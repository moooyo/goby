use std::ffi::c_int;
use std::fmt;
use std::fs::File;
use std::io::{self, ErrorKind, Read, Write};
use std::net::Shutdown;
use std::os::unix::io::{AsRawFd, FromRawFd};
use std::os::unix::net::UnixStream;
use std::sync::Mutex;

use serde::{Deserialize, Deserializer, Serialize};

extern "C" {
    fn goby_ignore_sigpipe();
    fn goby_recv_ctrl_header(
        sock: c_int,
        hdr: *mut u8,
        out_fds: *mut c_int,
        max_fds: c_int,
        out_nfds: *mut c_int,
    ) -> c_int;
}

/// Installs `SIG_IGN` for `SIGPIPE` so closed host pipes/sockets surface as `EPIPE`.
pub fn ignore_sigpipe() {
    unsafe { goby_ignore_sigpipe() };
}

/// Maximum JSON control frame size (1 MiB).
pub const MAX_CONTROL_FRAME_BYTES: usize = 1024 * 1024;

/// Maximum per-write payload chunk size so large JSON replies (up to 1 MiB)
/// stay well below Linux AF_UNIX SOCK_SEQPACKET SO_SNDBUF limits (~212 KiB).
const SEQPACKET_CHUNK_BYTES: usize = 64 * 1024;

/// Maximum number of file descriptors passed via SCM_RIGHTS per control frame.
pub const MAX_CTRL_FDS: usize = 2;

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
                write!(
                    f,
                    "control frame too large: {} > {}",
                    n, MAX_CONTROL_FRAME_BYTES
                )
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
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub lane: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub max_concurrent_jobs: u32,
}

/// Host -> Helper tagged JSON control envelope.
#[derive(Debug, Clone, Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum IncomingMessage {
    Hello(HelloPayload),
    Run {
        #[serde(default, deserialize_with = "deserialize_null_default")]
        id: u64,
        #[serde(default, deserialize_with = "deserialize_null_default")]
        kind: String,
        #[serde(default, deserialize_with = "deserialize_null_default")]
        fds: Vec<String>,
        #[serde(default)]
        spec: serde_json::Value,
    },
    Cancel {
        #[serde(default, deserialize_with = "deserialize_null_default")]
        id: u64,
    },
    Ping,
    Shutdown,
}

/// Helper -> Host tagged JSON control envelope.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum OutgoingMessage {
    Ready {
        pid: u32,
        hw_backend: String,
        hw_device: String,
        hw_context_warm: bool,
        libav_version: String,
        supported_jobs: Vec<String>,
        max_concurrent_jobs: u32,
    },
    Done {
        id: u64,
        job_id: String,
        canceled: bool,
        encode_ms: i64,
        frames: i64,
        #[serde(skip_serializing_if = "Option::is_none")]
        result: Option<serde_json::Value>,
    },
    Err {
        id: u64,
        job_id: String,
        code: String,
        message: String,
        fallback_ok: bool,
    },
    Pong,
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
    pub dv_profile: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub dv_bl_compat_id: i32,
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
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub burn_subtitle_path: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub burn_subtitle_fonts_dir: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub burn_subtitle_codec: String,
    #[serde(default)]
    pub burn_subtitle_stream_index: Option<i32>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub output_container: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub output_framing: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub stream_epoch: u32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub start_segment: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub segment_schedule: Vec<SegmentWindow>,
}

