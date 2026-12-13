#![forbid(unsafe_code)]

pub mod codec;
pub mod mkv;
pub mod mp4;
pub mod types;

use std::collections::HashSet;
use std::fs::File;
use std::io::{self, BufRead, BufReader, Read, Write};
use std::net::{IpAddr, Ipv4Addr, SocketAddr, TcpStream};
use std::os::unix::fs::FileExt;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use serde::{Deserialize, Serialize};

use goby_helper_wire::{CancelState, JobResult};

use self::codec::marshal_multi_audio_index;
use self::mkv::index_multi_audio_mkv;
use self::mp4::index_multi_audio_mp4;
use self::types::{IndexError, MultiAudioIndex};

/// Maximum pipe-buffered input size when a non-seekable fd (e.g. MemoryBackend
/// in unit tests) is passed to `build_index`. Regular POSIX files use zero-copy
/// `pread` directly with no buffering cap.
const MAX_PIPE_INDEX_INPUT_BYTES: u64 = 32 << 20;

/// Request payload for `op: "run", kind: "build_index"`.
#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct BuildIndexSpec {
    pub job_id: String,
    pub input_mode: String,
    pub input_url: String,
    pub source_mtime_ns: i64,
    pub video_track_idx: i32,
    pub audio_track_idxs: Vec<i32>,
    pub fallback_auto_audio: bool,
    /// When true, fuses Phase 2 libavformat probing and goby.idx.v2 index
    /// building into a single helper IPC round-trip over one input fd,
    /// automatically selecting video/audio tracks from the probed streams.
    pub include_probe: bool,
}

/// Minimal stream metadata projected from an external probe JSON result so
/// `goby-index` can auto-select tracks without depending on `libav*`.
#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct ProbeStreamHint {
    pub stream_index: i32,
    pub kind: String,
    pub codec: String,
}

/// Minimal container metadata projected from an external probe JSON result.
#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct ProbeSummary {
    pub container: String,
    pub duration_ms: i64,
    pub streams: Vec<ProbeStreamHint>,
}

/// Structured telemetry emitted in `OutgoingMessage::Done.result` alongside the
/// binary `goby.idx.v2` blob streamed to the `out` fd.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct BuildIndexResult {
    pub container: String,
    pub duration_ms: i64,
    pub video_track_idx: i32,
    pub audio_track_count: usize,
    pub subtitle_track_count: usize,
    pub keyframe_count: usize,
    pub blob_bytes: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe: Option<serde_json::Value>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub index_unsupported_reason: String,
}

pub trait IndexReader {
    fn size(&self) -> u64;
    fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()>;
}

struct FileReader {
    file: File,
    size: u64,
}

impl IndexReader for FileReader {
    fn size(&self) -> u64 {
        self.size
    }

    fn read_exact_at(&self, mut buf: &mut [u8], mut offset: u64) -> io::Result<()> {
        while !buf.is_empty() {
            let n = self.file.read_at(buf, offset)?;
            if n == 0 {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "unexpected eof",
                ));
            }
            buf = &mut buf[n..];
            offset += n as u64;
        }
        Ok(())
    }
}

pub struct SliceReader<'a> {
    data: &'a [u8],
}

impl<'a> SliceReader<'a> {
    pub fn new(data: &'a [u8]) -> Self {
        Self { data }
    }
}

impl IndexReader for SliceReader<'_> {
    fn size(&self) -> u64 {
        self.data.len() as u64
    }

    fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()> {
        let start = offset as usize;
        let end = start
            .checked_add(buf.len())
            .ok_or_else(|| io::Error::new(io::ErrorKind::UnexpectedEof, "offset overflow"))?;
        if end > self.data.len() {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "unexpected eof",
            ));
        }
        buf.copy_from_slice(&self.data[start..end]);
        Ok(())
    }
}

pub fn parse_build_index_spec(val: serde_json::Value) -> Result<BuildIndexSpec, serde_json::Error> {
    serde_json::from_value(val)
}

pub fn index_multi_audio(
    r: &dyn IndexReader,
    video_track_idx: i32,
    audio_track_idxs: &[i32],
) -> Result<MultiAudioIndex, IndexError> {
    let size = r.size();
    if size < 16 {
        return Err(IndexError::unsupported("file_too_small"));
    }
    if video_track_idx < 0 && audio_track_idxs.is_empty() {
        return Err(IndexError::unsupported("no_tracks_selected"));
    }

    let mut seen = HashSet::with_capacity(audio_track_idxs.len() + 1);
    if video_track_idx >= 0 {
        seen.insert(video_track_idx);
    }
    for &idx in audio_track_idxs {
        if idx < 0 {
            return Err(IndexError::unsupported("invalid_audio_track_idx"));
        }
        if !seen.insert(idx) {
            return Err(IndexError::unsupported("duplicate_track_idx"));
        }
    }

    let mut head = [0u8; 12];
    r.read_exact_at(&mut head, 0)
        .map_err(|_| IndexError::unsupported("read_header_failed"))?;

    if head[0..4] == [0x1A, 0x45, 0xDF, 0xA3] {
        return index_multi_audio_mkv(r, video_track_idx, audio_track_idxs);
    }
    if matches!(
        &head[4..8],
        b"ftyp" | b"moov" | b"mdat" | b"free" | b"skip" | b"wide" | b"pnot" | b"uuid"
    ) {
        return index_multi_audio_mp4(r, video_track_idx, audio_track_idxs);
    }

    Err(IndexError::unsupported("unsupported_container"))
}

