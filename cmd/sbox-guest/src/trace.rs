// Optional, single-boot diagnostics for the immutable guest kernel.
use std::fs::{File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::unix::fs::{FileExt, OpenOptionsExt};

const PROFILE_PHASES: usize = 8;

#[derive(Clone, Copy)]
struct Phase {
    name: [u8; 64],
    len: usize,
    us: u64,
}

impl Phase {
    const EMPTY: Self = Self {
        name: [0; 64],
        len: 0,
        us: 0,
    };
}

pub fn uptime_us() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // The kernel clock is authoritative while early boot may still switch
    // clock sources. Avoid the userspace fast path for these two samples.
    if unsafe { libc::syscall(libc::SYS_clock_gettime, libc::CLOCK_BOOTTIME, &mut ts) } == 0 {
        ts.tv_sec as u64 * 1_000_000 + ts.tv_nsec as u64 / 1_000
    } else {
        0
    }
}

pub fn progress(line: &[u8]) {
    let fd = unsafe {
        libc::open(
            c"/dev/ttyS0".as_ptr(),
            libc::O_WRONLY | libc::O_NOCTTY | libc::O_NOFOLLOW | libc::O_NONBLOCK | libc::O_CLOEXEC,
        )
    };
    unsafe {
        libc::write(
            if fd < 0 { libc::STDERR_FILENO } else { fd },
            line.as_ptr().cast(),
            line.len(),
        );
        if fd >= 0 {
            libc::close(fd);
        }
    }
}

fn initcall(record: &[u8]) -> Option<(&str, u64)> {
    let (_, message) = std::str::from_utf8(record).ok()?.split_once(";initcall ")?;
    let (name, tail) = message.split_once(" returned ")?;
    let (_, duration) = tail.split_once(" after ")?;
    let name = name.split('+').next()?;
    let mut symbol = name.bytes();
    if !symbol
        .next()
        .is_some_and(|ch| ch.is_ascii_alphabetic() || ch == b'_')
        || !symbol.all(|ch| ch.is_ascii_alphanumeric() || matches!(ch, b'_' | b'.' | b'$'))
    {
        return None;
    }
    Some((
        name,
        duration.split_ascii_whitespace().next()?.parse().ok()?,
    ))
}

fn collect(serial: &mut File, start: u64, ready: u64) -> io::Result<()> {
    writeln!(
        serial,
        "SBOX profile guest PID1={start} us, mounts/network/listener ready={ready} us"
    )?;
    if cfg!(target_arch = "x86_64") {
        // The x86 decompressor sets KASLR_FLAG in the boot header's loadflags byte.
        let mut flags = [0];
        match File::open("/sys/kernel/boot_params/data")
            .and_then(|params| params.read_exact_at(&mut flags, 0x211))
        {
            Ok(()) => writeln!(
                serial,
                "SBOX profile kernel KASLR enabled={}",
                flags[0] & 2 != 0
            )?,
            Err(error) => writeln!(serial, "SBOX profile kernel KASLR unavailable: {error}")?,
        }
        if let Ok(status) =
            std::fs::read_to_string("/sys/devices/system/cpu/vulnerabilities/spec_rstack_overflow")
        {
            writeln!(serial, "SBOX profile kernel SRSO {}", status.trim())?;
        }
    }
    let mut log = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NONBLOCK)
        .open("/dev/kmsg")?;
    let mut top = [Phase::EMPTY; PROFILE_PHASES];
    let mut record = [0; 8192];
    for _ in 0..4096 {
        let size = match log.read(&mut record) {
            Ok(0) => break,
            Ok(n) => n,
            Err(err) if err.kind() == io::ErrorKind::WouldBlock => break,
            Err(err) if err.raw_os_error() == Some(libc::EPIPE) => continue,
            Err(err) => return Err(err),
        };
        let Some((name, us)) = initcall(&record[..size]) else {
            continue;
        };
        if let Some(index) = top.iter().position(|phase| phase.len == 0 || phase.us < us) {
            top.copy_within(index..PROFILE_PHASES - 1, index + 1);
            let len = name.len().min(top[index].name.len());
            top[index].name[..len].copy_from_slice(&name.as_bytes()[..len]);
            top[index].len = len;
            top[index].us = us;
        }
    }
    for phase in top.iter().take_while(|phase| phase.len != 0) {
        let name = std::str::from_utf8(&phase.name[..phase.len]).expect("ASCII initcall name");
        writeln!(serial, "SBOX profile initcall {name} {} us", phase.us)?;
    }
    writeln!(serial, "SBOX profile complete")?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::initcall;

    #[test]
    fn initcalls_expose_symbols_and_skip_unsymbolicated_addresses() {
        assert_eq!(
            initcall(b"7,13,280,-;initcall acpi_init+0x0/0x24 returned 0 after 213 usecs\n"),
            Some(("acpi_init", 213))
        );
        assert_eq!(
            initcall(b"7,42,170,-;initcall 0x1000 returned 0 after 21 usecs\n"),
            None
        );
    }
}

pub fn boot(start: u64) -> io::Result<()> {
    let ready = uptime_us();
    // The base image may have had no /dev/console when the kernel opened PID
    // 1's initial descriptors. devtmpfs now exposes the actual serial port.
    let mut serial = OpenOptions::new()
        .write(true)
        .custom_flags(libc::O_NOCTTY | libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open("/dev/ttyS0")?;
    // Before accepting requests PID 1 is single-threaded. A fault while
    // reading the optional kernel trace cannot terminate the guest daemon.
    let pid = crate::sys::check(unsafe { libc::fork() })?;
    if pid == 0 {
        let result = collect(&mut serial, start, ready);
        if let Err(error) = &result {
            let _ = writeln!(serial, "SBOX profile read failed: {error}");
        }
        unsafe { libc::_exit(i32::from(result.is_err())) }
    }
    let mut status = 0;
    loop {
        match crate::sys::check(unsafe { libc::waitpid(pid, &mut status, 0) }) {
            Ok(_) => break,
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(error) => return Err(error),
        }
    }
    let failure = if libc::WIFSIGNALED(status) {
        format!("diagnostic process signal {}", libc::WTERMSIG(status))
    } else if !libc::WIFEXITED(status) || libc::WEXITSTATUS(status) != 0 {
        "diagnostic process did not complete".to_owned()
    } else {
        return Ok(());
    };
    let _ = writeln!(serial, "SBOX profile unavailable: {failure}");
    Err(io::Error::other(failure))
}
