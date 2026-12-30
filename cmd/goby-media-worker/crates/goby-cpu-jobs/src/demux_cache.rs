//! Bounded LRU cache of parsed pure-Rust MP4/MKV container indices, plus
//! shared zero-copy `pread` helpers, timestamp rescaling, and coalesced
//! GBRA v1 framing.

#![forbid(unsafe_code)]

use std::collections::HashMap;
use std::fs::File;
use std::io::{self, Write};
use std::os::unix::fs::{FileExt, MetadataExt};
use std::sync::{Arc, Condvar, Mutex, OnceLock};
use std::time::{Duration, Instant};

use goby_helper_wire::{IndexKeyframe, IndexSegmentSpec, JobResult};
use goby_mediaframe::Codec;

use crate::mkv_demux::{looks_like_ebml, ParsedMkv};
use crate::mp4_demux::{looks_like_mp4, ParsedMp4};

/// Unified error / fallback outcome for pure-Rust Tier-1 fast paths.
pub enum FastRemuxError {
    /// Feature unsupported by pure-Rust path; caller must fall back to FFmpeg
    /// (guaranteed zero bytes written to the output sink).
    Fallback,
    /// Job was canceled before completion.
    Canceled,
    /// Output sink write error (caller maps `slab_overflow` vs `io_error`).
    Write(io::Error),
    /// Terminal job error (e.g. `segment_empty`, `too_many_samples`, `unsupported`).
    Job(JobResult),
}

/// Default target CMAF segment duration in milliseconds (matches Go `cmaf.DefaultSegmentDurationMS`).
pub const DEFAULT_GRID_MS: i64 = 4_000;

/// GBRA v1 wire format constants (must match `internal/kernel/cmaf/raw_audio.go`
/// and `web/player/wasm/goby_audio_wasm.c` byte-for-byte).
pub const GBRA_MAGIC: [u8; 4] = *b"GBRA";
pub const GBRA_VERSION: u8 = 1;
pub const GBRA_HEADER_SIZE: usize = 32;
pub const GBRA_CODEC_UNKNOWN: u8 = 0;
pub const GBRA_CODEC_AC3: u8 = 1;
pub const GBRA_CODEC_EAC3: u8 = 2;
pub const GBRA_CODEC_DTS: u8 = 3;
pub const GBRA_CODEC_TRUEHD: u8 = 4;
pub const GBRA_CODEC_MLP: u8 = 5;
pub const GBRA_CODEC_FLAC: u8 = 6;
pub const GBRA_CODEC_PCM: u8 = 7;

pub const MAX_GBRA_CODEC_CFG: usize = 1 << 20;
pub const MAX_GBRA_SAMPLES: usize = 250_000;
pub const MAX_GBRA_PACKET_BYTES: usize = 4 << 20;

/// Default maximum cached container indices per worker process.
pub const DEFAULT_DEMUX_CACHE_MAX_ENTRIES: usize = 128;
/// Default total RAM budget (128 MiB) for cached parsed container indices.
pub const DEFAULT_DEMUX_CACHE_MAX_BYTES: usize = 128 * 1024 * 1024;
/// Estimated footprint of a negative (`Unsupported`) cache entry.
const UNSUPPORTED_ENTRY_BYTES: usize = 64;

/// Maximum gap (64 KiB) between consecutive sample extents coalesced into one `pread`.
const COALESCE_MAX_GAP_BYTES: u64 = 64 * 1024;
/// Maximum span (4 MiB) of a single coalesced `pread` batch.
const COALESCE_MAX_SPAN_BYTES: usize = 4 * 1024 * 1024;
/// Adaptive small refill size (8 KiB) used by `BufferedPread` after jumping past
/// `buf_end` (e.g. skipping large non-target video blocks during MKV audio remux).
const ADAPTIVE_SKIP_REFILL_BYTES: usize = 8 * 1024;

// ---------------------------------------------------------------------------
// File identity & bounded LRU container index cache
// ---------------------------------------------------------------------------

/// Filesystem identity key so cached container indices automatically invalidate
/// if a file is modified or replaced on disk.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct FileIdentity {
    pub dev: u64,
    pub ino: u64,
    pub size: u64,
    pub mtime_sec: i64,
    pub mtime_nsec: i64,
}

impl FileIdentity {
    /// Extracts identity from an open `File`. Returns `None` for non-regular
    /// files (pipes, sockets, FIFOs) that do not support `pread`.
    pub fn from_file(file: &File) -> Option<Self> {
        let meta = file.metadata().ok()?;
        if !meta.is_file() {
            return None;
        }
        Some(Self {
            dev: meta.dev(),
            ino: meta.ino(),
            size: meta.len(),
            mtime_sec: meta.mtime(),
            mtime_nsec: meta.mtime_nsec(),
        })
    }
}

/// Cached result of parsing a local container header/index.
#[derive(Clone)]
pub enum CachedContainer {
    Mp4(Arc<ParsedMp4>),
    Mkv(Arc<ParsedMkv>),
    /// Negative cache entry so repeated 4s segment jobs on a known-unsupported
    /// file (fragmented MP4, MPEG-TS, encrypted MKV, MKV lacking Cues, etc.)
    /// fall back to FFmpeg in O(1) without re-reading headers every segment.
    Unsupported,
}

impl CachedContainer {
    pub fn estimated_heap_bytes(&self) -> usize {
        match self {
            CachedContainer::Mp4(mp4) => mp4.estimated_heap_bytes(),
            CachedContainer::Mkv(mkv) => mkv.estimated_heap_bytes(),
            CachedContainer::Unsupported => UNSUPPORTED_ENTRY_BYTES,
        }
    }
}

struct CacheEntry {
    value: CachedContainer,
    bytes: usize,
    tick: u64,
    last_used: Instant,
}

struct InFlightState {
    done: bool,
    result: Option<CachedContainer>,
}

struct InFlightParse {
    state: Mutex<InFlightState>,
    ready: Condvar,
}

impl InFlightParse {
    fn new() -> Self {
        Self {
            state: Mutex::new(InFlightState {
                done: false,
                result: None,
            }),
            ready: Condvar::new(),
        }
    }

    fn wait(&self) -> Option<CachedContainer> {
        let mut guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
        while !guard.done {
            guard = self.ready.wait(guard).unwrap_or_else(|e| e.into_inner());
        }
        guard.result.clone()
    }

    fn finish(&self, value: Option<CachedContainer>) {
        let mut guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
        guard.result = value;
        guard.done = true;
        self.ready.notify_all();
    }
}

struct InFlightGuard<'a> {
    cache: &'a Mutex<DemuxCache>,
    key: FileIdentity,
    flight: Arc<InFlightParse>,
    completed: bool,
}

impl<'a> InFlightGuard<'a> {
    fn complete(mut self, value: CachedContainer, est_bytes: usize) {
        {
            let mut guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
            if guard
                .in_flight
                .get(&self.key)
                .map_or(false, |cur| Arc::ptr_eq(cur, &self.flight))
            {
                guard.in_flight.remove(&self.key);
            }
            guard.insert(self.key, value.clone(), est_bytes);
        }
        self.flight.finish(Some(value));
        self.completed = true;
    }
}

