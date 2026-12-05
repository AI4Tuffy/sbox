use std::ffi::{CStr, CString, OsStr};
use std::fs::File;
use std::io::{self, Read};
use std::mem::MaybeUninit;
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, RawFd};
use std::os::unix::ffi::OsStrExt;
use std::ptr;

use libc::{c_char, c_int, c_ulong, pid_t};

pub const WORKSPACE: &CStr = c"/workspace";
pub const WORKSPACE_NAME: &str = "/workspace";
const COMMAND_PATH: &str = "/opt/runtimes/bin:/usr/local/bin:/usr/bin:/bin";
#[cfg(not(feature = "qualification"))]
pub(crate) const EXEC_UID: libc::uid_t = 1000;
#[cfg(feature = "qualification")]
pub(crate) const EXEC_UID: libc::uid_t = 0;

pub fn check(result: c_int) -> io::Result<c_int> {
    if result < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(result)
    }
}

pub fn take_fd(result: c_int) -> io::Result<File> {
    check(result).map(|fd| unsafe { File::from_raw_fd(fd) })
}

pub fn close(file: File) -> io::Result<()> {
    check(unsafe { libc::close(file.into_raw_fd()) }).map(drop)
}

pub fn c_string(value: impl AsRef<OsStr>) -> io::Result<CString> {
    CString::new(value.as_ref().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "argument contains NUL"))
}

pub fn mount(
    source: &CStr,
    target: &CStr,
    fs: &CStr,
    flags: c_ulong,
    data: Option<&CStr>,
) -> io::Result<()> {
    let data = data.map_or(ptr::null(), |value| value.as_ptr().cast());
    check(unsafe { libc::mount(source.as_ptr(), target.as_ptr(), fs.as_ptr(), flags, data) })
        .map(drop)
}

pub fn mount_workspace(workspace: &CStr) -> io::Result<()> {
    mount(
        c"workspace",
        workspace,
        c"virtiofs",
        libc::MS_NOSUID | libc::MS_NODEV,
        None,
    )
}

pub fn open_workspace(workspace: &CStr) -> io::Result<File> {
    take_fd(unsafe {
        libc::open(
            workspace.as_ptr(),
            libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    })
}

fn safe_dir(parent: &File, name: &CStr) -> io::Result<File> {
    let parent = parent.as_raw_fd();
    if let Err(error) = check(unsafe { libc::mkdirat(parent, name.as_ptr(), 0o755) }) {
        if error.raw_os_error() != Some(libc::EEXIST) {
            return Err(error);
        }
    }
    take_fd(unsafe {
        libc::openat(
            parent,
            name.as_ptr(),
            libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    })
}

pub fn open_log(workspace: &CStr, id: &str) -> io::Result<File> {
    let root = open_workspace(workspace)?;
    let metadata = safe_dir(&root, c".sbox")?;
    let logs = safe_dir(&metadata, c"logs")?;
    let name = c_string(format!("{id}.log"))?;
    take_fd(unsafe {
        libc::openat(
            logs.as_raw_fd(),
            name.as_ptr(),
            libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL | libc::O_NOFOLLOW | libc::O_CLOEXEC,
            0o644,
        )
    })
}

pub fn subreaper() -> io::Result<()> {
    check(unsafe { libc::prctl(libc::PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) }).map(drop)
}

pub fn nonblocking(fd: RawFd) -> io::Result<()> {
    let flags = check(unsafe { libc::fcntl(fd, libc::F_GETFL) })?;
    check(unsafe { libc::fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) }).map(drop)
}

pub fn poll(fds: &mut [libc::pollfd], timeout: c_int) -> io::Result<c_int> {
    loop {
        let result =
            check(unsafe { libc::poll(fds.as_mut_ptr(), fds.len() as libc::nfds_t, timeout) });
        if !result
            .as_ref()
            .is_err_and(|error| error.kind() == io::ErrorKind::Interrupted)
        {
            return result;
        }
    }
}

pub fn pipe() -> io::Result<(File, File)> {
    let mut fds = [-1; 2];
    check(unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC) })?;
    Ok(unsafe { (File::from_raw_fd(fds[0]), File::from_raw_fd(fds[1])) })
}