const LOOPBACK_HTTP_CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
const LOOPBACK_HTTP_READ_TIMEOUT: Duration = Duration::from_secs(15);
const LOOPBACK_HTTP_WRITE_TIMEOUT: Duration = Duration::from_secs(10);
const MAX_HTTP_HEADER_LINES: usize = 128;

/// Safe, stdlib-only HTTP/1.1 persistent-connection Range reader restricted
/// strictly to loopback (`127.0.0.1` / `[::1]` / `localhost`) URLs so
/// `build_index` can index arbitrarily large S3/WebDAV MKV/MP4 files via Goby's
/// ephemeral `LoopbackRangeProxy` with zero 32 MiB pipe buffering limit.
pub struct LoopbackHttpRangeReader {
    addr: SocketAddr,
    host_header: String,
    path: String,
    size: u64,
    conn: Mutex<Option<BufReader<TcpStream>>>,
}

fn parse_loopback_http_url(raw_url: &str) -> io::Result<(SocketAddr, String, String)> {
    let trimmed = raw_url.trim();
    let rest = trimmed.strip_prefix("http://").ok_or_else(|| {
        io::Error::new(
            io::ErrorKind::InvalidInput,
            "range_url must use http:// loopback scheme",
        )
    })?;
    if rest.bytes().any(|b| b <= 0x20 || b == 0x7f) {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "range_url contains invalid control or whitespace characters",
        ));
    }
    let slash_idx = rest.find('/').ok_or_else(|| {
        io::Error::new(io::ErrorKind::InvalidInput, "range_url missing request path")
    })?;
    let authority = &rest[..slash_idx];
    let path = &rest[slash_idx..];
    if authority.is_empty() || path.is_empty() || authority.contains('@') {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "range_url has invalid authority or path",
        ));
    }

    let (ip, port): (IpAddr, u16) = if let Some(after_open) = authority.strip_prefix('[') {
        let close = after_open.find(']').ok_or_else(|| {
            io::Error::new(io::ErrorKind::InvalidInput, "unterminated IPv6 host")
        })?;
        let host_str = &after_open[..close];
        let ip: IpAddr = host_str.parse().map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "invalid IPv6 loopback host")
        })?;
        let port_part = &after_open[close + 1..];
        let port = if port_part.is_empty() {
            80
        } else if let Some(p) = port_part.strip_prefix(':') {
            p.parse::<u16>().map_err(|_| {
                io::Error::new(io::ErrorKind::InvalidInput, "invalid loopback port")
            })?
        } else {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "malformed IPv6 authority",
            ));
        };
        (ip, port)
    } else {
        let (host_str, port) = match authority.rsplit_once(':') {
            Some((h, p)) => {
                let port = p.parse::<u16>().map_err(|_| {
                    io::Error::new(io::ErrorKind::InvalidInput, "invalid loopback port")
                })?;
                (h, port)
            }
            None => (authority, 80),
        };
        let ip = if host_str.eq_ignore_ascii_case("localhost") {
            IpAddr::V4(Ipv4Addr::LOCALHOST)
        } else {
            host_str.parse::<IpAddr>().map_err(|_| {
                io::Error::new(
                    io::ErrorKind::PermissionDenied,
                    "range_url host is not a loopback address",
                )
            })?
        };
        (ip, port)
    };

    if !ip.is_loopback() {
        return Err(io::Error::new(
            io::ErrorKind::PermissionDenied,
            format!("range_url host {} is not loopback", ip),
        ));
    }
    if port == 0 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "range_url port must be non-zero",
        ));
    }

    Ok((
        SocketAddr::new(ip, port),
        authority.to_string(),
        path.to_string(),
    ))
}

struct ParsedHttpResponseHead {
    status: u16,
    content_length: Option<u64>,
    close_conn: bool,
}