impl Drop for InFlightGuard<'_> {
    fn drop(&mut self) {
        if self.completed {
            return;
        }
        {
            let mut guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
            if guard
                .in_flight
                .get(&self.key)
                .map_or(false, |cur| Arc::ptr_eq(cur, &self.flight))
            {
                guard.in_flight.remove(&self.key);
            }
        }
        self.flight.finish(None);
    }
}

/// Mutex-protected bounded LRU cache enforcing both entry-count and byte-budget caps,
/// with per-key single-flight coalescing so racing threads never duplicate `moov`/`Cues`
/// parsing for the same uncached file.
pub struct DemuxCache {
    entries: HashMap<FileIdentity, CacheEntry>,
    in_flight: HashMap<FileIdentity, Arc<InFlightParse>>,
    max_entries: usize,
    max_bytes: usize,
    total_bytes: usize,
    clock: u64,
}

impl DemuxCache {
    pub fn new(max_entries: usize, max_bytes: usize) -> Self {
        Self {
            entries: HashMap::with_capacity(max_entries.min(256)),
            in_flight: HashMap::new(),
            max_entries: max_entries.max(1),
            max_bytes: max_bytes.max(UNSUPPORTED_ENTRY_BYTES),
            total_bytes: 0,
            clock: 0,
        }
    }

    /// Looks up `key` in `cache`, or elects a single leader thread to run `parse_fn`
    /// outside the mutex while concurrent peers for the same `key` wait on a per-key
    /// `Condvar` and reuse the resulting `CachedContainer`.
    pub fn get_or_parse_with<F>(
        cache: &Mutex<DemuxCache>,
        key: FileIdentity,
        parse_fn: F,
    ) -> CachedContainer
    where
        F: FnOnce() -> (CachedContainer, usize),
    {
        let mut parse_once = Some(parse_fn);
        loop {
            let wait_flight = {
                let mut guard = cache.lock().unwrap_or_else(|e| e.into_inner());
                if let Some(hit) = guard.get(&key) {
                    return hit;
                }
                if let Some(existing) = guard.in_flight.get(&key) {
                    Some(Arc::clone(existing))
                } else {
                    let flight = Arc::new(InFlightParse::new());
                    guard.in_flight.insert(key, Arc::clone(&flight));
                    drop(guard);

                    let in_flight_guard = InFlightGuard {
                        cache,
                        key,
                        flight,
                        completed: false,
                    };
                    let f = parse_once
                        .take()
                        .expect("single-flight leader must still own parse_fn");
                    let (parsed, est_bytes) = f();
                    in_flight_guard.complete(parsed.clone(), est_bytes);
                    return parsed;
                }
            };

            if let Some(flight) = wait_flight {
                if let Some(val) = flight.wait() {
                    return val;
                }
                // Leader unwound before producing a result; retry to elect a new leader.
            }
        }
    }

    fn next_tick(&mut self) -> u64 {
        self.clock = self.clock.wrapping_add(1);
        self.clock
    }

    pub fn get(&mut self, key: &FileIdentity) -> Option<CachedContainer> {
        let tick = self.next_tick();
        let now = Instant::now();
        let value = {
            let entry = self.entries.get_mut(key)?;
            entry.tick = tick;
            entry.last_used = now;
            // MP4 and MKV containers both mutate their heap footprint lazily
            // after header-only parse (MP4 `OnceLock<Mp4SampleTable>` and
            // MKV lazy `OnceLock<Vec<MkvCue>>` / `OnceLock<Vec<MkvAttachmentMeta>>`).
            if matches!(entry.value, CachedContainer::Mp4(_) | CachedContainer::Mkv(_)) {
                let actual_bytes = entry
                    .value
                    .estimated_heap_bytes()
                    .max(UNSUPPORTED_ENTRY_BYTES);
                if actual_bytes != entry.bytes {
                    self.total_bytes = self
                        .total_bytes
                        .saturating_sub(entry.bytes)
                        .saturating_add(actual_bytes);
                    entry.bytes = actual_bytes;
                }
            }
            entry.value.clone()
        };
        if self.total_bytes > self.max_bytes {
            self.evict_if_needed(key);
        }
        Some(value)
    }

    pub fn insert(&mut self, key: FileIdentity, value: CachedContainer, bytes: usize) {
        let bytes = bytes.max(UNSUPPORTED_ENTRY_BYTES);
        if let Some(old) = self.entries.remove(&key) {
            self.total_bytes = self.total_bytes.saturating_sub(old.bytes);
        }
        if bytes > self.max_bytes {
            return;
        }
        let tick = self.next_tick();
        self.entries.insert(
            key,
            CacheEntry {
                value,
                bytes,
                tick,
                last_used: Instant::now(),
            },
        );
        self.total_bytes = self.total_bytes.saturating_add(bytes);
        self.evict_if_needed(&key);
    }

    /// Evicts entries whose `last_used` timestamp is older than `ttl`, returning
    /// the number of evicted entries.
    pub fn evict_expired(&mut self, ttl: Duration) -> usize {
        self.evict_expired_at(Instant::now(), ttl)
    }

    fn evict_expired_at(&mut self, now: Instant, ttl: Duration) -> usize {
        let before = self.entries.len();
        let mut removed_bytes = 0usize;
        self.entries.retain(|_, entry| {
            if now.saturating_duration_since(entry.last_used) >= ttl {
                removed_bytes = removed_bytes.saturating_add(entry.bytes);
                false
            } else {
                true
            }
        });
        self.total_bytes = self.total_bytes.saturating_sub(removed_bytes);
        before - self.entries.len()
    }

    fn evict_if_needed(&mut self, keep: &FileIdentity) {
        while self.entries.len() > self.max_entries || self.total_bytes > self.max_bytes {
            let victim = self
                .entries
                .iter()
                .filter(|(k, _)| *k != keep)
                .min_by_key(|(_, e)| e.tick)
                .map(|(k, _)| *k);
            let Some(victim_key) = victim else {
                break;
            };
            if let Some(removed) = self.entries.remove(&victim_key) {
                self.total_bytes = self.total_bytes.saturating_sub(removed.bytes);
            }
        }
    }

    pub fn len(&self) -> usize {
        self.entries.len()
    }

    pub fn is_empty(&self) -> bool {
        self.entries.is_empty()
    }

    pub fn total_bytes(&self) -> usize {
        self.total_bytes
    }

    pub fn clear(&mut self) {
        self.entries.clear();
        self.total_bytes = 0;
    }
}

static GLOBAL_DEMUX_CACHE: OnceLock<Mutex<DemuxCache>> = OnceLock::new();

fn global_cache() -> &'static Mutex<DemuxCache> {
    GLOBAL_DEMUX_CACHE.get_or_init(|| {
        Mutex::new(DemuxCache::new(
            DEFAULT_DEMUX_CACHE_MAX_ENTRIES,
            DEFAULT_DEMUX_CACHE_MAX_BYTES,
        ))
    })
}

