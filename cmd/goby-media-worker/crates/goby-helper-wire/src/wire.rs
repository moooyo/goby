use std::borrow::Cow;
use std::ffi::{c_int, c_void};
use std::fmt;
use std::fs::File;
use std::io::{self, ErrorKind, Read, Write};
use std::mem::{size_of, MaybeUninit};
use std::net::Shutdown;
use std::os::unix::io::{AsRawFd, FromRawFd, RawFd};
use std::os::unix::net::UnixStream;
use std::ptr;
use std::sync::Mutex;

use serde::{Deserialize, Deserializer, Serialize};
use serde_json::value::RawValue;

#[repr(C)]
struct IoVec {
    iov_base: *mut c_void,
    iov_len: usize,
}

#[cfg(target_os = "linux")]
mod posix {
    use super::{c_int, c_void, size_of, IoVec};

    pub const SOL_SOCKET: c_int = 1;
    pub const SO_TYPE: c_int = 3;
    pub const SCM_RIGHTS: c_int = 1;
    pub const SOCK_SEQPACKET: c_int = 5;
    pub const MSG_CTRUNC: c_int = 0x8;
    pub const MSG_TRUNC: c_int = 0x20;
    pub const MSG_CMSG_CLOEXEC: c_int = 0x4000_0000;
    pub const F_SETFD: c_int = 2;
    pub const FD_CLOEXEC: c_int = 1;
    pub const SIGPIPE: c_int = 13;
    pub const SIG_IGN: usize = 1;
    pub const EINTR: c_int = 4;
    pub const EINVAL: c_int = 22;
    pub const EPIPE: c_int = 32;
    pub const EMSGSIZE: c_int = 90;

    pub const fn cmsg_align(len: usize) -> usize {
        (len + size_of::<usize>() - 1) & !(size_of::<usize>() - 1)
    }

    #[repr(C)]
    pub struct MsgHdr {
        pub msg_name: *mut c_void,
        pub msg_namelen: u32,
        pub msg_iov: *mut IoVec,
        pub msg_iovlen: usize,
        pub msg_control: *mut c_void,
        pub msg_controllen: usize,
        pub msg_flags: c_int,
    }

    #[repr(C)]
    pub struct CmsgHdr {
        pub cmsg_len: usize,
        pub cmsg_level: c_int,
        pub cmsg_type: c_int,
    }
}

#[cfg(target_os = "macos")]
mod posix {
    use super::{c_int, c_void, size_of, IoVec};

    pub const SOL_SOCKET: c_int = 0xffff;
    pub const SO_TYPE: c_int = 0x1008;
    pub const SCM_RIGHTS: c_int = 1;
    pub const SOCK_SEQPACKET: c_int = 5;
    pub const MSG_TRUNC: c_int = 0x10;
    pub const MSG_CTRUNC: c_int = 0x20;
    pub const MSG_CMSG_CLOEXEC: c_int = 0;
    pub const F_SETFD: c_int = 2;
    pub const FD_CLOEXEC: c_int = 1;
    pub const SIGPIPE: c_int = 13;
    pub const SIG_IGN: usize = 1;
    pub const EINTR: c_int = 4;
    pub const EINVAL: c_int = 22;
    pub const EPIPE: c_int = 32;
    pub const EMSGSIZE: c_int = 40;

    pub const fn cmsg_align(len: usize) -> usize {
        (len + size_of::<u32>() - 1) & !(size_of::<u32>() - 1)
    }

    #[repr(C)]
    pub struct MsgHdr {
        pub msg_name: *mut c_void,
        pub msg_namelen: u32,
        pub msg_iov: *mut IoVec,
        pub msg_iovlen: c_int,
        pub msg_control: *mut c_void,
        pub msg_controllen: u32,
        pub msg_flags: c_int,
    }

    #[repr(C)]
    pub struct CmsgHdr {
        pub cmsg_len: u32,
        pub cmsg_level: c_int,
        pub cmsg_type: c_int,
    }
}