#[derive(Debug, Clone, Copy, Default, Deserialize, PartialEq, Eq)]
pub struct SegmentWindow {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub start_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub end_ms: i64,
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

pub fn parse_transcode_spec(spec: serde_json::Value) -> Result<JobStartPayload, WireError> {
    if spec.is_null() {
        return Err(WireError::Io(io::Error::new(
            ErrorKind::InvalidData,
            "empty transcode spec",
        )));
    }
    Ok(serde_json::from_value(spec)?)
}

/// Serializes any `Serialize` value to compact UTF-8 JSON bytes using the
/// workspace's `serde_json` dependency without requiring downstream crates to
/// depend on `serde_json` directly.
pub fn to_json_vec<T: Serialize>(value: &T) -> Result<Vec<u8>, WireError> {
    Ok(serde_json::to_vec(value)?)
}

/// Deserializes any `Deserialize` value from UTF-8 JSON bytes.
pub fn from_json_slice<'a, T: Deserialize<'a>>(raw: &'a [u8]) -> Result<T, WireError> {
    Ok(serde_json::from_slice(raw)?)
}

/// Reads one control frame (`[4B big-endian u32 json_len][json_bytes]`) and any
/// attached `SCM_RIGHTS` file descriptors from an unbuffered `UnixStream`.
/// Returns `Ok(None)` on clean EOF at a frame boundary.
pub fn read_ctrl_message(
    stream: &mut UnixStream,
) -> Result<Option<(IncomingMessage, Vec<File>)>, WireError> {
    let mut hdr = [0u8; 4];
    let mut raw_fds = [-1 as c_int; MAX_CTRL_FDS];
    let mut nfds: c_int = 0;

    let rc = unsafe {
        goby_recv_ctrl_header(
            stream.as_raw_fd(),
            hdr.as_mut_ptr(),
            raw_fds.as_mut_ptr(),
            MAX_CTRL_FDS as c_int,
            &mut nfds,
        )
    };
    if rc == 0 {
        return Ok(None);
    }
    if rc < 0 {
        return Err(WireError::Io(io::Error::last_os_error()));
    }

    // Wrap every received fd in File immediately so RAII closes them on any error path.
    let mut files = Vec::with_capacity(nfds.max(0) as usize);
    for &fd in raw_fds.iter().take(nfds.max(0) as usize) {
        if fd >= 0 {
            files.push(unsafe { File::from_raw_fd(fd) });
        }
    }

    let json_len = u32::from_be_bytes(hdr);
    if json_len == 0 {
        return Err(WireError::Io(io::Error::new(
            ErrorKind::InvalidData,
            "zero-length control frame",
        )));
    }
    if (json_len as usize) > MAX_CONTROL_FRAME_BYTES {
        return Err(WireError::FrameTooLarge(json_len));
    }

    let mut payload = vec![0u8; json_len as usize];
    stream.read_exact(&mut payload)?;

    let msg: IncomingMessage = serde_json::from_slice(&payload)?;
    Ok(Some((msg, files)))
}

/// Thread-safe control socket writer serialized by an internal mutex.
/// Writes `[4B big-endian u32 json_len][json_bytes]` atomically.
pub struct ControlWriter<W: Write = UnixStream> {
    inner: Mutex<W>,
}

/// Concrete `ControlWriter` targeting a Unix domain socket stream.
pub type SocketControlWriter = ControlWriter<UnixStream>;

impl ControlWriter<UnixStream> {
    pub fn shutdown_both(&self) {
        if let Ok(guard) = self.inner.lock() {
            let _ = guard.shutdown(Shutdown::Both);
        }
    }
}

impl<W: Write> ControlWriter<W> {
    pub fn new(w: W) -> Self {
        Self {
            inner: Mutex::new(w),
        }
    }