/// Looks up a parsed container index in the worker-wide LRU cache, or parses
/// the container headers via `pread` outside the lock on cache miss with
/// single-flight coalescing so racing threads share one parse per file identity.
///
/// Returns `None` if `file` is not a regular seekable file or is too small.
pub fn get_or_parse_container(file: &File) -> Option<CachedContainer> {
    let id = FileIdentity::from_file(file)?;
    if id.size < 12 {
        return Some(CachedContainer::Unsupported);
    }

    Some(DemuxCache::get_or_parse_with(global_cache(), id, || {
        parse_container_uncached(file, id.size)
    }))
}

/// Evicts container index entries from the worker-wide `DemuxCache` that have
/// been unused for at least `ttl`, freeing cached `moov`/`Cues` RAM when idle.
pub fn evict_expired_containers(ttl: Duration) -> usize {
    let Some(cache) = GLOBAL_DEMUX_CACHE.get() else {
        return 0;
    };
    let mut guard = cache.lock().unwrap_or_else(|e| e.into_inner());
    guard.evict_expired(ttl)
}

fn parse_container_uncached(file: &File, file_size: u64) -> (CachedContainer, usize) {
    // Container header parsing seeks between head, SeekHead, tail Cues/moov, and
    // attachment metadata; advise RANDOM so the kernel never readaheads skipped payloads.
    goby_libav::hint_file_access(file, true);

    let mut magic = [0u8; 16];
    let probe_len = (file_size as usize).min(magic.len());
    if read_exact_at(file, 0, &mut magic[..probe_len]).is_err() {
        return (CachedContainer::Unsupported, UNSUPPORTED_ENTRY_BYTES);
    }
    let head = &magic[..probe_len];

    if looks_like_ebml(head) {
        return match ParsedMkv::parse_headers(file, file_size) {
            Ok(mkv) => {
                let bytes = mkv.estimated_heap_bytes();
                (CachedContainer::Mkv(Arc::new(mkv)), bytes)
            }
            Err(_) => (CachedContainer::Unsupported, UNSUPPORTED_ENTRY_BYTES),
        };
    }

    if looks_like_mp4(head) {
        return match ParsedMp4::parse(file, file_size) {
            Ok(mp4) => {
                let bytes = mp4.estimated_heap_bytes();
                (CachedContainer::Mp4(Arc::new(mp4)), bytes)
            }
            Err(_) => (CachedContainer::Unsupported, UNSUPPORTED_ENTRY_BYTES),
        };
    }

    (CachedContainer::Unsupported, UNSUPPORTED_ENTRY_BYTES)
}

// ---------------------------------------------------------------------------
// Zero-copy `pread` helpers & buffered reader
// ---------------------------------------------------------------------------

/// Random-access byte source supporting positional reads (`pread`-style) without
/// mutating shared seek cursor state. Implemented for local [`File`] and loopback
/// HTTP Range sources ([`crate::http_range::LoopbackRangeSource`]).
pub trait PreadSource {
    fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> io::Result<usize>;

    /// Advises the OS kernel (when backed by a local file descriptor) that
    /// subsequent reads will perform random seeks rather than sequential scans.
    #[inline]
    fn hint_random_access(&self) {}
}

impl PreadSource for File {
    #[inline]
    fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> io::Result<usize> {
        self.read_at(buf, offset)
    }

    #[inline]
    fn hint_random_access(&self) {
        goby_libav::hint_file_access(self, true);
    }
}

/// Reads `buf.len()` bytes starting at `offset` via `pread`, retrying short
/// reads and `EINTR` without modifying the OS file descriptor's seek cursor.
pub fn read_exact_at<S: PreadSource + ?Sized>(
    file: &S,
    mut offset: u64,
    mut buf: &mut [u8],
) -> io::Result<()> {
    while !buf.is_empty() {
        match file.read_at_pos(buf, offset) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "unexpected EOF during pread",
                ));
            }
            Ok(n) => {
                offset = offset.checked_add(n as u64).ok_or_else(|| {
                    io::Error::new(io::ErrorKind::InvalidInput, "pread offset overflow")
                })?;
                buf = &mut buf[n..];
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(())
}

/// Allocates a `Vec<u8>` of `len` bytes and fills it from `file` at `offset`.
pub fn read_range_at<S: PreadSource + ?Sized>(
    file: &S,
    offset: u64,
    len: usize,
) -> io::Result<Vec<u8>> {
    let mut buf = vec![0u8; len];
    if len > 0 {
        read_exact_at(file, offset, &mut buf)?;
    }
    Ok(buf)
}

