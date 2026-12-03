use std::ffi::CStr;
use std::fs::File;
use std::io::{self, Read, Write};
use std::mem;
use std::net::Ipv4Addr;
use std::os::fd::{AsRawFd, RawFd};
use std::ptr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc::{sync_channel, TrySendError};
use std::thread;

use crate::sys;

const GUEST_PORT: u32 = 1024;
const MODEL_PORT: u16 = 8174;
const CLIENT_LIMIT: usize = 64;
static CLIENTS: AtomicUsize = AtomicUsize::new(0);

fn socket(domain: libc::c_int, kind: libc::c_int) -> io::Result<File> {
    sys::take_fd(unsafe { libc::socket(domain, kind | libc::SOCK_CLOEXEC, 0) })
}

fn bind<T>(socket: &File, address: &T) -> io::Result<()> {
    sys::check(unsafe {
        libc::bind(
            socket.as_raw_fd(),
            ptr::from_ref(address).cast(),
            mem::size_of::<T>() as libc::socklen_t,
        )
    })
    .map(drop)
}

pub fn listen(socket: &File) -> io::Result<()> {
    sys::check(unsafe { libc::listen(socket.as_raw_fd(), CLIENT_LIMIT as libc::c_int) }).map(drop)
}

fn unix_address(path: &CStr) -> io::Result<libc::sockaddr_un> {
    let mut address: libc::sockaddr_un = unsafe { mem::zeroed() };
    let path = path.to_bytes_with_nul();
    if path.len() > address.sun_path.len() {
        return Err(io::Error::from_raw_os_error(libc::ENAMETOOLONG));
    }
    address.sun_family = libc::AF_UNIX as libc::sa_family_t;
    for (dest, value) in address.sun_path.iter_mut().zip(path) {
        *dest = *value as libc::c_char;
    }
    Ok(address)
}

pub fn unix_listener(path: &CStr) -> io::Result<File> {
    let address = unix_address(path)?;
    let socket = socket(libc::AF_UNIX, libc::SOCK_STREAM)?;
    // A socket created by this single-threaded startup is owner-only.
    let mask = unsafe { libc::umask(0o177) };
    let bound = bind(&socket, &address);
    unsafe {
        libc::umask(mask);
    }
    bound?;
    Ok(socket)
}

pub fn vsock_listener() -> io::Result<File> {
    let mut address: libc::sockaddr_vm = unsafe { mem::zeroed() };
    address.svm_family = libc::AF_VSOCK as libc::sa_family_t;
    address.svm_port = GUEST_PORT;
    address.svm_cid = libc::VMADDR_CID_ANY;
    let socket = socket(libc::AF_VSOCK, libc::SOCK_STREAM)?;
    bind(&socket, &address)?;
    Ok(socket)
}

pub fn set_request_timeout(socket: &File) -> io::Result<()> {
    let timeout = libc::timeval {
        tv_sec: 5,
        tv_usec: 0,
    };
    for option in [libc::SO_RCVTIMEO, libc::SO_SNDTIMEO] {
        sys::check(unsafe {
            libc::setsockopt(
                socket.as_raw_fd(),
                libc::SOL_SOCKET,
                option,
                ptr::from_ref(&timeout).cast(),
                mem::size_of_val(&timeout) as libc::socklen_t,
            )
        })?;
    }
    Ok(())
}

struct ClientPermit;

impl Drop for ClientPermit {
    fn drop(&mut self) {
        CLIENTS.fetch_sub(1, Ordering::Relaxed);
    }
}

// A zero-capacity handoff keeps one worker warm for short host RPCs.
// Busy execs, terminals and relays continue to get independent workers so
// a blocked client cannot hold up cancel, remount or subsequent admission.
fn dispatcher(
    handler: impl Fn(File) + Clone + Send + 'static,
) -> io::Result<impl Fn(File) -> io::Result<()>> {
    let (sender, receiver) = sync_channel::<(File, ClientPermit)>(0);
    let worker = handler.clone();
    thread::Builder::new()
        .name("guest-rpc".into())
        .spawn(move || {
            while let Ok((client, _permit)) = receiver.recv() {
                worker(client);
            }
        })?;
    Ok(move |client| {
        let occupied = CLIENTS.fetch_add(1, Ordering::Relaxed);
        let permit = ClientPermit;
        if occupied >= CLIENT_LIMIT {
            return Ok(());
        }
        match sender.try_send((client, permit)) {
            Ok(()) => Ok(()),
            Err(TrySendError::Disconnected(_)) => Err(io::Error::other("guest RPC worker stopped")),
            Err(TrySendError::Full((client, permit))) => {
                let run = handler.clone();
                if let Err(error) = thread::Builder::new().spawn(move || {
                    let _permit = permit;
                    run(client);
                }) {
                    // OS resource exhaustion rejects this one client. Dropping
                    // the closure releases the descriptor and admission permit.
                    eprintln!("sbox-guest: could not start client worker: {error}");
                }
                Ok(())
            }
        }
    })
}