    pub fn write_message(&self, msg: &OutgoingMessage) -> Result<(), WireError> {
        let raw = serde_json::to_vec(msg)?;
        if raw.len() > MAX_CONTROL_FRAME_BYTES {
            return Err(WireError::FrameTooLarge(raw.len() as u32));
        }
        let len_be = (raw.len() as u32).to_be_bytes();

        let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        // Emit the 4-byte length header as its own atomic write followed by
        // <=64 KiB payload chunks so both Linux AF_UNIX SOCK_SEQPACKET (atomic
        // datagram boundaries) and SOCK_STREAM (continuous byte stream) decode
        // identically without MSG_TRUNC or EMSGSIZE.
        guard.write_all(&len_be)?;
        for chunk in raw.chunks(SEQPACKET_CHUNK_BYTES) {
            guard.write_all(chunk)?;
        }
        guard.flush()?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn serialize_outgoing_messages_matches_wire_contract() {
        let ready = OutgoingMessage::Ready {
            pid: 4242,
            hw_backend: "vaapi".to_string(),
            hw_device: "/dev/dri/renderD128".to_string(),
            hw_context_warm: true,
            libav_version: "ffmpeg-7.1".to_string(),
            supported_jobs: vec!["transcode".to_string()],
            max_concurrent_jobs: 4,
        };
        let v: serde_json::Value = serde_json::to_value(&ready).unwrap();
        assert_eq!(v["op"], "ready");
        assert_eq!(v["pid"], 4242);
        assert_eq!(v["supported_jobs"], serde_json::json!(["transcode"]));
        assert_eq!(v["max_concurrent_jobs"], 4);

        let done = OutgoingMessage::Done {
            id: 7,
            job_id: "j7".to_string(),
            canceled: false,
            encode_ms: 120,
            frames: 48,
            result: None,
        };
        let dv: serde_json::Value = serde_json::to_value(&done).unwrap();
        assert_eq!(dv["op"], "done");
        assert_eq!(dv["id"], 7);
        assert!(dv.get("result").is_none());

        let err = OutgoingMessage::Err {
            id: 8,
            job_id: "j8".to_string(),
            code: "unsupported".to_string(),
            message: "bad".to_string(),
            fallback_ok: true,
        };
        let ev: serde_json::Value = serde_json::to_value(&err).unwrap();
        assert_eq!(ev["op"], "err");
        assert_eq!(ev["fallback_ok"], true);

        let pong = OutgoingMessage::Pong;
        let pv: serde_json::Value = serde_json::to_value(&pong).unwrap();
        assert_eq!(pv["op"], "pong");
    }

    #[test]
    fn parse_incoming_messages_handles_nulls_and_omitted_fields() {
        let hello: IncomingMessage = serde_json::from_slice(
            br#"{"op":"hello","hw_backend":"vaapi","hw_device":null,"lane":"background","max_concurrent_jobs":4}"#,
        )
        .unwrap();
        match hello {
            IncomingMessage::Hello(h) => {
                assert_eq!(h.hw_backend, "vaapi");
                assert_eq!(h.hw_device, "");
                assert_eq!(h.lane, "background");
                assert_eq!(h.max_concurrent_jobs, 4);
            }
            other => panic!("unexpected: {:?}", other),
        }

        let run: IncomingMessage = serde_json::from_slice(
            br#"{"op":"run","id":3,"kind":"transcode","fds":["in","out"],"spec":{"job_id":"j1","mode":"window_cmaf","video_stream_index":0,"audio_stream_index":-1,"burn_subtitle_fonts_dir":"/tmp/fonts","dv_profile":8,"dv_bl_compat_id":1}}"#,
        )
        .unwrap();
        match run {
            IncomingMessage::Run { id, kind, fds, spec } => {
                assert_eq!(id, 3);
                assert_eq!(kind, "transcode");
                assert_eq!(fds, vec!["in", "out"]);
                let job = parse_transcode_spec(spec).unwrap();
                assert_eq!(job.job_id, "j1");
                assert_eq!(job.video_stream_index, Some(0));
                assert_eq!(job.audio_stream_index, Some(-1));
                assert_eq!(job.burn_subtitle_fonts_dir, "/tmp/fonts");
                assert_eq!(job.dv_profile, 8);
                assert_eq!(job.dv_bl_compat_id, 1);
            }
            other => panic!("unexpected: {:?}", other),
        }

        let cancel: IncomingMessage = serde_json::from_slice(br#"{"op":"cancel","id":3}"#).unwrap();
        assert!(matches!(cancel, IncomingMessage::Cancel { id: 3 }));

        let ping: IncomingMessage = serde_json::from_slice(br#"{"op":"ping"}"#).unwrap();
        assert!(matches!(ping, IncomingMessage::Ping));

        let shutdown: IncomingMessage = serde_json::from_slice(br#"{"op":"shutdown"}"#).unwrap();
        assert!(matches!(shutdown, IncomingMessage::Shutdown));
    }

    #[test]
    fn unix_socket_ctrl_round_trip_with_shim() {
        let (mut tx, mut rx) = UnixStream::pair().unwrap();
        let raw = br#"{"op":"ping"}"#;
        let len_be = (raw.len() as u32).to_be_bytes();
        tx.write_all(&len_be).unwrap();
        tx.write_all(raw).unwrap();
        tx.shutdown(Shutdown::Write).unwrap();

        let (msg, files) = read_ctrl_message(&mut rx).unwrap().unwrap();
        assert!(matches!(msg, IncomingMessage::Ping));
        assert!(files.is_empty());
        assert!(read_ctrl_message(&mut rx).unwrap().is_none());
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn unix_seqpacket_ctrl_round_trip_with_shim_and_large_payload() {
        extern "C" {
            fn socketpair(domain: c_int, ty: c_int, protocol: c_int, sv: *mut c_int) -> c_int;
        }
        const AF_UNIX_LINUX: c_int = 1;
        const SOCK_SEQPACKET_LINUX: c_int = 5;

        let mut sv = [-1 as c_int; 2];
        assert_eq!(
            unsafe { socketpair(AF_UNIX_LINUX, SOCK_SEQPACKET_LINUX, 0, sv.as_mut_ptr()) },
            0
        );
        let mut tx = unsafe { UnixStream::from_raw_fd(sv[0]) };
        let mut rx = unsafe { UnixStream::from_raw_fd(sv[1]) };

        // 1. Incoming frame: 4-byte header packet + >64 KiB chunked JSON payload.
        let big_pad = "x".repeat(90_000);
        let raw = serde_json::to_vec(&serde_json::json!({
            "op": "hello",
            "hw_backend": "software",
            "cache_dir": big_pad,
        }))
        .unwrap();
        tx.write_all(&(raw.len() as u32).to_be_bytes()).unwrap();
        for chunk in raw.chunks(SEQPACKET_CHUNK_BYTES) {
            tx.write_all(chunk).unwrap();
        }
        let (msg, files) = read_ctrl_message(&mut rx).unwrap().unwrap();
        assert!(files.is_empty());
        match msg {
            IncomingMessage::Hello(h) => assert_eq!(h.cache_dir.len(), 90_000),
            other => panic!("unexpected msg: {:?}", other),
        }

        // 2. Outgoing frame via ControlWriter over SOCK_SEQPACKET (>64 KiB reply).
        let writer = ControlWriter::new(rx);
        let big_err = OutgoingMessage::Err {
            id: 42,
            job_id: "j42".to_string(),
            code: "test".to_string(),
            message: "y".repeat(80_000),
            fallback_ok: false,
        };
        writer.write_message(&big_err).unwrap();

        let mut hdr = [0u8; 4];
        tx.read_exact(&mut hdr).unwrap();
        let reply_len = u32::from_be_bytes(hdr) as usize;
        let mut reply_buf = vec![0u8; reply_len];
        tx.read_exact(&mut reply_buf).unwrap();
        let decoded: OutgoingMessage = serde_json::from_slice(&reply_buf).unwrap();
        assert_eq!(decoded, big_err);
    }
}
