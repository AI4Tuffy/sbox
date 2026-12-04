use std::collections::{HashMap, VecDeque};
use std::ffi::CString;
use std::fs::File;
use std::io::{self, Read, Write};
use std::os::fd::AsRawFd;
use std::sync::{Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use crate::{socket, sys, trace, wire};

const EXEC_LIMIT: usize = 24;
const CLEANUP_LIMIT: Duration = Duration::from_secs(2);
const CLEANUP_FAILED: &str = "execution descendants did not exit";

struct Execution {
    pid: libc::pid_t,
    cancel_terminal: Option<File>,
    pty: Option<File>,
    cancelled: bool,
    stopping: bool,
    cleanup_failed: bool,
}

impl Execution {
    fn stop(&mut self) -> io::Result<()> {
        if self.pid > 0 && !self.stopping {
            sys::kill_group(self.pid)?;
            self.stopping = true;
            if let Some(mut notify) = self.cancel_terminal.as_ref() {
                notify.write_all(&1_u64.to_ne_bytes())?;
            }
        }
        Ok(())
    }
}

struct State {
    mounted: bool,
    active: HashMap<String, Execution>,
    cancellations: VecDeque<(String, Instant)>,
}

pub struct Control {
    workspace: CString,
    vm_mode: bool,
    proxy_port: Option<u16>,
    boot_timing: Option<trace::BootTiming>,
    state: Mutex<State>,
    changed: Condvar,
}

impl Control {
    pub fn new(
        workspace: CString,
        vm_mode: bool,
        proxy_port: Option<u16>,
        boot_timing: Option<trace::BootTiming>,
    ) -> Self {
        Self {
            workspace,
            vm_mode,
            proxy_port,
            boot_timing,
            state: Mutex::new(State {
                mounted: true,
                active: HashMap::new(),
                cancellations: VecDeque::new(),
            }),
            changed: Condvar::new(),
        }
    }

    pub fn serve(&self, mut client: File) -> io::Result<()> {
        socket::set_request_timeout(&client)?;
        let Some(req) = wire::read_request(&mut client) else {
            return wire::fail(&mut client, "invalid guest request");
        };
        let result = match req.op.as_str() {
            "ping" => Ok(()),
            "boot-profile" => {
                if let Some(timing) = self.boot_timing {
                    return match trace::inspect(timing) {
                        Ok(report) => wire::respond(&mut client, &report),
                        Err(error) => wire::fail(&mut client, &error.to_string()),
                    };
                }
                Err(io::Error::other("boot profile was not enabled"))
            }
            "exec" | "exec-stream"
                if wire::valid_id(&req.id)
                    && req.argv.first().is_some_and(|arg| !arg.is_empty()) =>
            {
                let stream = req.op == "exec-stream";
                let outcome = self.execute(&req, &mut client, stream);
                if stream {
                    client.write_all(&0u32.to_be_bytes())?;
                }
                return match outcome {
                    Ok(result) => wire::respond(&mut client, &result),
                    Err(error) => wire::fail(&mut client, &error.to_string()),
                };
            }
            "term" if wire::valid_id(&req.id) => return self.terminal(client, &req.id),
            "resize" if wire::valid_id(&req.id) && req.rows > 0 && req.cols > 0 => {
                let state = self.state.lock().unwrap();
                match state
                    .active
                    .get(&req.id)
                    .and_then(|execution| execution.pty.as_ref())
                {
                    Some(master) => {
                        let size = libc::winsize {
                            ws_row: req.rows,
                            ws_col: req.cols,
                            ws_xpixel: 0,
                            ws_ypixel: 0,
                        };
                        sys::check(unsafe {
                            libc::ioctl(master.as_raw_fd(), libc::TIOCSWINSZ, &size)
                        })
                        .map(|_| ())
                    }
                    None => Err(io::Error::other("unknown terminal")),
                }
            }
            "cancel" if wire::valid_id(&req.id) => self.cancel(&req.id),
            "sync" | "remount" | "unmount" => self.workspace(&req.op),
            _ => Err(io::Error::other("invalid operation or arguments")),
        };
        match result {
            Ok(()) => wire::ok(&mut client),
            Err(error) => wire::fail(&mut client, &error.to_string()),
        }
    }

    fn launch<T>(
        &self,
        id: &str,
        spawn: impl FnOnce() -> io::Result<(libc::pid_t, Option<File>, T)>,
    ) -> io::Result<(libc::pid_t, T)> {
        let mut state = self.state.lock().unwrap();
        if !state.mounted
            || state.active.len() >= EXEC_LIMIT
            || state.active.contains_key(id)
            || state
                .cancellations
                .iter()
                .any(|(key, at)| key == id && at.elapsed() < Duration::from_secs(60))
        {
            return Err(io::Error::other(
                "workspace is unmounted, execution is active, or execution limit reached",
            ));
        }
        state.active.insert(
            id.to_owned(),
            Execution {
                pid: 0,
                cancel_terminal: None,
                pty: None,
                cancelled: false,
                stopping: false,
                cleanup_failed: false,
            },
        );
        drop(state);
        let result = spawn();
        let mut state = self.state.lock().unwrap();
        let (pid, cancel_terminal, handles) = match result {
            Ok(value) => value,
            Err(err) => {
                self.finish(&mut state, id, false);
                return Err(err);
            }
        };
        let execution = state.active.get_mut(id).expect("reserved execution");
        execution.pid = pid;
        execution.cancel_terminal = cancel_terminal;
        if execution.cancelled {
            // The execution loop owns reaping even if the first signal fails.
            if let Err(error) = execution.stop() {
                eprintln!("sbox-guest: cancel starting execution {id}: {error}");
            }
        }
        Ok((pid, handles))
    }

    fn finish(&self, state: &mut State, id: &str, failed: bool) -> bool {
        let execution = state.active.get_mut(id).expect("reserved execution");
        let cancelled = execution.cancelled;
        if failed {
            execution.cleanup_failed = true;
        } else {
            state.active.remove(id);
        }
        self.changed.notify_all();
        cancelled
    }

    fn execute<'a>(
        &self,
        req: &'a wire::Request,
        client: &mut File,
        stream: bool,
    ) -> io::Result<wire::ExecutionResult<'a>> {
        let command = sys::Command::new(&self.workspace, &req.argv, self.proxy_port, false)?;
        let (pid, (mut reader, mut log)) = self.launch(&req.id, || {
            let (reader, writer) = sys::pipe()?;
            sys::nonblocking(reader.as_raw_fd())?;
            let log = if stream {
                None
            } else {
                Some(sys::open_log(&self.workspace, &req.id)?)
            };
            let pid = command.spawn(&writer)?;
            Ok((pid, None, (reader, log)))
        })?;
        let started = Instant::now();
        let timeout_ms = if req.timeout_ms == 0 {
            30_000
        } else {
            req.timeout_ms
        };
        let deadline = started + Duration::from_millis(u64::from(timeout_ms));
        let mut capture = wire::Capture::new();
        let mut remaining = wire::LOG_LIMIT;
        let mut buffer = [0; 32768];
        let mut error = None;
        let mut cleanup_deadline = None;
        let mut status = None;
        let mut eof = false;
        let mut group_gone = false;
        let mut timed_out = false;
        loop {
            let mut poller = [libc::pollfd {
                fd: if eof { -1 } else { reader.as_raw_fd() },
                events: libc::POLLIN,
                revents: 0,
            }];
            let poll_ms = if cleanup_deadline.is_some() { 2 } else { 8 };
            if let Err(failed) = sys::poll(&mut poller, poll_ms) {
                error.get_or_insert(failed);
            }
            if poller[0].revents & (libc::POLLIN | libc::POLLHUP | libc::POLLERR) != 0 {
                match reader.read(&mut buffer) {
                    Ok(0) => eof = true,
                    Ok(count) if error.is_none() => {
                        let part = &buffer[..count.min(remaining)];
                        let saved = if part.is_empty() {
                            Ok(())
                        } else if let Some(file) = &mut log {
                            file.write_all(part)
                        } else {
                            client
                                .write_all(&(part.len() as u32).to_be_bytes())
                                .and_then(|()| client.write_all(part))
                        };
                        match saved {
                            Ok(()) => {
                                remaining = remaining.saturating_sub(count);
                                capture.append(&buffer[..count]);
                            }
                            Err(write_error) => {
                                error = Some(write_error);
                            }
                        }
                    }
                    Err(failed)
                        if !matches!(
                            failed.kind(),
                            io::ErrorKind::Interrupted | io::ErrorKind::WouldBlock
                        ) =>
                    {
                        error.get_or_insert(failed);
                        eof = true;
                    }
                    _ => {}
                }
            }
            let mut state = self.state.lock().unwrap();
            let execution = state.active.get_mut(&req.id).expect("reserved execution");
            let now = Instant::now();
            if cleanup_deadline.is_none() {
                let ended = match sys::leader_exited(pid) {
                    Ok(ended) => ended,
                    Err(failed) => {
                        error.get_or_insert(failed);
                        false
                    }
                };
                timed_out = !ended && !execution.cancelled && now >= deadline;
                if ended || execution.cancelled || timed_out || error.is_some() {
                    // Signal the group while the unreaped leader still reserves its PID.
                    if let Err(failed) = execution.stop() {
                        error.get_or_insert(failed);
                    }
                    cleanup_deadline = Some(now + CLEANUP_LIMIT);
                }
            }
            if let Some(limit) = cleanup_deadline {
                if !group_gone {
                    match sys::reap_group(pid, &mut status) {
                        Ok(gone) => group_gone = gone,
                        Err(failed) => {
                            error.get_or_insert(failed);
                        }
                    }
                }
                if group_gone && eof {
                    let cancelled = self.finish(&mut state, &req.id, false);
                    drop(state);
                    if let Some(error) = error {
                        return Err(error);
                    }
                    if let Some(file) = log {
                        sys::close(file)?;
                    }
                    return Ok(capture.result(
                        &req.id,
                        sys::exit_code(status.expect("reaped leader")),
                        started.elapsed().as_millis(),
                        cancelled,
                        timed_out,
                    ));
                }
                if now >= limit {
                    self.finish(&mut state, &req.id, true);
                    return Err(io::Error::other(CLEANUP_FAILED));
                }
            }
        }
    }

    fn cancel(&self, id: &str) -> io::Result<()> {
        let mut state = self.state.lock().unwrap();
        if state.cancellations.len() == 128 {
            state.cancellations.pop_front();
        }
        state
            .cancellations
            .push_back((id.to_owned(), Instant::now()));
        if let Some(execution) = state.active.get_mut(id) {
            if !execution.cleanup_failed {
                execution.cancelled = true;
                execution.stop()?;
                state = self
                    .changed
                    .wait_while(state, |state| {
                        state
                            .active
                            .get(id)
                            .is_some_and(|execution| !execution.cleanup_failed)
                    })
                    .unwrap();
            }
            if state.active.contains_key(id) {
                return Err(io::Error::other(CLEANUP_FAILED));
            }
        }
        Ok(())
    }

    fn terminal(&self, mut client: File, id: &str) -> io::Result<()> {
        let started = self.launch(id, || {
            let command = sys::Command::new(
                &self.workspace,
                &["sh".to_owned(), "-i".to_owned()],
                self.proxy_port,
                true,
            )?;
            let (master, slave) = sys::pty()?;
            let notify =
                sys::take_fd(unsafe { libc::eventfd(0, libc::EFD_CLOEXEC | libc::EFD_NONBLOCK) })?;
            let stop = notify.try_clone()?;
            let resize = master.try_clone()?;
            let pid = command.spawn_terminal(&slave)?;
            Ok((pid, Some(notify), (master, stop, resize)))
        });
        let (pid, (master, stop, resize)) = match started {
            Ok(launched) => launched,
            Err(error) => return wire::fail(&mut client, &error.to_string()),
        };
        self.state
            .lock()
            .unwrap()
            .active
            .get_mut(id)
            .expect("reserved terminal")
            .pty = Some(resize);
        let acknowledged = wire::ok(&mut client);
        if acknowledged.is_ok() {
            socket::pump_pair(&client, &master, Some(&stop));
        }
        self.state
            .lock()
            .unwrap()
            .active
            .get_mut(id)
            .expect("reserved terminal")
            .pty
            .take();
        drop(master);
        let mut state = self.state.lock().unwrap();
        let execution = state.active.get_mut(id).expect("reserved terminal");
        let result = execution.stop();
        drop(state);
        let deadline = Instant::now() + CLEANUP_LIMIT;
        let mut status = None;
        let cleanup = result.and_then(|()| {
            loop {
                if sys::reap_group(pid, &mut status)? {
                    break Ok(());
                }
                if Instant::now() >= deadline {
                    break Err(io::Error::other(CLEANUP_FAILED));
                }
                thread::sleep(Duration::from_millis(1));
            }
        });
        self.finish(&mut self.state.lock().unwrap(), id, cleanup.is_err());
        if let Err(error) = &cleanup {
            eprintln!("sbox-guest: terminal {id}: {error}");
        }
        cleanup.and(acknowledged)
    }

    fn workspace(&self, operation: &str) -> io::Result<()> {
        let mut state = self.state.lock().unwrap();
        if !state.active.is_empty() {
            return Err(io::Error::other("workspace has active executions"));
        }
        if operation == "remount" {
            if !state.mounted {
                sys::mount_workspace(&self.workspace)?;
                state.mounted = true;
            }
            return Ok(());
        }
        if !state.mounted {
            return Err(io::Error::other("workspace is unmounted"));
        }
        let fd = sys::open_workspace(&self.workspace)?;
        sys::check(unsafe { libc::syncfs(fd.as_raw_fd()) })?;
        drop(fd);
        if operation == "unmount" {
            if !self.vm_mode {
                return Err(io::Error::from_raw_os_error(libc::ENOTSUP));
            }
            sys::check(unsafe { libc::umount2(self.workspace.as_ptr(), 0) })?;
            state.mounted = false;
        }
        Ok(())
    }
}