/// Reads up to `buf.len()` bytes starting at `offset`, returning the actual
/// count read (only shorter than `buf.len()` at EOF).
pub fn read_some_at<S: PreadSource + ?Sized>(
    file: &S,
    mut offset: u64,
    buf: &mut [u8],
) -> io::Result<usize> {
    let mut total = 0usize;
    while total < buf.len() {
        match file.read_at_pos(&mut buf[total..], offset) {
            Ok(0) => break,
            Ok(n) => {
                total += n;
                offset = offset.saturating_add(n as u64);
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(total)
}

/// Reusable buffered `pread` cursor for sequential scanning of Matroska
/// Clusters without modifying the FD's seek cursor and without reading large
/// skipped payloads from non-target tracks.
pub struct BufferedPread<'a, S: PreadSource + ?Sized = File> {
    file: &'a S,
    file_size: u64,
    pos: u64,
    buf: Vec<u8>,
    buf_start: u64,
    buf_len: usize,
    small_refill: bool,
    sticky_small_refill: bool,
}

impl<'a, S: PreadSource + ?Sized> BufferedPread<'a, S> {
    pub fn new(file: &'a S, file_size: u64, start_pos: u64, buf_cap: usize) -> Self {
        Self {
            file,
            file_size,
            pos: start_pos.min(file_size),
            buf: vec![0u8; buf_cap.max(4096)],
            buf_start: 0,
            buf_len: 0,
            small_refill: false,
            sticky_small_refill: false,
        }
    }

    /// Enables sticky 8 KiB header refills for sparse audio/subtitle-only Cluster
    /// scans where reading a matched audio/subtitle block or Cluster Timecode must
    /// never revert to large refills into interleaved video frames.
    pub fn with_sticky_small_refill(mut self) -> Self {
        self.small_refill = true;
        self.sticky_small_refill = true;
        self
    }

    #[cfg(test)]
    pub(crate) fn last_buf_len(&self) -> usize {
        self.buf_len
    }

    #[inline]
    pub fn pos(&self) -> u64 {
        self.pos
    }

    #[inline]
    pub fn remaining(&self) -> u64 {
        self.file_size.saturating_sub(self.pos)
    }

    #[inline]
    pub fn seek_to(&mut self, offset: u64) {
        let target = offset.min(self.file_size);
        let buf_end = self.buf_start.saturating_add(self.buf_len as u64);
        if self.buf_len > 0 && (target < self.buf_start || target > buf_end) {
            self.small_refill = true;
        }
        self.pos = target;
    }

    #[inline]
    pub fn skip(&mut self, n: u64) {
        let target = self.pos.saturating_add(n).min(self.file_size);
        let buf_end = self.buf_start.saturating_add(self.buf_len as u64);
        if self.buf_len > 0 && target > buf_end {
            self.small_refill = true;
        }
        self.pos = target;
    }

    /// Ensures at least `min_bytes` (clamped to remaining file bytes) are
    /// resident in the buffer starting at `self.pos`, returning the available
    /// slice starting at `self.pos`.
    pub fn peek(&mut self, min_bytes: usize) -> io::Result<&[u8]> {
        let rem = self.remaining();
        if rem == 0 {
            return Ok(&[]);
        }
        let want = (min_bytes as u64).min(rem).min(self.buf.len() as u64) as usize;
        let buf_end = self.buf_start.saturating_add(self.buf_len as u64);
        if self.pos >= self.buf_start && self.pos.saturating_add(want as u64) <= buf_end {
            let rel = (self.pos - self.buf_start) as usize;
            return Ok(&self.buf[rel..self.buf_len]);
        }
        if !self.sticky_small_refill && self.buf_len > 0 && self.pos == buf_end {
            // Sequential advance past the previous window: restore full refill size.
            self.small_refill = false;
        }
        let refill_cap = if self.small_refill {
            ADAPTIVE_SKIP_REFILL_BYTES.max(want).min(self.buf.len())
        } else {
            self.buf.len()
        };
        let to_read = (refill_cap as u64).min(rem) as usize;
        let n = read_some_at(self.file, self.pos, &mut self.buf[..to_read])?;
        self.buf_start = self.pos;
        self.buf_len = n;
        Ok(&self.buf[..n])
    }

    /// Reads exactly `len` bytes at `self.pos` into `dst` (clearing `dst`
    /// first) and advances `self.pos` by `len`.
    pub fn read_exact_into(&mut self, len: usize, dst: &mut Vec<u8>) -> io::Result<()> {
        dst.clear();
        if len == 0 {
            return Ok(());
        }
        if (len as u64) > self.remaining() {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "buffered pread past EOF",
            ));
        }
        let buf_end = self.buf_start.saturating_add(self.buf_len as u64);
        if self.pos >= self.buf_start && self.pos < buf_end {
            let rel = (self.pos - self.buf_start) as usize;
            let avail = (buf_end - self.pos) as usize;
            if len <= avail {
                dst.extend_from_slice(&self.buf[rel..rel + len]);
                self.pos += len as u64;
                return Ok(());
            }
            // Reuse the already-buffered prefix and pread only the unbuffered
            // suffix, avoiding re-reading up to ~16 KiB per MKV keyframe.
            dst.resize(len, 0);
            dst[..avail].copy_from_slice(&self.buf[rel..rel + avail]);
            read_exact_at(self.file, buf_end, &mut dst[avail..])?;
            self.pos += len as u64;
            return Ok(());
        }
        // Large read: read directly into dst with one pread syscall without
        // resetting `small_refill`, so the next header peek stays bounded instead
        // of over-reading 256 KiB of interleaved video blocks.
        dst.resize(len, 0);
        read_exact_at(self.file, self.pos, dst)?;
        self.pos += len as u64;
        Ok(())
    }
}

