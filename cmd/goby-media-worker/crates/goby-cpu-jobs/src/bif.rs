use std::ffi::c_int;
use std::fs::File;
use std::io::{self, Write};
use std::ops::Range;
use std::ptr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, OnceLock};

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::BuildBifSpec;
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, ffi, rational, AvCodecCtx, AvFrame, AvPacket,
    OpenInput, SlabSlice, SwsScaler,
};

use crate::analyze_video::KeyframeVideoDecoder;

/// 8-byte Roku / Emby / Jellyfin BIF v0 file signature.
pub const BIF_MAGIC: [u8; 8] = [0x89, 0x42, 0x49, 0x46, 0x0d, 0x0a, 0x1a, 0x0a];

/// Fixed 64-byte BIF v0 header size.
pub const BIF_HEADER_SIZE: usize = 64;

/// Fixed 8-byte (timestamp, offset) index table entry size.
pub const BIF_INDEX_ENTRY_SIZE: usize = 8;

/// Index terminator sentinel carrying the final end-of-last-frame byte offset.
pub const BIF_SENTINEL_TIMESTAMP: u32 = 0xFFFF_FFFF;

const DEFAULT_INTERVAL_MS: i64 = 10_000;
const MIN_INTERVAL_MS: i64 = 1_000;
const MAX_INTERVAL_MS: i64 = 600_000;
const DEFAULT_WIDTH: i32 = 320;
const DEFAULT_MAX_FRAMES: i32 = 720;
const MAX_ALLOWED_FRAMES: i32 = 10_000;
const MAX_SINGLE_FRAME_BYTES: usize = 512 * 1024;
const MAX_ARCHIVE_BYTES: usize = 32 * 1024 * 1024;
pub(crate) const MAX_PACKETS_PER_SEEK: usize = 2048;

/// Minimum target thumbnail count required before partitioning seek-based BIF
/// generation across parallel worker threads.
pub(crate) const PARALLEL_BIF_MIN_FRAMES: usize = 16;
const PARALLEL_BIF_MAX_WORKERS: usize = 4;

/// Process-wide atomic thread-slot budget bounding concurrent parallel BIF
/// worker threads across all active `build_bif` and `analyze_video` jobs so
/// multiple concurrent CPU jobs cannot multiply `4 * N` FFmpeg decoder threads.
pub(crate) struct ThreadSlotBudget {
    in_use: AtomicUsize,
    limit: usize,
}

/// RAII permit returning reserved thread slots to its [`ThreadSlotBudget`] on
/// normal drop or panic unwind.
pub(crate) struct ThreadSlotPermit<'a> {
    budget: &'a ThreadSlotBudget,
    acquired: usize,
}

impl ThreadSlotBudget {
    pub(crate) const fn new(limit: usize) -> Self {
        Self {
            in_use: AtomicUsize::new(0),
            limit,
        }
    }

    #[cfg(test)]
    pub(crate) fn limit(&self) -> usize {
        self.limit
    }

    #[cfg(test)]
    pub(crate) fn in_use(&self) -> usize {
        self.in_use.load(Ordering::Acquire)
    }

    /// Atomically acquires between `0` and `requested` permits without blocking,
    /// clamping to the remaining budget (`limit - in_use`).
    pub(crate) fn acquire_up_to(&self, requested: usize) -> ThreadSlotPermit<'_> {
        if requested == 0 || self.limit == 0 {
            return ThreadSlotPermit {
                budget: self,
                acquired: 0,
            };
        }
        let mut cur = self.in_use.load(Ordering::Acquire);
        loop {
            let avail = self.limit.saturating_sub(cur);
            let take = requested.min(avail);
            if take == 0 {
                return ThreadSlotPermit {
                    budget: self,
                    acquired: 0,
                };
            }
            match self.in_use.compare_exchange_weak(
                cur,
                cur + take,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => {
                    return ThreadSlotPermit {
                        budget: self,
                        acquired: take,
                    };
                }
                Err(actual) => cur = actual,
            }
        }
    }
}

impl ThreadSlotPermit<'_> {
    pub(crate) fn count(&self) -> usize {
        self.acquired
    }
}

impl Drop for ThreadSlotPermit<'_> {
    fn drop(&mut self) {
        if self.acquired > 0 {
            self.budget
                .in_use
                .fetch_sub(self.acquired, Ordering::AcqRel);
        }
    }
}

pub(crate) fn shared_thread_budget() -> &'static ThreadSlotBudget {
    static BUDGET: OnceLock<ThreadSlotBudget> = OnceLock::new();
    BUDGET.get_or_init(|| {
        let avail = std::thread::available_parallelism()
            .map(|n| n.get())
            .unwrap_or(1);
        ThreadSlotBudget::new(avail.max(2))
    })
}

/// Matches FFmpeg's `#define FF_QP2LAMBDA 118` (not included in bindgen allowlist).
const QP2LAMBDA: c_int = 118;
const MJPEG_QSCALE: c_int = 8;

pub fn parse_build_bif_spec(spec: Option<&RawValue>) -> Result<BuildBifSpec, WireError> {
    parse_raw_spec(spec, "build_bif")
}

pub(crate) fn normalize_bif_params(interval_ms: i64, width: i32, max_frames: i32) -> (i64, i32, i32) {
    let eff_interval = if interval_ms <= 0 {
        DEFAULT_INTERVAL_MS
    } else {
        interval_ms.clamp(MIN_INTERVAL_MS, MAX_INTERVAL_MS)
    };
    let eff_width = if width <= 0 {
        DEFAULT_WIDTH
    } else {
        (width.clamp(64, 1920)) & !1
    };
    let eff_max = if max_frames <= 0 {
        DEFAULT_MAX_FRAMES
    } else {
        max_frames.clamp(1, MAX_ALLOWED_FRAMES)
    };
    (eff_interval, eff_width, eff_max)
}

/// Computes how many concurrent worker threads to use for seek-based BIF
/// thumbnail extraction (`1` means single-threaded fallback).
pub(crate) fn parallel_bif_worker_count(num_targets: usize, avail_parallelism: usize) -> usize {
    if num_targets < PARALLEL_BIF_MIN_FRAMES || avail_parallelism <= 1 {
        return 1;
    }
    let max_by_work = (num_targets / 4).max(1);
    avail_parallelism
        .min(PARALLEL_BIF_MAX_WORKERS)
        .min(max_by_work)
        .max(1)
}

/// Partitions `0..total` into `parts` balanced contiguous ranges covering every
/// index deterministically without gaps or overlaps.
pub(crate) fn partition_ranges(total: usize, parts: usize) -> Vec<Range<usize>> {
    if total == 0 {
        return Vec::new();
    }
    let k = parts.max(1).min(total);
    let base = total / k;
    let rem = total % k;
    let mut out = Vec::with_capacity(k);
    let mut start = 0usize;
    for i in 0..k {
        let len = base + usize::from(i < rem);
        let end = start + len;
        out.push(start..end);
        start = end;
    }
    out
}

#[cfg(all(target_os = "linux", any(target_arch = "x86_64", target_arch = "aarch64")))]
extern "C" {
    fn posix_fadvise(fd: c_int, offset: i64, len: i64, advice: c_int) -> c_int;
}

