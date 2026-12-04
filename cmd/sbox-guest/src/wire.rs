use std::io::{self, Read, Write};
use std::str;

use serde::{Deserialize, Serialize};

pub const LOG_LIMIT: usize = 64 << 20;
const FRAME_SIZE: usize = 65536;
const HEAD_SIZE: usize = 8192;
const TAIL_SIZE: usize = 24576;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Request {
    pub op: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub stage_bin: bool,
    #[serde(default)]
    pub offset: u64,
    #[serde(default)]
    pub limit: u32,
    #[serde(default)]
    pub tail: bool,
    #[serde(default)]
    pub id: String,
    #[serde(default, deserialize_with = "read_argv")]
    pub argv: Vec<String>,
    #[serde(default)]
    pub timeout_ms: u32,
    #[serde(default)]
    pub cols: u16,
    #[serde(default)]
    pub rows: u16,
}

fn read_argv<'de, D: serde::Deserializer<'de>>(input: D) -> Result<Vec<String>, D::Error> {
    let argv = Vec::<String>::deserialize(input)?;
    if (1..=256).contains(&argv.len()) {
        Ok(argv)
    } else {
        Err(serde::de::Error::custom("invalid argument count"))
    }
}

pub fn read_request(input: &mut impl Read) -> Option<Request> {
    let mut frame = vec![0; FRAME_SIZE];
    let mut size = 0;
    while size < FRAME_SIZE {
        let chunk = match input.read(&mut frame[size..]) {
            Ok(0) => return None,
            Ok(n) => &frame[size..size + n],
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(_) => return None,
        };
        if let Some(end) = chunk.iter().position(|&byte| byte == b'\n') {
            if end + 1 != chunk.len() {
                return None;
            }
            let req: Request = serde_json::from_slice(&frame[..size + end]).ok()?;
            return (req.timeout_ms <= 86_400_000
                && !req.op.contains('\0')
                && !req.id.contains('\0')
                && !req.argv.iter().any(|arg| arg.contains('\0')))
            .then_some(req);
        }
        size += chunk.len();
    }
    None
}

pub fn valid_id(id: &str) -> bool {
    !id.is_empty()
        && id.len() <= 80
        && id
            .bytes()
            .all(|ch| ch.is_ascii_alphanumeric() || ch == b'_' || ch == b'-')
}

pub fn respond(output: &mut impl Write, value: &impl Serialize) -> io::Result<()> {
    let mut message = serde_json::to_vec(value)?;
    message.push(b'\n');
    output.write_all(&message)
}

pub fn ok(output: &mut impl Write) -> io::Result<()> {
    output.write_all(b"{\"ok\":true}\n")
}

#[derive(Serialize)]
struct Failure<'a> {
    ok: bool,
    error: &'a str,
}

pub fn fail(output: &mut impl Write, reason: &str) -> io::Result<()> {
    respond(
        output,
        &Failure {
            ok: false,
            error: reason,
        },
    )
}

#[derive(Serialize)]
pub struct ExecutionResult<'a> {
    ok: bool,
    id: &'a str,
    exit_code: i32,
    duration_ms: u128,
    bytes: u64,
    tail_offset: u64,
    log_path: String,
    log_truncated: bool,
    cancelled: bool,
    timed_out: bool,
    truncated: bool,
    head: String,
    tail: String,
}

pub struct Capture {
    head: [u8; HEAD_SIZE],
    tail: [u8; TAIL_SIZE],
    bytes: u64,
}

impl Capture {
    pub fn new() -> Self {
        Self {
            head: [0; HEAD_SIZE],
            tail: [0; TAIL_SIZE],
            bytes: 0,
        }
    }

    pub fn append(&mut self, mut data: &[u8]) {
        if self.bytes < HEAD_SIZE as u64 {
            let offset = self.bytes as usize;
            let take = data.len().min(HEAD_SIZE - offset);
            self.head[offset..offset + take].copy_from_slice(&data[..take]);
            self.bytes += take as u64;
            data = &data[take..];
        }
        while !data.is_empty() {
            let offset = ((self.bytes - HEAD_SIZE as u64) % TAIL_SIZE as u64) as usize;
            let take = data.len().min(TAIL_SIZE - offset);
            self.tail[offset..offset + take].copy_from_slice(&data[..take]);
            self.bytes += take as u64;
            data = &data[take..];
        }
    }

    pub fn result<'a>(
        self,
        id: &'a str,
        exit_code: i32,
        duration_ms: u128,
        cancelled: bool,
        timed_out: bool,
    ) -> ExecutionResult<'a> {
        let head = self.bytes.min(HEAD_SIZE as u64) as usize;
        let tail = (self.bytes - head as u64).min(TAIL_SIZE as u64) as usize;
        let offset = ((self.bytes - head as u64 - tail as u64) % TAIL_SIZE as u64) as usize;
        let first = tail.min(TAIL_SIZE - offset);
        let ordered = [
            &self.tail[offset..offset + first],
            &self.tail[..tail - first],
        ]
        .concat();
        ExecutionResult {
            ok: true,
            id,
            exit_code,
            duration_ms,
            bytes: self.bytes,
            tail_offset: self.bytes - tail as u64,
            log_truncated: self.bytes > LOG_LIMIT as u64,
            log_path: format!("/workspace/.sbox/logs/{id}.log"),
            cancelled,
            timed_out,
            truncated: self.bytes > (head + tail) as u64,
            head: preview(&self.head[..head]),
            tail: preview(&ordered),
        }
    }
}

// The wire keeps valid UTF-8 and represents each other byte as its U+00xx codepoint.
fn preview(mut bytes: &[u8]) -> String {
    let mut preview = String::with_capacity(bytes.len());
    while let Err(error) = str::from_utf8(bytes) {
        let (valid, remaining) = bytes.split_at(error.valid_up_to());
        preview.push_str(str::from_utf8(valid).expect("valid UTF-8 prefix"));
        let count = error.error_len().unwrap_or(remaining.len());
        preview.extend(remaining[..count].iter().copied().map(char::from));
        bytes = &remaining[count..];
    }
    preview.push_str(str::from_utf8(bytes).expect("valid UTF-8 suffix"));
    preview
}
