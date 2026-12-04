use crate::{sys, wire};
use serde_json::{json, Value};
use std::ffi::CStr;
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read, Seek, SeekFrom, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::time::{Duration, Instant};

const LOG_LIMIT: usize = 16 << 20;
const LOG_DIR: &str = "/run/sbox/svc";
const BIN_DIR: &str = "/run/sbox/svc-bin";
pub struct Service {
    stop: AtomicBool,
    state: Mutex<String>,
    changed: Condvar,
}
impl Service {
    pub fn new() -> Self {
        Self {
            stop: AtomicBool::new(false),
            state: Mutex::new("starting".into()),
            changed: Condvar::new(),
        }
    }
    pub fn status(&self) -> String {
        self.state.lock().unwrap().clone()
    }
    pub fn finish(&self, msg: String) {
        *self.state.lock().unwrap() = msg;
        self.changed.notify_all()
    }
    pub fn stop(&self) -> io::Result<()> {
        self.stop.store(true, Ordering::Release);
        let (s, _) = self
            .changed
            .wait_timeout_while(self.state.lock().unwrap(), Duration::from_secs(4), |s| {
                s == "starting" || s == "running"
            })
            .unwrap();
        if *s == "starting" || *s == "running" {
            return Err(io::Error::other("service group did not stop"));
        }
        Ok(())
    }
    pub fn launch(
        self: &Arc<Self>,
        req: &wire::Request,
        workspace: &CStr,
        proxy: Option<u16>,
    ) -> io::Result<()> {
        let mut args = req.argv.clone();
        if args.is_empty() {
            return Err(io::Error::other("service command required"));
        }
        let cwd = if req.stage_bin {
            args[0] = stage(&args[0], &req.name, workspace)?;
            c"/tmp"
        } else {
            workspace
        };
        let log = OpenOptions::new()
            .create(true)
            .truncate(true)
            .write(true)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW)
            .open(Path::new(LOG_DIR).join(format!("{}.log", req.name)))?;
        let (input, output) = sys::pipe()?;
        sys::nonblocking(input.as_raw_fd())?;
        let cmd = sys::Command::new(cwd, &args, proxy, false)?;
        if self.stop.load(Ordering::Acquire) {
            return Err(io::Error::other("service cancelled during launch"));
        }
        let pid = cmd.spawn(&output)?;
        drop(output);
        *self.state.lock().unwrap() = "running".into();
        let handle = Arc::clone(self);
        if let Err(e) = std::thread::Builder::new()
            .name("sbox-service".into())
            .spawn(move || {
                let result = monitor(&handle, pid, input, log);
                handle.finish(match result {
                    Ok(code) => format!("exited:{code}"),
                    Err(e) => format!("failed:{e}"),
                });
            })
        {
            sys::kill_group(pid)?;
            let mut status = None;
            while !sys::reap_group(pid, &mut status)? {
                std::thread::sleep(Duration::from_millis(1))
            }
            return Err(e);
        }
        Ok(())
    }
}
fn stage(program: &str, name: &str, workspace: &CStr) -> io::Result<String> {
    let file = Path::new(program);
    let original = if file.is_absolute() {
        file.to_owned()
    } else if program.contains('/') {
        Path::new(workspace.to_str().map_err(io::Error::other)?).join(file)
    } else {
        ["/opt/runtimes/bin", "/usr/local/bin", "/usr/bin", "/bin"]
            .iter()
            .map(|dir| Path::new(dir).join(file))
            .find(|p| p.is_file())
            .ok_or_else(|| io::Error::other("service executable not found"))?
    };
    // Open the source with the same filesystem identity as a normal guest command.
    let gid = unsafe { libc::setfsgid(sys::EXEC_UID) };
    let uid = unsafe { libc::setfsuid(sys::EXEC_UID) };
    let source = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NONBLOCK)
        .open(original);
    unsafe {
        libc::setfsuid(uid as _);
        libc::setfsgid(gid as _);
    }
    let src = source?;
    let st = src.metadata()?;
    if !st.is_file() || st.permissions().mode() & 0o111 == 0 || st.len() > 64 << 20 {
        return Err(io::Error::other(
            "staging requires a regular executable at most 64 MiB",
        ));
    }
    let target = Path::new(BIN_DIR).join(name);
    let mut output = OpenOptions::new()
        .write(true)
        .create(true)
        .truncate(true)
        .mode(0o755)
        .custom_flags(libc::O_NOFOLLOW)
        .open(&target)?;
    if io::copy(&mut src.take((64 << 20) + 1), &mut output)? > 64 << 20 {
        return Err(io::Error::other("service executable grew during copy"));
    }
    output.set_permissions(fs::Permissions::from_mode(0o755))?;
    Ok(target.to_string_lossy().into_owned())
}
fn monitor(handle: &Service, pid: libc::pid_t, mut input: File, mut log: File) -> io::Result<i32> {
    let mut saved = 0;
    let mut buf = [0u8; 16384];
    let mut error = None;
    loop {
        match input.read(&mut buf) {
            Ok(n) => {
                let keep = n.min(LOG_LIMIT - saved);
                if keep > 0 {
                    if let Err(e) = log.write_all(&buf[..keep]) {
                        error = Some(e);
                        break;
                    }
                    saved += keep
                }
            }
            Err(e)
                if matches!(
                    e.kind(),
                    io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
                ) => {}
            Err(e) => {
                error = Some(e);
                break;
            }
        }
        if handle.stop.load(Ordering::Acquire) {
            break;
        }
        match sys::leader_exited(pid) {
            Ok(true) => break,
            Err(e) => {
                error = Some(e);
                break;
            }
            _ => {}
        }
        let mut p = [libc::pollfd {
            fd: input.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        }];
        if let Err(e) = sys::poll(&mut p, 20) {
            error = Some(e);
            break;
        }
    }
    sys::kill_group(pid)?;
    let mut status = None;
    let start = Instant::now();
    while !sys::reap_group(pid, &mut status)? {
        if start.elapsed() > Duration::from_secs(3) {
            return Err(io::Error::other("service descendants did not exit"));
        }
        std::thread::sleep(Duration::from_millis(2))
    }
    // Pipe writers are gone after the group is reaped.
    let n = io::copy(&mut input.take((LOG_LIMIT - saved) as u64), &mut log);
    if let Some(e) = error {
        return Err(e);
    }
    n?;
    Ok(sys::exit_code(status.unwrap()))
}
pub fn logs(req: &wire::Request) -> io::Result<Value> {
    let mut f = File::open(Path::new(LOG_DIR).join(format!("{}.log", req.name)))?;
    let size = f.metadata()?.len();
    let offset = if req.tail {
        size.saturating_sub(req.limit as u64)
    } else {
        req.offset
    };
    if offset > size {
        return Err(io::Error::other("log offset beyond end"));
    }
    f.seek(SeekFrom::Start(offset))?;
    let mut data = Vec::new();
    f.take(req.limit.clamp(1, 32768) as u64)
        .read_to_end(&mut data)?;
    Ok(json!({"ok":true,"offset":offset,"size":size,"data":data}))
}
pub fn remove_files(name: &str) -> io::Result<()> {
    for p in [
        PathBuf::from(LOG_DIR).join(format!("{name}.log")),
        PathBuf::from(BIN_DIR).join(name),
    ] {
        if let Err(e) = fs::remove_file(p) {
            if e.kind() != io::ErrorKind::NotFound {
                return Err(e);
            }
        }
    }
    Ok(())
}