/// Coalesces a sequence of `(offset, size)` sample extents into batched
/// `pread` calls (merging gaps up to 64 KiB up to a 4 MiB span per syscall)
/// and invokes `on_sample(idx, payload)` for each sample in order.
pub fn read_coalesced_extents<S, F>(
    file: &S,
    extents: &[(u64, u32)],
    scratch: &mut Vec<u8>,
    mut on_sample: F,
) -> io::Result<()>
where
    S: PreadSource + ?Sized,
    F: FnMut(usize, &[u8]) -> io::Result<()>,
{
    let mut i = 0usize;
    while i < extents.len() {
        let (batch_start, first_sz) = extents[i];
        let mut batch_end = batch_start.saturating_add(first_sz as u64);
        let mut j = i + 1;

        while j < extents.len() {
            let (off, sz) = extents[j];
            // Only coalesce forward-ordered extents within the gap & span limits.
            if off < batch_start {
                break;
            }
            let end = off.saturating_add(sz as u64);
            let new_end = batch_end.max(end);
            let gap = off.saturating_sub(batch_end);
            let new_span = new_end.saturating_sub(batch_start);
            if gap > COALESCE_MAX_GAP_BYTES || new_span > COALESCE_MAX_SPAN_BYTES as u64 {
                break;
            }
            batch_end = new_end;
            j += 1;
        }

        let span = (batch_end.saturating_sub(batch_start)) as usize;
        scratch.resize(span, 0);
        if span > 0 {
            read_exact_at(file, batch_start, &mut scratch[..span])?;
        }

        for (k, &(off, sz)) in extents[i..j].iter().enumerate() {
            let rel = (off - batch_start) as usize;
            let end = rel + (sz as usize);
            on_sample(i + k, &scratch[rel..end])?;
        }
        i = j;
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Timestamp rescaling, canonical timescales, language, base64, segments
// ---------------------------------------------------------------------------

pub fn gcd_u64(mut a: u64, mut b: u64) -> u64 {
    while b != 0 {
        let t = a % b;
        a = b;
        b = t;
    }
    a
}

/// Exact integer rational rescale matching FFmpeg's `av_rescale_q`
/// (`AV_ROUND_NEAR_INF`: half-away-from-zero).
pub fn rescale_ticks(val: i64, src_num: u64, src_den: u64, dst_num: u64, dst_den: u64) -> i64 {
    if val == 0 || src_num == 0 || dst_den == 0 {
        return 0;
    }
    let den = (src_den as i128).saturating_mul(dst_num as i128);
    if den <= 0 {
        return 0;
    }
    let scale_num = (src_num as i128).saturating_mul(dst_den as i128);
    let prod = (val as i128).saturating_mul(scale_num);
    let rounded = if prod >= 0 {
        (prod + den / 2) / den
    } else {
        -((-prod + den / 2) / den)
    };
    rounded.clamp(i64::MIN as i128, i64::MAX as i128) as i64
}

/// Deterministic canonical CMAF timescale matching `remux::canonical_track_timescale`
/// for any container stream timebase `(tb_num / tb_den)`.
pub fn canonical_timescale_from_rational(
    is_video: bool,
    codec: Option<Codec>,
    tb_num: u64,
    tb_den: u64,
    sample_rate: u32,
) -> u32 {
    if !is_video {
        if codec == Some(Codec::Opus) {
            return 48_000;
        }
        return if sample_rate > 0 { sample_rate } else { 48_000 };
    }
    if tb_num > 0 && tb_den > 0 {
        let g = gcd_u64(tb_num, tb_den);
        let num = tb_num / g;
        let den = tb_den / g;
        if num == 1 && (1_000..=1_000_000).contains(&den) {
            return den as u32;
        }
    }
    90_000
}

pub fn normalize_lang(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    if lower.is_empty() || lower == "und" {
        String::new()
    } else {
        lower
    }
}

/// Minimal zero-dependency RFC 4648 standard base64 encoder matching Go `encoding/json` `[]byte`.
pub fn encode_base64(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    if input.is_empty() {
        return String::new();
    }
    let mut out = String::with_capacity(input.len().div_ceil(3) * 4);
    let mut i = 0usize;
    while i < input.len() {
        let b0 = input[i] as u32;
        let b1 = if i + 1 < input.len() {
            input[i + 1] as u32
        } else {
            0
        };
        let b2 = if i + 2 < input.len() {
            input[i + 2] as u32
        } else {
            0
        };
        let triple = (b0 << 16) | (b1 << 8) | b2;
        out.push(TABLE[((triple >> 18) & 0x3F) as usize] as char);
        out.push(TABLE[((triple >> 12) & 0x3F) as usize] as char);
        if i + 1 < input.len() {
            out.push(TABLE[((triple >> 6) & 0x3F) as usize] as char);
        } else {
            out.push('=');
        }
        if i + 2 < input.len() {
            out.push(TABLE[(triple & 0x3F) as usize] as char);
        } else {
            out.push('=');
        }
        i += 3;
    }
    out
}

/// Partitions keyframe timestamps into natural-GOP CMAF segments aligned to
/// `grid_ms` (matching Go `internal/kernel/cmaf/types.go:partitionSegments`).
pub fn partition_segments(
    keyframes: &[IndexKeyframe],
    origin_ms: i64,
    duration_ms: i64,
    total_samples: i32,
    grid_ms: i64,
) -> Vec<IndexSegmentSpec> {
    let target = if grid_ms > 0 {
        grid_ms
    } else {
        DEFAULT_GRID_MS
    };
    if keyframes.is_empty() {
        if duration_ms <= origin_ms {
            return Vec::new();
        }
        let mut segs = Vec::new();
        let mut t = origin_ms;
        let mut idx = 0i32;
        while t < duration_ms {
            let end = (t + target).min(duration_ms);
            segs.push(IndexSegmentSpec {
                index: idx,
                start_ms: t,
                end_ms: end,
                keyframe_time_ms: t,
                start_sample: 0,
                end_sample: 0,
                byte_offset: 0,
            });
            t = end;
            idx += 1;
        }
        return segs;
    }

    let mut segs = Vec::new();
    let mut i = 0usize;
    let mut seg_idx = 0i32;
    while i < keyframes.len() {
        let mut j = i + 1;
        while j < keyframes.len() && keyframes[j].time_ms - keyframes[i].time_ms < target {
            j += 1;
        }
        let start_ms = keyframes[i].time_ms;
        let (end_ms, end_sample) = if j < keyframes.len() {
            (keyframes[j].time_ms, keyframes[j].sample_index)
        } else {
            (duration_ms.max(start_ms), total_samples)
        };
        segs.push(IndexSegmentSpec {
            index: seg_idx,
            start_ms,
            end_ms,
            keyframe_time_ms: start_ms,
            start_sample: keyframes[i].sample_index,
            end_sample,
            byte_offset: keyframes[i].offset,
        });
        seg_idx += 1;
        i = j;
    }
    segs
}

// ---------------------------------------------------------------------------
// Coalesced single-write GBRA v1 serializer
// ---------------------------------------------------------------------------

/// Encodes the 32-byte GBRA v1 envelope header.
pub fn encode_gbra_v1_header(
    codec_id: u8,
    channels: u16,
    sample_rate: u32,
    timescale: u32,
    base_decode_time: u64,
    packet_count: u32,
    codec_config_len: u32,
) -> [u8; GBRA_HEADER_SIZE] {
    let sr = if sample_rate > 0 { sample_rate } else { 48_000 };
    let ts = if timescale > 0 { timescale } else { sr };
    let ch = if channels > 0 { channels } else { 2 };

    let mut hdr = [0u8; GBRA_HEADER_SIZE];
    hdr[0..4].copy_from_slice(&GBRA_MAGIC);
    hdr[4] = GBRA_VERSION;
    hdr[5] = codec_id;
    hdr[6..8].copy_from_slice(&ch.to_be_bytes());
    hdr[8..12].copy_from_slice(&sr.to_be_bytes());
    hdr[12..16].copy_from_slice(&ts.to_be_bytes());
    hdr[16..24].copy_from_slice(&base_decode_time.to_be_bytes());
    hdr[24..28].copy_from_slice(&packet_count.to_be_bytes());
    hdr[28..32].copy_from_slice(&codec_config_len.to_be_bytes());
    hdr
}

/// Error returned while appending packets into [`GbraV1Builder`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GbraPushError {
    TooManySamples,
    PacketTooLarge,
    SizeOverflow,
}

/// Summary returned by [`GbraV1Builder::finish_into`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct GbraV1Stats {
    pub bytes_written: u64,
    pub packet_count: u32,
    pub base_decode_time: u64,
}

/// Unified single-pass contiguous GBRA v1 serializer shared across pure-Rust
/// MP4, pure-Rust MKV, and FFmpeg fallback raw-audio remuxers.
///
/// Appends `[dur: u32 BE][len: u32 BE][payload]` directly into one contiguous
/// buffer (back-patching inter-packet durations and the 32-byte header in place)
/// and flushes with ONE `write_all` syscall — zero per-packet `Vec<u8>`
/// allocations and zero double-copy.
pub struct GbraV1Builder {
    codec_id: u8,
    channels: u16,
    sample_rate: u32,
    timescale: u32,
    codec_config_len: u32,
    default_dur: u32,
    buf: Vec<u8>,
    packet_count: u32,
    first_dts: Option<i64>,
    last_dts: i64,
    last_dur_off: Option<usize>,
    last_dur: u32,
}