pub fn accept_clients(
    listener: File,
    require_host: bool,
    handler: impl Fn(File) + Clone + Send + 'static,
) -> io::Result<()> {
    let dispatch = dispatcher(handler)?;
    loop {
        let mut peer: libc::sockaddr_vm = unsafe { mem::zeroed() };
        let mut len = mem::size_of_val(&peer) as libc::socklen_t;
        let (address, size) = if require_host {
            (ptr::from_mut(&mut peer).cast(), &mut len as *mut _)
        } else {
            (ptr::null_mut(), ptr::null_mut())
        };
        let client = match sys::take_fd(unsafe {
            libc::accept4(listener.as_raw_fd(), address, size, libc::SOCK_CLOEXEC)
        }) {
            Ok(client) => client,
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(error) => return Err(error),
        };
        if !require_host
            || (len as usize == mem::size_of_val(&peer)
                && peer.svm_family == libc::AF_VSOCK as libc::sa_family_t
                && peer.svm_cid == libc::VMADDR_CID_HOST)
        {
            dispatch(client)?;
        }
    }
}

fn ifreq(name: &[u8]) -> libc::ifreq {
    let mut request: libc::ifreq = unsafe { mem::zeroed() };
    for (dest, byte) in request.ifr_name.iter_mut().zip(name) {
        *dest = *byte as libc::c_char;
    }
    request
}

fn enable_interface(fd: RawFd, request: &mut libc::ifreq) -> io::Result<()> {
    sys::check(unsafe { libc::ioctl(fd, libc::SIOCGIFFLAGS as _, ptr::from_mut(request)) })?;
    let current = unsafe { request.ifr_ifru.ifru_flags };
    let up = current | libc::IFF_UP as libc::c_short;
    if current != up {
        request.ifr_ifru.ifru_flags = up;
        sys::check(unsafe { libc::ioctl(fd, libc::SIOCSIFFLAGS as _, ptr::from_mut(request)) })?;
    }
    Ok(())
}

fn inet_address(ip: Ipv4Addr, port: u16) -> libc::sockaddr_in {
    libc::sockaddr_in {
        sin_family: libc::AF_INET as libc::sa_family_t,
        sin_port: port.to_be(),
        sin_addr: libc::in_addr {
            s_addr: u32::from_ne_bytes(ip.octets()),
        },
        sin_zero: [0; 8],
    }
}

fn lab_ipv4(ip: &str) -> io::Result<Ipv4Addr> {
    let address: Ipv4Addr = ip
        .parse()
        .map_err(|_| io::Error::other("invalid sbox.ipv4 address"))?;
    let [a, b, c, host] = address.octets();
    if [a, b, c] != [10, 82, 0] || !(2..=254).contains(&host) {
        return Err(io::Error::other("sbox.ipv4 is outside the sandbox network"));
    }
    Ok(address)
}

pub fn configure_ipv4(ip: &str) -> io::Result<()> {
    let address = lab_ipv4(ip)?;
    let socket = socket(libc::AF_INET, libc::SOCK_DGRAM)?;
    let fd = socket.as_raw_fd();
    let mut request = ifreq(b"eth0");
    for (operation, ip) in [
        (libc::SIOCSIFADDR, address),
        (libc::SIOCSIFNETMASK, Ipv4Addr::new(255, 255, 255, 0)),
        (libc::SIOCSIFBRDADDR, Ipv4Addr::new(10, 82, 0, 255)),
    ] {
        request.ifr_ifru.ifru_addr = unsafe { mem::transmute(inet_address(ip, 0)) };
        sys::check(unsafe { libc::ioctl(fd, operation as _, &mut request) })?;
    }
    enable_interface(fd, &mut request)
}

pub fn model_listener() -> io::Result<File> {
    let setup = socket(libc::AF_INET, libc::SOCK_DGRAM)?;
    enable_interface(setup.as_raw_fd(), &mut ifreq(b"lo"))?;
    let listener = socket(libc::AF_INET, libc::SOCK_STREAM)?;
    bind(&listener, &inet_address(Ipv4Addr::LOCALHOST, MODEL_PORT))?;
    listen(&listener)?;
    Ok(listener)
}

pub fn relay(client: File) {
    let connect = || -> io::Result<File> {
        let address = unix_address(c"/run/sbox/model.sock")?;
        let upstream = socket(libc::AF_UNIX, libc::SOCK_STREAM)?;
        sys::check(unsafe {
            libc::connect(
                upstream.as_raw_fd(),
                ptr::from_ref(&address).cast(),
                mem::size_of_val(&address) as libc::socklen_t,
            )
        })?;
        Ok(upstream)
    };
    if let Ok(upstream) = connect() {
        pump_pair(&client, &upstream, None);
    }
}

struct Flow {
    bytes: Box<[u8]>,
    from: usize,
    to: usize,
    ended: bool,
}

impl Flow {
    fn new() -> Self {
        Self {
            bytes: vec![0; 16384].into_boxed_slice(),
            from: 0,
            to: 0,
            ended: false,
        }
    }
    fn pending(&self) -> bool {
        self.from != self.to
    }
}