pub fn pty() -> io::Result<(File, File)> {
    let flags = libc::O_RDWR | libc::O_NOCTTY | libc::O_CLOEXEC;
    let master = take_fd(unsafe { libc::open(c"/dev/ptmx".as_ptr(), flags) })?;
    check(unsafe { libc::ioctl(master.as_raw_fd(), libc::TIOCSPTLCK, &0) })?;
    // Opening the peer by ioctl keeps both descriptors CLOEXEC from creation.
    let slave = take_fd(unsafe { libc::ioctl(master.as_raw_fd(), libc::TIOCGPTPEER, flags) })?;
    let size = libc::winsize {
        ws_row: 24,
        ws_col: 80,
        ws_xpixel: 0,
        ws_ypixel: 0,
    };
    check(unsafe { libc::ioctl(master.as_raw_fd(), libc::TIOCSWINSZ, &size) })?;
    Ok((master, slave))
}

pub fn drop_identity() -> io::Result<()> {
    if unsafe { libc::geteuid() } != 0 {
        return Err(io::Error::from_raw_os_error(libc::EPERM));
    }
    // A restricted user namespace may prohibit setgroups. In that case the
    // supplementary identity must already be equivalent to the target GID.
    if let Err(error) = check(unsafe { libc::setgroups(0, ptr::null()) }) {
        let mut group = 0;
        if error.raw_os_error() != Some(libc::EPERM)
            || !matches!(
                (unsafe { libc::getgroups(1, &mut group) }, group),
                (0, _) | (1, EXEC_UID)
            )
        {
            return Err(error);
        }
    }
    check(unsafe { libc::setresgid(EXEC_UID, EXEC_UID, EXEC_UID) })?;
    check(unsafe { libc::setresuid(EXEC_UID, EXEC_UID, EXEC_UID) }).map(drop)
}

fn filter(code: u16, value: u32, yes: u8, no: u8) -> libc::sock_filter {
    libc::sock_filter {
        code,
        jt: yes,
        jf: no,
        k: value,
    }
}

fn command_filter() -> Vec<libc::sock_filter> {
    const LOAD: u16 = 0x20; // BPF_LD | BPF_W | BPF_ABS
    const EQUAL: u16 = 0x15; // BPF_JMP | BPF_JEQ | BPF_K
    const AT_LEAST: u16 = 0x35; // BPF_JMP | BPF_JGE | BPF_K
    const MASK: u16 = 0x45; // BPF_JMP | BPF_JSET | BPF_K
    const RETURN: u16 = 0x06; // BPF_RET | BPF_K
    const KILL: u32 = libc::SECCOMP_RET_KILL_PROCESS;
    const DENY: u32 = libc::SECCOMP_RET_ERRNO | libc::EPERM as u32;
    const NO_SYSCALL: u32 = libc::SECCOMP_RET_ERRNO | libc::ENOSYS as u32;
    const NR: u32 = 0;
    const ARCH: u32 = 4;
    const ARG_0_LOW: u32 = 16;
    #[cfg(target_arch = "x86_64")]
    const NATIVE_ARCH: u32 = 0xc000003e;
    #[cfg(target_arch = "aarch64")]
    const NATIVE_ARCH: u32 = 0xc00000b7;

    let mut rules = vec![
        filter(LOAD, ARCH, 0, 0),
        filter(EQUAL, NATIVE_ARCH, 1, 0),
        filter(RETURN, KILL, 0, 0),
        filter(LOAD, NR, 0, 0),
    ];
    if cfg!(target_arch = "x86_64") {
        rules.extend([
            filter(AT_LEAST, 0x40000000, 0, 1),
            filter(RETURN, KILL, 0, 0),
        ]);
    }
    for call in [
        libc::SYS_setsid,
        libc::SYS_setpgid,
        libc::SYS_setns,
        libc::SYS_unshare,
        libc::SYS_ptrace,
        libc::SYS_pidfd_getfd,
        libc::SYS_bpf,
        libc::SYS_perf_event_open,
        libc::SYS_userfaultfd,
        libc::SYS_io_uring_setup,
        libc::SYS_keyctl,
        libc::SYS_mount,
        libc::SYS_umount2,
    ] {
        rules.extend([filter(EQUAL, call as u32, 0, 1), filter(RETURN, DENY, 0, 0)]);
    }
    rules.extend([
        filter(EQUAL, libc::SYS_socket as u32, 0, 4),
        filter(LOAD, ARG_0_LOW, 0, 0),
        filter(EQUAL, libc::AF_VSOCK as u32, 1, 0),
        filter(EQUAL, libc::AF_PACKET as u32, 0, 1),
        filter(RETURN, DENY, 0, 0),
        filter(LOAD, NR, 0, 0),
        filter(EQUAL, libc::SYS_clone3 as u32, 0, 1),
        filter(RETURN, NO_SYSCALL, 0, 0),
        filter(EQUAL, libc::SYS_clone as u32, 0, 3),
        filter(LOAD, ARG_0_LOW, 0, 0),
        filter(MASK, 0x7e020080, 0, 1), // CLONE_NEW* and CLONE_NEWTIME
        filter(RETURN, DENY, 0, 0),
        filter(RETURN, libc::SECCOMP_RET_ALLOW, 0, 0),
    ]);
    rules
}