/// Advises the OS kernel that reads on `file` will be isolated random seeks
/// (suppressing wasteful multi-megabyte sequential read-ahead on CIFS/NFS/HDD).
pub(crate) fn hint_random_access_file(file: &File) {
    #[cfg(all(target_os = "linux", any(target_arch = "x86_64", target_arch = "aarch64")))]
    {
        use std::os::unix::io::AsRawFd;
        const POSIX_FADV_RANDOM: c_int = 1;
        unsafe {
            let _ = posix_fadvise(file.as_raw_fd(), 0, 0, POSIX_FADV_RANDOM);
        }
    }
    #[cfg(not(all(target_os = "linux", any(target_arch = "x86_64", target_arch = "aarch64"))))]
    {
        let _ = file;
    }
}

pub(crate) fn hint_random_access_input(in_source: Option<&JobInput>) {
    if let Some(JobInput::File(file)) = in_source {
        hint_random_access_file(file);
    }
}

fn is_network_or_fuse_fstype(fstype: &str) -> bool {
    matches!(
        fstype,
        "cifs"
            | "smb3"
            | "smbfs"
            | "nfs"
            | "nfs4"
            | "fuse"
            | "9p"
            | "afs"
            | "ceph"
            | "glusterfs"
            | "lustre"
            | "davfs"
            | "sshfs"
    ) || fstype.starts_with("fuse.")
}

fn parse_mountinfo_fstype(mountinfo: &str, major: u32, minor: u32) -> Option<&str> {
    let target = format!("{major}:{minor}");
    for line in mountinfo.lines() {
        let mut cols = line.split_whitespace();
        let _mnt_id = cols.next()?;
        let _parent_id = cols.next()?;
        let dev = cols.next()?;
        if dev != target {
            continue;
        }
        if let Some((_, after_sep)) = line.split_once(" - ") {
            if let Some(fstype) = after_sep.split_whitespace().next() {
                return Some(fstype);
            }
        }
    }
    None
}

#[cfg(target_os = "linux")]
fn linux_dev_major_minor(dev: u64) -> (u32, u32) {
    let major = (((dev >> 8) & 0x0000_0fff) | ((dev >> 32) & 0xffff_f000)) as u32;
    let minor = ((dev & 0x0000_00ff) | ((dev >> 12) & 0xffff_ff00)) as u32;
    (major, minor)
}

#[cfg(target_os = "linux")]
fn is_parallel_seek_friendly_meta(meta: &std::fs::Metadata) -> bool {
    use std::os::unix::fs::MetadataExt;
    let (major, minor) = linux_dev_major_minor(meta.dev());
    if let Ok(mountinfo) = std::fs::read_to_string("/proc/self/mountinfo") {
        if let Some(fstype) = parse_mountinfo_fstype(&mountinfo, major, minor) {
            if is_network_or_fuse_fstype(fstype) {
                return false;
            }
        }
    }
    if major > 0 {
        for path in [
            format!("/sys/dev/block/{major}:{minor}/queue/rotational"),
            format!("/sys/dev/block/{major}:{minor}/../queue/rotational"),
        ] {
            if let Ok(raw) = std::fs::read_to_string(&path) {
                if raw.trim() == "1" {
                    return false;
                }
                break;
            }
        }
    }
    true
}

#[cfg(not(target_os = "linux"))]
fn is_parallel_seek_friendly_meta(_meta: &std::fs::Metadata) -> bool {
    true
}

fn reopen_file_readonly(file: &File) -> io::Result<File> {
    #[cfg(target_os = "linux")]
    {
        use std::os::unix::io::AsRawFd;
        // Open an independent kernel open-file description on Linux when possible.
        let proc_path = format!("/proc/self/fd/{}", file.as_raw_fd());
        if let Ok(f) = File::open(&proc_path) {
            hint_random_access_file(&f);
            return Ok(f);
        }
    }
    // Safe fallback: goby-libav's FileSeekableAvioOpaque exclusively uses pread
    // (`FileExt::read_at`) with its own AtomicU64 cursor, never the shared kernel offset.
    file.try_clone()
}

/// Reopenable local seekable input descriptor used to spawn independent
/// demuxer/decoder instances across parallel BIF worker threads.
pub(crate) enum ReopenableInput {
    File { file: File, format: String },
    Slab { slab: SlabSlice, format: String },
    LocalPath { url: String, format: String },
}

impl ReopenableInput {
    pub(crate) fn open_input(&self) -> io::Result<OpenInput<'_>> {
        match self {
            ReopenableInput::File { file, format } => {
                let cloned = reopen_file_readonly(file)?;
                Ok(OpenInput::new("", format.as_str(), Some(cloned)))
            }
            ReopenableInput::Slab { slab, format } => Ok(OpenInput {
                url: "",
                format: format.as_str(),
                file: None,
                slab: Some(slab.clone()),
            }),
            ReopenableInput::LocalPath { url, format } => {
                Ok(OpenInput::new(url.as_str(), format.as_str(), None))
            }
        }
    }
}

/// Captures a reopenable handle for local seekable inputs before `in_source` is
/// consumed by the primary `KeyframeVideoDecoder`. Returns `None` for pipes,
/// sockets, remote HTTP(S) URLs, or empty inputs so callers fall back cleanly
/// to single-threaded mode.
pub(crate) fn clone_reopenable_input(
    url: &str,
    format: &str,
    in_source: Option<&JobInput>,
) -> Option<ReopenableInput> {
    match in_source {
        Some(JobInput::File(file)) => {
            let Ok(meta) = file.metadata() else {
                return None;
            };
            if !meta.is_file() || !is_parallel_seek_friendly_meta(&meta) {
                return None;
            }
            reopen_file_readonly(file)
                .ok()
                .map(|f| ReopenableInput::File {
                    file: f,
                    format: format.to_string(),
                })
        }
        Some(JobInput::Slab(slab)) => Some(ReopenableInput::Slab {
            slab: slab.clone(),
            format: format.to_string(),
        }),
        None => {
            if url.is_empty() || url.starts_with("http://") || url.starts_with("https://") {
                return None;
            }
            if let Ok(meta) = std::fs::metadata(url) {
                if !is_parallel_seek_friendly_meta(&meta) {
                    return None;
                }
            }
            Some(ReopenableInput::LocalPath {
                url: url.to_string(),
                format: format.to_string(),
            })
        }
    }
}

/// Quantizes a decoded frame timestamp (`ts_ms`) to its nearest Roku BIF v0
/// index slot matching Go's `TimestampMS = uint64(ts) * uint64(intervalMS)`.
#[inline]
pub(crate) fn quantize_bif_slot(ts_ms: i64, interval_ms: i64) -> u32 {
    let iv = interval_ms.max(1);
    let clamped = ts_ms.max(0);
    let slot = clamped.saturating_add(iv / 2) / iv;
    slot.min((BIF_SENTINEL_TIMESTAMP - 1) as i64) as u32
}

