// Optional, single-boot diagnostics for the immutable guest kernel.
use std::fs::OpenOptions;
use std::io::{self, Read};
use std::os::unix::fs::OpenOptionsExt;

pub fn uptime_us() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    if unsafe { libc::clock_gettime(libc::CLOCK_BOOTTIME, &mut ts) } == 0 {
        ts.tv_sec as u64 * 1_000_000 + ts.tv_nsec as u64 / 1_000
    } else {
        0
    }
}

pub fn boot(start: u64) -> io::Result<()> {
    let mut log = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NONBLOCK)
        .open("/dev/kmsg")?;
    let mut top: Vec<(u64, String)> = Vec::new();
    let mut record = [0; 8192];
    for _ in 0..4096 {
        let size = match log.read(&mut record) {
            Ok(0) => break,
            Ok(n) => n,
            Err(err) if err.kind() == io::ErrorKind::WouldBlock => break,
            Err(err) if err.raw_os_error() == Some(libc::EPIPE) => continue,
            Err(err) => return Err(err),
        };
        let line = String::from_utf8_lossy(&record[..size]);
        let Some((_, message)) = line.split_once(";initcall ") else {
            continue;
        };
        let Some((name, tail)) = message.split_once(" returned ") else {
            continue;
        };
        let Some((_, duration)) = tail.split_once(" after ") else {
            continue;
        };
        let Some(us) = duration
            .split_whitespace()
            .next()
            .and_then(|s| s.parse::<u64>().ok())
        else {
            continue;
        };
        if top.len() < 8 || us > top.last().unwrap().0 {
            top.push((us, name.split('+').next().unwrap_or(name).to_owned()));
            top.sort_unstable_by(|a, b| b.0.cmp(&a.0));
            top.truncate(8);
        }
    }
    eprintln!(
        "SBOX profile guest PID1={start} us, mounts/network/listener ready={} us",
        uptime_us()
    );
    for (us, name) in top {
        eprintln!("SBOX profile initcall {name} {us} us");
    }
    Ok(())
}