extern "C" {
    fn signal(sig: c_int, handler: usize) -> usize;
    fn recvmsg(sockfd: c_int, msg: *mut posix::MsgHdr, flags: c_int) -> isize;
    fn getsockopt(
        sockfd: c_int,
        level: c_int,
        optname: c_int,
        optval: *mut c_void,
        optlen: *mut u32,
    ) -> c_int;
    fn read(fd: c_int, buf: *mut c_void, count: usize) -> isize;
    fn close(fd: c_int) -> c_int;
    fn fcntl(fd: c_int, cmd: c_int, ...) -> c_int;
}

/// Installs `SIG_IGN` for `SIGPIPE` so closed host pipes/sockets surface as `EPIPE`.
pub fn ignore_sigpipe() {
    unsafe {
        let _ = signal(posix::SIGPIPE, posix::SIG_IGN);
    }
}

/// Reports whether `fd` is an `AF_UNIX` `SOCK_SEQPACKET` socket.
pub fn is_seqpacket_socket(fd: RawFd) -> bool {
    let mut sock_type: c_int = 0;
    let mut optlen: u32 = size_of::<c_int>() as u32;
    let rc = unsafe {
        getsockopt(
            fd,
            posix::SOL_SOCKET,
            posix::SO_TYPE,
            (&mut sock_type as *mut c_int).cast::<c_void>(),
            &mut optlen,
        )
    };
    rc == 0 && sock_type == posix::SOCK_SEQPACKET
}

/// Maximum JSON control frame size (1 MiB).
pub const MAX_CONTROL_FRAME_BYTES: usize = 1024 * 1024;

/// Maximum per-write payload chunk size so large JSON replies (up to 1 MiB)
/// stay well below Linux AF_UNIX SOCK_SEQPACKET SO_SNDBUF limits (~212 KiB).
const SEQPACKET_CHUNK_BYTES: usize = 64 * 1024;

/// Maximum number of file descriptors passed via SCM_RIGHTS per control frame
/// ("in", "out", and optional "arena" / "slab").
pub const MAX_CTRL_FDS: usize = 3;

const CMSG_HDR_LEN: usize = posix::cmsg_align(size_of::<posix::CmsgHdr>());
const CMSG_BUF_LEN: usize = CMSG_HDR_LEN + posix::cmsg_align(size_of::<c_int>() * MAX_CTRL_FDS) + 32;

#[repr(C, align(8))]
struct AlignedCmsgBuf([u8; CMSG_BUF_LEN]);

fn close_raw_fds(fds: &[c_int]) {
    for &fd in fds {
        if fd >= 0 {
            unsafe {
                let _ = close(fd);
            }
        }
    }
}