/// Contiguous staging buffer of JPEG thumbnail payloads, per-frame byte lengths,
/// and quantized BIF v0 timestamp slots (`ts * interval_ms`), avoiding per-frame
/// `Vec<u8>` heap allocations and preventing timestamp drift when GOPs exceed
/// `interval_ms` or individual seeks fail.
#[derive(Default)]
pub(crate) struct BifFrameBuffer {
    data: Vec<u8>,
    lengths: Vec<u32>,
    timestamps: Vec<u32>,
}

impl BifFrameBuffer {
    pub(crate) fn with_capacity(frame_cap: usize, bytes_cap: usize) -> Self {
        Self {
            data: Vec::with_capacity(bytes_cap),
            lengths: Vec::with_capacity(frame_cap),
            timestamps: Vec::with_capacity(frame_cap),
        }
    }

    pub(crate) fn len(&self) -> usize {
        self.lengths.len()
    }

    #[cfg(test)]
    pub(crate) fn total_bytes(&self) -> usize {
        self.data.len()
    }

    pub(crate) fn data(&self) -> &[u8] {
        &self.data
    }

    pub(crate) fn lengths(&self) -> &[u32] {
        &self.lengths
    }

    pub(crate) fn timestamps(&self) -> &[u32] {
        &self.timestamps
    }

    pub(crate) fn last_timestamp(&self) -> Option<u32> {
        self.timestamps.last().copied()
    }

    #[cfg(test)]
    pub(crate) fn push_frame(&mut self, timestamp: u32, bytes: &[u8]) {
        let slot = timestamp.min(BIF_SENTINEL_TIMESTAMP - 1);
        if self.timestamps.last().is_some_and(|&prev| slot <= prev) {
            return;
        }
        self.data.extend_from_slice(bytes);
        self.lengths.push(bytes.len() as u32);
        self.timestamps.push(slot);
    }

    /// Appends frames from `other` in order while enforcing strictly increasing
    /// unique timestamp slots (deduplicating backward-seeked keyframes across
    /// parallel partition boundaries) and honoring `max_frames` and `max_bytes`.
    /// Returns `true` if `max_bytes` was hit.
    pub(crate) fn append_capped(
        &mut self,
        other: &BifFrameBuffer,
        max_frames: usize,
        max_bytes: usize,
    ) -> bool {
        let mut byte_capped = false;
        let mut src_off = 0usize;

        for (&ts, &len_u32) in other.timestamps.iter().zip(other.lengths.iter()) {
            let len = len_u32 as usize;
            let src_end = src_off + len;
            if self.lengths.len() >= max_frames {
                break;
            }
            let slot = ts.min(BIF_SENTINEL_TIMESTAMP - 1);
            if self.timestamps.last().is_some_and(|&prev| slot <= prev) {
                src_off = src_end;
                continue;
            }
            if self.data.len().saturating_add(len) > max_bytes {
                byte_capped = true;
                break;
            }
            self.data.extend_from_slice(&other.data[src_off..src_end]);
            self.lengths.push(len_u32);
            self.timestamps.push(slot);
            src_off = src_end;
        }
        byte_capped
    }
}

/// Encodes contiguous JPEG thumbnail payloads (`data`, `lengths`, `timestamps`)
/// into a single flat pre-sized Roku BIF v0 staging buffer and writes it in one
/// `write_all`.
pub(crate) fn encode_bif_v0_flat<W: Write>(
    w: &mut W,
    interval_ms: u32,
    data: &[u8],
    lengths: &[u32],
    timestamps: &[u32],
) -> io::Result<()> {
    if timestamps.len() != lengths.len() {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "bif timestamp/length count mismatch",
        ));
    }
    let eff_interval = if interval_ms == 0 { 1000 } else { interval_ms };
    let index_bytes = (lengths.len() as u64 + 1) * (BIF_INDEX_ENTRY_SIZE as u64);
    let mut cur_offset = (BIF_HEADER_SIZE as u64) + index_bytes;
    let mut sum_payload: u64 = 0;

    for (&ts, &len) in timestamps.iter().zip(lengths.iter()) {
        if ts == BIF_SENTINEL_TIMESTAMP {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif frame timestamp collides with sentinel",
            ));
        }
        if cur_offset > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif archive offset exceeds uint32",
            ));
        }
        let len_u64 = len as u64;
        sum_payload = sum_payload
            .checked_add(len_u64)
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "bif size overflow"))?;
        let next = cur_offset
            .checked_add(len_u64)
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "bif size overflow"))?;
        if next > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif total size exceeds uint32",
            ));
        }
        cur_offset = next;
    }
    if sum_payload != data.len() as u64 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "bif flat payload length mismatch",
        ));
    }

    let total_size = cur_offset as usize;
    let mut out = Vec::with_capacity(total_size);

    let mut hdr = [0u8; BIF_HEADER_SIZE];
    hdr[0..8].copy_from_slice(&BIF_MAGIC);
    hdr[8..12].copy_from_slice(&0u32.to_le_bytes());
    hdr[12..16].copy_from_slice(&(lengths.len() as u32).to_le_bytes());
    hdr[16..20].copy_from_slice(&eff_interval.to_le_bytes());
    out.extend_from_slice(&hdr);

    let mut off = ((BIF_HEADER_SIZE as u64) + index_bytes) as u32;
    for (&ts, &len) in timestamps.iter().zip(lengths.iter()) {
        out.extend_from_slice(&ts.to_le_bytes());
        out.extend_from_slice(&off.to_le_bytes());
        off += len;
    }
    out.extend_from_slice(&BIF_SENTINEL_TIMESTAMP.to_le_bytes());
    out.extend_from_slice(&off.to_le_bytes());
    out.extend_from_slice(data);

    w.write_all(&out)
}

/// Encodes JPEG thumbnail frames into a spec-compliant Roku BIF v0 binary archive
/// matching `internal/kernel/bif/bif.go` byte-for-byte via a single flat pre-sized
/// staging buffer.
pub fn encode_bif_v0<W: Write>(
    w: &mut W,
    interval_ms: u32,
    frames: &[Vec<u8>],
) -> io::Result<()> {
    let eff_interval = if interval_ms == 0 { 1000 } else { interval_ms };
    let index_bytes = (frames.len() as u64 + 1) * (BIF_INDEX_ENTRY_SIZE as u64);
    let mut cur_offset = (BIF_HEADER_SIZE as u64) + index_bytes;

    for frame in frames {
        if cur_offset > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif archive offset exceeds uint32",
            ));
        }
        let next = cur_offset
            .checked_add(frame.len() as u64)
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "bif size overflow"))?;
        if next > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif total size exceeds uint32",
            ));
        }
        cur_offset = next;
    }

    let mut out = Vec::with_capacity(cur_offset as usize);

    let mut hdr = [0u8; BIF_HEADER_SIZE];
    hdr[0..8].copy_from_slice(&BIF_MAGIC);
    hdr[8..12].copy_from_slice(&0u32.to_le_bytes());
    hdr[12..16].copy_from_slice(&(frames.len() as u32).to_le_bytes());
    hdr[16..20].copy_from_slice(&eff_interval.to_le_bytes());
    out.extend_from_slice(&hdr);

    let mut off = ((BIF_HEADER_SIZE as u64) + index_bytes) as u32;
    for (i, frame) in frames.iter().enumerate() {
        out.extend_from_slice(&(i as u32).to_le_bytes());
        out.extend_from_slice(&off.to_le_bytes());
        off += frame.len() as u32;
    }
    out.extend_from_slice(&BIF_SENTINEL_TIMESTAMP.to_le_bytes());
    out.extend_from_slice(&off.to_le_bytes());

    for frame in frames {
        if !frame.is_empty() {
            out.extend_from_slice(frame);
        }
    }

    w.write_all(&out)
}