impl GbraV1Builder {
    pub fn new(
        codec_id: u8,
        channels: u16,
        sample_rate: u32,
        timescale: u32,
        default_dur: u32,
        codec_config: &[u8],
        reserve_payload_bytes: usize,
    ) -> io::Result<Self> {
        if codec_id == GBRA_CODEC_UNKNOWN {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "unsupported GBRA codec id",
            ));
        }
        if codec_config.len() > MAX_GBRA_CODEC_CFG {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "GBRA codec config exceeds limit",
            ));
        }
        let header_plus_cfg = GBRA_HEADER_SIZE
            .checked_add(codec_config.len())
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "GBRA size overflow"))?;
        let cap = header_plus_cfg.saturating_add(reserve_payload_bytes);
        let mut buf = Vec::with_capacity(cap);
        buf.resize(GBRA_HEADER_SIZE, 0);
        if !codec_config.is_empty() {
            buf.extend_from_slice(codec_config);
        }
        Ok(Self {
            codec_id,
            channels,
            sample_rate,
            timescale,
            codec_config_len: codec_config.len() as u32,
            default_dur: if default_dur > 0 { default_dur } else { 1536 },
            buf,
            packet_count: 0,
            first_dts: None,
            last_dts: 0,
            last_dur_off: None,
            last_dur: 0,
        })
    }

    pub fn is_empty(&self) -> bool {
        self.packet_count == 0
    }

    pub fn packet_count(&self) -> u32 {
        self.packet_count
    }

    /// Appends a packet with its track-timescale DTS, back-patching the previous
    /// packet's duration from exact `dts - prev_dts`.
    pub fn push_packet(
        &mut self,
        dts: i64,
        raw_dur: u32,
        data: &[u8],
    ) -> Result<(), GbraPushError> {
        if self.packet_count as usize >= MAX_GBRA_SAMPLES {
            return Err(GbraPushError::TooManySamples);
        }
        if data.len() > MAX_GBRA_PACKET_BYTES {
            return Err(GbraPushError::PacketTooLarge);
        }
        if self
            .buf
            .len()
            .checked_add(8)
            .and_then(|v| v.checked_add(data.len()))
            .is_none()
        {
            return Err(GbraPushError::SizeOverflow);
        }

        if let Some(off) = self.last_dur_off {
            let delta = dts.saturating_sub(self.last_dts);
            let prev_dur = if delta > 0 && delta <= u32::MAX as i64 {
                delta as u32
            } else if self.last_dur > 0 {
                self.last_dur
            } else {
                self.default_dur
            };
            self.buf[off..off + 4].copy_from_slice(&prev_dur.to_be_bytes());
        } else {
            self.first_dts = Some(dts);
        }

        let dur_off = self.buf.len();
        self.buf.extend_from_slice(&raw_dur.to_be_bytes());
        self.buf.extend_from_slice(&(data.len() as u32).to_be_bytes());
        self.buf.extend_from_slice(data);
        self.last_dts = dts;
        self.last_dur_off = Some(dur_off);
        self.last_dur = raw_dur;
        self.packet_count += 1;
        Ok(())
    }

    /// Appends a packet with an already-finalized explicit duration (without DTS back-patching).
    pub fn push_packet_explicit_dur(&mut self, dur: u32, data: &[u8]) -> Result<(), GbraPushError> {
        if self.packet_count as usize >= MAX_GBRA_SAMPLES {
            return Err(GbraPushError::TooManySamples);
        }
        if data.len() > MAX_GBRA_PACKET_BYTES {
            return Err(GbraPushError::PacketTooLarge);
        }
        if self
            .buf
            .len()
            .checked_add(8)
            .and_then(|v| v.checked_add(data.len()))
            .is_none()
        {
            return Err(GbraPushError::SizeOverflow);
        }
        self.buf.extend_from_slice(&dur.to_be_bytes());
        self.buf.extend_from_slice(&(data.len() as u32).to_be_bytes());
        self.buf.extend_from_slice(data);
        self.packet_count += 1;
        Ok(())
    }

    /// Finalizes the last packet's duration (when `push_packet` was used),
    /// writes the 32-byte GBRA v1 header in place, and flushes the entire
    /// envelope to `out` in ONE `write_all` call.
    pub fn finish_into<W: Write>(
        mut self,
        out: &mut W,
        next_dts: Option<i64>,
        explicit_base_dts: Option<u64>,
    ) -> io::Result<GbraV1Stats> {
        if let Some(off) = self.last_dur_off {
            let mut final_dur = self.last_dur;
            if let Some(nd) = next_dts {
                let delta = nd.saturating_sub(self.last_dts);
                if delta > 0 && delta <= u32::MAX as i64 {
                    final_dur = delta as u32;
                }
            }
            if final_dur == 0 {
                final_dur = self.default_dur;
            }
            self.buf[off..off + 4].copy_from_slice(&final_dur.to_be_bytes());
        }

        let base_dts = explicit_base_dts
            .unwrap_or_else(|| self.first_dts.unwrap_or(0).max(0) as u64);
        let hdr = encode_gbra_v1_header(
            self.codec_id,
            self.channels,
            self.sample_rate,
            self.timescale,
            base_dts,
            self.packet_count,
            self.codec_config_len,
        );
        self.buf[0..GBRA_HEADER_SIZE].copy_from_slice(&hdr);

        out.write_all(&self.buf)?;
        out.flush()?;
        Ok(GbraV1Stats {
            bytes_written: self.buf.len() as u64,
            packet_count: self.packet_count,
            base_decode_time: base_dts,
        })
    }
}