fn read_http_response_head(
    reader: &mut BufReader<TcpStream>,
) -> io::Result<ParsedHttpResponseHead> {
    let mut status_line = String::new();
    let n = reader.read_line(&mut status_line)?;
    if n == 0 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "loopback proxy closed connection before status line",
        ));
    }
    let mut parts = status_line.split_whitespace();
    let version = parts.next().unwrap_or("");
    if !version.starts_with("HTTP/1.") {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("unexpected HTTP version {:?}", version),
        ));
    }
    let status: u16 = parts
        .next()
        .and_then(|s| s.parse::<u16>().ok())
        .ok_or_else(|| {
            io::Error::new(io::ErrorKind::InvalidData, "invalid HTTP status code")
        })?;

    let mut content_length: Option<u64> = None;
    let mut close_conn = version == "HTTP/1.0";
    for _ in 0..MAX_HTTP_HEADER_LINES {
        let mut line = String::new();
        let read = reader.read_line(&mut line)?;
        if read == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "loopback proxy closed connection in headers",
            ));
        }
        let trimmed = line.trim_end_matches(['\r', '\n']);
        if trimmed.is_empty() {
            return Ok(ParsedHttpResponseHead {
                status,
                content_length,
                close_conn,
            });
        }
        if let Some((name, val)) = trimmed.split_once(':') {
            let v = val.trim();
            if name.eq_ignore_ascii_case("content-length") {
                content_length = v.parse::<u64>().ok();
            } else if name.eq_ignore_ascii_case("connection")
                && v.eq_ignore_ascii_case("close")
            {
                close_conn = true;
            }
        }
    }
    Err(io::Error::new(
        io::ErrorKind::InvalidData,
        "HTTP response exceeded header line limit",
    ))
}

fn connect_loopback(addr: SocketAddr) -> io::Result<BufReader<TcpStream>> {
    let stream = TcpStream::connect_timeout(&addr, LOOPBACK_HTTP_CONNECT_TIMEOUT)?;
    stream.set_read_timeout(Some(LOOPBACK_HTTP_READ_TIMEOUT))?;
    stream.set_write_timeout(Some(LOOPBACK_HTTP_WRITE_TIMEOUT))?;
    let _ = stream.set_nodelay(true);
    Ok(BufReader::with_capacity(64 * 1024, stream))
}

fn is_retryable_keepalive_err(err: &io::Error) -> bool {
    matches!(
        err.kind(),
        io::ErrorKind::UnexpectedEof
            | io::ErrorKind::ConnectionReset
            | io::ErrorKind::BrokenPipe
            | io::ErrorKind::ConnectionAborted
    )
}

impl LoopbackHttpRangeReader {
    pub fn open(url: &str) -> io::Result<Self> {
        let (addr, host_header, path) = parse_loopback_http_url(url)?;
        let mut reader = connect_loopback(addr)?;
        let req = format!(
            "HEAD {} HTTP/1.1\r\nHost: {}\r\nConnection: keep-alive\r\n\r\n",
            path, host_header
        );
        reader.get_mut().write_all(req.as_bytes())?;
        reader.get_mut().flush()?;

        let head = read_http_response_head(&mut reader)?;
        if head.status != 200 {
            return Err(io::Error::new(
                io::ErrorKind::Other,
                format!("loopback HEAD returned HTTP {}", head.status),
            ));
        }
        let size = head.content_length.ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidData,
                "loopback HEAD response missing Content-Length",
            )
        })?;
        let cached_conn = if head.close_conn { None } else { Some(reader) };
        Ok(Self {
            addr,
            host_header,
            path,
            size,
            conn: Mutex::new(cached_conn),
        })
    }
}

impl IndexReader for LoopbackHttpRangeReader {
    fn size(&self) -> u64 {
        self.size
    }

    fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()> {
        if buf.is_empty() {
            return Ok(());
        }
        let end_excl = offset
            .checked_add(buf.len() as u64)
            .ok_or_else(|| io::Error::new(io::ErrorKind::UnexpectedEof, "offset overflow"))?;
        if end_excl > self.size {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "read past end of loopback range source",
            ));
        }
        let end_incl = end_excl - 1;
        let req = format!(
            "GET {} HTTP/1.1\r\nHost: {}\r\nRange: bytes={}-{}\r\nConnection: keep-alive\r\n\r\n",
            self.path, self.host_header, offset, end_incl
        );

        let mut guard = self
            .conn
            .lock()
            .map_err(|_| io::Error::new(io::ErrorKind::Other, "loopback conn mutex poisoned"))?;

        for attempt in 0..2 {
            let reused = guard.is_some();
            let mut reader = match guard.take() {
                Some(r) => r,
                None => connect_loopback(self.addr)?,
            };

            let write_res = {
                let stream = reader.get_mut();
                stream.write_all(req.as_bytes()).and_then(|_| stream.flush())
            };
            if let Err(e) = write_res {
                if attempt == 0 && reused && is_retryable_keepalive_err(&e) {
                    continue;
                }
                return Err(e);
            }

            let head = match read_http_response_head(&mut reader) {
                Ok(h) => h,
                Err(e) => {
                    if attempt == 0 && reused && is_retryable_keepalive_err(&e) {
                        continue;
                    }
                    return Err(e);
                }
            };

            let ok_full = head.status == 200 && offset == 0 && (buf.len() as u64) == self.size;
            if head.status != 206 && !ok_full {
                return Err(io::Error::new(
                    io::ErrorKind::Other,
                    format!("loopback Range GET returned HTTP {}", head.status),
                ));
            }
            if let Some(cl) = head.content_length {
                if cl != buf.len() as u64 {
                    return Err(io::Error::new(
                        io::ErrorKind::UnexpectedEof,
                        format!(
                            "loopback Range GET Content-Length {} != requested {}",
                            cl,
                            buf.len()
                        ),
                    ));
                }
            }

            reader.read_exact(buf)?;
            if !head.close_conn {
                *guard = Some(reader);
            }
            return Ok(());
        }

        Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "loopback Range GET failed after reconnect",
        ))
    }
}