pub(crate) fn compute_thumbnail_height(src_w: i32, src_h: i32, sar: ffi::AVRational, target_w: i32) -> i32 {
    if src_w <= 0 || src_h <= 0 || target_w <= 0 {
        return 2;
    }
    let (dar_w, dar_h) = if sar.num > 0 && sar.den > 0 {
        (src_w as i64 * sar.num as i64, src_h as i64 * sar.den as i64)
    } else {
        (src_w as i64, src_h as i64)
    };
    if dar_w <= 0 || dar_h <= 0 {
        return 2;
    }
    let raw_h = ((target_w as i64 * dar_h) + (dar_w / 2)) / dar_w;
    let even_h = ((raw_h + 1) / 2) * 2;
    even_h.clamp(2, 4320) as i32
}

pub(crate) struct ThumbnailPipeline {
    scaler: SwsScaler,
    src_color_space: ffi::AVColorSpace,
    src_color_range: ffi::AVColorRange,
    enc_ctx: AvCodecCtx,
    dst_frame: AvFrame,
    enc_pkt: AvPacket,
    next_pts: i64,
}

impl ThumbnailPipeline {
    fn init(
        first_frame: *const ffi::AVFrame,
        in_vstream: *const ffi::AVStream,
        target_width: i32,
    ) -> Result<Self, JobResult> {
        let (default_cs, default_cr) = unsafe {
            let par = &*(*in_vstream).codecpar;
            (par.color_space, par.color_range)
        };
        Self::init_with_color(first_frame, default_cs, default_cr, target_width)
    }

    pub(crate) fn init_with_color(
        first_frame: *const ffi::AVFrame,
        default_color_space: ffi::AVColorSpace,
        default_color_range: ffi::AVColorRange,
        target_width: i32,
    ) -> Result<Self, JobResult> {
        let (frame_w, frame_h, frame_sar, color_space, color_range) = unsafe {
            let f = &*first_frame;
            (
                f.width,
                f.height,
                f.sample_aspect_ratio,
                if f.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                    f.colorspace
                } else {
                    default_color_space
                },
                if f.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                    f.color_range
                } else {
                    default_color_range
                },
            )
        };

        let dst_w = ((target_width.max(2) + 1) / 2) * 2;
        let dst_h = compute_thumbnail_height(frame_w, frame_h, frame_sar, dst_w);

        let mjpeg = unsafe { ffi::avcodec_find_encoder(ffi::AV_CODEC_ID_MJPEG) };
        if mjpeg.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                "MJPEG encoder not compiled into libavcodec",
            ));
        }

        let mut enc_ctx = AvCodecCtx::alloc(mjpeg).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc MJPEG encoder context")
        })?;
        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            (*ctx).width = dst_w;
            (*ctx).height = dst_h;
            (*ctx).pix_fmt = ffi::AV_PIX_FMT_YUVJ420P;
            (*ctx).sample_aspect_ratio = rational(1, 1);
            (*ctx).colorspace = ffi::AVCOL_SPC_BT470BG;
            (*ctx).color_range = ffi::AVCOL_RANGE_JPEG;
            (*ctx).time_base = rational(1, 25);
            (*ctx).flags |= ffi::AV_CODEC_FLAG_QSCALE as c_int;
            (*ctx).global_quality = MJPEG_QSCALE * QP2LAMBDA;
            (*ctx).thread_count = 1;
        }
        let open_err = unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), mjpeg, ptr::null_mut()) };
        if open_err < 0 {
            return Err(JobResult::error(
                "mjpeg_open_failed",
                true,
                format!("open MJPEG encoder failed: {}", av_err_string(open_err)),
            ));
        }

        let mut dst_frame = AvFrame::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate thumbnail AVFrame"))?;
        unsafe {
            let f = dst_frame.as_mut_ptr();
            (*f).width = dst_w;
            (*f).height = dst_h;
            (*f).format = ffi::AV_PIX_FMT_YUVJ420P as c_int;
            (*f).sample_aspect_ratio = rational(1, 1);
            let buf_err = ffi::av_frame_get_buffer(f, 0);
            if buf_err < 0 {
                return Err(JobResult::error(
                    "oom",
                    false,
                    format!(
                        "failed to alloc thumbnail frame buffer: {}",
                        av_err_string(buf_err)
                    ),
                ));
            }
        }
        let enc_pkt = AvPacket::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate encoder AVPacket"))?;

        Ok(Self {
            scaler: SwsScaler::new(),
            src_color_space: color_space,
            src_color_range: color_range,
            enc_ctx,
            dst_frame,
            enc_pkt,
            next_pts: 0,
        })
    }

    pub(crate) fn encode_frame_into(&mut self, decoded: *mut ffi::AVFrame, out: &mut Vec<u8>) -> Option<usize> {
        let pts = self.next_pts;
        self.next_pts += 1;

        if unsafe { ffi::av_frame_make_writable(self.dst_frame.as_mut_ptr()) } < 0 {
            return None;
        }
        if self
            .scaler
            .scale_frame(
                decoded,
                self.dst_frame.as_mut_ptr(),
                self.src_color_space,
                self.src_color_range,
                ffi::AVCOL_SPC_BT470BG,
                ffi::AVCOL_RANGE_JPEG,
                ffi::SWS_FAST_BILINEAR as c_int,
            )
            .is_err()
        {
            return None;
        }

        unsafe {
            let f = self.dst_frame.as_mut_ptr();
            (*f).pts = pts;
            (*f).quality = MJPEG_QSCALE * QP2LAMBDA;
            (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
        }
        let send_err = unsafe {
            ffi::avcodec_send_frame(self.enc_ctx.as_mut_ptr(), self.dst_frame.as_ptr())
        };
        if send_err < 0 {
            return None;
        }

        let start_len = out.len();
        let mut wrote = false;
        loop {
            self.enc_pkt.unref();
            let recv_err = unsafe {
                ffi::avcodec_receive_packet(self.enc_ctx.as_mut_ptr(), self.enc_pkt.as_mut_ptr())
            };
            if recv_err == av_err_eagain() || recv_err == av_err_eof() || recv_err < 0 {
                break;
            }
            let (data_ptr, size) = unsafe {
                let p = &*self.enc_pkt.as_ptr();
                (p.data, p.size)
            };
            if !data_ptr.is_null() && size > 0 && (size as usize) <= MAX_SINGLE_FRAME_BYTES {
                let slice = unsafe { std::slice::from_raw_parts(data_ptr, size as usize) };
                out.truncate(start_len);
                out.extend_from_slice(slice);
                wrote = true;
            }
            self.enc_pkt.unref();
        }
        if wrote {
            Some(out.len() - start_len)
        } else {
            out.truncate(start_len);
            None
        }
    }
}