pub struct Command<'a> {
    workspace: &'a CStr,
    paths: Vec<CString>,
    _arguments: Vec<CString>,
    _environment: Vec<CString>,
    argv: Vec<*const c_char>,
    envp: Vec<*const c_char>,
    rules: Vec<libc::sock_filter>,
}

fn pointers(values: &[CString]) -> Vec<*const c_char> {
    values
        .iter()
        .map(|s| s.as_ptr())
        .chain([ptr::null()])
        .collect()
}

impl<'a> Command<'a> {
    pub fn new(
        workspace: &'a CStr,
        args: &[String],
        proxy_port: Option<u16>,
        terminal: bool,
    ) -> io::Result<Self> {
        let paths = if terminal {
            vec![c"/bin/sh".into()]
        } else if args[0].contains('/') {
            vec![c_string(&args[0])?]
        } else {
            COMMAND_PATH
                .split(':')
                .map(|dir| c_string(format!("{dir}/{}", args[0])))
                .collect::<io::Result<_>>()?
        };
        let arguments = args.iter().map(c_string).collect::<io::Result<Vec<_>>>()?;
        let mut environment = vec![
            c_string(format!("PATH={COMMAND_PATH}"))?,
            c"HOME=/workspace".into(),
            c"LANG=C.UTF-8".into(),
        ];
        if terminal {
            environment.push(c"TERM=xterm-256color".into());
        }
        if let Some(port) = proxy_port {
            environment.push(c_string(format!("http_proxy=http://10.82.0.1:{port}"))?);
            environment.push(c_string(format!("https_proxy=http://10.82.0.1:{port}"))?);
            environment.push(c_string(format!("HTTP_PROXY=http://10.82.0.1:{port}"))?);
            environment.push(c_string(format!("HTTPS_PROXY=http://10.82.0.1:{port}"))?);
            environment.push(c"no_proxy=127.0.0.1,localhost,10.82.0.0/24".into());
            environment.push(c"NO_PROXY=127.0.0.1,localhost,10.82.0.0/24".into());
        }
        Ok(Self {
            workspace,
            paths,
            argv: pointers(&arguments),
            envp: pointers(&environment),
            _arguments: arguments,
            _environment: environment,
            rules: command_filter(),
        })
    }

    pub fn spawn(&self, output: &File) -> io::Result<pid_t> {
        let input = take_fd(unsafe {
            libc::open(c"/dev/null".as_ptr(), libc::O_RDONLY | libc::O_CLOEXEC)
        })?;
        let pid = check(unsafe { libc::fork() })?;
        if pid == 0 {
            unsafe { self.child(input.as_raw_fd(), output.as_raw_fd(), None) };
        }
        // Establish the group before making the execution visible to cancellation.
        if let Err(error) = check(unsafe { libc::setpgid(pid, pid) }) {
            if !matches!(error.raw_os_error(), Some(libc::EACCES | libc::ESRCH)) {
                abort_start(pid);
                return Err(error);
            }
        }
        Ok(pid)
    }

    pub fn spawn_terminal(&self, slave: &File) -> io::Result<pid_t> {
        let (mut read, ready) = pipe()?;
        let pid = check(unsafe { libc::fork() })?;
        if pid == 0 {
            unsafe {
                libc::close(read.as_raw_fd());
                self.child(
                    slave.as_raw_fd(),
                    slave.as_raw_fd(),
                    Some(ready.as_raw_fd()),
                );
            }
        }
        drop(ready);
        let mut mark = [0];
        if read.read_exact(&mut mark).is_err() || mark != *b"1" {
            abort_start(pid);
            return Err(io::Error::other("could not start isolated terminal"));
        }
        Ok(pid)
    }