enum InputSource {
    File(FileReader),
    Memory(Vec<u8>),
    HttpRange(LoopbackHttpRangeReader),
}

impl InputSource {
    fn as_reader(&self) -> &dyn IndexReader {
        match self {
            Self::File(f) => f,
            Self::Memory(buf) => buf,
            Self::HttpRange(http) => http,
        }
    }
}

impl IndexReader for Vec<u8> {
    fn size(&self) -> u64 {
        self.len() as u64
    }

    fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()> {
        SliceReader::new(self.as_slice()).read_exact_at(buf, offset)
    }
}

fn open_input_source(
    spec: &BuildIndexSpec,
    in_file: Option<File>,
) -> Result<InputSource, IndexError> {
    let file = match in_file {
        Some(f) => f,
        None => {
            if spec.input_url.is_empty() {
                return Err(IndexError::io(
                    "build_index requires an input fd or input_url",
                ));
            }
            if spec.input_mode == "range_url"
                || spec.input_url.starts_with("http://")
                || spec.input_url.starts_with("https://")
            {
                let http_reader = LoopbackHttpRangeReader::open(&spec.input_url)
                    .map_err(|e| IndexError::io(format!("open range_url: {}", e)))?;
                return Ok(InputSource::HttpRange(http_reader));
            }
            File::open(&spec.input_url)
                .map_err(|e| IndexError::io(format!("open {}: {}", spec.input_url, e)))?
        }
    };

    let meta = file
        .metadata()
        .map_err(|e| IndexError::io(format!("fstat input fd: {}", e)))?;
    if meta.is_file() {
        return Ok(InputSource::File(FileReader {
            file,
            size: meta.len(),
        }));
    }

    // Non-seekable pipe (e.g. unit tests with storage.MemoryBackend).
    let mut buf = Vec::new();
    let mut limited = file.take(MAX_PIPE_INDEX_INPUT_BYTES + 1);
    limited
        .read_to_end(&mut buf)
        .map_err(|e| IndexError::io(format!("read pipe input: {}", e)))?;
    if buf.len() as u64 > MAX_PIPE_INDEX_INPUT_BYTES {
        return Err(IndexError::unsupported("pipe_input_too_large"));
    }
    Ok(InputSource::Memory(buf))
}

fn is_cmaf_muxable_audio_codec(codec: &str) -> bool {
    matches!(codec, "aac" | "opus" | "ac3" | "eac3" | "flac")
}

/// Selects canonical 0-based video and audio stream indices from probed stream
/// facts, matching Go `mediaplane.ResolveIndexTrackSelection`.
pub fn select_index_tracks_from_probe(probe_res: &ProbeSummary) -> (i32, Vec<i32>) {
    let is_mkv = matches!(probe_res.container.as_str(), "mkv" | "webm");
    let video_idx = probe_res
        .streams
        .iter()
        .find(|s| s.kind == "video")
        .map(|s| s.stream_index)
        .unwrap_or(-1);
    let mut audio_idxs = Vec::new();
    for st in &probe_res.streams {
        if st.kind != "audio" || st.stream_index == video_idx || st.stream_index < 0 {
            continue;
        }
        if is_mkv || is_cmaf_muxable_audio_codec(st.codec.as_str()) {
            audio_idxs.push(st.stream_index);
        }
    }
    (video_idx, audio_idxs)
}