/// Shared MJPEG thumbnail collector used by both standalone `build_bif` and
/// single-pass `analyze_video`, backed by a contiguous `BifFrameBuffer`.
pub(crate) struct BifCollector {
    width: i32,
    max_frames: usize,
    interval_ms: i64,
    pipeline: Option<ThumbnailPipeline>,
    buf: BifFrameBuffer,
    capped: bool,
}

impl BifCollector {
    pub(crate) fn new(width: i32, max_frames: usize, interval_ms: i64) -> Self {
        let cap_frames = max_frames.min(1024);
        let cap_bytes = cap_frames.min(64).saturating_mul(8 * 1024);
        Self {
            width,
            max_frames,
            interval_ms: interval_ms.max(1),
            pipeline: None,
            buf: BifFrameBuffer::with_capacity(cap_frames, cap_bytes),
            capped: false,
        }
    }

    pub(crate) fn is_full(&self) -> bool {
        self.capped || self.buf.len() >= self.max_frames
    }

    pub(crate) fn len(&self) -> usize {
        self.buf.len()
    }

    pub(crate) fn remaining_frames(&self) -> usize {
        if self.capped {
            0
        } else {
            self.max_frames.saturating_sub(self.buf.len())
        }
    }

    pub(crate) fn width(&self) -> i32 {
        self.width
    }

    pub(crate) fn interval_ms(&self) -> i64 {
        self.interval_ms
    }

    pub(crate) fn push_decoded_frame(
        &mut self,
        ts_ms: i64,
        frame: *mut ffi::AVFrame,
        in_vstream: *const ffi::AVStream,
    ) -> Result<(), JobResult> {
        if self.is_full() {
            return Ok(());
        }
        let slot = quantize_bif_slot(ts_ms, self.interval_ms);
        if self.buf.last_timestamp().is_some_and(|prev| slot <= prev) {
            return Ok(());
        }
        if self.pipeline.is_none() {
            self.pipeline = Some(ThumbnailPipeline::init(frame, in_vstream, self.width)?);
        }
        if let Some(ref mut pipe) = self.pipeline {
            let before_len = self.buf.data.len();
            if let Some(jpeg_len) = pipe.encode_frame_into(frame, &mut self.buf.data) {
                if self.buf.data.len() > MAX_ARCHIVE_BYTES {
                    self.buf.data.truncate(before_len);
                    self.capped = true;
                    return Ok(());
                }
                self.buf.lengths.push(jpeg_len as u32);
                self.buf.timestamps.push(slot);
            }
        }
        Ok(())
    }

    pub(crate) fn push_encoded_frame(&mut self, ts_ms: i64, jpeg_bytes: &[u8]) {
        if self.is_full() || jpeg_bytes.is_empty() || jpeg_bytes.len() > MAX_SINGLE_FRAME_BYTES {
            return;
        }
        let slot = quantize_bif_slot(ts_ms, self.interval_ms);
        if self.buf.last_timestamp().is_some_and(|prev| slot <= prev) {
            return;
        }
        if self.buf.data.len().saturating_add(jpeg_bytes.len()) > MAX_ARCHIVE_BYTES {
            self.capped = true;
            return;
        }
        self.buf.data.extend_from_slice(jpeg_bytes);
        self.buf.lengths.push(jpeg_bytes.len() as u32);
        self.buf.timestamps.push(slot);
    }

    pub(crate) fn append_buffer(&mut self, other: &BifFrameBuffer) {
        if self.is_full() || other.len() == 0 {
            return;
        }
        if self
            .buf
            .append_capped(other, self.max_frames, MAX_ARCHIVE_BYTES)
        {
            self.capped = true;
        }
    }

    pub(crate) fn into_buffer(self) -> BifFrameBuffer {
        self.buf
    }
}

fn collect_bif_targets_on_decoder(
    dec: &mut KeyframeVideoDecoder,
    targets_ms: &[i64],
    first_needs_seek: bool,
    bif: &mut BifCollector,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    for (idx, &target_ms) in targets_ms.iter().enumerate() {
        if bif.is_full() {
            break;
        }
        let do_seek = first_needs_seek || idx > 0;
        match dec.seek_and_decode_next(target_ms, do_seek, cancel)? {
            false => {
                if idx == 0 && !first_needs_seek {
                    break;
                }
                continue;
            }
            true => {}
        }
        let actual_ts_ms = dec.frame_ts_ms().unwrap_or(target_ms);
        let frame_ptr = dec.current_frame_mut();
        let vstream = dec.in_vstream();
        bif.push_decoded_frame(actual_ts_ms, frame_ptr, vstream)?;
        dec.unref_frame();
    }
    Ok(())
}

/// Collects seek-based BIF thumbnails for `targets_ms`. When `dec` is seekable,
/// `reopen` provides independent local file/slab handles, and there are at least
/// `PARALLEL_BIF_MIN_FRAMES` target timestamps, partitions `targets_ms` across
/// `K = min(4, available_parallelism)` contiguous ranges with `std::thread::scope`
/// and merges partition buffers in deterministic timestamp order.
pub(crate) fn collect_bif_targets(
    dec: &mut KeyframeVideoDecoder,
    reopen: Option<&ReopenableInput>,
    targets_ms: &[i64],
    first_needs_seek: bool,
    bif: &mut BifCollector,
    cancel: &Arc<CancelState>,
) -> Result<(), JobResult> {
    let remaining = bif.remaining_frames();
    if targets_ms.is_empty() || remaining == 0 {
        return Ok(());
    }
    let targets_ms = &targets_ms[..targets_ms.len().min(remaining)];
    let avail = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1);
    let desired_workers = if dec.is_seekable() && reopen.is_some() {
        parallel_bif_worker_count(targets_ms.len(), avail)
    } else {
        1
    };

    if desired_workers <= 1 {
        return collect_bif_targets_on_decoder(dec, targets_ms, first_needs_seek, bif, cancel);
    }

    let extra_permit = shared_thread_budget().acquire_up_to(desired_workers - 1);
    let workers = 1 + extra_permit.count();
    if workers <= 1 {
        drop(extra_permit);
        return collect_bif_targets_on_decoder(dec, targets_ms, first_needs_seek, bif, cancel);
    }

    let reopen_ref = reopen.expect("checked is_some above");
    let mut extra_inputs = Vec::with_capacity(workers - 1);
    for _ in 1..workers {
        match reopen_ref.open_input() {
            Ok(inp) => extra_inputs.push(inp),
            Err(_) => {
                // Fall back cleanly to single-threaded mode if handle reopen fails.
                drop(extra_permit);
                return collect_bif_targets_on_decoder(
                    dec,
                    targets_ms,
                    first_needs_seek,
                    bif,
                    cancel,
                );
            }
        }
    }

    let ranges = partition_ranges(targets_ms.len(), workers);
    let width = bif.width();
    let interval_ms = bif.interval_ms();

    let (part0_res, other_results) = std::thread::scope(|scope| {
        let mut handles = Vec::with_capacity(ranges.len() - 1);
        for (range, worker_input) in ranges[1..].iter().cloned().zip(extra_inputs.into_iter()) {
            let part_targets = &targets_ms[range];
            let cancel_ref = cancel;
            handles.push(scope.spawn(move || -> Result<BifFrameBuffer, JobResult> {
                let mut worker_dec = KeyframeVideoDecoder::open(worker_input, 1, cancel_ref)?;
                let mut worker_bif = BifCollector::new(width, part_targets.len(), interval_ms);
                collect_bif_targets_on_decoder(
                    &mut worker_dec,
                    part_targets,
                    true,
                    &mut worker_bif,
                    cancel_ref,
                )?;
                Ok(worker_bif.into_buffer())
            }));
        }

        let part0_targets = &targets_ms[ranges[0].clone()];
        let mut part0_bif = BifCollector::new(width, part0_targets.len(), interval_ms);
        let p0 = collect_bif_targets_on_decoder(
            dec,
            part0_targets,
            first_needs_seek,
            &mut part0_bif,
            cancel,
        )
        .map(|()| part0_bif.into_buffer());

        let mut others = Vec::with_capacity(handles.len());
        for handle in handles {
            match handle.join() {
                Ok(res) => others.push(res),
                Err(_) => others.push(Err(JobResult::error(
                    "bif_worker_panicked",
                    false,
                    "parallel BIF worker thread panicked",
                ))),
            }
        }
        (p0, others)
    });
    drop(extra_permit);

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(bif.len() as i64));
    }

    let part0_buf = part0_res?;
    bif.append_buffer(&part0_buf);
    for res in other_results {
        let part_buf = res?;
        bif.append_buffer(&part_buf);
    }
    Ok(())
}

