// Optional, single-boot diagnostics for the immutable guest kernel.
use std::fs::{File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::unix::fs::{FileExt, OpenOptionsExt};
use std::process::{Command, Stdio};

const PROFILE_PHASES: usize = 8;

#[derive(Clone, Copy)]
pub struct BootTiming {
    pub pid1: u64,
    pub ready: u64,
}

#[derive(serde::Serialize)]
pub struct BootReport {
    ok: bool,
    head: String,
}

pub fn inspect(timing: BootTiming) -> io::Result<BootReport> {
    // The only caller is the host transport after PID 1 serves heartbeats.
    // A diagnostic fault is then confined to a separate process.
    let output = Command::new("/sbin/sbox-guest")
        .arg("--boot-inspect")
        .env_clear()
        .stdin(Stdio::null())
        .output()?;
    if !output.status.success() {
        return Err(io::Error::other(format!(
            "boot diagnostic process {}",
            output.status
        )));
    }
    let messages = String::from_utf8(output.stdout).map_err(io::Error::other)?;
    Ok(BootReport {
        ok: true,
        head: format!(
            "SBOX profile guest PID1={} us, mounts/network/listener ready={} us\n{messages}",
            timing.pid1, timing.ready
        ),
    })
}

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

pub fn collect(output: &mut impl Write) -> io::Result<()> {
    if cfg!(target_arch = "x86_64") {
        // The x86 decompressor sets KASLR_FLAG in the boot header's loadflags byte.
        let mut flags = [0];
        match File::open("/sys/kernel/boot_params/data")
            .and_then(|params| params.read_exact_at(&mut flags, 0x211))
        {
            Ok(()) => writeln!(
                output,
                "SBOX profile kernel KASLR enabled={}",
                flags[0] & 2 != 0
            )?,
            Err(error) => writeln!(output, "SBOX profile kernel KASLR unavailable: {error}")?,
        }
        if let Ok(status) =
            std::fs::read_to_string("/sys/devices/system/cpu/vulnerabilities/spec_rstack_overflow")
        {
            writeln!(output, "SBOX profile kernel SRSO {}", status.trim())?;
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
        writeln!(output, "SBOX profile initcall {name} {} us", phase.us)?;
    }
    writeln!(output, "SBOX profile complete")?;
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