/// Receives the initial packet of a control frame (4-byte length prefix plus any
/// inline payload bytes on `SOCK_SEQPACKET`) and any attached `SCM_RIGHTS` file
/// descriptors. Returns `Ok(0)` on clean EOF at a frame boundary, or `Ok(n)`
/// where `n >= 4` is the number of bytes written into `buf`.
fn recv_ctrl_packet(sock: RawFd, buf: &mut [u8], out_files: &mut Vec<File>) -> io::Result<usize> {
    if buf.len() < 4 {
        return Err(io::Error::from_raw_os_error(posix::EINVAL));
    }

    let mut cmsg_buf = AlignedCmsgBuf([0u8; CMSG_BUF_LEN]);
    let mut iov = IoVec {
        iov_base: buf.as_mut_ptr().cast::<c_void>(),
        iov_len: buf.len(),
    };
    #[cfg(target_os = "linux")]
    let mut msg = posix::MsgHdr {
        msg_name: ptr::null_mut(),
        msg_namelen: 0,
        msg_iov: &mut iov,
        msg_iovlen: 1,
        msg_control: cmsg_buf.0.as_mut_ptr().cast::<c_void>(),
        msg_controllen: CMSG_BUF_LEN,
        msg_flags: 0,
    };
    #[cfg(target_os = "macos")]
    let mut msg = posix::MsgHdr {
        msg_name: ptr::null_mut(),
        msg_namelen: 0,
        msg_iov: &mut iov,
        msg_iovlen: 1,
        msg_control: cmsg_buf.0.as_mut_ptr().cast::<c_void>(),
        msg_controllen: CMSG_BUF_LEN as u32,
        msg_flags: 0,
    };

    let n = loop {
        let rc = unsafe { recvmsg(sock, &mut msg, posix::MSG_CMSG_CLOEXEC) };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(posix::EINTR) {
                continue;
            }
            return Err(err);
        }
        break rc as usize;
    };

    let mut received_fds = [-1 as c_int; MAX_CTRL_FDS];
    let mut nfds = 0usize;
    let mut fd_err = false;

    let controllen = (msg.msg_controllen as usize).min(CMSG_BUF_LEN);
    let mut off = 0usize;
    while off + size_of::<posix::CmsgHdr>() <= controllen {
        let mut chdr = MaybeUninit::<posix::CmsgHdr>::uninit();
        unsafe {
            ptr::copy_nonoverlapping(
                cmsg_buf.0.as_ptr().add(off),
                chdr.as_mut_ptr().cast::<u8>(),
                size_of::<posix::CmsgHdr>(),
            );
        }
        let chdr = unsafe { chdr.assume_init() };
        let clen = chdr.cmsg_len as usize;
        if clen < CMSG_HDR_LEN || off + clen > controllen {
            break;
        }
        if chdr.cmsg_level == posix::SOL_SOCKET && chdr.cmsg_type == posix::SCM_RIGHTS {
            let data_off = off + CMSG_HDR_LEN;
            let data_len = clen - CMSG_HDR_LEN;
            let count = data_len / size_of::<c_int>();
            for i in 0..count {
                let mut fd: c_int = -1;
                unsafe {
                    ptr::copy_nonoverlapping(
                        cmsg_buf.0.as_ptr().add(data_off + i * size_of::<c_int>()),
                        (&mut fd as *mut c_int).cast::<u8>(),
                        size_of::<c_int>(),
                    );
                }
                if fd < 0 {
                    continue;
                }
                unsafe {
                    let _ = fcntl(fd, posix::F_SETFD, posix::FD_CLOEXEC);
                }
                if nfds < MAX_CTRL_FDS {
                    received_fds[nfds] = fd;
                    nfds += 1;
                } else {
                    unsafe {
                        let _ = close(fd);
                    }
                    fd_err = true;
                }
            }
        }
        let step = posix::cmsg_align(clen);
        if step == 0 {
            break;
        }
        off += step;
    }

    if n == 0 {
        close_raw_fds(&received_fds[..nfds]);
        return Ok(0);
    }

    if (msg.msg_flags & (posix::MSG_CTRUNC | posix::MSG_TRUNC)) != 0 || fd_err {
        close_raw_fds(&received_fds[..nfds]);
        return Err(io::Error::from_raw_os_error(posix::EMSGSIZE));
    }

    let mut got = n;
    while got < 4 {
        let rc = unsafe {
            read(
                sock,
                buf.as_mut_ptr().add(got).cast::<c_void>(),
                4 - got,
            )
        };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(posix::EINTR) {
                continue;
            }
            close_raw_fds(&received_fds[..nfds]);
            return Err(err);
        }
        if rc == 0 {
            close_raw_fds(&received_fds[..nfds]);
            return Err(io::Error::from_raw_os_error(posix::EPIPE));
        }
        got += rc as usize;
    }

    out_files.reserve(nfds);
    for &fd in &received_fds[..nfds] {
        out_files.push(unsafe { File::from_raw_fd(fd) });
    }
    Ok(got)
}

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

pub fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

fn is_zero_usize(v: &usize) -> bool {
    *v == 0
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
    pub lane: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub max_concurrent_jobs: u32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub fds: Vec<String>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub slab_bytes: usize,
}

/// Optional shared-memory slab byte ranges carried on `IncomingMessage::Run`.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct SlabRange {
    pub in_offset: usize,
    pub in_len: usize,
    pub out_offset: usize,
    pub out_cap: usize,
}

impl SlabRange {
    pub fn has_input(&self) -> bool {
        self.in_len > 0
    }

    pub fn has_output(&self) -> bool {
        self.out_cap > 0
    }
}