pub(crate) fn collect_bif_from_decoder_with_reopen(
    dec: &mut KeyframeVideoDecoder,
    reopen: Option<&ReopenableInput>,
    interval_ms: i64,
    max_frames: i32,
    bif: &mut BifCollector,
    cancel: &Arc<CancelState>,
) -> Result<(), JobResult> {
    let duration_ms = dec.duration_ms();
    if dec.is_seekable() && duration_ms > 0 {
        let num_targets = ((duration_ms / interval_ms) + 1)
            .max(1)
            .min(max_frames as i64) as usize;
        let targets: Vec<i64> = (0..num_targets)
            .map(|idx| (idx as i64).saturating_mul(interval_ms))
            .collect();
        collect_bif_targets(dec, reopen, &targets, false, bif, cancel)?;
    } else {
        let mut next_target_ms: i64 = 0;
        dec.scan_keyframes(
            0,
            i64::MAX,
            false,
            usize::MAX,
            cancel,
            |ts_opt, frame_ptr, vstream| {
                let pts_ms = ts_opt.unwrap_or(next_target_ms);
                if pts_ms >= next_target_ms {
                    bif.push_decoded_frame(pts_ms, frame_ptr, vstream)?;
                    next_target_ms = pts_ms.saturating_add(interval_ms);
                }
                Ok(!bif.is_full())
            },
        )?;
    }
    Ok(())
}

/// Generates a complete Roku BIF v0 trickplay archive using the shared
/// `KeyframeVideoDecoder` core, writing the BIF binary directly to `out_file`.
pub fn run_build_bif(
    spec: &BuildBifSpec,
    in_source: Option<JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let (interval_ms, width, max_frames) =
        normalize_bif_params(spec.interval_ms, spec.width, spec.max_frames);

    let reopen = clone_reopenable_input(&spec.input_url, &spec.input_format, in_source.as_ref());
    hint_random_access_input(in_source.as_ref());

    let mut dec = match KeyframeVideoDecoder::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        1,
        cancel,
    ) {
        Ok(d) => d,
        Err(res) => return res,
    };

    let mut bif = BifCollector::new(width, max_frames as usize, interval_ms);
    if let Err(res) = collect_bif_from_decoder_with_reopen(
        &mut dec,
        reopen.as_ref(),
        interval_ms,
        max_frames,
        &mut bif,
        cancel,
    ) {
        return res;
    }

    let buf = bif.into_buffer();
    let frame_count = buf.len();
    if let Err(e) = encode_bif_v0_flat(
        out_file,
        interval_ms as u32,
        buf.data(),
        buf.lengths(),
        buf.timestamps(),
    ) {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(frame_count as i64);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to write BIF archive: {}", e),
        );
    }
    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(frame_count as i64);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to flush BIF archive: {}", e),
        );
    }

    JobResult::success(frame_count as i64)
}

#[cfg(test)]
mod tests {
    use super::*;

    struct CountingWriter {
        buf: Vec<u8>,
        writes: usize,
    }

    impl CountingWriter {
        fn new() -> Self {
            Self {
                buf: Vec::new(),
                writes: 0,
            }
        }
    }

    impl Write for CountingWriter {
        fn write(&mut self, data: &[u8]) -> io::Result<usize> {
            self.writes += 1;
            self.buf.extend_from_slice(data);
            Ok(data.len())
        }

        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    #[test]
    fn encode_bif_v0_layout_matches_roku_spec_byte_for_byte() {
        let f0 = vec![0xFF, 0xD8, 0x01, 0xFF, 0xD9];
        let f1 = vec![0xFF, 0xD8, 0x02, 0x03, 0xFF, 0xD9];
        let mut out = CountingWriter::new();
        encode_bif_v0(&mut out, 10_000, &[f0.clone(), f1.clone()]).unwrap();
        assert_eq!(out.writes, 1, "staging buffer must emit a single write_all");
        let out = out.buf;

        let index_size = (2 + 1) * 8;
        let off0 = (64 + index_size) as u32;
        let off1 = off0 + f0.len() as u32;
        let off_end = off1 + f1.len() as u32;

        assert_eq!(out.len(), off_end as usize);
        assert_eq!(&out[0..8], &BIF_MAGIC);
        assert_eq!(u32::from_le_bytes(out[8..12].try_into().unwrap()), 0);
        assert_eq!(u32::from_le_bytes(out[12..16].try_into().unwrap()), 2);
        assert_eq!(u32::from_le_bytes(out[16..20].try_into().unwrap()), 10_000);
        assert!(out[20..64].iter().all(|&b| b == 0));

        assert_eq!(u32::from_le_bytes(out[64..68].try_into().unwrap()), 0);
        assert_eq!(u32::from_le_bytes(out[68..72].try_into().unwrap()), off0);
        assert_eq!(u32::from_le_bytes(out[72..76].try_into().unwrap()), 1);
        assert_eq!(u32::from_le_bytes(out[76..80].try_into().unwrap()), off1);
        assert_eq!(
            u32::from_le_bytes(out[80..84].try_into().unwrap()),
            BIF_SENTINEL_TIMESTAMP
        );
        assert_eq!(u32::from_le_bytes(out[84..88].try_into().unwrap()), off_end);

        assert_eq!(&out[off0 as usize..off1 as usize], f0.as_slice());
        assert_eq!(&out[off1 as usize..off_end as usize], f1.as_slice());
    }

