mod control;
mod service;
mod socket;
mod sys;
mod trace;
mod wire;

use std::ffi::{CStr, OsString};
use std::fs;
use std::io;
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::{self, Command};
use std::sync::Arc;

use control::Control;

fn boot_mounts() -> io::Result<()> {
    sys::mount(c"devtmpfs", c"/dev", c"devtmpfs", libc::MS_NOSUID, None)?;
    match fs::create_dir("/dev/pts") {
        Err(error) if error.kind() != io::ErrorKind::AlreadyExists => return Err(error),
        _ => {}
    }
    sys::mount(
        c"devpts",
        c"/dev/pts",
        c"devpts",
        libc::MS_NOSUID | libc::MS_NOEXEC,
        Some(c"mode=0620,ptmxmode=0666"),
    )?;
    sys::mount(
        c"proc",
        c"/proc",
        c"proc",
        libc::MS_NOSUID | libc::MS_NOEXEC | libc::MS_NODEV,
        None,
    )?;
    sys::mount(
        c"sysfs",
        c"/sys",
        c"sysfs",
        libc::MS_NOSUID | libc::MS_NOEXEC | libc::MS_NODEV | libc::MS_RDONLY,
        None,
    )?;
    sys::mount(
        c"tmpfs",
        c"/tmp",
        c"tmpfs",
        libc::MS_NOSUID | libc::MS_NODEV,
        Some(c"mode=1777,size=64m"),
    )?;
    sys::mount(
        c"tmpfs",
        c"/run",
        c"tmpfs",
        libc::MS_NOSUID | libc::MS_NODEV,
        Some(c"mode=0755,size=160m"),
    )?;
    fs::create_dir_all("/run/sbox/svc")?;
    fs::create_dir_all("/run/sbox/svc-bin")?;
    sys::mount_workspace(sys::WORKSPACE)?;
    if Path::new("/dev/pmem1").try_exists()? {
        sys::mount(
            c"/dev/pmem1",
            c"/opt/runtimes",
            c"erofs",
            libc::MS_RDONLY | libc::MS_NOSUID | libc::MS_NODEV,
            Some(c"dax=always"),
        )?;
    }
    Ok(())
}

fn kernel_option<'a>(command_line: &'a str, name: &str) -> Option<&'a str> {
    command_line
        .split_ascii_whitespace()
        .filter_map(|arg| arg.split_once('='))
        .find(|&(key, _)| key == name)
        .map(|(_, value)| value)
}

fn proxy_port(command_line: &str) -> Option<u16> {
    let port = std::env::var("SBOX_PROXY_PORT").ok();
    port.as_deref()
        .or_else(|| kernel_option(command_line, "sbox.proxyport"))
        .and_then(|value| value.parse().ok())
        .filter(|value| (8102..=8354).contains(value))
}

fn agent(args: &[OsString]) -> io::Result<()> {
    let model = if Path::new("/run/sbox/model.sock").try_exists()? {
        Some(socket::model_listener()?)
    } else {
        None
    };
    sys::drop_identity()?;
    std::env::set_current_dir(sys::WORKSPACE_NAME)?;
    if let Some(listener) = model {
        if sys::check(unsafe { libc::fork() })? == 0 {
            // Agent mode is single-threaded at fork. The child retains only its
            // unprivileged loopback listener inside the Agent Box namespace.
            if let Err(error) = socket::accept_clients(listener, false, socket::relay) {
                eprintln!("sbox-guest: model relay: {error}");
            }
            unsafe {
                libc::_exit(1);
            }
        }
    }
    Err(Command::new(&args[0]).args(&args[1..]).exec())
}

fn serve(
    workspace: &CStr,
    vm_mode: bool,
    cmdline: &str,
    boot_timing: Option<trace::BootTiming>,
) -> impl Fn(fs::File) + Clone + Send + 'static {
    let control = Arc::new(Control::new(
        workspace.into(),
        vm_mode,
        proxy_port(cmdline),
        boot_timing,
    ));
    move |client| {
        // A disconnected client does not affect the service or leave its process group live.
        let _ = control.serve(client);
    }
}

fn run(args: &[OsString]) -> io::Result<()> {
    let unix_mode = if cfg!(feature = "qualification") {
        "--qualification-unix"
    } else {
        "--unix"
    };
    if cfg!(feature = "qualification")
        && (process::id() != 1
            || !matches!(
                args.first().and_then(|arg| arg.to_str()),
                Some("--qualification-unix" | "--test-channel")
            ))
    {
        return Err(io::Error::other(
            "qualification guest requires its private test namespace and transport",
        ));
    }
    if args.len() >= 2 && args[0] == "--agent" {
        return agent(&args[1..]);
    }
    if unsafe { libc::geteuid() } != 0 {
        return Err(io::Error::other(
            "sbox-guest requires the sandbox's privileged identity",
        ));
    }
    if args.len() == 1 && args[0] == "--boot-inspect" && unsafe { libc::getppid() } == 1 {
        return trace::collect(&mut io::stdout().lock());
    }
    sys::subreaper()?;
    #[cfg(feature = "qualification")]
    if args.len() == 2 && args[0] == "--test-channel" {
        let gate = args[1]
            .to_str()
            .and_then(|value| value.parse::<i32>().ok())
            .filter(|&fd| fd >= 3)
            .ok_or_else(|| io::Error::other("invalid guest test channel"))?;
        return socket::serve_channel(gate, serve(sys::WORKSPACE, false, "", None));
    }
    if args.is_empty() && process::id() == 1 {
        let pid1 = trace::uptime_us();
        boot_mounts().map_err(|error| io::Error::other(format!("VM mounts: {error}")))?;
        let cmdline = fs::read_to_string("/proc/cmdline")?;
        if let Some(ip) = kernel_option(&cmdline, "sbox.ipv4") {
            socket::configure_ipv4(ip)
                .map_err(|error| io::Error::other(format!("VM network: {error}")))?;
        }
        let listener = socket::vsock_listener()?;
        socket::listen(&listener)?;
        let boot_timing =
            (kernel_option(&cmdline, "sbox.boot-report") == Some("1")).then(|| trace::BootTiming {
                pid1,
                ready: trace::uptime_us(),
            });
        socket::accept_clients(
            listener,
            true,
            serve(sys::WORKSPACE, true, &cmdline, boot_timing),
        )
    } else if (2..=3).contains(&args.len()) && args[0] == unix_mode {
        let path = sys::c_string(&args[1])?;
        let workspace = args.get(2).map(sys::c_string).transpose()?;
        let listener = socket::unix_listener(&path)?;
        socket::listen(&listener)?;
        socket::accept_clients(
            listener,
            false,
            serve(
                workspace.as_deref().unwrap_or(sys::WORKSPACE),
                false,
                "",
                None,
            ),
        )
    } else {
        eprintln!("usage: sbox-guest --unix SOCKET [WORKSPACE] | --agent COMMAND [ARG...] | --capabilities");
        process::exit(2);
    }
}

fn main() {
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    if !cfg!(feature = "qualification") && args.len() == 1 && args[0] == "--capabilities" {
        println!("static-ipv4");
        return;
    }
    if let Err(error) = run(&args) {
        eprintln!("sbox-guest: {error}");
        process::exit(1);
    }
}