/// Host -> Helper tagged JSON control envelope.
/// Deserializes via a flat `IncomingEnvelope` (avoiding serde's internal
/// `#[serde(tag = "op")]` `Content` buffering) so `spec` stays a zero-DOM
/// `Box<RawValue>` decoded directly from the wire slice in one pass.
#[derive(Debug)]
pub enum IncomingMessage {
    Hello(HelloPayload),
    Run {
        id: u64,
        kind: String,
        fds: Vec<String>,
        slab_in_offset: usize,
        slab_in_len: usize,
        slab_out_offset: usize,
        slab_out_cap: usize,
        spec: Option<Box<RawValue>>,
    },
    Cancel {
        id: u64,
    },
    Ping,
    Shutdown,
}

impl<'de> Deserialize<'de> for IncomingMessage {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        #[derive(Deserialize)]
        struct IncomingEnvelope {
            op: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            id: u64,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            kind: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            fds: Vec<String>,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_in_offset: usize,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_in_len: usize,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_out_offset: usize,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_out_cap: usize,
            #[serde(default)]
            spec: Option<Box<RawValue>>,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            hw_backend: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            hw_device: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            cache_dir: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            lane: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            max_concurrent_jobs: u32,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_bytes: usize,
        }

        let env = IncomingEnvelope::deserialize(deserializer)?;
        match env.op.as_str() {
            "hello" => Ok(IncomingMessage::Hello(HelloPayload {
                hw_backend: env.hw_backend,
                hw_device: env.hw_device,
                cache_dir: env.cache_dir,
                lane: env.lane,
                max_concurrent_jobs: env.max_concurrent_jobs,
                fds: env.fds,
                slab_bytes: env.slab_bytes,
            })),
            "run" => Ok(IncomingMessage::Run {
                id: env.id,
                kind: env.kind,
                fds: env.fds,
                slab_in_offset: env.slab_in_offset,
                slab_in_len: env.slab_in_len,
                slab_out_offset: env.slab_out_offset,
                slab_out_cap: env.slab_out_cap,
                spec: env.spec,
            }),
            "cancel" => Ok(IncomingMessage::Cancel { id: env.id }),
            "ping" => Ok(IncomingMessage::Ping),
            "shutdown" => Ok(IncomingMessage::Shutdown),
            other => Err(serde::de::Error::unknown_variant(
                other,
                &["hello", "run", "cancel", "ping", "shutdown"],
            )),
        }
    }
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
        #[serde(default, skip_serializing_if = "is_zero_usize")]
        slab_bytes: usize,
    },
    Done {
        id: u64,
        job_id: String,
        canceled: bool,
        encode_ms: i64,
        frames: i64,
        #[serde(default, skip_serializing_if = "is_zero_usize")]
        slab_out_offset: usize,
        #[serde(default, skip_serializing_if = "is_zero_usize")]
        slab_out_len: usize,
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
    pub decode_backend: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub filter_backend: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub encode_backend: String,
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

/// Extracts `(job_id, stream_key)` from a raw JSON spec without building a
/// `serde_json::Value` DOM tree.
pub(crate) fn extract_spec_meta(spec: Option<&RawValue>) -> (String, String) {
    #[derive(Deserialize)]
    struct SpecMeta<'a> {
        #[serde(default, borrow)]
        job_id: Option<Cow<'a, str>>,
        #[serde(default, borrow)]
        stream_key: Option<Cow<'a, str>>,
    }
    let Some(raw) = spec else {
        return (String::new(), String::new());
    };
    match serde_json::from_str::<SpecMeta<'_>>(raw.get()) {
        Ok(m) => (
            m.job_id.map(|s| s.trim().to_string()).unwrap_or_default(),
            m.stream_key
                .map(|s| s.trim().to_string())
                .unwrap_or_default(),
        ),
        Err(_) => (String::new(), String::new()),
    }
}

