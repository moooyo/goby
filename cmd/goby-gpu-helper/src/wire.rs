use std::fmt;
use std::io::{self, ErrorKind, Read, Write};
use std::net::Shutdown;
use std::os::unix::net::UnixStream;
use std::sync::Mutex;

use serde::{Deserialize, Deserializer, Serialize};

/// Binary frame header size: [1B MsgType][4B big-endian u32 PayloadLen].
/// Matches `internal/kernel/helperwire/helperwire.go`.
pub const FRAME_HEADER_BYTES: usize = 5;

/// Maximum payload bytes per frame (64 MiB — matches `helperwire.MaxPayloadBytes`).
pub const MAX_PAYLOAD_BYTES: usize = 64 * 1024 * 1024;

// Host -> Helper message types
pub const MSG_HELLO: u8 = 0x01;
pub const MSG_JOB_START: u8 = 0x02;
pub const MSG_INPUT_CHUNK: u8 = 0x03;
pub const MSG_INPUT_EOF: u8 = 0x04;
pub const MSG_JOB_CANCEL: u8 = 0x05;
pub const MSG_PING: u8 = 0x06;
pub const MSG_SHUTDOWN: u8 = 0x07;

// Helper -> Host message types
pub const MSG_READY: u8 = 0x81;
pub const MSG_OUTPUT_CHUNK: u8 = 0x82;
pub const MSG_JOB_DONE: u8 = 0x83;
pub const MSG_JOB_ERROR: u8 = 0x84;
pub const MSG_PONG: u8 = 0x85;

#[derive(Debug)]
pub enum WireError {
    FrameTooLarge(u32),
    Io(io::Error),
    Json(serde_json::Error),
}

impl fmt::Display for WireError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            WireError::FrameTooLarge(n) => {
                write!(f, "frame payload too large: {} > {}", n, MAX_PAYLOAD_BYTES)
            }
            WireError::Io(e) => write!(f, "wire I/O error: {}", e),
            WireError::Json(e) => write!(f, "wire JSON error: {}", e),
        }
    }
}

impl std::error::Error for WireError {}

impl From<io::Error> for WireError {
    fn from(e: io::Error) -> Self {
        WireError::Io(e)
    }
}

impl From<serde_json::Error> for WireError {
    fn from(e: serde_json::Error) -> Self {
        WireError::Json(e)
    }
}

/// One decoded length-prefixed binary IPC frame.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Frame {
    pub msg_type: u8,
    pub payload: Vec<u8>,
}

fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
pub struct HelloPayload {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub hw_backend: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub hw_device: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub cache_dir: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub vaapi_vulkan_reverse_hwmap: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReadyPayload {
    pub pid: u32,
    pub hw_backend: String,
    pub hw_device: String,
    pub hw_context_warm: bool,
    pub libav_version: String,
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
pub struct JobStartPayload {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub stream_key: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub mode: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub start_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub pre_roll_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub duration_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub grid_duration_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub chunk_duration_ms: i64,
    #[serde(default)]
    pub video_stream_index: Option<i32>,
    #[serde(default)]
    pub audio_stream_index: Option<i32>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub video_codec: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub audio_codec: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub target_width: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub target_height: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub video_bitrate_bps: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub target_bit_depth: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub audio_channels: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub audio_bitrate_bps: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub audio_sample_rate: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub source_codec: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub source_bit_depth: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub source_hdr: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub source_interlaced: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub preserve_hdr: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub vaapi_vulkan_reverse_hwmap: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub decode_backend: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub filter_backend: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub encode_backend: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub filter_graph: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub threads: i32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct JobDonePayload {
    pub job_id: String,
    pub canceled: bool,
    pub encode_ms: i64,
    pub frames: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct JobErrorPayload {
    pub job_id: String,
    pub code: String,
    pub message: String,
    pub fallback_ok: bool,
}

#[derive(Debug, Clone, Default)]
pub struct JobResult {
    pub ok: bool,
    pub canceled: bool,
    pub fallback_ok: bool,
    pub frames: i64,
    pub code: String,
    pub message: String,
}

impl JobResult {
    pub fn success(frames: i64) -> Self {
        Self {
            ok: true,
            frames,
            ..Default::default()
        }
    }

    pub fn canceled(frames: i64) -> Self {
        Self {
            canceled: true,
            frames,
            ..Default::default()
        }
    }

    pub fn error(code: impl Into<String>, fallback_ok: bool, message: impl Into<String>) -> Self {
        Self {
            ok: false,
            canceled: false,
            fallback_ok,
            frames: 0,
            code: code.into(),
            message: message.into(),
        }
    }
}

pub fn parse_hello_payload(buf: &[u8]) -> Result<HelloPayload, WireError> {
    if buf.is_empty() {
        return Ok(HelloPayload::default());
    }
    Ok(serde_json::from_slice(buf)?)
}

pub fn parse_job_start_payload(buf: &[u8]) -> Result<JobStartPayload, WireError> {
    if buf.is_empty() {
        return Err(WireError::Io(io::Error::new(
            ErrorKind::InvalidData,
            "empty JobStart payload",
        )));
    }
    Ok(serde_json::from_slice(buf)?)
}

fn read_exact_or_eof<R: Read>(r: &mut R, buf: &mut [u8]) -> io::Result<bool> {
    let mut got = 0;
    while got < buf.len() {
        match r.read(&mut buf[got..]) {
            Ok(0) => {
                if got == 0 {
                    return Ok(false);
                }
                return Err(io::Error::new(
                    ErrorKind::UnexpectedEof,
                    "truncated frame header",
                ));
            }
            Ok(n) => got += n,
            Err(e) if e.kind() == ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(true)
}

/// Reads one binary IPC frame from `r`. Returns `Ok(None)` on clean EOF at a frame boundary.
pub fn read_frame<R: Read>(r: &mut R) -> Result<Option<Frame>, WireError> {
    let mut hdr = [0u8; FRAME_HEADER_BYTES];
    if !read_exact_or_eof(r, &mut hdr)? {
        return Ok(None);
    }
    let msg_type = hdr[0];
    let len = u32::from_be_bytes([hdr[1], hdr[2], hdr[3], hdr[4]]);
    if (len as usize) > MAX_PAYLOAD_BYTES {
        return Err(WireError::FrameTooLarge(len));
    }
    let mut payload = vec![0u8; len as usize];
    if !payload.is_empty() {
        r.read_exact(&mut payload)?;
    }
    Ok(Some(Frame { msg_type, payload }))
}

/// Thread-safe binary IPC frame writer serialized by an internal mutex.
pub struct FrameWriter<W: Write = UnixStream> {
    inner: Mutex<W>,
}

/// Concrete `FrameWriter` targeting a Unix domain socket stream.
pub type SocketFrameWriter = FrameWriter<UnixStream>;

impl FrameWriter<UnixStream> {
    pub fn shutdown_both(&self) {
        if let Ok(guard) = self.inner.lock() {
            let _ = guard.shutdown(Shutdown::Both);
        }
    }
}

impl<W: Write> FrameWriter<W> {
    pub fn new(w: W) -> Self {
        Self {
            inner: Mutex::new(w),
        }
    }

    pub fn write_frame(&self, msg_type: u8, payload: &[u8]) -> Result<(), WireError> {
        if payload.len() > MAX_PAYLOAD_BYTES {
            return Err(WireError::FrameTooLarge(payload.len() as u32));
        }
        let len = payload.len() as u32;
        let len_be = len.to_be_bytes();
        let hdr = [msg_type, len_be[0], len_be[1], len_be[2], len_be[3]];

        let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        guard.write_all(&hdr)?;
        if !payload.is_empty() {
            guard.write_all(payload)?;
        }
        guard.flush()?;
        Ok(())
    }

    pub fn write_json<T: Serialize>(&self, msg_type: u8, val: &T) -> Result<(), WireError> {
        let raw = serde_json::to_vec(val)?;
        self.write_frame(msg_type, &raw)
    }

    #[cfg(test)]
    pub fn into_inner(self) -> W {
        self.inner.into_inner().unwrap_or_else(|e| e.into_inner())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn round_trip_frame_and_json() {
        let writer = FrameWriter::new(Vec::<u8>::new());
        let ready = ReadyPayload {
            pid: 4242,
            hw_backend: "vaapi".to_string(),
            hw_device: "/dev/dri/renderD128".to_string(),
            hw_context_warm: true,
            libav_version: "ffmpeg-7.1".to_string(),
        };
        writer.write_json(MSG_READY, &ready).unwrap();
        writer.write_frame(MSG_PONG, b"ping-1").unwrap();
        writer.write_frame(MSG_OUTPUT_CHUNK, &[1, 2, 3, 4]).unwrap();

        let bytes = writer.into_inner();
        let mut cur = Cursor::new(bytes);

        let f1 = read_frame(&mut cur).unwrap().unwrap();
        assert_eq!(f1.msg_type, MSG_READY);
        let decoded: ReadyPayload = serde_json::from_slice(&f1.payload).unwrap();
        assert_eq!(decoded, ready);

        let f2 = read_frame(&mut cur).unwrap().unwrap();
        assert_eq!(f2.msg_type, MSG_PONG);
        assert_eq!(f2.payload, b"ping-1");

        let f3 = read_frame(&mut cur).unwrap().unwrap();
        assert_eq!(f3.msg_type, MSG_OUTPUT_CHUNK);
        assert_eq!(f3.payload, vec![1, 2, 3, 4]);

        assert!(read_frame(&mut cur).unwrap().is_none());
    }

    #[test]
    fn rejects_oversized_frame_header() {
        let too_big = (MAX_PAYLOAD_BYTES as u32) + 1;
        let mut raw = Vec::new();
        raw.push(MSG_INPUT_CHUNK);
        raw.extend_from_slice(&too_big.to_be_bytes());
        let mut cur = Cursor::new(raw);
        let err = read_frame(&mut cur).unwrap_err();
        assert!(matches!(err, WireError::FrameTooLarge(n) if n == too_big));
    }

    #[test]
    fn parse_hello_handles_empty_and_nulls() {
        let empty = parse_hello_payload(&[]).unwrap();
        assert_eq!(empty, HelloPayload::default());

        let with_nulls =
            parse_hello_payload(br#"{"hw_backend":"vaapi","hw_device":null,"extra":[1,2,3]}"#)
                .unwrap();
        assert_eq!(with_nulls.hw_backend, "vaapi");
        assert_eq!(with_nulls.hw_device, "");
        assert_eq!(with_nulls.cache_dir, "");
    }

    #[test]
    fn parse_job_start_distinguishes_missing_and_present_stream_indices() {
        let j1 = parse_job_start_payload(
            br#"{"job_id":"j1","stream_key":"a1:r2:h264:v","mode":"window_cmaf","video_stream_index":0,"audio_stream_index":-1,"chunk_duration_ms":500,"preserve_hdr":true,"vaapi_vulkan_reverse_hwmap":true}"#,
        )
        .unwrap();
        assert_eq!(j1.job_id, "j1");
        assert_eq!(j1.stream_key, "a1:r2:h264:v");
        assert_eq!(j1.video_stream_index, Some(0));
        assert_eq!(j1.audio_stream_index, Some(-1));
        assert_eq!(j1.chunk_duration_ms, 500);
        assert!(j1.preserve_hdr);
        assert!(j1.vaapi_vulkan_reverse_hwmap);

        let j2 = parse_job_start_payload(br#"{"job_id":"j2","mode":"audio_cmaf"}"#).unwrap();
        assert_eq!(j2.stream_key, "");
        assert!(!j2.vaapi_vulkan_reverse_hwmap);
        assert_eq!(j2.video_stream_index, None);
        assert_eq!(j2.audio_stream_index, None);
    }

    #[test]
    fn unix_socket_frame_writer_round_trip() {
        let (tx, mut rx) = UnixStream::pair().unwrap();
        let writer = FrameWriter::new(tx);
        writer.write_frame(MSG_PONG, b"ok").unwrap();
        writer.shutdown_both();

        let frame = read_frame(&mut rx).unwrap().unwrap();
        assert_eq!(frame.msg_type, MSG_PONG);
        assert_eq!(frame.payload, b"ok");
        assert!(read_frame(&mut rx).unwrap().is_none());
    }
}