    #[test]
    fn encode_bif_v0_empty_and_default_interval() {
        let mut out = Vec::new();
        encode_bif_v0(&mut out, 0, &[]).unwrap();

        assert_eq!(out.len(), 64 + 8);
        assert_eq!(&out[0..8], &BIF_MAGIC);
        assert_eq!(u32::from_le_bytes(out[12..16].try_into().unwrap()), 0);
        assert_eq!(u32::from_le_bytes(out[16..20].try_into().unwrap()), 1000);
        assert_eq!(
            u32::from_le_bytes(out[64..68].try_into().unwrap()),
            BIF_SENTINEL_TIMESTAMP
        );
        assert_eq!(u32::from_le_bytes(out[68..72].try_into().unwrap()), 72);
    }

    #[test]
    fn compute_thumbnail_height_preserves_aspect_and_sar_even() {
        assert_eq!(compute_thumbnail_height(1920, 1080, rational(1, 1), 320), 180);
        assert_eq!(compute_thumbnail_height(1920, 800, rational(1, 1), 320), 134);
        assert_eq!(compute_thumbnail_height(720, 480, rational(32, 27), 320), 180);
        assert_eq!(compute_thumbnail_height(0, 0, rational(1, 1), 320), 2);
    }

    #[test]
    fn mountinfo_parser_detects_network_and_fuse_filesystems() {
        let sample = "\
2064 2051 0:109 / /media/movie ro,relatime master:933 - cifs //10.0.2.1/Movie rw,vers=3.1.1
2065 2051 0:63 / /media/cloud ro,relatime - fuse.rclone remote:/media rw
2066 2051 253:0 /var/lib/docker/volumes/goby/_data /var/cache/goby rw - xfs /dev/mapper/cs-root rw
";
        assert_eq!(parse_mountinfo_fstype(sample, 0, 109), Some("cifs"));
        assert_eq!(parse_mountinfo_fstype(sample, 0, 63), Some("fuse.rclone"));
        assert_eq!(parse_mountinfo_fstype(sample, 253, 0), Some("xfs"));
        assert_eq!(parse_mountinfo_fstype(sample, 8, 1), None);

        assert!(is_network_or_fuse_fstype("cifs"));
        assert!(is_network_or_fuse_fstype("smb3"));
        assert!(is_network_or_fuse_fstype("nfs4"));
        assert!(is_network_or_fuse_fstype("fuse.rclone"));
        assert!(!is_network_or_fuse_fstype("xfs"));
        assert!(!is_network_or_fuse_fstype("ext4"));
        assert!(!is_network_or_fuse_fstype("tmpfs"));
    }

    #[test]
    fn parallel_bif_worker_count_and_partition_ranges_are_deterministic() {
        assert_eq!(parallel_bif_worker_count(0, 8), 1);
        assert_eq!(parallel_bif_worker_count(15, 8), 1);
        assert_eq!(parallel_bif_worker_count(16, 1), 1);
        assert_eq!(parallel_bif_worker_count(16, 2), 2);
        assert_eq!(parallel_bif_worker_count(16, 8), 4);
        assert_eq!(parallel_bif_worker_count(100, 16), 4);

        for total in [1, 4, 16, 17, 18, 19, 20, 720] {
            for parts in [1, 2, 3, 4] {
                let ranges = partition_ranges(total, parts);
                assert_eq!(ranges.len(), parts.min(total));
                let mut expected_start = 0usize;
                for r in &ranges {
                    assert_eq!(r.start, expected_start);
                    assert!(r.end > r.start);
                    expected_start = r.end;
                }
                assert_eq!(expected_start, total);
            }
        }
        assert!(partition_ranges(0, 4).is_empty());
    }

    #[test]
    fn parallel_partition_merge_matches_single_pass_bif_v0_byte_for_byte() {
        let total_frames = 35usize;
        let expected_frames: Vec<Vec<u8>> = (0..total_frames)
            .map(|i| {
                // Synthetic JPEG-framed payloads of varying sizes carrying unique frame IDs.
                let mut f = Vec::with_capacity(6 + (i % 7));
                f.extend_from_slice(&[0xFF, 0xD8]);
                f.extend_from_slice(&(i as u16).to_le_bytes());
                f.resize(4 + (i % 7), (i as u8).wrapping_mul(37));
                f.extend_from_slice(&[0xFF, 0xD9]);
                f
            })
            .collect();

        let mut single_out = Vec::new();
        encode_bif_v0(&mut single_out, 10_000, &expected_frames).unwrap();

        let ranges = partition_ranges(total_frames, 4);
        let part_bufs: Vec<BifFrameBuffer> = std::thread::scope(|s| {
            let handles: Vec<_> = ranges
                .iter()
                .cloned()
                .enumerate()
                .map(|(part_idx, range)| {
                    let base_idx = range.start;
                    let slice = &expected_frames[range];
                    s.spawn(move || {
                        // Reverse-skew work slightly so later partitions can finish first.
                        if part_idx == 0 {
                            std::thread::yield_now();
                        }
                        let mut pb = BifFrameBuffer::with_capacity(slice.len(), 512);
                        for (rel, frame) in slice.iter().enumerate() {
                            pb.push_frame((base_idx + rel) as u32, frame);
                        }
                        pb
                    })
                })
                .collect();
            handles.into_iter().map(|h| h.join().unwrap()).collect()
        });

        let mut merged = BifCollector::new(320, total_frames, 10_000);
        for pb in &part_bufs {
            merged.append_buffer(pb);
        }
        let merged_buf = merged.into_buffer();
        assert_eq!(merged_buf.len(), total_frames);

        let mut flat_out = CountingWriter::new();
        encode_bif_v0_flat(
            &mut flat_out,
            10_000,
            merged_buf.data(),
            merged_buf.lengths(),
            merged_buf.timestamps(),
        )
        .unwrap();
        assert_eq!(
            flat_out.writes, 1,
            "encode_bif_v0_flat must write single flat staging buffer"
        );
        assert_eq!(
            flat_out.buf, single_out,
            "parallel merged BIF v0 must match single-pass output byte-for-byte"
        );

        // Verify header, monotonically increasing index offsets, sentinel, and payloads.
        let out = &flat_out.buf;
        assert_eq!(&out[0..8], &BIF_MAGIC);
        assert_eq!(u32::from_le_bytes(out[8..12].try_into().unwrap()), 0);
        assert_eq!(
            u32::from_le_bytes(out[12..16].try_into().unwrap()) as usize,
            total_frames
        );
        assert_eq!(u32::from_le_bytes(out[16..20].try_into().unwrap()), 10_000);
        for i in 0..total_frames {
            let idx_off = BIF_HEADER_SIZE + i * BIF_INDEX_ENTRY_SIZE;
            let ts = u32::from_le_bytes(out[idx_off..idx_off + 4].try_into().unwrap());
            let off = u32::from_le_bytes(out[idx_off + 4..idx_off + 8].try_into().unwrap()) as usize;
            let next_off =
                u32::from_le_bytes(out[idx_off + 12..idx_off + 16].try_into().unwrap()) as usize;
            assert_eq!(ts, i as u32);
            assert!(next_off > off);
            assert_eq!(&out[off..next_off], expected_frames[i].as_slice());
        }
        let sent_off = BIF_HEADER_SIZE + total_frames * BIF_INDEX_ENTRY_SIZE;
        assert_eq!(
            u32::from_le_bytes(out[sent_off..sent_off + 4].try_into().unwrap()),
            BIF_SENTINEL_TIMESTAMP
        );
        assert_eq!(
            u32::from_le_bytes(out[sent_off + 4..sent_off + 8].try_into().unwrap()) as usize,
            out.len()
        );
    }