    // The daemon can have other active threads at fork. This path uses only
    // prepared data and libc calls until exec or _exit, with no unwinding.
    unsafe fn child(&self, input: RawFd, output: RawFd, ready: Option<RawFd>) -> ! {
        let group = if ready.is_some() {
            libc::setsid() >= 0 && libc::ioctl(input, libc::TIOCSCTTY, 0) == 0
        } else {
            libc::setpgid(0, 0) == 0
        };
        let filter = libc::sock_fprog {
            len: self.rules.len() as u16,
            filter: self.rules.as_ptr().cast_mut(),
        };
        if !group
            || libc::dup2(input, libc::STDIN_FILENO) < 0
            || libc::dup2(output, libc::STDOUT_FILENO) < 0
            || libc::dup2(output, libc::STDERR_FILENO) < 0
            || drop_identity().is_err()
            || libc::chdir(self.workspace.as_ptr()) != 0
            || libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0
            || libc::prctl(libc::PR_SET_SECCOMP, libc::SECCOMP_MODE_FILTER, &filter) != 0
        {
            let reason = b"sbox-guest: command isolation setup failed\n";
            if ready.is_none() {
                libc::write(output, reason.as_ptr().cast(), reason.len());
            }
            libc::_exit(126);
        }
        if let Some(ready) = ready {
            if libc::write(ready, b"1".as_ptr().cast(), 1) != 1 {
                libc::_exit(126);
            }
            libc::close(ready);
        }
        libc::signal(libc::SIGPIPE, libc::SIG_DFL);
        for path in &self.paths {
            libc::execve(path.as_ptr(), self.argv.as_ptr(), self.envp.as_ptr());
        }
        if ready.is_none() {
            let reason = b"sbox-guest: could not exec command\n";
            libc::write(libc::STDERR_FILENO, reason.as_ptr().cast(), reason.len());
        }
        libc::_exit(127);
    }
}

fn abort_start(pid: pid_t) {
    unsafe {
        libc::kill(-pid, libc::SIGKILL);
        libc::kill(pid, libc::SIGKILL);
        while libc::waitpid(pid, ptr::null_mut(), 0) < 0
            && io::Error::last_os_error().kind() == io::ErrorKind::Interrupted
        {}
    }
}

pub fn kill_group(pid: pid_t) -> io::Result<()> {
    match check(unsafe { libc::kill(-pid, libc::SIGKILL) }) {
        Err(error) if error.raw_os_error() != Some(libc::ESRCH) => Err(error),
        _ => Ok(()),
    }
}

pub fn leader_exited(pid: pid_t) -> io::Result<bool> {
    let mut info = MaybeUninit::<libc::siginfo_t>::zeroed();
    let result = unsafe {
        libc::waitid(
            libc::P_PID,
            pid as libc::id_t,
            info.as_mut_ptr(),
            libc::WEXITED | libc::WNOHANG | libc::WNOWAIT,
        )
    };
    match check(result) {
        Ok(_) => Ok(unsafe { info.assume_init().si_pid() } == pid),
        Err(error) if error.kind() == io::ErrorKind::Interrupted => Ok(false),
        Err(error) => Err(error),
    }
}

pub fn reap_group(pid: pid_t, status: &mut Option<c_int>) -> io::Result<bool> {
    if status.is_none() {
        let mut value = 0;
        match check(unsafe { libc::waitpid(pid, &mut value, libc::WNOHANG) }) {
            Ok(0) => {
                kill_group(pid)?;
                return Ok(false);
            }
            Ok(_) => *status = Some(value),
            Err(error) if error.kind() == io::ErrorKind::Interrupted => return Ok(false),
            Err(error) => return Err(error),
        }
    }
    loop {
        match check(unsafe { libc::waitpid(-pid, ptr::null_mut(), libc::WNOHANG) }) {
            Ok(0) => break,
            Ok(_) => continue,
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(error) if error.raw_os_error() == Some(libc::ECHILD) => break,
            Err(error) => return Err(error),
        }
    }
    match check(unsafe { libc::kill(-pid, libc::SIGKILL) }) {
        Ok(_) => Ok(false),
        Err(error) if error.raw_os_error() == Some(libc::ESRCH) => Ok(true),
        Err(error) => Err(error),
    }
}

pub fn exit_code(status: c_int) -> c_int {
    if libc::WIFEXITED(status) {
        libc::WEXITSTATUS(status)
    } else {
        128 + libc::WTERMSIG(status)
    }
}

#[cfg(test)]
mod reap_tests {
    use super::*;
    use std::{
        os::unix::process::CommandExt,
        process::Command,
        time::{Duration, Instant},
    };
    #[test]
    fn reaping_a_live_group_resends_kill_until_gone() {
        let child = Command::new("/bin/sleep")
            .arg("30")
            .process_group(0)
            .spawn()
            .unwrap();
        let pid = child.id() as libc::pid_t;
        let mut status = None;
        let deadline = Instant::now() + Duration::from_secs(3);
        while !reap_group(pid, &mut status).unwrap() {
            assert!(Instant::now() < deadline);
            std::thread::sleep(Duration::from_millis(2));
        }
        assert_eq!(exit_code(status.unwrap()), 128 + libc::SIGKILL);
    }
}