/// Serializes a GBRA v1 envelope into a single contiguous buffer and emits it
/// with ONE `write_all` syscall, matching `internal/kernel/cmaf/raw_audio.go`
/// and `web/player/wasm/goby_audio_wasm.c` byte-for-byte.
pub fn write_gbra_v1<W: Write>(
    out: &mut W,
    codec_id: u8,
    channels: u16,
    sample_rate: u32,
    timescale: u32,
    base_decode_time: u64,
    codec_config: &[u8],
    packets: &[(u32, Vec<u8>)],
) -> io::Result<u64> {
    let mut payload_bytes = 0usize;
    for (_, data) in packets {
        payload_bytes = payload_bytes
            .checked_add(8)
            .and_then(|v| v.checked_add(data.len()))
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "GBRA size overflow"))?;
    }
    let mut builder = GbraV1Builder::new(
        codec_id,
        channels,
        sample_rate,
        timescale,
        1536,
        codec_config,
        payload_bytes,
    )?;
    for (dur, data) in packets {
        builder
            .push_packet_explicit_dur(*dur, data)
            .map_err(|e| match e {
                GbraPushError::TooManySamples => {
                    io::Error::new(io::ErrorKind::InvalidInput, "GBRA packet count exceeds limit")
                }
                GbraPushError::PacketTooLarge => {
                    io::Error::new(io::ErrorKind::InvalidData, "GBRA packet exceeds 4 MiB cap")
                }
                GbraPushError::SizeOverflow => {
                    io::Error::new(io::ErrorKind::InvalidData, "GBRA size overflow")
                }
            })?;
    }
    let stats = builder.finish_into(out, None, Some(base_decode_time))?;
    Ok(stats.bytes_written)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::OpenOptions;

    fn fid(ino: u64) -> FileIdentity {
        FileIdentity {
            dev: 1,
            ino,
            size: 1024,
            mtime_sec: 1700000000,
            mtime_nsec: 0,
        }
    }

    #[test]
    fn demux_cache_evicts_lru_by_entry_count() {
        let mut cache = DemuxCache::new(2, 1024 * 1024);
        cache.insert(fid(1), CachedContainer::Unsupported, 100);
        cache.insert(fid(2), CachedContainer::Unsupported, 100);
        // Touch entry 1 so entry 2 becomes LRU.
        assert!(cache.get(&fid(1)).is_some());
        cache.insert(fid(3), CachedContainer::Unsupported, 100);

        assert_eq!(cache.len(), 2);
        assert!(cache.get(&fid(1)).is_some());
        assert!(cache.get(&fid(2)).is_none());
        assert!(cache.get(&fid(3)).is_some());
    }

    #[test]
    fn demux_cache_evicts_lru_by_byte_budget() {
        let mut cache = DemuxCache::new(16, 1000);
        cache.insert(fid(1), CachedContainer::Unsupported, 400);
        cache.insert(fid(2), CachedContainer::Unsupported, 400);
        assert_eq!(cache.total_bytes(), 800);

        // Touch 1 so 2 is evicted when 3 (400B) is inserted.
        assert!(cache.get(&fid(1)).is_some());
        cache.insert(fid(3), CachedContainer::Unsupported, 400);
        assert_eq!(cache.len(), 2);
        assert_eq!(cache.total_bytes(), 800);
        assert!(cache.get(&fid(2)).is_none());
        assert!(cache.get(&fid(1)).is_some());
        assert!(cache.get(&fid(3)).is_some());

        // Oversized entry (> max_bytes) is skipped without evicting existing entries.
        cache.insert(fid(4), CachedContainer::Unsupported, 2000);
        assert!(cache.get(&fid(4)).is_none());
        assert_eq!(cache.len(), 2);
    }

    #[test]
    fn write_gbra_v1_coalesces_into_single_write_call() {
        struct CountingWriter {
            buf: Vec<u8>,
            writes: usize,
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

        let mut cw = CountingWriter {
            buf: Vec::new(),
            writes: 0,
        };
        let pkts = vec![
            (1536, vec![0x0B, 0x77, 1, 2]),
            (1536, vec![0x0B, 0x77, 3, 4, 5]),
            (1536, vec![0x0B, 0x77, 6, 7, 8, 9]),
        ];
        let written = write_gbra_v1(
            &mut cw,
            GBRA_CODEC_AC3,
            6,
            48_000,
            48_000,
            0,
            &[0xAA, 0xBB],
            &pkts,
        )
        .unwrap();
        assert_eq!(cw.writes, 1, "write_gbra_v1 must issue exactly 1 write syscall");
        assert_eq!(written as usize, cw.buf.len());
        assert_eq!(&cw.buf[0..4], b"GBRA");
        assert_eq!(cw.buf[5], GBRA_CODEC_AC3);
    }

    #[test]
    fn coalesced_read_extents_and_buffered_pread_match_file_bytes() {
        let tmp = std::env::temp_dir().join(format!(
            "goby-demux-cache-pread-{}.bin",
            std::process::id()
        ));
        let data: Vec<u8> = (0..200_000u32).map(|i| (i % 251) as u8).collect();
        std::fs::write(&tmp, &data).unwrap();
        let file = OpenOptions::new().read(true).open(&tmp).unwrap();
        let _ = std::fs::remove_file(&tmp);

        // Coalesced extents: two nearby + one far apart (> 64 KiB gap).
        let extents = [(10u64, 50u32), (100, 40), (150_000, 64)];
        let mut scratch = Vec::new();
        let mut got = Vec::new();
        read_coalesced_extents(&file, &extents, &mut scratch, |idx, slice| {
            got.push((idx, slice.to_vec()));
            Ok(())
        })
        .unwrap();
        assert_eq!(got.len(), 3);
        assert_eq!(got[0], (0, data[10..60].to_vec()));
        assert_eq!(got[1], (1, data[100..140].to_vec()));
        assert_eq!(got[2], (2, data[150_000..150_064].to_vec()));

        // BufferedPread across window boundaries and skips.
        let mut bp = BufferedPread::new(&file, data.len() as u64, 0, 4096);
        assert_eq!(&bp.peek(8).unwrap()[..8], &data[0..8]);
        bp.skip(100_000);
        let mut chunk = Vec::new();
        bp.read_exact_into(128, &mut chunk).unwrap();
        assert_eq!(chunk, data[100_000..100_128]);
        assert_eq!(bp.pos(), 100_128);
    }

    #[test]
    fn rescale_and_canonical_timescale_match_ffmpeg() {
        // MKV default TimecodeScale = 1_000_000 ns -> 1/1000 -> canonical 1000.
        assert_eq!(
            canonical_timescale_from_rational(true, Some(Codec::H264), 1_000_000, 1_000_000_000, 0),
            1_000
        );
        // MP4 24000 -> canonical 24000; 600 -> fallback 90000.
        assert_eq!(
            canonical_timescale_from_rational(true, Some(Codec::Hevc), 1, 24_000, 0),
            24_000
        );
        assert_eq!(
            canonical_timescale_from_rational(true, Some(Codec::H264), 1, 600, 0),
            90_000
        );
        // Opus audio always 48000.
        assert_eq!(
            canonical_timescale_from_rational(false, Some(Codec::Opus), 1, 1_000, 44_100),
            48_000
        );
        // Rounding half-away-from-zero.
        assert_eq!(rescale_ticks(1, 1, 2, 1, 1), 1);
        assert_eq!(rescale_ticks(-1, 1, 2, 1, 1), -1);
        assert_eq!(rescale_ticks(1001, 1, 24_000, 1, 1_000), 42);
    }

    #[test]
    fn demux_cache_single_flight_runs_parse_once_across_racing_threads() {
        use std::sync::atomic::{AtomicUsize, Ordering};
        use std::sync::Barrier;
        use std::time::Duration;

        let cache = Arc::new(Mutex::new(DemuxCache::new(16, 1024 * 1024)));
        let key = fid(777);
        let threads = 8usize;
        let barrier = Arc::new(Barrier::new(threads));
        let parse_calls = Arc::new(AtomicUsize::new(0));

        let mut handles = Vec::with_capacity(threads);
        for _ in 0..threads {
            let c = Arc::clone(&cache);
            let b = Arc::clone(&barrier);
            let calls = Arc::clone(&parse_calls);
            handles.push(std::thread::spawn(move || {
                b.wait();
                DemuxCache::get_or_parse_with(&c, key, || {
                    calls.fetch_add(1, Ordering::SeqCst);
                    // Hold parse briefly so all peers race into the in_flight wait path.
                    std::thread::sleep(Duration::from_millis(20));
                    (CachedContainer::Unsupported, 128)
                })
            }));
        }

        for h in handles {
            let res = h.join().expect("racing thread panicked");
            assert!(matches!(res, CachedContainer::Unsupported));
        }
        assert_eq!(
            parse_calls.load(Ordering::SeqCst),
            1,
            "single-flight DemuxCache must execute parse closure exactly once across N racing threads"
        );
        let guard = cache.lock().unwrap();
        assert_eq!(guard.len(), 1);
        assert!(guard.in_flight.is_empty());
    }

    #[test]
    fn gbra_v1_builder_backpatches_durations_and_emits_single_write() {
        let mut builder = GbraV1Builder::new(
            GBRA_CODEC_EAC3,
            8,
            48_000,
            48_000,
            1536,
            &[0x11, 0x22],
            64,
        )
        .unwrap();
        builder.push_packet(48_000, 0, &[0x0B, 0x77, 1]).unwrap();
        builder.push_packet(49_536, 0, &[0x0B, 0x77, 2, 3]).unwrap();
        let mut out = Vec::new();
        let stats = builder.finish_into(&mut out, Some(51_072), None).unwrap();
        assert_eq!(stats.packet_count, 2);
        assert_eq!(stats.base_decode_time, 48_000);
        assert_eq!(stats.bytes_written as usize, out.len());
        assert_eq!(&out[0..4], b"GBRA");
        assert_eq!(u32::from_be_bytes([out[24], out[25], out[26], out[27]]), 2);
        assert_eq!(u32::from_be_bytes([out[28], out[29], out[30], out[31]]), 2);
        assert_eq!(&out[32..34], &[0x11, 0x22]);
        // Packet 0 back-patched to 49536 - 48000 = 1536
        assert_eq!(u32::from_be_bytes([out[34], out[35], out[36], out[37]]), 1536);
        assert_eq!(u32::from_be_bytes([out[38], out[39], out[40], out[41]]), 3);
        // Packet 1 back-patched to next_dts (51072) - 49536 = 1536
        assert_eq!(u32::from_be_bytes([out[45], out[46], out[47], out[48]]), 1536);
        assert_eq!(u32::from_be_bytes([out[49], out[50], out[51], out[52]]), 4);
    }

    #[test]
    fn demux_cache_evicts_expired_entries_and_updates_total_bytes() {
        let mut cache = DemuxCache::new(16, 1024 * 1024);
        let k1 = fid(101);
        let k2 = fid(102);
        cache.insert(k1, CachedContainer::Unsupported, 500);
        cache.insert(k2, CachedContainer::Unsupported, 200);
        assert_eq!(cache.total_bytes(), 700);

        // Age k2 past the TTL while keeping k1 fresh.
        let now = Instant::now();
        cache.entries.get_mut(&k1).unwrap().last_used = now;
        cache.entries.get_mut(&k2).unwrap().last_used =
            now.checked_sub(Duration::from_secs(600)).unwrap_or(now);

        let evicted = cache.evict_expired_at(now, Duration::from_secs(300));
        assert_eq!(evicted, 1);
        assert_eq!(cache.len(), 1);
        assert_eq!(cache.total_bytes(), 500);
        assert!(cache.entries.contains_key(&k1));
        assert!(!cache.entries.contains_key(&k2));
    }

    #[test]
    fn buffered_pread_uses_8k_refill_after_skip_and_restores_full_window_on_sequential_read() {
        let tmp = std::env::temp_dir().join(format!(
            "goby-demux-cache-adaptive-pread-{}.bin",
            std::process::id()
        ));
        let data: Vec<u8> = (0..512_000u32).map(|i| (i % 251) as u8).collect();
        std::fs::write(&tmp, &data).unwrap();
        let file = OpenOptions::new().read(true).open(&tmp).unwrap();
        let _ = std::fs::remove_file(&tmp);

        let mut bp = BufferedPread::new(&file, data.len() as u64, 0, 64 * 1024);
        // 1. Initial sequential peek fills the full 64 KiB buffer.
        assert_eq!(&bp.peek(12).unwrap()[..12], &data[0..12]);
        assert_eq!(bp.last_buf_len(), 64 * 1024);

        // 2. Jumping past buf_end (simulating skipping a 200 KiB video block) drops refill to 8 KiB.
        bp.seek_to(200_000);
        assert_eq!(&bp.peek(12).unwrap()[..12], &data[200_000..200_012]);
        assert_eq!(bp.last_buf_len(), ADAPTIVE_SKIP_REFILL_BYTES);

        // 3. Another large skip stays in 8 KiB adaptive mode.
        bp.skip(100_000);
        assert_eq!(&bp.peek(12).unwrap()[..12], &data[300_000..300_012]);
        assert_eq!(bp.last_buf_len(), ADAPTIVE_SKIP_REFILL_BYTES);

        // 4. Sequential advance to buf_end (or reading a target block) restores full 64 KiB refill.
        bp.skip(ADAPTIVE_SKIP_REFILL_BYTES as u64);
        assert_eq!(
            &bp.peek(12).unwrap()[..12],
            &data[300_000 + ADAPTIVE_SKIP_REFILL_BYTES..300_012 + ADAPTIVE_SKIP_REFILL_BYTES]
        );
        assert_eq!(bp.last_buf_len(), 64 * 1024);

        // 5. Direct large read_exact_into after skip (e.g. 40 KiB FLAC frame) must NOT
        //    reset small_refill back to 64 KiB on the next header peek.
        bp.seek_to(400_000);
        let mut audio_pkt = Vec::new();
        bp.read_exact_into(40_000, &mut audio_pkt).unwrap();
        assert_eq!(audio_pkt.as_slice(), &data[400_000..440_000]);
        assert_eq!(&bp.peek(12).unwrap()[..12], &data[440_000..440_012]);
        assert_eq!(bp.last_buf_len(), ADAPTIVE_SKIP_REFILL_BYTES);

        // 6. Sticky small-refill mode stays capped at 8 KiB even across sequential refills.
        let mut sticky = BufferedPread::new(&file, data.len() as u64, 0, 64 * 1024)
            .with_sticky_small_refill();
        assert_eq!(&sticky.peek(12).unwrap()[..12], &data[0..12]);
        assert_eq!(sticky.last_buf_len(), ADAPTIVE_SKIP_REFILL_BYTES);
        sticky.skip(ADAPTIVE_SKIP_REFILL_BYTES as u64);
        assert_eq!(
            &sticky.peek(12).unwrap()[..12],
            &data[ADAPTIVE_SKIP_REFILL_BYTES..ADAPTIVE_SKIP_REFILL_BYTES + 12]
        );
        assert_eq!(sticky.last_buf_len(), ADAPTIVE_SKIP_REFILL_BYTES);
    }

    #[test]
    fn buffered_pread_read_exact_into_reuses_buffered_prefix() {
        use std::sync::Mutex;

        struct RecordingSource {
            data: Vec<u8>,
            reads: Mutex<Vec<(u64, usize)>>,
        }
        impl PreadSource for RecordingSource {
            fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> io::Result<usize> {
                let start = (offset as usize).min(self.data.len());
                let n = buf.len().min(self.data.len() - start);
                buf[..n].copy_from_slice(&self.data[start..start + n]);
                self.reads.lock().unwrap().push((offset, n));
                Ok(n)
            }
        }

        let data: Vec<u8> = (0..128_000u32).map(|i| ((i * 29 + 11) & 0xff) as u8).collect();
        let src = RecordingSource {
            data: data.clone(),
            reads: Mutex::new(Vec::new()),
        };

        // Emulate analyze_video MKV keyframe sampling: 16 KiB buffer refills at
        // offset 1000, peek + skip 64-byte header, then read a 50 KiB keyframe.
        let mut bp = BufferedPread::new(&src, data.len() as u64, 1000, 16 * 1024);
        assert_eq!(&bp.peek(64).unwrap()[..64], &data[1000..1064]);
        bp.skip(64);
        let mut frame = Vec::new();
        bp.read_exact_into(50_000, &mut frame).unwrap();
        assert_eq!(frame.as_slice(), &data[1064..51_064]);

        let reads = src.reads.lock().unwrap().clone();
        assert_eq!(
            reads,
            vec![(1000, 16 * 1024), (1000 + 16 * 1024, 50_000 - (16 * 1024 - 64))],
            "read_exact_into must reuse buffered prefix and pread only the remaining suffix"
        );
    }
}