    #[test]
    fn bif_frame_buffer_append_capped_enforces_frame_and_byte_limits() {
        let mut p1 = BifFrameBuffer::default();
        p1.push_frame(0, &[1u8; 10]);
        p1.push_frame(1, &[2u8; 10]);

        let mut p2 = BifFrameBuffer::default();
        p2.push_frame(2, &[3u8; 10]);
        p2.push_frame(3, &[4u8; 10]);

        let mut dst = BifFrameBuffer::default();
        assert!(!dst.append_capped(&p1, 10, 25));
        assert_eq!(dst.len(), 2);
        assert_eq!(dst.total_bytes(), 20);
        // Next 10-byte frame exceeds 25-byte cap -> stops cleanly at boundary.
        assert!(dst.append_capped(&p2, 10, 25));
        assert_eq!(dst.len(), 2);
        assert_eq!(dst.total_bytes(), 20);

        // Frame count cap stops at max_frames = 3.
        let mut dst2 = BifFrameBuffer::default();
        assert!(!dst2.append_capped(&p1, 3, 100));
        assert!(!dst2.append_capped(&p2, 3, 100));
        assert_eq!(dst2.len(), 3);
        assert_eq!(dst2.total_bytes(), 30);
    }

    #[test]
    fn bif_timestamps_avoid_drift_for_long_gops_and_skipped_seeks() {
        let interval_ms = 10_000i64;
        // GOP > 10s (keyframes at 0s, 25s, 50s) + failed seek at 60s + recovery at 70s.
        let mut part0 = BifFrameBuffer::default();
        part0.push_frame(quantize_bif_slot(0, interval_ms), b"kf-00s");
        // Backward seek for 10s target lands back on 0s -> duplicate slot 0 skipped.
        part0.push_frame(quantize_bif_slot(0, interval_ms), b"kf-00s-dup");
        part0.push_frame(quantize_bif_slot(25_000, interval_ms), b"kf-25s");

        // Second parallel partition starts on 40s target, backward-seeking to 25s (slot 3),
        // then 50s (slot 5), skips failed 60s seek, then decodes 70s (slot 7).
        let mut part1 = BifFrameBuffer::default();
        part1.push_frame(quantize_bif_slot(25_000, interval_ms), b"kf-25s-dup");
        part1.push_frame(quantize_bif_slot(50_000, interval_ms), b"kf-50s");
        part1.push_frame(quantize_bif_slot(70_000, interval_ms), b"kf-70s");

        let mut merged = BifCollector::new(320, 16, interval_ms);
        merged.append_buffer(&part0);
        merged.append_buffer(&part1);
        let buf = merged.into_buffer();

        // Expected strictly monotonic actual slots [0, 3, 5, 7], NOT dense [0, 1, 2, 3]!
        assert_eq!(buf.timestamps(), &[0, 3, 5, 7]);
        assert_eq!(buf.len(), 4);

        let mut out = Vec::new();
        encode_bif_v0_flat(
            &mut out,
            interval_ms as u32,
            buf.data(),
            buf.lengths(),
            buf.timestamps(),
        )
        .unwrap();

        let frame_count = u32::from_le_bytes(out[12..16].try_into().unwrap()) as usize;
        assert_eq!(frame_count, 4);
        let mut decoded_ts = Vec::new();
        for i in 0..frame_count {
            let pos = BIF_HEADER_SIZE + i * BIF_INDEX_ENTRY_SIZE;
            decoded_ts.push(u32::from_le_bytes(out[pos..pos + 4].try_into().unwrap()));
        }
        assert_eq!(decoded_ts, vec![0, 3, 5, 7]);
    }

    #[test]
    fn clone_reopenable_input_excludes_remote_urls_and_empty_inputs() {
        assert!(clone_reopenable_input("", "", None).is_none());
        assert!(clone_reopenable_input("http://example.com/a.mkv", "", None).is_none());
        assert!(clone_reopenable_input("https://example.com/a.mkv", "", None).is_none());
        assert!(clone_reopenable_input("/tmp/local-video.mkv", "matroska", None).is_some());
    }

    #[test]
    fn parallel_bif_thread_budget_clamps_under_contention_and_releases_on_drop_and_panic() {
        assert!(shared_thread_budget().limit() >= 2);

        let budget = ThreadSlotBudget::new(4);
        assert_eq!(budget.in_use(), 0);

        // Acquire, clamp partial availability, and clamp to zero when saturated.
        let p0 = budget.acquire_up_to(0);
        assert_eq!(p0.count(), 0);
        assert_eq!(budget.in_use(), 0);
        drop(p0);

        let p1 = budget.acquire_up_to(3);
        assert_eq!(p1.count(), 3);
        assert_eq!(budget.in_use(), 3);

        let p2 = budget.acquire_up_to(3);
        assert_eq!(p2.count(), 1, "must clamp to remaining 1 slot");
        assert_eq!(budget.in_use(), 4);

        let p3 = budget.acquire_up_to(3);
        assert_eq!(p3.count(), 0, "saturated budget must return 0 permits");
        assert_eq!(budget.in_use(), 4);

        // RAII drop releases exact permit count.
        drop(p1);
        assert_eq!(budget.in_use(), 1);
        let p4 = budget.acquire_up_to(2);
        assert_eq!(p4.count(), 2);
        assert_eq!(budget.in_use(), 3);
        drop(p2);
        drop(p3);
        drop(p4);
        assert_eq!(budget.in_use(), 0);

        // RAII drop releases permits cleanly across panic unwind.
        let panicked = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let _guard = budget.acquire_up_to(3);
            assert_eq!(budget.in_use(), 3);
            panic!("simulated BIF worker panic");
        }));
        assert!(panicked.is_err());
        assert_eq!(budget.in_use(), 0, "permit must be released on panic unwind");

        // Multi-threaded contention stress: active count must never exceed limit.
        let max_observed = AtomicUsize::new(0);
        std::thread::scope(|s| {
            for _ in 0..16 {
                s.spawn(|| {
                    for _ in 0..200 {
                        let permit = budget.acquire_up_to(3);
                        let cur = budget.in_use();
                        assert!(cur <= budget.limit(), "budget exceeded: {} > {}", cur, budget.limit());
                        let _ = max_observed.fetch_max(cur, Ordering::Relaxed);
                        if permit.count() > 0 {
                            std::thread::yield_now();
                        }
                        drop(permit);
                    }
                });
            }
        });
        assert_eq!(budget.in_use(), 0);
        assert!(max_observed.load(Ordering::Relaxed) <= budget.limit());
        assert!(max_observed.load(Ordering::Relaxed) > 0);
    }
}