/// Executes a `kind: "build_index"` job, writing the serialized binary `goby.idx.v2`
/// blob to `out_file` and returning summary telemetry JSON. When `spec.include_probe`
/// is true, invokes `probe_fn` first on a duplicated handle of the same input fd
/// and auto-selects index tracks in one IPC round-trip.
pub fn run_build_index_with_probe<F>(
    spec: &BuildIndexSpec,
    in_file: Option<File>,
    mut out_file: File,
    cancel: &Arc<CancelState>,
    probe_fn: Option<F>,
) -> (JobResult, Option<serde_json::Value>)
where
    F: FnOnce(&BuildIndexSpec, Option<File>, &Arc<CancelState>) -> (JobResult, Option<serde_json::Value>),
{
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let mut probed: Option<(ProbeSummary, serde_json::Value)> = None;
    let mut video_track_idx = spec.video_track_idx;
    let mut audio_track_idxs = spec.audio_track_idxs.clone();
    let mut fallback_auto_audio = spec.fallback_auto_audio;

    let index_in_file = if spec.include_probe {
        let Some(run_probe) = probe_fn else {
            return (
                JobResult::error(
                    "unsupported",
                    false,
                    "include_probe is not enabled in this helper binary",
                ),
                None,
            );
        };
        // Duplicate the regular input file fd so libavformat probing (which
        // seeks via lseek) and pure-Rust index building (which reads via pread)
        // share one SCM_RIGHTS transfer without reopening the file.
        let (probe_fd, keep_fd) = match in_file {
            Some(f) => match f.try_clone() {
                Ok(cloned) => (Some(cloned), Some(f)),
                Err(e) => {
                    return (
                        JobResult::error(
                            "input_open_failed",
                            false,
                            format!("dup input fd: {}", e),
                        ),
                        None,
                    );
                }
            },
            None => (None, None),
        };

        let (probe_job_res, probe_val) = run_probe(spec, probe_fd, cancel);
        if probe_job_res.canceled || cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(0), None);
        }
        if !probe_job_res.ok {
            return (probe_job_res, None);
        }
        let Some(raw_probe_val) = probe_val else {
            return (
                JobResult::error("probe_failed", false, "failed to decode probe result"),
                None,
            );
        };
        let parsed_probe: ProbeSummary = match serde_json::from_value(raw_probe_val.clone()) {
            Ok(p) => p,
            Err(_) => {
                return (
                    JobResult::error("probe_failed", false, "failed to decode probe result"),
                    None,
                );
            }
        };

        let (sel_v, sel_a) = select_index_tracks_from_probe(&parsed_probe);
        video_track_idx = sel_v;
        audio_track_idxs = sel_a;
        fallback_auto_audio = !audio_track_idxs.is_empty();
        probed = Some((parsed_probe, raw_probe_val));
        keep_fd
    } else {
        in_file
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let source = match open_input_source(spec, index_in_file) {
        Ok(s) => s,
        Err(IndexError::Unsupported(reason)) => {
            if let Some((p, raw)) = probed {
                let summary = BuildIndexResult {
                    container: p.container,
                    duration_ms: p.duration_ms,
                    video_track_idx,
                    probe: Some(raw),
                    index_unsupported_reason: reason,
                    ..Default::default()
                };
                return (JobResult::success(0), serde_json::to_value(&summary).ok());
            }
            return (JobResult::error("unsupported", false, reason), None);
        }
        Err(IndexError::Io(msg)) => {
            return (JobResult::error("input_open_failed", false, msg), None);
        }
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let reader = source.as_reader();
    let idx_res = match index_multi_audio(reader, video_track_idx, &audio_track_idxs) {
        Ok(idx) => Ok(idx),
        Err(e) if fallback_auto_audio && !audio_track_idxs.is_empty() => {
            index_multi_audio(reader, video_track_idx, &[]).map_err(|_| e)
        }
        Err(e) => Err(e),
    };

    let idx = match idx_res {
        Ok(i) => i,
        Err(IndexError::Unsupported(reason)) => {
            if let Some((p, raw)) = probed {
                let summary = BuildIndexResult {
                    container: p.container,
                    duration_ms: p.duration_ms,
                    video_track_idx,
                    probe: Some(raw),
                    index_unsupported_reason: reason,
                    ..Default::default()
                };
                return (JobResult::success(0), serde_json::to_value(&summary).ok());
            }
            return (JobResult::error("unsupported", false, reason), None);
        }
        Err(IndexError::Io(msg)) => {
            return (JobResult::error("index_failed", false, msg), None);
        }
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let blob = match marshal_multi_audio_index(&idx, spec.source_mtime_ns) {
        Ok(b) => b,
        Err(IndexError::Unsupported(reason)) => {
            if let Some((p, raw)) = probed {
                let summary = BuildIndexResult {
                    container: p.container,
                    duration_ms: p.duration_ms,
                    video_track_idx,
                    probe: Some(raw),
                    index_unsupported_reason: reason,
                    ..Default::default()
                };
                return (JobResult::success(0), serde_json::to_value(&summary).ok());
            }
            return (JobResult::error("unsupported", false, reason), None);
        }
        Err(IndexError::Io(msg)) => {
            return (JobResult::error("marshal_failed", false, msg), None);
        }
    };

    if let Err(e) = out_file.write_all(&blob).and_then(|_| out_file.flush()) {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(0), None);
        }
        return (
            JobResult::error(
                "output_write_failed",
                false,
                format!("write goby.idx.v2: {}", e),
            ),
            None,
        );
    }

    let summary = BuildIndexResult {
        container: idx.container.to_string(),
        duration_ms: idx.duration_ms,
        video_track_idx: idx.video_track_idx,
        audio_track_count: idx.audio_tracks.len(),
        subtitle_track_count: idx.subtitle_tracks.len(),
        keyframe_count: idx.keyframes.len(),
        blob_bytes: blob.len(),
        probe: probed.map(|(_, raw)| raw),
        index_unsupported_reason: String::new(),
    };

    let result_val = serde_json::to_value(&summary).ok();
    (JobResult::success(idx.keyframes.len() as i64), result_val)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_build_index_spec_defaults_and_fields() {
        let empty: BuildIndexSpec = parse_build_index_spec(serde_json::json!({})).unwrap();
        assert_eq!(empty.video_track_idx, 0);
        assert!(empty.audio_track_idxs.is_empty());
        assert!(!empty.fallback_auto_audio);

        let full: BuildIndexSpec = parse_build_index_spec(serde_json::json!({
            "job_id": "idx-42",
            "source_mtime_ns": 1735689600000000000i64,
            "video_track_idx": 0,
            "audio_track_idxs": [1, 2],
            "fallback_auto_audio": true,
        }))
        .unwrap();
        assert_eq!(full.job_id, "idx-42");
        assert_eq!(full.source_mtime_ns, 1735689600000000000);
        assert_eq!(full.video_track_idx, 0);
        assert_eq!(full.audio_track_idxs, vec![1, 2]);
        assert!(full.fallback_auto_audio);
    }

    #[test]
    fn index_multi_audio_rejects_invalid_track_selections() {
        let dummy = SliceReader::new(&[0u8; 32]);
        assert_eq!(
            index_multi_audio(&dummy, -1, &[]).unwrap_err(),
            IndexError::unsupported("no_tracks_selected")
        );
        assert_eq!(
            index_multi_audio(&dummy, 0, &[0]).unwrap_err(),
            IndexError::unsupported("duplicate_track_idx")
        );
        assert_eq!(
            index_multi_audio(&dummy, 0, &[1, 1]).unwrap_err(),
            IndexError::unsupported("duplicate_track_idx")
        );
        assert_eq!(
            index_multi_audio(&dummy, 0, &[-1]).unwrap_err(),
            IndexError::unsupported("invalid_audio_track_idx")
        );
    }

    #[test]
    fn select_index_tracks_from_probe_matches_container_rules() {
        let mkv = ProbeSummary {
            container: "mkv".to_string(),
            streams: vec![
                ProbeStreamHint {
                    stream_index: 0,
                    kind: "video".to_string(),
                    codec: "hevc".to_string(),
                },
                ProbeStreamHint {
                    stream_index: 1,
                    kind: "audio".to_string(),
                    codec: "truehd".to_string(),
                },
                ProbeStreamHint {
                    stream_index: 2,
                    kind: "audio".to_string(),
                    codec: "aac".to_string(),
                },
                ProbeStreamHint {
                    stream_index: 3,
                    kind: "subtitle".to_string(),
                    codec: "subrip".to_string(),
                },
            ],
            ..Default::default()
        };
        assert_eq!(select_index_tracks_from_probe(&mkv), (0, vec![1, 2]));

        let mp4 = ProbeSummary {
            container: "mp4".to_string(),
            streams: vec![
                ProbeStreamHint {
                    stream_index: 0,
                    kind: "video".to_string(),
                    codec: "h264".to_string(),
                },
                ProbeStreamHint {
                    stream_index: 1,
                    kind: "audio".to_string(),
                    codec: "aac".to_string(),
                },
                ProbeStreamHint {
                    stream_index: 2,
                    kind: "audio".to_string(),
                    codec: "dts".to_string(),
                },
                ProbeStreamHint {
                    stream_index: 3,
                    kind: "audio".to_string(),
                    codec: "ac3".to_string(),
                },
            ],
            ..Default::default()
        };
        assert_eq!(select_index_tracks_from_probe(&mp4), (0, vec![1, 3]));
    }

    #[test]
    fn loopback_http_range_reader_rejects_non_loopback_and_non_http() {
        for bad in [
            "http://10.0.0.1:8080/range/abc",
            "http://169.254.169.254/latest/meta-data",
            "http://192.168.1.10:9000/range/abc",
            "http://example.com:8080/range/abc",
            "https://127.0.0.1:8443/range/abc",
            "file:///etc/passwd",
            "http://127.0.0.1:8080/bad\r\nInjected: 1",
            "http://user:pass@127.0.0.1:8080/range/abc",
        ] {
            let err = parse_loopback_http_url(bad).expect_err(bad);
            assert!(
                err.kind() == io::ErrorKind::PermissionDenied
                    || err.kind() == io::ErrorKind::InvalidInput,
                "unexpected error kind for {}: {:?}",
                bad,
                err
            );
        }

        let (addr, host, path) =
            parse_loopback_http_url("http://127.0.0.1:12345/range/deadbeef").unwrap();
        assert_eq!(addr.port(), 12345);
        assert!(addr.ip().is_loopback());
        assert_eq!(host, "127.0.0.1:12345");
        assert_eq!(path, "/range/deadbeef");

        let (v6_addr, _, v6_path) =
            parse_loopback_http_url("http://[::1]:54321/range/cafe").unwrap();
        assert!(v6_addr.ip().is_loopback());
        assert_eq!(v6_addr.port(), 54321);
        assert_eq!(v6_path, "/range/cafe");
    }

    #[test]
    fn loopback_http_range_reader_reads_ranges_and_reconnects_on_eof() {
        use std::net::TcpListener;
        use std::thread;

        let payload: Arc<Vec<u8>> = Arc::new((0..4096usize).map(|i| (i % 251) as u8).collect());
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let srv_payload = Arc::clone(&payload);
        let handle = thread::spawn(move || {
            let mut served_conns = 0usize;
            for stream_res in listener.incoming() {
                let stream = match stream_res {
                    Ok(s) => s,
                    Err(_) => break,
                };
                served_conns += 1;
                let mut reader = BufReader::new(stream);
                let mut reqs_on_conn = 0usize;
                loop {
                    let mut req_line = String::new();
                    match reader.read_line(&mut req_line) {
                        Ok(0) | Err(_) => break,
                        Ok(_) => {}
                    }
                    let mut parts = req_line.split_whitespace();
                    let method = parts.next().unwrap_or("").to_string();
                    let path = parts.next().unwrap_or("").to_string();
                    let mut range_hdr = String::new();
                    loop {
                        let mut line = String::new();
                        if reader.read_line(&mut line).unwrap_or(0) == 0 {
                            break;
                        }
                        let trimmed = line.trim();
                        if trimmed.is_empty() {
                            break;
                        }
                        if let Some((k, v)) = trimmed.split_once(':') {
                            if k.eq_ignore_ascii_case("range") {
                                range_hdr = v.trim().to_string();
                            }
                        }
                    }

                    reqs_on_conn += 1;
                    if path != "/range/testtoken" {
                        let _ = reader.get_mut().write_all(
                            b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                        );
                        break;
                    }

                    if method == "HEAD" {
                        let resp = format!(
                            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nAccept-Ranges: bytes\r\nConnection: keep-alive\r\n\r\n",
                            srv_payload.len()
                        );
                        let _ = reader.get_mut().write_all(resp.as_bytes());
                        let _ = reader.get_mut().flush();
                        continue;
                    }

                    if method == "GET" {
                        let spec = range_hdr.strip_prefix("bytes=").unwrap_or("0-0");
                        let (s_str, e_str) = spec.split_once('-').unwrap_or(("0", "0"));
                        let start: usize = s_str.parse().unwrap_or(0);
                        let end: usize = e_str.parse().unwrap_or(0);
                        let slice = &srv_payload[start..=end];
                        let resp = format!(
                            "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes {}-{}/{}\r\nContent-Length: {}\r\nConnection: keep-alive\r\n\r\n",
                            start,
                            end,
                            srv_payload.len(),
                            slice.len()
                        );
                        let _ = reader.get_mut().write_all(resp.as_bytes());
                        let _ = reader.get_mut().write_all(slice);
                        let _ = reader.get_mut().flush();

                        // Simulate an unexpected server idle close after the first GET
                        // on connection 1 to exercise transparent keep-alive reconnect.
                        if served_conns == 1 && reqs_on_conn >= 2 {
                            break;
                        }
                        if served_conns >= 2 && reqs_on_conn >= 2 {
                            return;
                        }
                    }
                }
            }
        });

        let url = format!("http://{}/range/testtoken", addr);
        let reader = LoopbackHttpRangeReader::open(&url).unwrap();
        assert_eq!(reader.size(), payload.len() as u64);

        // First Range GET reuses the HEAD keep-alive connection.
        let mut buf1 = [0u8; 256];
        reader.read_exact_at(&mut buf1, 100).unwrap();
        assert_eq!(&buf1[..], &payload[100..356]);

        // Second Range GET hits simulated EOF from connection 1 and reconnects transparently.
        let mut buf2 = [0u8; 512];
        reader.read_exact_at(&mut buf2, 1024).unwrap();
        assert_eq!(&buf2[..], &payload[1024..1536]);

        // Third Range GET reuses connection 2.
        let mut buf3 = [0u8; 64];
        reader.read_exact_at(&mut buf3, 4032).unwrap();
        assert_eq!(&buf3[..], &payload[4032..4096]);

        // Past-EOF read returns UnexpectedEof without issuing a bad network request.
        let mut oob = [0u8; 16];
        let oob_err = reader.read_exact_at(&mut oob, 4090).unwrap_err();
        assert_eq!(oob_err.kind(), io::ErrorKind::UnexpectedEof);

        drop(reader);
        let _ = handle.join();
    }

    #[test]
    fn adversarial_fuzz_smoke_never_panics() {
        use crate::codec::crc32c;
        use crate::types::{
            build_dfla_payload, normalize_iso639_lang, opus_head_to_dops, parse_flac_metadata,
            rescale_i64, synthesize_aac_asc, synthesize_dac3_from_frame,
            synthesize_dec3_from_frame,
        };

        // Deterministic xorshift64 PRNG so every `cargo test` run stress-tests
        // MP4/MKV parsers and codec helpers against malformed/adversarial inputs
        // without requiring nightly libFuzzer.
        let mut state: u64 = 0x5EED_60B7_1D3F_A519;
        let mut next_u64 = || -> u64 {
            state ^= state << 13;
            state ^= state >> 7;
            state ^= state << 17;
            state
        };

        let seeds: &[&[u8]] = &[
            &[],
            b"\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp41\x00\x00\x00\x08moov",
            b"\x00\x00\x00\x01moov\x00\x00\x00\x00\x00\x00\x00\x10\x00\x00\x00\x08trak",
            b"\x1A\x45\xDF\xA3\x93\x42\x82\x88matroska\x18\x53\x80\x67\x01\xFF\xFF\xFF\xFF\xFF\xFF\xFF",
            b"\x1A\x45\xDF\xA3\x84\x42\x82\x82mk\x18\x53\x80\x67\x90\x16\x54\xAE\x6B\x88\xAE\x86\xD7\x81\x01\x83\x81\x01",
            b"OpusHead\x01\x02\x38\x01\x80\xBB\x00\x00\x00\x00\x00",
            b"fLaC\x80\x00\x00\x22\x10\x00\x10\x00\x00\x00\x00\x00\x00\x00\x0B\xB8\x02\xF0\x00\x00\x00\x00",
            b"\x0B\x77\x00\x00\x1C\x00\x00\x00\x00\x00",
        ];

        for iter in 0..1024usize {
            let base = seeds[iter % seeds.len()];
            let target_len = (next_u64() as usize) % 256;
            let mut buf = Vec::with_capacity(base.len() + target_len);
            buf.extend_from_slice(base);
            for _ in 0..target_len {
                buf.push((next_u64() & 0xFF) as u8);
            }
            // Apply random byte mutations to structure headers as well.
            if !buf.is_empty() {
                let flips = 1 + ((next_u64() as usize) % 6);
                for _ in 0..flips {
                    let pos = (next_u64() as usize) % buf.len();
                    buf[pos] ^= ((next_u64() & 0xFF) as u8).max(1);
                }
            }

            let reader = SliceReader::new(&buf);
            if let Ok(idx) = index_multi_audio(&reader, 0, &[1]) {
                let _ = marshal_multi_audio_index(&idx, iter as i64);
            }
            if let Ok(idx) = index_multi_audio_mp4(&reader, 0, &[1]) {
                let _ = marshal_multi_audio_index(&idx, iter as i64);
            }
            if let Ok(idx) = index_multi_audio_mkv(&reader, 0, &[1]) {
                let _ = marshal_multi_audio_index(&idx, iter as i64);
            }

            let _ = crc32c(&buf);
            let _ = opus_head_to_dops(&buf);
            let _ = build_dfla_payload(&buf);
            let _ = parse_flac_metadata(&buf);
            let _ = synthesize_dac3_from_frame(&buf);
            let _ = synthesize_dec3_from_frame(&buf);
            if let Ok(s) = std::str::from_utf8(&buf) {
                let _ = normalize_iso639_lang(s);
            }
            let _ = synthesize_aac_asc(
                (next_u64() as i32) % 32,
                (next_u64() as i32).wrapping_abs() % 192_000,
                (next_u64() as i32) % 16,
            );
            let _ = rescale_i64(next_u64() as i64, next_u64() as i64, next_u64() as i64);
        }
    }
}