/// Deserializes a typed spec directly from an optional `RawValue` in a single
/// pass with zero intermediate `serde_json::Value` allocation.
pub fn parse_raw_spec<T: for<'de> Deserialize<'de>>(
    spec: Option<&RawValue>,
    empty_label: &str,
) -> Result<T, WireError> {
    let Some(raw) = spec else {
        return Err(WireError::Io(io::Error::new(
            ErrorKind::InvalidData,
            format!("empty {} spec", empty_label),
        )));
    };
    let s = raw.get().trim();
    if s.is_empty() || s == "null" {
        return Err(WireError::Io(io::Error::new(
            ErrorKind::InvalidData,
            format!("empty {} spec", empty_label),
        )));
    }
    Ok(serde_json::from_str(s)?)
}

pub fn parse_transcode_spec(spec: Option<&RawValue>) -> Result<JobStartPayload, WireError> {
    parse_raw_spec(spec, "transcode")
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

/// Reusable unbuffered control socket reader that caches socket type
/// (`SOCK_SEQPACKET` vs `SOCK_STREAM`) and reuses its read buffer across frames.
pub struct CtrlReader {
    stream: UnixStream,
    seqpacket: bool,
    buf: Vec<u8>,
}

impl CtrlReader {
    pub fn new(stream: UnixStream) -> Self {
        let seqpacket = is_seqpacket_socket(stream.as_raw_fd());
        let initial_cap = if seqpacket { SEQPACKET_CHUNK_BYTES } else { 4096 };
        Self {
            stream,
            seqpacket,
            buf: vec![0u8; initial_cap],
        }
    }

    pub fn read_message(&mut self) -> Result<Option<(IncomingMessage, Vec<File>)>, WireError> {
        let mut files = Vec::new();
        if self.seqpacket {
            if self.buf.len() < SEQPACKET_CHUNK_BYTES {
                self.buf.resize(SEQPACKET_CHUNK_BYTES, 0);
            }
            let got = recv_ctrl_packet(
                self.stream.as_raw_fd(),
                &mut self.buf[..SEQPACKET_CHUNK_BYTES],
                &mut files,
            )?;
            if got == 0 {
                return Ok(None);
            }
            let hdr: [u8; 4] = self.buf[..4].try_into().unwrap();
            let json_len = u32::from_be_bytes(hdr) as usize;
            if json_len == 0 {
                return Err(WireError::Io(io::Error::new(
                    ErrorKind::InvalidData,
                    "zero-length control frame",
                )));
            }
            if json_len > MAX_CONTROL_FRAME_BYTES {
                return Err(WireError::FrameTooLarge(json_len as u32));
            }
            let got_payload = got - 4;
            let total = 4 + json_len;
            if got_payload > json_len {
                return Err(WireError::Io(io::Error::new(
                    ErrorKind::InvalidData,
                    format!(
                        "control packet length {} exceeds declared frame {}",
                        got_payload, json_len
                    ),
                )));
            }
            if got_payload < json_len {
                if self.buf.len() < total {
                    self.buf.resize(total, 0);
                }
                self.stream.read_exact(&mut self.buf[4 + got_payload..total])?;
            }
            let msg: IncomingMessage = serde_json::from_slice(&self.buf[4..total])?;
            return Ok(Some((msg, files)));
        }

        let mut hdr = [0u8; 4];
        let got = recv_ctrl_packet(self.stream.as_raw_fd(), &mut hdr, &mut files)?;
        if got == 0 {
            return Ok(None);
        }
        let json_len = u32::from_be_bytes(hdr) as usize;
        if json_len == 0 {
            return Err(WireError::Io(io::Error::new(
                ErrorKind::InvalidData,
                "zero-length control frame",
            )));
        }
        if json_len > MAX_CONTROL_FRAME_BYTES {
            return Err(WireError::FrameTooLarge(json_len as u32));
        }
        if self.buf.len() < json_len {
            self.buf.resize(json_len, 0);
        }
        self.stream.read_exact(&mut self.buf[..json_len])?;
        let msg: IncomingMessage = serde_json::from_slice(&self.buf[..json_len])?;
        Ok(Some((msg, files)))
    }
}

/// Reads one control frame (`[4B big-endian u32 json_len][json_bytes]`) and any
/// attached `SCM_RIGHTS` file descriptors from an unbuffered `UnixStream`.
/// Returns `Ok(None)` on clean EOF at a frame boundary.
pub fn read_ctrl_message(
    stream: &mut UnixStream,
) -> Result<Option<(IncomingMessage, Vec<File>)>, WireError> {
    let seqpacket = is_seqpacket_socket(stream.as_raw_fd());
    let mut files = Vec::new();
    if seqpacket {
        let mut buf = vec![0u8; SEQPACKET_CHUNK_BYTES];
        let got = recv_ctrl_packet(stream.as_raw_fd(), &mut buf, &mut files)?;
        if got == 0 {
            return Ok(None);
        }
        let hdr: [u8; 4] = buf[..4].try_into().unwrap();
        let json_len = u32::from_be_bytes(hdr) as usize;
        if json_len == 0 {
            return Err(WireError::Io(io::Error::new(
                ErrorKind::InvalidData,
                "zero-length control frame",
            )));
        }
        if json_len > MAX_CONTROL_FRAME_BYTES {
            return Err(WireError::FrameTooLarge(json_len as u32));
        }
        let got_payload = got - 4;
        let total = 4 + json_len;
        if got_payload > json_len {
            return Err(WireError::Io(io::Error::new(
                ErrorKind::InvalidData,
                format!(
                    "control packet length {} exceeds declared frame {}",
                    got_payload, json_len
                ),
            )));
        }
        if got_payload < json_len {
            buf.resize(total, 0);
            stream.read_exact(&mut buf[4 + got_payload..total])?;
        }
        let msg: IncomingMessage = serde_json::from_slice(&buf[4..total])?;
        return Ok(Some((msg, files)));
    }

    let mut hdr = [0u8; 4];
    let got = recv_ctrl_packet(stream.as_raw_fd(), &mut hdr, &mut files)?;
    if got == 0 {
        return Ok(None);
    }
    let json_len = u32::from_be_bytes(hdr) as usize;
    if json_len == 0 {
        return Err(WireError::Io(io::Error::new(
            ErrorKind::InvalidData,
            "zero-length control frame",
        )));
    }
    if json_len > MAX_CONTROL_FRAME_BYTES {
        return Err(WireError::FrameTooLarge(json_len as u32));
    }
    let mut payload = vec![0u8; json_len];
    stream.read_exact(&mut payload)?;
    let msg: IncomingMessage = serde_json::from_slice(&payload)?;
    Ok(Some((msg, files)))
}

/// Thread-safe control socket writer serialized by an internal mutex.
/// Writes `[4B big-endian u32 json_len][json_bytes]` atomically in a single
/// syscall when the total frame fits in `<= 64 KiB`, falling back to chunked
/// writes for oversized payloads so Linux `SOCK_SEQPACKET` stays below `SO_SNDBUF`.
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
        let mut buf = Vec::with_capacity(256);
        buf.extend_from_slice(&[0u8; 4]);
        serde_json::to_writer(&mut buf, msg)?;
        let json_len = buf.len() - 4;
        if json_len > MAX_CONTROL_FRAME_BYTES {
            return Err(WireError::FrameTooLarge(json_len as u32));
        }
        buf[..4].copy_from_slice(&(json_len as u32).to_be_bytes());

        let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if buf.len() <= SEQPACKET_CHUNK_BYTES {
            guard.write_all(&buf)?;
        } else {
            guard.write_all(&buf[..4])?;
            for chunk in buf[4..].chunks(SEQPACKET_CHUNK_BYTES) {
                guard.write_all(chunk)?;
            }
        }
        guard.flush()?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    extern "C" {
        fn sendmsg(sockfd: c_int, msg: *const posix::MsgHdr, flags: c_int) -> isize;
    }

    fn send_with_fd(sock: RawFd, data: &[u8], fd: RawFd) {
        let mut cmsg_buf = AlignedCmsgBuf([0u8; CMSG_BUF_LEN]);
        let clen = CMSG_HDR_LEN + size_of::<c_int>();
        let cspace = CMSG_HDR_LEN + posix::cmsg_align(size_of::<c_int>());
        #[cfg(target_os = "linux")]
        let chdr = posix::CmsgHdr {
            cmsg_len: clen,
            cmsg_level: posix::SOL_SOCKET,
            cmsg_type: posix::SCM_RIGHTS,
        };
        #[cfg(target_os = "macos")]
        let chdr = posix::CmsgHdr {
            cmsg_len: clen as u32,
            cmsg_level: posix::SOL_SOCKET,
            cmsg_type: posix::SCM_RIGHTS,
        };
        unsafe {
            ptr::copy_nonoverlapping(
                (&chdr as *const posix::CmsgHdr).cast::<u8>(),
                cmsg_buf.0.as_mut_ptr(),
                size_of::<posix::CmsgHdr>(),
            );
            ptr::copy_nonoverlapping(
                (&fd as *const c_int).cast::<u8>(),
                cmsg_buf.0.as_mut_ptr().add(CMSG_HDR_LEN),
                size_of::<c_int>(),
            );
        }
        let mut iov = IoVec {
            iov_base: data.as_ptr() as *mut c_void,
            iov_len: data.len(),
        };
        #[cfg(target_os = "linux")]
        let msg = posix::MsgHdr {
            msg_name: ptr::null_mut(),
            msg_namelen: 0,
            msg_iov: &mut iov,
            msg_iovlen: 1,
            msg_control: cmsg_buf.0.as_mut_ptr().cast::<c_void>(),
            msg_controllen: cspace,
            msg_flags: 0,
        };
        #[cfg(target_os = "macos")]
        let msg = posix::MsgHdr {
            msg_name: ptr::null_mut(),
            msg_namelen: 0,
            msg_iov: &mut iov,
            msg_iovlen: 1,
            msg_control: cmsg_buf.0.as_mut_ptr().cast::<c_void>(),
            msg_controllen: cspace as u32,
            msg_flags: 0,
        };
        let n = unsafe { sendmsg(sock, &msg, 0) };
        assert_eq!(n as usize, data.len(), "sendmsg failed: {}", io::Error::last_os_error());
    }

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
            slab_bytes: 0,
        };
        let v: serde_json::Value = serde_json::to_value(&ready).unwrap();
        assert_eq!(v["op"], "ready");
        assert_eq!(v["pid"], 4242);
        assert_eq!(v["supported_jobs"], serde_json::json!(["transcode"]));
        assert_eq!(v["max_concurrent_jobs"], 4);
        assert!(v.get("slab_bytes").is_none());

        let done = OutgoingMessage::Done {
            id: 7,
            job_id: "j7".to_string(),
            canceled: false,
            encode_ms: 120,
            frames: 48,
            slab_out_offset: 0,
            slab_out_len: 0,
            result: None,
        };
        let dv: serde_json::Value = serde_json::to_value(&done).unwrap();
        assert_eq!(dv["op"], "done");
        assert_eq!(dv["id"], 7);
        assert!(dv.get("result").is_none());
        assert!(dv.get("slab_out_len").is_none());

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
    fn parse_incoming_messages_handles_nulls_raw_value_and_slab() {
        let hello: IncomingMessage = serde_json::from_slice(
            br#"{"op":"hello","hw_backend":"vaapi","hw_device":null,"lane":"background","max_concurrent_jobs":4,"fds":["slab"],"slab_bytes":8388608}"#,
        )
        .unwrap();
        match hello {
            IncomingMessage::Hello(h) => {
                assert_eq!(h.hw_backend, "vaapi");
                assert_eq!(h.hw_device, "");
                assert_eq!(h.lane, "background");
                assert_eq!(h.max_concurrent_jobs, 4);
                assert_eq!(h.fds, vec!["slab"]);
                assert_eq!(h.slab_bytes, 8_388_608);
            }
            other => panic!("unexpected: {:?}", other),
        }

        let run: IncomingMessage = serde_json::from_slice(
            br#"{"op":"run","id":3,"kind":"transcode","fds":["in","out"],"slab_in_offset":1024,"slab_in_len":512,"slab_out_offset":2048,"slab_out_cap":4096,"spec":{"job_id":"j1","stream_key":"s1","mode":"window_cmaf","video_stream_index":0,"audio_stream_index":-1,"burn_subtitle_fonts_dir":"/tmp/fonts","dv_profile":8,"dv_bl_compat_id":1}}"#,
        )
        .unwrap();
        match run {
            IncomingMessage::Run {
                id,
                kind,
                fds,
                slab_in_offset,
                slab_in_len,
                slab_out_offset,
                slab_out_cap,
                spec,
            } => {
                assert_eq!(id, 3);
                assert_eq!(kind, "transcode");
                assert_eq!(fds, vec!["in", "out"]);
                assert_eq!((slab_in_offset, slab_in_len, slab_out_offset, slab_out_cap), (1024, 512, 2048, 4096));
                assert_eq!(
                    extract_spec_meta(spec.as_deref()),
                    ("j1".to_string(), "s1".to_string())
                );
                let job = parse_transcode_spec(spec.as_deref()).unwrap();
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
    fn unix_socket_ctrl_round_trip_with_scm_rights_pure_rust() {
        let (tx, rx) = UnixStream::pair().unwrap();
        let dev_null = File::open("/dev/null").unwrap();
        let raw = br#"{"op":"run","id":1,"kind":"probe","fds":["in"],"spec":{"job_id":"p1"}}"#;
        let mut frame = Vec::with_capacity(4 + raw.len());
        frame.extend_from_slice(&(raw.len() as u32).to_be_bytes());
        frame.extend_from_slice(raw);
        send_with_fd(tx.as_raw_fd(), &frame, dev_null.as_raw_fd());
        tx.shutdown(Shutdown::Write).unwrap();

        let mut reader = CtrlReader::new(rx);
        let (msg, files) = reader.read_message().unwrap().unwrap();
        assert_eq!(files.len(), 1);
        match msg {
            IncomingMessage::Run { id, kind, fds, .. } => {
                assert_eq!(id, 1);
                assert_eq!(kind, "probe");
                assert_eq!(fds, vec!["in"]);
            }
            other => panic!("unexpected: {:?}", other),
        }
        assert!(reader.read_message().unwrap().is_none());
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn unix_seqpacket_ctrl_round_trip_small_single_write_and_large_chunked() {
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
        let rx = unsafe { UnixStream::from_raw_fd(sv[1]) };
        let rx_clone = rx.try_clone().unwrap();
        let mut reader = CtrlReader::new(rx);

        // 1. Small single-write combined frame ([4B len][payload]) with SCM_RIGHTS.
        let dev_null = File::open("/dev/null").unwrap();
        let small_raw = br#"{"op":"ping"}"#;
        let mut small_frame = Vec::with_capacity(4 + small_raw.len());
        small_frame.extend_from_slice(&(small_raw.len() as u32).to_be_bytes());
        small_frame.extend_from_slice(small_raw);
        send_with_fd(tx.as_raw_fd(), &small_frame, dev_null.as_raw_fd());
        let (msg, files) = reader.read_message().unwrap().unwrap();
        assert!(matches!(msg, IncomingMessage::Ping));
        assert_eq!(files.len(), 1);

        // 2. Large (>64 KiB) chunked incoming frame.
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
        let (msg, files) = reader.read_message().unwrap().unwrap();
        assert!(files.is_empty());
        match msg {
            IncomingMessage::Hello(h) => assert_eq!(h.cache_dir.len(), 90_000),
            other => panic!("unexpected msg: {:?}", other),
        }

        // 3. Outgoing frames via ControlWriter over SOCK_SEQPACKET (both <=64 KiB single write and >64 KiB chunked).
        let writer = ControlWriter::new(rx_clone);
        writer.write_message(&OutgoingMessage::Pong).unwrap();
        let mut small_rx = vec![0u8; SEQPACKET_CHUNK_BYTES];
        let n = tx.read(&mut small_rx).unwrap();
        assert!(n > 4);
        let small_len = u32::from_be_bytes(small_rx[..4].try_into().unwrap()) as usize;
        assert_eq!(n, 4 + small_len);
        let decoded_small: OutgoingMessage = serde_json::from_slice(&small_rx[4..n]).unwrap();
        assert_eq!(decoded_small, OutgoingMessage::Pong);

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