pub fn pump_pair(first: &File, second: &File, stop: Option<&File>) {
    let mut peers = [first, second];
    let fds = [first.as_raw_fd(), second.as_raw_fd()];
    if fds.iter().any(|&fd| sys::nonblocking(fd).is_err()) {
        return;
    }
    let mut flow = [Flow::new(), Flow::new()];
    while flow.iter().any(|flow| !flow.ended || flow.pending()) {
        let mut pollers = [0, 1, 2].map(|i| {
            if i == 2 {
                return libc::pollfd {
                    fd: stop.map_or(-1, AsRawFd::as_raw_fd),
                    events: libc::POLLIN,
                    revents: 0,
                };
            }
            let mut events = 0;
            if !flow[i].ended && !flow[i].pending() {
                events |= libc::POLLIN;
            }
            if flow[1 - i].pending() {
                events |= libc::POLLOUT;
            }
            libc::pollfd {
                fd: if events == 0 { -1 } else { fds[i] },
                events,
                revents: 0,
            }
        });
        if sys::poll(&mut pollers, -1).is_err() || pollers[2].revents != 0 {
            return;
        }
        for (i, poller) in pollers[..2].iter().enumerate() {
            let events = poller.revents;
            if events & (libc::POLLIN | libc::POLLHUP | libc::POLLERR) != 0
                && !flow[i].ended
                && !flow[i].pending()
            {
                match peers[i].read(&mut flow[i].bytes) {
                    Ok(n) if n > 0 => {
                        flow[i].from = 0;
                        flow[i].to = n;
                    }
                    Err(error) if transient(&error) => {}
                    _ => {
                        flow[i].ended = true;
                        if stop.is_some() {
                            return;
                        }
                        unsafe {
                            libc::shutdown(fds[1 - i], libc::SHUT_WR);
                        }
                    }
                }
            }
            let outgoing = &mut flow[1 - i];
            if events & (libc::POLLOUT | libc::POLLHUP | libc::POLLERR) != 0 && outgoing.pending() {
                match peers[i].write(&outgoing.bytes[outgoing.from..outgoing.to]) {
                    Ok(n) if n > 0 => outgoing.from += n,
                    Err(error) if transient(&error) => {}
                    _ => return,
                }
            }
        }
    }
}

fn transient(error: &io::Error) -> bool {
    matches!(
        error.kind(),
        io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
    )
}

#[cfg(feature = "qualification")]
pub fn serve_channel(
    gate: RawFd,
    handler: impl Fn(File) + Clone + Send + 'static,
) -> io::Result<()> {
    sys::check(unsafe { libc::fcntl(gate, libc::F_SETFD, libc::FD_CLOEXEC) })?;
    let dispatch = dispatcher(handler)?;
    loop {
        let mut mark: u8 = 0;
        let mut vector = libc::iovec {
            iov_base: ptr::from_mut(&mut mark).cast(),
            iov_len: 1,
        };
        let mut control = [0_usize; 4];
        let mut message: libc::msghdr = unsafe { mem::zeroed() };
        message.msg_iov = &mut vector;
        message.msg_iovlen = 1;
        message.msg_control = control.as_mut_ptr().cast();
        let size = mem::size_of::<RawFd>() as libc::c_uint;
        message.msg_controllen = unsafe { libc::CMSG_SPACE(size) } as _;
        let bytes = unsafe { libc::recvmsg(gate, &mut message, libc::MSG_CMSG_CLOEXEC) };
        if bytes == 0 {
            return Ok(());
        }
        if bytes < 0 {
            let error = io::Error::last_os_error();
            if error.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(error);
        }
        let header = unsafe { libc::CMSG_FIRSTHDR(&message) };
        if header.is_null()
            || message.msg_flags & libc::MSG_CTRUNC != 0
            || unsafe {
                (*header).cmsg_type != libc::SCM_RIGHTS
                    || (*header).cmsg_level != libc::SOL_SOCKET
                    || (*header).cmsg_len as usize != libc::CMSG_LEN(size) as usize
            }
        {
            return Err(io::Error::other("invalid guest test channel descriptor"));
        }
        let received = unsafe { libc::CMSG_DATA(header).cast::<RawFd>().read_unaligned() };
        dispatch(sys::take_fd(received)?)?;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn vm_address_is_a_lab_peer() {
        assert_eq!(lab_ipv4("10.82.0.2").unwrap(), Ipv4Addr::new(10, 82, 0, 2));
        assert_eq!(
            lab_ipv4("10.82.0.254").unwrap(),
            Ipv4Addr::new(10, 82, 0, 254)
        );
        for invalid in [
            "10.82.0.0",
            "10.82.0.1",
            "10.82.0.255",
            "10.82.1.2",
            "127.0.0.1",
            "10.82.0.2/24",
            "::1",
        ] {
            assert!(lab_ipv4(invalid).is_err(), "accepted {invalid}");
        }
    }
}
