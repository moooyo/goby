//! Unified 32-byte big-endian `mediaframe.v1` producer and zero-copy pure-Rust
//! ISO-BMFF / CMAF fragment writer for `goby-media-worker`.
//!
//! Matches `internal/kernel/mediaframe` byte-for-byte:
//!   Bytes  0..2  : magic ("GF" = 0x47, 0x46)
//!   Byte   2     : (version << 4) | frame_type   (version = 1)
//!   Byte   3     : flags (IDR=0x01, DISCONT=0x02, CACHED=0x04, FINAL_PART=0x08, AUDIO=0x10, VIDEO=0x20, ARENA_OFFSET=0x40)
//!   Bytes  4..8  : stream_epoch (u32 BE)
//!   Bytes  8..12 : seg_index    (u32 BE)
//!   Bytes 12..14 : part_index   (u16 BE)
//!   Bytes 14..16 : reserved     (u16 BE, 0 in v1)
//!   Bytes 16..24 : start_us     (i64 BE)
//!   Bytes 24..28 : duration_us  (u32 BE)
//!   Bytes 28..32 : payload_len  (u32 BE)

#![forbid(unsafe_code)]

mod box_writer;
mod codec;

use std::fs::File;
use std::io::{self, IoSlice, Write};
use std::sync::Arc;

use goby_helper_wire::CancelState;

use crate::box_writer::BoxWriter;
pub use crate::codec::{
    build_init_segment, build_init_segment_with_fallback, find_annexb_start_code,
    strip_emulation_prevention, BitReader, Codec, TrackConfig, VideoColorInfo,
};
use crate::codec::{normalize_sample_into, write_init_segment, PreparedCodecBox};

pub const HEADER_SIZE: usize = 32;
pub const VERSION_1: u8 = 1;
pub const MAGIC: [u8; 2] = *b"GF";

/// Sentinel indicating an unset timestamp (matches FFmpeg `AV_NOPTS_VALUE`).
pub const NOPTS: i64 = i64::MIN;

/// Matches Go StreamSplitter's 20ms lip-sync deadband before rebasing fragment tfdt.
const TIMESTAMP_REBASE_DEADBAND_US: i64 = 20_000;

/// Canonical per-segment `mfhd.sequence_number` stride for chunked deterministic-grid
/// CMAF streams (`seg_index * 1024 + 1 + part_index`), guaranteeing identical strictly
/// monotonic fragment sequence numbers across sequential and random-seek transcodes
/// even for long natural GOPs (>32s / >64 parts).
pub const CHUNKED_SEQUENCE_STRIDE: u32 = 1024;

pub const NO_SEGMENT: u32 = 0xFFFF_FFFF;
pub const NO_PART: u16 = 0xFFFF;

pub const TYPE_INIT: u8 = 0x1;
pub const TYPE_PART: u8 = 0x2;
pub const TYPE_SEG_DONE: u8 = 0x3;
pub const TYPE_EOS: u8 = 0x4;

pub const FLAG_IDR: u8 = 0x01;
pub const FLAG_FINAL_PART: u8 = 0x08;
pub const FLAG_AUDIO: u8 = 0x10;
pub const FLAG_VIDEO: u8 = 0x20;
pub const FLAG_ARENA_OFFSET: u8 = 0x40;

// ISO/IEC 14496-12 Section 8.8.7 `tfhd` flags.
const TFHD_FLAG_DEFAULT_SAMPLE_FLAGS_PRESENT: u32 = 0x00_0020;
const TFHD_FLAG_DEFAULT_BASE_IS_MOOF: u32 = 0x02_0000;

// ISO/IEC 14496-12 Section 8.8.8 `trun` flags.
const TRUN_FLAG_DATA_OFFSET_PRESENT: u32 = 0x00_0001;
const TRUN_FLAG_FIRST_SAMPLE_FLAGS_PRESENT: u32 = 0x00_0004;
const TRUN_FLAG_SAMPLE_DURATION_PRESENT: u32 = 0x00_0100;
const TRUN_FLAG_SAMPLE_SIZE_PRESENT: u32 = 0x00_0200;
const TRUN_FLAG_SAMPLE_FLAGS_PRESENT: u32 = 0x00_0400;
const TRUN_FLAG_SAMPLE_CTO_PRESENT: u32 = 0x00_0800;

// ISO/IEC 14496-12 Section 8.8.3.1 `sample_flags`.
const SAMPLE_FLAG_SYNC: u32 = 0x0200_0000;
const SAMPLE_FLAG_NON_SYNC: u32 = 0x0101_0000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Header {
    pub frame_type: u8,
    pub flags: u8,
    pub stream_epoch: u32,
    pub seg_index: u32,
    pub part_index: u16,
    pub start_us: i64,
    pub duration_us: u32,
    pub payload_len: u32,
}

impl Header {
    pub fn encode(&self) -> [u8; HEADER_SIZE] {
        let mut dst = [0u8; HEADER_SIZE];
        dst[0] = MAGIC[0];
        dst[1] = MAGIC[1];
        dst[2] = (VERSION_1 << 4) | (self.frame_type & 0x0F);
        dst[3] = self.flags;
        dst[4..8].copy_from_slice(&self.stream_epoch.to_be_bytes());
        dst[8..12].copy_from_slice(&self.seg_index.to_be_bytes());
        dst[12..14].copy_from_slice(&self.part_index.to_be_bytes());
        dst[14..16].copy_from_slice(&0u16.to_be_bytes());
        dst[16..24].copy_from_slice(&self.start_us.to_be_bytes());
        dst[24..28].copy_from_slice(&self.duration_us.to_be_bytes());
        dst[28..32].copy_from_slice(&self.payload_len.to_be_bytes());
        dst
    }
}

#[derive(Debug, Clone)]
pub struct MediaFrameConfig {
    pub stream_epoch: u32,
    pub grid_duration_ms: i64,
    pub anchor_start_ms: i64,
    pub start_sequence: u32,
    pub start_segment: u32,
    pub schedule: Vec<goby_helper_wire::SegmentWindow>,
    pub track_flags: u8, // FLAG_VIDEO or FLAG_AUDIO
}

/// Encoded access unit passed directly from `libavcodec` into `CmafWriter`.
#[derive(Debug, Clone, Copy)]
pub struct SampleInput<'a> {
    /// Decode timestamp in track timescale ticks, or `NOPTS` to fall back to `pts`.
    pub dts: i64,
    /// Presentation timestamp in track timescale ticks, or `NOPTS` to fall back to `dts`.
    pub pts: i64,
    /// Duration in track timescale ticks (`0` -> computed from the next sample's DTS).
    pub duration: u32,
    /// True if this sample is an IDR / random-access sync sample (ignored for audio,
    /// where every frame is a sync sample).
    pub is_keyframe: bool,
    /// Raw encoded packet bytes.
    pub data: &'a [u8],
}

#[derive(Debug, Clone, Copy)]
struct BufferedSample {
    dts: i64,
    duration: u32,
    size: u32,
    cts_offset: i32,
    is_sync: bool,
}

/// Shared per-track CMAF fragment accumulator handling sample payload
/// normalization, monotonic DTS enforcement, one-time negative-DTS shifting,
/// duration back-patching, and ISO-BMFF `moof` serialization for both
/// `CmafWriter` and `StandaloneSegmentWriter`.
struct TrackState {
    cfg: TrackConfig,
    prepared: Option<PreparedCodecBox>,
    samples: Vec<BufferedSample>,
    mdat_buf: Vec<u8>,
    neg_ts_shift: i64,
    neg_ts_locked: bool,
    last_dts: Option<i64>,
    last_duration: u32,
    rebase_delta_ticks: i128,
}

impl TrackState {
    fn new(cfg: TrackConfig) -> Self {
        let prepared = PreparedCodecBox::from_track_config(&cfg);
        let default_dur = cfg.default_sample_duration;
        let mdat_cap = if cfg.codec.is_video() {
            256 * 1024
        } else {
            32 * 1024
        };
        Self {
            cfg,
            prepared,
            samples: Vec::with_capacity(64),
            mdat_buf: Vec::with_capacity(mdat_cap),
            neg_ts_shift: 0,
            neg_ts_locked: false,
            last_dts: None,
            last_duration: default_dur,
            rebase_delta_ticks: 0,
        }
    }

    fn effective_default_duration(&self) -> u32 {
        if self.last_duration > 0 {
            self.last_duration
        } else if self.cfg.default_sample_duration > 0 {
            self.cfg.default_sample_duration
        } else {
            1
        }
    }

    /// Lazily extracts codec configuration from the first non-empty packet if
    /// the encoder/demuxer left extradata empty at open time.
    fn ensure_prepared(&mut self, sample_data: &[u8]) {
        if self.prepared.is_none() && !sample_data.is_empty() {
            if let Some(prep) = PreparedCodecBox::from_raw(&self.cfg, sample_data) {
                self.prepared = Some(prep);
            }
        }
    }

    /// Normalizes and appends one encoded sample into the reusable fragment
    /// buffer, enforcing monotonic DTS and back-patching the previous sample's
    /// duration.
    fn push_sample(
        &mut self,
        sample: SampleInput<'_>,
        max_box_bytes: Option<usize>,
    ) -> Result<(), String> {
        self.ensure_prepared(sample.data);

        let src_nal_len = self
            .prepared
            .as_ref()
            .map(|p| p.src_nal_len_size)
            .unwrap_or(0);
        let mdat_start = self.mdat_buf.len();
        let written = normalize_sample_into(
            self.cfg.codec,
            src_nal_len,
            sample.data,
            &mut self.mdat_buf,
        );
        // Skip packets whose normalized payload is empty (e.g. standalone HEVC
        // VPS/SPS/PPS or AV1 temporal-delimiter packets stripped in-band) so
        // trun never emits 0-byte samples.
        if written == 0 {
            return Ok(());
        }
        if let Some(cap) = max_box_bytes {
            if 8usize.saturating_add(written) > cap {
                self.mdat_buf.truncate(mdat_start);
                return Err(format!(
                    "CMAF sample ({} bytes) exceeds max box cap ({})",
                    written, cap
                ));
            }
        }
        let size = u32::try_from(written).map_err(|_| "CMAF sample size exceeds u32".to_string())?;

        let (mut dts, mut pts) = match (sample.dts != NOPTS, sample.pts != NOPTS) {
            (true, true) => (sample.dts, sample.pts),
            (true, false) => (sample.dts, sample.dts),
            (false, true) => (sample.pts, sample.pts),
            (false, false) => {
                let synth = match self.last_dts {
                    Some(prev) => prev.saturating_add(self.effective_default_duration() as i64),
                    None => 0,
                };
                (synth, synth)
            }
        };

        if self.neg_ts_locked {
            if self.neg_ts_shift > 0 {
                dts = dts.saturating_add(self.neg_ts_shift);
                pts = pts.saturating_add(self.neg_ts_shift);
            }
            if dts < 0 {
                let bump = -dts;
                dts = 0;
                pts = pts.saturating_add(bump);
            }
        }

        // Guarantee strictly monotonic DTS within the track.
        if let Some(prev_dts) = self.last_dts {
            if dts <= prev_dts {
                dts = prev_dts.saturating_add(1);
            }
        }
        self.last_dts = Some(dts);

        // Back-patch the preceding buffered sample's duration so consecutive
        // samples sum to the exact DTS delta with zero rounding gap.
        if let Some(prev) = self.samples.last_mut() {
            let delta = dts.saturating_sub(prev.dts);
            if delta > 0 && delta <= u32::MAX as i64 {
                prev.duration = delta as u32;
                self.last_duration = delta as u32;
            }
        }

        let cts_offset = pts
            .saturating_sub(dts)
            .clamp(i32::MIN as i64, i32::MAX as i64) as i32;
        if sample.duration > 0 {
            self.last_duration = sample.duration;
        }
        let is_sync = if self.cfg.codec.is_video() {
            sample.is_keyframe
        } else {
            true
        };

        self.samples.push(BufferedSample {
            dts,
            duration: sample.duration,
            size,
            cts_offset,
            is_sync,
        });
        Ok(())
    }

    /// Locks one-time negative-DTS shift (if B-frame reordering or audio
    /// priming emitted `dts < 0`) and finalizes the last buffered sample's
    /// duration from `next_dts` or the effective default duration.
    fn finalize_buffered_timing(&mut self, next_dts: Option<i64>) {
        if !self.neg_ts_locked {
            self.neg_ts_locked = true;
            if let Some(min_dts) = self.samples.iter().map(|s| s.dts).min() {
                if min_dts < 0 {
                    let shift = min_dts.saturating_neg();
                    self.neg_ts_shift = shift;
                    for s in &mut self.samples {
                        s.dts = s.dts.saturating_add(shift);
                    }
                    if let Some(ref mut ld) = self.last_dts {
                        *ld = ld.saturating_add(shift);
                    }
                }
            }
        }

        let fallback_dur = self.effective_default_duration();
        let shifted_next = next_dts.map(|nd| nd.saturating_add(self.neg_ts_shift));
        if let Some(last) = self.samples.last_mut() {
            if let Some(nd) = shifted_next {
                let delta = nd.saturating_sub(last.dts);
                if delta > 0 && delta <= u32::MAX as i64 {
                    last.duration = delta as u32;
                }
            }
            if last.duration == 0 {
                last.duration = fallback_dur;
            }
            self.last_duration = last.duration;
        }
    }

    fn base_decode_time(&self) -> u64 {
        let raw_base = self.samples[0].dts.max(0) as i128;
        (raw_base + self.rebase_delta_ticks).clamp(0, u64::MAX as i128) as u64
    }

    fn buffered_duration_ticks(&self) -> u64 {
        self.samples
            .iter()
            .fold(0u64, |acc, s| acc.saturating_add(s.duration as u64))
    }

    fn mdat_box_size(&self, max_box_bytes: Option<usize>) -> io::Result<u32> {
        let mdat_box_size =
            u32::try_from(8usize.checked_add(self.mdat_buf.len()).ok_or_else(|| {
                io::Error::new(io::ErrorKind::InvalidData, "CMAF mdat box size overflow")
            })?)
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "CMAF mdat exceeds 4 GiB"))?;
        if let Some(cap) = max_box_bytes {
            if (mdat_box_size as usize) > cap {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    format!(
                        "CMAF mdat box ({} bytes) exceeds max box cap ({})",
                        mdat_box_size, cap
                    ),
                ));
            }
        }
        Ok(mdat_box_size)
    }

    /// Serializes `moof` (`mfhd` + `traf` -> `tfhd` + `tfdt` v1 + `trun`) into
    /// `w` with exact `base_dts` and back-patched `trun.data_offset`.
    fn write_moof_into(&self, w: &mut BoxWriter<'_>, seq: u32, base_dts: u64) -> io::Result<()> {
        let moof_start = w.begin_box(b"moof");

        let mfhd = w.begin_full_box(b"mfhd", 0, 0);
        w.u32(seq);
        w.end_box(mfhd);

        let is_video = self.cfg.codec.is_video();
        let samples = &self.samples;
        let first_is_sync = samples[0].is_sync;
        let has_later_sync = samples[1..].iter().any(|s| s.is_sync);
        let has_cto = samples.iter().any(|s| s.cts_offset != 0);
        let has_neg_cto = samples.iter().any(|s| s.cts_offset < 0);

        let traf = w.begin_box(b"traf");

        // tfhd: default-base-is-moof | default-sample-flags-present
        let tfhd = w.begin_full_box(
            b"tfhd",
            0,
            TFHD_FLAG_DEFAULT_BASE_IS_MOOF | TFHD_FLAG_DEFAULT_SAMPLE_FLAGS_PRESENT,
        );
        w.u32(self.cfg.track_id);
        w.u32(if is_video {
            SAMPLE_FLAG_NON_SYNC
        } else {
            SAMPLE_FLAG_SYNC
        });
        w.end_box(tfhd);

        // tfdt v1 (64-bit baseMediaDecodeTime)
        let tfdt = w.begin_full_box(b"tfdt", 1, 0);
        w.u64(base_dts);
        w.end_box(tfdt);

        let mut trun_flags = TRUN_FLAG_DATA_OFFSET_PRESENT
            | TRUN_FLAG_SAMPLE_DURATION_PRESENT
            | TRUN_FLAG_SAMPLE_SIZE_PRESENT;
        let mut use_first_flags = false;
        let mut use_per_sample_flags = false;
        if is_video {
            if has_later_sync {
                trun_flags |= TRUN_FLAG_SAMPLE_FLAGS_PRESENT;
                use_per_sample_flags = true;
            } else if first_is_sync {
                trun_flags |= TRUN_FLAG_FIRST_SAMPLE_FLAGS_PRESENT;
                use_first_flags = true;
            }
        }
        if has_cto {
            trun_flags |= TRUN_FLAG_SAMPLE_CTO_PRESENT;
        }
        let trun_version = if has_neg_cto { 1u8 } else { 0u8 };

        let trun = w.begin_full_box(b"trun", trun_version, trun_flags);
        w.u32(samples.len() as u32);
        let doff_pos = w.len();
        w.i32(0); // patched once moof_size is finalized
        if use_first_flags {
            w.u32(SAMPLE_FLAG_SYNC);
        }
        for s in samples {
            w.u32(s.duration);
            w.u32(s.size);
            if use_per_sample_flags {
                w.u32(if s.is_sync {
                    SAMPLE_FLAG_SYNC
                } else {
                    SAMPLE_FLAG_NON_SYNC
                });
            }
            if has_cto {
                if trun_version == 1 {
                    w.i32(s.cts_offset);
                } else {
                    w.u32(s.cts_offset as u32);
                }
            }
        }
        w.end_box(trun);
        w.end_box(traf);
        w.end_box(moof_start);

        let moof_size = w.len() - moof_start;
        let data_off = i32::try_from(moof_size + 8).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidData, "trun data_offset exceeds i32")
        })?;
        w.patch_i32_at(doff_pos, data_off);
        Ok(())
    }

    /// Clears buffered samples and payload bytes while retaining heap capacity.
    fn clear_fragment(&mut self) {
        self.samples.clear();
        self.mdat_buf.clear();
    }
}

/// Pure-Rust zero-copy single-track CMAF fragment builder and `mediaframe.v1` producer.
///
/// Builds ISO-BMFF `ftyp`+`moov` init segments and `moof`+`mdat` media fragments
/// directly from encoded packets with canonical seek-anchor `tfdt` rebasing and
/// monotonic `mfhd.sequence_number` assignment, writing fragments via vectored
/// I/O straight into the shared `ArenaFile` FD (or inline `out` pipe) with zero
/// `libavformat` muxing, zero post-hoc box re-parsing, and zero full-`mdat`
/// `.to_vec()` allocations.
pub struct CmafWriter {
    cfg: MediaFrameConfig,
    arena: Option<File>,
    arena_offset: u64,
    track: Option<TrackState>,
    init_emitted: bool,
    /// Reusable serialization buffer for `ftyp`+`moov` and `moof` headers.
    box_buf: Vec<u8>,
    anchor_us: i64,
    rebase_decided: bool,
    next_seq: u32,
    last_emitted_seq: u32,
    last_grid_segment: Option<u32>,
    current_seg: Option<u32>,
    current_seg_start_us: i64,
    current_seg_dur_us: u64,
    next_part_index: u16,
    finished: bool,
}

impl CmafWriter {
    pub fn new(cfg: MediaFrameConfig) -> Self {
        Self::with_arena(cfg, None)
    }

    pub fn with_arena(cfg: MediaFrameConfig, arena: Option<File>) -> Self {
        let anchor_ms = if cfg.anchor_start_ms > 0 {
            cfg.anchor_start_ms
        } else if let Some(first) = cfg.schedule.first() {
            first.start_ms.max(0)
        } else {
            0
        };
        let next_seq = cfg.start_sequence.max(1);
        Self {
            cfg,
            arena,
            arena_offset: 0,
            track: None,
            init_emitted: false,
            box_buf: Vec::with_capacity(8 * 1024),
            anchor_us: anchor_ms.saturating_mul(1000),
            rebase_decided: false,
            next_seq,
            last_emitted_seq: 0,
            last_grid_segment: None,
            current_seg: None,
            current_seg_start_us: 0,
            current_seg_dur_us: 0,
            next_part_index: 0,
            finished: false,
        }
    }

    /// Registers the single video or audio track before emitting the init segment.
    pub fn set_track(&mut self, mut cfg: TrackConfig) -> Result<(), String> {
        if self.init_emitted {
            return Err("cannot set CMAF track after init segment has been emitted".to_string());
        }
        if self.track.is_some() {
            return Err("CMAF writer supports only a single track".to_string());
        }
        if cfg.timescale == 0 {
            return Err("CMAF track timescale must be > 0".to_string());
        }
        if cfg.track_id == 0 {
            cfg.track_id = 1;
        }
        self.track = Some(TrackState::new(cfg));
        Ok(())
    }

    /// Returns true if the registered track has its codec configuration ready.
    pub fn init_ready(&self) -> bool {
        self.track
            .as_ref()
            .map(|t| t.prepared.is_some())
            .unwrap_or(false)
    }

    /// Returns true if the `TYPE_INIT` frame has already been written.
    pub fn init_emitted(&self) -> bool {
        self.init_emitted
    }

    /// Returns true if the registered track currently holds unflushed samples.
    pub fn has_buffered_samples(&self) -> bool {
        self.track
            .as_ref()
            .map(|t| !t.samples.is_empty())
            .unwrap_or(false)
    }

    /// Emits `TYPE_INIT` (`ftyp` + `moov`) immediately if the track has a ready
    /// codec config. If it relies on lazy extradata from its first keyframe
    /// packet, this is a no-op and `flush_fragment` emits `TYPE_INIT` right before
    /// the first `TYPE_PART`.
    pub fn emit_init<W: Write>(&mut self, out: &mut W) -> io::Result<()> {
        if self.init_emitted || !self.init_ready() {
            return Ok(());
        }
        self.emit_init_now(out)
    }

    fn emit_init_now<W: Write>(&mut self, out: &mut W) -> io::Result<()> {
        let Some(ref track) = self.track else {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "cannot build CMAF init segment without a registered track",
            ));
        };
        let Some(ref prepared) = track.prepared else {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!(
                    "CMAF track {} ({:?}) missing codec configuration for init segment",
                    track.cfg.track_id, track.cfg.codec
                ),
            ));
        };
        write_init_segment(&track.cfg, prepared, &mut self.box_buf)
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;

        let hdr = Header {
            frame_type: TYPE_INIT,
            flags: self.cfg.track_flags,
            stream_epoch: self.cfg.stream_epoch,
            seg_index: NO_SEGMENT,
            part_index: NO_PART,
            start_us: 0,
            duration_us: 0,
            payload_len: self.box_buf.len() as u32,
        };
        let init_len = self.box_buf.len();
        write_payload_frame_inner(
            &mut self.arena,
            &mut self.arena_offset,
            out,
            hdr,
            &[&self.box_buf[..init_len]],
        )?;
        self.init_emitted = true;
        Ok(())
    }

    /// Appends an encoded sample into the track's reusable fragment buffer.
    ///
    /// Sample payload normalization (Annex-B -> 4-byte length-prefixed AVCC/HVCC,
    /// HEVC in-band VPS/SPS/PPS stripping, AV1 TD stripping, AAC ADTS stripping)
    /// writes directly into the reusable `mdat_buf` without intermediate allocations.
    pub fn push_sample(&mut self, sample: SampleInput<'_>) -> Result<(), String> {
        let Some(ref mut track) = self.track else {
            return Err("CMAF track not registered".to_string());
        };
        track.push_sample(sample, None)
    }

    /// Serializes all currently buffered samples into one atomic `moof`+`mdat`
    /// CMAF fragment and writes a `TYPE_PART` frame (preceded by `TYPE_INIT` if
    /// deferred and `TYPE_SEG_DONE` if the segment index advanced) straight into
    /// the shared `ArenaFile` FD or inline `out` writer.
    ///
    /// Pass `next_dts` when flushing ahead of a newly arrived packet so the last
    /// sample receives its exact inter-fragment duration (`next_dts - last.dts`).
    pub fn flush_fragment<W: Write>(
        &mut self,
        out: &mut W,
        next_dts: Option<i64>,
    ) -> io::Result<()> {
        if !self.has_buffered_samples() {
            return Ok(());
        }
        if !self.init_emitted {
            self.emit_init_now(out)?;
        }

        let track = self.track.as_mut().expect("has_buffered_samples checked");
        track.finalize_buffered_timing(next_dts);

        // Decide one-time seek-anchor tfdt rebase from the earliest presentation
        // timestamp (min(dts + cts_offset)) so reordering encoders (B-frames / AV1)
        // present at anchor_start_ms with zero A/V drift against audio_cmaf tracks.
        let ts = track.cfg.timescale.max(1) as u64;
        if !self.rebase_decided {
            self.rebase_decided = true;
            let raw_pts_ticks = track
                .samples
                .iter()
                .map(|s| (s.dts as i128) + (s.cts_offset as i128))
                .min()
                .unwrap_or(0)
                .max(0) as u64;
            let raw_pts_us = ((raw_pts_ticks as u128) * 1_000_000u128 / (ts as u128)) as i64;
            if self.anchor_us > 0 {
                let delta_us = self.anchor_us.saturating_sub(raw_pts_us);
                if delta_us.abs() > TIMESTAMP_REBASE_DEADBAND_US {
                    let anchor_ticks = (self.anchor_us as i128) * (ts as i128) / 1_000_000i128;
                    let min_allowed = -(track.samples[0].dts.max(0) as i128);
                    track.rebase_delta_ticks = (anchor_ticks - (raw_pts_ticks as i128)).max(min_allowed);
                }
            }
        }

        // Compute presentation timing & sync flag for mediaframe.v1 Header.
        let (start_us, duration_us, is_idr) = {
            let ts_u128 = ts as u128;
            let raw_min_pts = track
                .samples
                .iter()
                .map(|s| (s.dts as i128) + (s.cts_offset as i128))
                .min()
                .unwrap_or(0);
            let eff_pts =
                (raw_min_pts + track.rebase_delta_ticks).clamp(0, u64::MAX as i128) as u64;
            let dur_ticks = track.buffered_duration_ticks();
            let s_us = ((eff_pts as u128) * 1_000_000u128 / ts_u128) as i64;
            let d_us = (((dur_ticks as u128) * 1_000_000u128 / ts_u128).min(u32::MAX as u128))
                as u32;
            (s_us, d_us, track.samples[0].is_sync)
        };

        let seg_index = self.resolve_seg_index(start_us, is_idr);
        if self.current_seg != Some(seg_index) {
            if let Some(prev_seg) = self.current_seg {
                self.write_seg_done(out, prev_seg)?;
            }
            self.current_seg = Some(seg_index);
            self.current_seg_start_us = start_us;
            self.current_seg_dur_us = 0;
            self.next_part_index = 0;
        }
        let part_index = self.next_part_index;
        self.next_part_index = self.next_part_index.saturating_add(1);
        self.current_seg_dur_us = self.current_seg_dur_us.saturating_add(duration_us as u64);

        let seq = if self.cfg.start_sequence == 0 {
            let canonical = seg_index
                .saturating_mul(CHUNKED_SEQUENCE_STRIDE)
                .saturating_add(1)
                .saturating_add(part_index as u32);
            canonical.max(self.last_emitted_seq.saturating_add(1))
        } else {
            let s = self.next_seq.max(1);
            self.next_seq = s.saturating_add(1);
            s
        };
        self.last_emitted_seq = seq;

        // Serialize `moof` directly into reusable `self.box_buf` with exact rebased
        // `tfdt` and canonical `mfhd.sequence_number` (zero post-hoc patching).
        let track = self.track.as_ref().expect("track registered");
        let mdat_box_size = track.mdat_box_size(None)?;
        let base_dts = track.base_decode_time();

        self.box_buf.clear();
        {
            let mut w = BoxWriter::new(&mut self.box_buf);
            track.write_moof_into(&mut w, seq, base_dts)?;
        }

        let mut mdat_hdr = [0u8; 8];
        mdat_hdr[0..4].copy_from_slice(&mdat_box_size.to_be_bytes());
        mdat_hdr[4..8].copy_from_slice(b"mdat");

        let mut flags = self.cfg.track_flags;
        if is_idr {
            flags |= FLAG_IDR;
        }
        let hdr = Header {
            frame_type: TYPE_PART,
            flags,
            stream_epoch: self.cfg.stream_epoch,
            seg_index,
            part_index,
            start_us,
            duration_us,
            payload_len: (self.box_buf.len() + mdat_box_size as usize) as u32,
        };

        // Zero-copy vectored write: [moof, mdat_hdr, track.mdat_buf]
        let chunks: [&[u8]; 3] = [&self.box_buf, &mdat_hdr, &track.mdat_buf];
        write_payload_frame_inner(
            &mut self.arena,
            &mut self.arena_offset,
            out,
            hdr,
            &chunks,
        )?;

        self.track
            .as_mut()
            .expect("track registered")
            .clear_fragment();
        Ok(())
    }

    /// Flushes any remaining buffered samples, emits `TYPE_SEG_DONE` for the
    /// last active segment (if any), and emits terminal `TYPE_EOS`.
    pub fn finish<W: Write>(&mut self, out: &mut W) -> io::Result<()> {
        if self.finished {
            return Ok(());
        }
        self.finished = true;
        self.flush_fragment(out, None)?;
        if let Some(last_seg) = self.current_seg.take() {
            self.write_seg_done(out, last_seg)?;
        }
        let eos = Header {
            frame_type: TYPE_EOS,
            flags: FLAG_FINAL_PART | self.cfg.track_flags,
            stream_epoch: self.cfg.stream_epoch,
            seg_index: NO_SEGMENT,
            part_index: NO_PART,
            start_us: 0,
            duration_us: 0,
            payload_len: 0,
        };
        out.write_all(&eos.encode())?;
        out.flush()
    }

    fn resolve_seg_index(&self, start_us: i64, is_idr: bool) -> u32 {
        if !self.cfg.schedule.is_empty() {
            for (i, slot) in self.cfg.schedule.iter().enumerate() {
                let end_us = slot.end_ms.saturating_mul(1000);
                // Match the first schedule slot whose end boundary exceeds this fragment's start
                // (with a tiny 2ms tolerance for AAC/Opus frame rounding near boundaries).
                if start_us < end_us.saturating_sub(2_000) || i + 1 == self.cfg.schedule.len() {
                    return self.cfg.start_segment.saturating_add(i as u32);
                }
            }
        }
        // Fragment timestamps are in source time; grid slots are relative to the window.
        let grid_us = self.cfg.grid_duration_ms.max(1000) * 1000;
        let elapsed_us = start_us.saturating_sub(self.anchor_us);
        let slot = self.cfg.start_segment.saturating_add((elapsed_us.max(0) / grid_us) as u32);
        if self.cfg.track_flags & FLAG_VIDEO == 0 {
            return slot;
        }
        let cap = self.last_grid_segment.unwrap_or(u32::MAX);
        let slot = slot.min(cap);
        // The encoder forces a closed GOP at each grid boundary, but rebasing
        // the first DTS to the seek anchor can shift the next IDR slightly
        // before the boundary. Never split the GOP at a later non-IDR part.
        let Some(current) = self.current_seg else {
            return slot;
        };
        // Allow one frame at 12 fps; an unrelated mid-grid IDR stays in place.
        // Do not change tfdt, advance on a non-IDR part (which would split a
        // video GOP into an undecodable segment), or move backwards if a very
        // short next part still falls before the nominal boundary.
        if !is_idr {
            return current;
        }
        if slot == current {
            let next_grid_us = (i64::from(current.saturating_sub(self.cfg.start_segment)) + 1)
                .saturating_mul(grid_us);
            if next_grid_us.saturating_sub(elapsed_us) <= 83_334 {
                return current.saturating_add(1).min(cap);
            }
        }
        current.max(slot)
    }

    fn write_seg_done<W: Write>(&self, out: &mut W, seg_index: u32) -> io::Result<()> {
        let hdr = Header {
            frame_type: TYPE_SEG_DONE,
            flags: self.cfg.track_flags,
            stream_epoch: self.cfg.stream_epoch,
            seg_index,
            part_index: NO_PART,
            start_us: self.current_seg_start_us,
            duration_us: self.current_seg_dur_us.min(u32::MAX as u64) as u32,
            payload_len: 0,
        };
        out.write_all(&hdr.encode())?;
        out.flush()
    }
}

/// Writes `slices` completely using `write_vectored` (`writev` on Unix),
/// handling partial writes and `EINTR` with zero intermediate heap allocation.
fn write_all_vectored<W: Write>(w: &mut W, slices: &[&[u8]]) -> io::Result<()> {
    let mut cur_idx = 0usize;
    let mut cur_off = 0usize;

    while cur_idx < slices.len() {
        while cur_idx < slices.len() && cur_off >= slices[cur_idx].len() {
            cur_idx += 1;
            cur_off = 0;
        }
        if cur_idx >= slices.len() {
            break;
        }
        let mut io_bufs: [IoSlice<'_>; 8] = [IoSlice::new(&[]); 8];
        let mut count = 0usize;
        for (i, s) in slices[cur_idx..].iter().enumerate() {
            let slice = if i == 0 { &s[cur_off..] } else { s };
            if slice.is_empty() {
                continue;
            }
            io_bufs[count] = IoSlice::new(slice);
            count += 1;
            if count == io_bufs.len() {
                break;
            }
        }
        if count == 0 {
            break;
        }
        match w.write_vectored(&io_bufs[..count]) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::WriteZero,
                    "failed to write whole vectored buffer",
                ));
            }
            Ok(mut written) => {
                while written > 0 && cur_idx < slices.len() {
                    let rem = slices[cur_idx].len() - cur_off;
                    if written < rem {
                        cur_off += written;
                        written = 0;
                    } else {
                        written -= rem;
                        cur_idx += 1;
                        cur_off = 0;
                    }
                }
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(())
}

fn write_payload_frame_inner<W: Write>(
    arena: &mut Option<File>,
    arena_offset: &mut u64,
    out: &mut W,
    mut hdr: Header,
    chunks: &[&[u8]],
) -> io::Result<()> {
    let mut total_len: usize = 0;
    for c in chunks {
        total_len = total_len.checked_add(c.len()).ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidData,
                "mediaframe payload length overflow",
            )
        })?;
    }
    hdr.payload_len = u32::try_from(total_len).map_err(|_| {
        io::Error::new(
            io::ErrorKind::InvalidData,
            "mediaframe payload exceeds u32",
        )
    })?;

    if let Some(ref mut arena_file) = arena {
        let offset = *arena_offset;
        write_all_vectored(arena_file, chunks)?;
        *arena_offset = arena_offset
            .checked_add(total_len as u64)
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "arena offset overflow"))?;
        hdr.flags |= FLAG_ARENA_OFFSET;
        let mut frame = [0u8; HEADER_SIZE + 8];
        frame[..HEADER_SIZE].copy_from_slice(&hdr.encode());
        frame[HEADER_SIZE..].copy_from_slice(&offset.to_be_bytes());
        out.write_all(&frame)?;
        out.flush()
    } else {
        let encoded_hdr = hdr.encode();
        let mut all: Vec<&[u8]> = Vec::with_capacity(1 + chunks.len());
        all.push(&encoded_hdr);
        all.extend_from_slice(chunks);
        write_all_vectored(out, &all)
    }
}

/// Owned file-backed pure-Rust CMAF output sink used by `goby-video` and `goby-audio`.
pub struct CmafFileOutput {
    writer: CmafWriter,
    out_file: File,
    cancel: Arc<CancelState>,
    write_failed: bool,
}

impl CmafFileOutput {
    pub fn new(
        out_file: File,
        arena_file: Option<File>,
        cfg: MediaFrameConfig,
        cancel: &Arc<CancelState>,
    ) -> Self {
        Self {
            writer: CmafWriter::with_arena(cfg, arena_file),
            out_file,
            cancel: Arc::clone(cancel),
            write_failed: false,
        }
    }

    /// Keep a bounded video batch's final IDR in its last scheduled slot,
    /// even if the encoder starts a new GOP inside a folded tail. Zero is unbounded.
    pub fn with_end_segment(mut self, end_segment: u32) -> Self {
        self.writer.last_grid_segment = end_segment.checked_sub(1);
        self
    }

    pub fn set_track(&mut self, cfg: TrackConfig) -> Result<(), String> {
        self.writer.set_track(cfg)
    }

    pub fn emit_init(&mut self) -> io::Result<()> {
        if self.cancel.is_canceled_or_shutdown() {
            return Err(io::Error::new(io::ErrorKind::Interrupted, "canceled"));
        }
        let res = self.writer.emit_init(&mut self.out_file);
        if res.is_err() {
            self.write_failed = true;
        }
        res
    }

    pub fn push_sample(&mut self, sample: SampleInput<'_>) -> Result<(), String> {
        self.writer.push_sample(sample)
    }

    pub fn flush_fragment(&mut self, next_dts: Option<i64>) -> io::Result<()> {
        if self.cancel.is_canceled_or_shutdown() {
            return Err(io::Error::new(io::ErrorKind::Interrupted, "canceled"));
        }
        let res = self.writer.flush_fragment(&mut self.out_file, next_dts);
        if res.is_err() {
            self.write_failed = true;
        }
        res
    }

    pub fn finish(&mut self) -> io::Result<()> {
        if self.cancel.is_canceled_or_shutdown() {
            return Err(io::Error::new(io::ErrorKind::Interrupted, "canceled"));
        }
        let res = self.writer.finish(&mut self.out_file);
        if res.is_err() {
            self.write_failed = true;
        }
        res
    }

    pub fn write_failed(&self) -> bool {
        self.write_failed
    }
}

/// Default soft per-fragment byte target (8 MiB) matching Go `cmaf.DefaultFragmentBudget`.
pub const DEFAULT_STANDALONE_FRAGMENT_TARGET_BYTES: usize = 8 * 1024 * 1024;
/// Hard per-box cap (32 MiB) matching browser CMAF framer limits.
pub const MAX_STANDALONE_BOX_BYTES: usize = 32 * 1024 * 1024;

/// Summary of a completed standalone Tier-1 CMAF media segment write.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct StandaloneSegmentStats {
    pub bytes_written: u64,
    pub fragment_count: u32,
    pub sample_count: u32,
    pub base_decode_time: u64,
    pub duration_ticks: u64,
    pub next_sequence_number: u32,
}

/// Pure-Rust standalone single-track CMAF media segment (`styp` + `moof` + `mdat`)
/// writer for Tier-1 remux jobs. Writes directly into an `ArenaFile` or `JobOutput`
/// via vectored I/O with zero `mediaframe.v1` framing overhead and bounded
/// fragment splitting.
pub struct StandaloneSegmentWriter {
    track: TrackState,
    box_buf: Vec<u8>,
    next_seq: u32,
    include_styp: bool,
    styp_written: bool,
    target_fragment_bytes: usize,
    max_box_bytes: usize,
    first_base_dts: Option<u64>,
    stats: StandaloneSegmentStats,
}

impl StandaloneSegmentWriter {
    pub fn new(mut cfg: TrackConfig, sequence_number: u32, include_styp: bool) -> Result<Self, String> {
        if cfg.timescale == 0 {
            return Err("CMAF track timescale must be > 0".to_string());
        }
        if cfg.track_id == 0 {
            cfg.track_id = 1;
        }
        let seq = sequence_number.max(1);
        Ok(Self {
            track: TrackState::new(cfg),
            box_buf: Vec::with_capacity(8 * 1024),
            next_seq: seq,
            include_styp,
            styp_written: false,
            target_fragment_bytes: DEFAULT_STANDALONE_FRAGMENT_TARGET_BYTES,
            max_box_bytes: MAX_STANDALONE_BOX_BYTES,
            first_base_dts: None,
            stats: StandaloneSegmentStats {
                next_sequence_number: seq,
                ..StandaloneSegmentStats::default()
            },
        })
    }

    pub fn set_fragment_budget(&mut self, target_bytes: usize, max_box_bytes: usize) {
        if max_box_bytes > 0 {
            self.max_box_bytes = max_box_bytes;
        }
        if target_bytes > 0 {
            self.target_fragment_bytes = target_bytes.min(self.max_box_bytes);
        }
    }

    pub fn has_samples(&self) -> bool {
        !self.track.samples.is_empty()
    }

    pub fn bytes_written(&self) -> u64 {
        self.stats.bytes_written
    }

    /// Pushes one encoded sample into the current fragment buffer, flushing a
    /// bounded `moof`+`mdat` fragment into `out` first if appending this sample
    /// would exceed `target_fragment_bytes`.
    pub fn push_sample<W: Write>(
        &mut self,
        sample: SampleInput<'_>,
        out: &mut W,
    ) -> io::Result<()> {
        self.track.ensure_prepared(sample.data);

        // Flush existing buffered samples before appending if adding this sample
        // would push mdat beyond the fragment byte budget.
        let est_incoming = sample.data.len().saturating_add(16);
        if !self.track.samples.is_empty()
            && self.track.mdat_buf.len().saturating_add(est_incoming) > self.target_fragment_bytes
        {
            let next_dts = if sample.dts != NOPTS {
                Some(sample.dts)
            } else if sample.pts != NOPTS {
                Some(sample.pts)
            } else {
                None
            };
            self.flush_buffered(out, next_dts)?;
        }

        self.track
            .push_sample(sample, Some(self.max_box_bytes))
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
    }

    fn flush_buffered<W: Write>(&mut self, out: &mut W, next_dts: Option<i64>) -> io::Result<()> {
        if self.track.samples.is_empty() {
            return Ok(());
        }

        self.track.finalize_buffered_timing(next_dts);

        let seq = self.next_seq.max(1);
        self.next_seq = seq.saturating_add(1);

        let mdat_box_size = self.track.mdat_box_size(Some(self.max_box_bytes))?;
        let base_dts = self.track.base_decode_time();
        if self.first_base_dts.is_none() {
            self.first_base_dts = Some(base_dts);
            self.stats.base_decode_time = base_dts;
        }
        let frag_dur_ticks = self.track.buffered_duration_ticks();

        self.box_buf.clear();
        {
            let mut w = BoxWriter::new(&mut self.box_buf);
            if self.include_styp && !self.styp_written {
                let styp = w.begin_box(b"styp");
                w.fourcc(b"msdh");
                w.u32(0);
                w.fourcc(b"msdh");
                w.fourcc(b"msix");
                w.fourcc(b"cmfc");
                w.end_box(styp);
                self.styp_written = true;
            }
            self.track.write_moof_into(&mut w, seq, base_dts)?;
        }

        let mut mdat_hdr = [0u8; 8];
        mdat_hdr[0..4].copy_from_slice(&mdat_box_size.to_be_bytes());
        mdat_hdr[4..8].copy_from_slice(b"mdat");

        let chunks: [&[u8]; 3] = [&self.box_buf, &mdat_hdr, &self.track.mdat_buf];
        write_all_vectored(out, &chunks)?;

        let written_now = (self.box_buf.len() + 8 + self.track.mdat_buf.len()) as u64;
        self.stats.bytes_written = self.stats.bytes_written.saturating_add(written_now);
        self.stats.fragment_count = self.stats.fragment_count.saturating_add(1);
        self.stats.sample_count = self
            .stats
            .sample_count
            .saturating_add(self.track.samples.len() as u32);
        self.stats.duration_ticks = self.stats.duration_ticks.saturating_add(frag_dur_ticks);
        self.stats.next_sequence_number = self.next_seq;

        self.track.clear_fragment();
        Ok(())
    }

    /// Flushes any remaining buffered samples and returns cumulative segment stats.
    pub fn finish<W: Write>(
        &mut self,
        out: &mut W,
        next_dts: Option<i64>,
    ) -> io::Result<StandaloneSegmentStats> {
        self.flush_buffered(out, next_dts)?;
        out.flush()?;
        Ok(self.stats)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn find_box<'a>(mut data: &'a [u8], want: &[u8; 4]) -> Option<&'a [u8]> {
        while data.len() >= 8 {
            let sz = u32::from_be_bytes([data[0], data[1], data[2], data[3]]) as usize;
            if sz < 8 || sz > data.len() {
                return None;
            }
            if &data[4..8] == want {
                return Some(&data[..sz]);
            }
            data = &data[sz..];
        }
        None
    }

    fn find_child_box<'a>(parent: &'a [u8], want: &[u8; 4]) -> Option<&'a [u8]> {
        if parent.len() < 8 {
            return None;
        }
        find_box(&parent[8..], want)
    }

    fn parse_wire_frames(wire: &[u8]) -> Vec<(Header, Vec<u8>)> {
        let mut off = 0usize;
        let mut frames = Vec::new();
        while off < wire.len() {
            let hdr = &wire[off..off + HEADER_SIZE];
            assert_eq!(&hdr[0..2], b"GF");
            assert_eq!(hdr[2] >> 4, VERSION_1);
            let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]);
            let h = Header {
                frame_type: hdr[2] & 0x0F,
                flags: hdr[3],
                stream_epoch: u32::from_be_bytes([hdr[4], hdr[5], hdr[6], hdr[7]]),
                seg_index: u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]),
                part_index: u16::from_be_bytes([hdr[12], hdr[13]]),
                start_us: i64::from_be_bytes([
                    hdr[16], hdr[17], hdr[18], hdr[19], hdr[20], hdr[21], hdr[22], hdr[23],
                ]),
                duration_us: u32::from_be_bytes([hdr[24], hdr[25], hdr[26], hdr[27]]),
                payload_len: plen,
            };
            let payload = wire[off + HEADER_SIZE..off + HEADER_SIZE + plen as usize].to_vec();
            frames.push((h, payload));
            off += HEADER_SIZE + plen as usize;
        }
        assert_eq!(off, wire.len());
        frames
    }

    fn parse_mfhd_seq(moof: &[u8]) -> u32 {
        let mfhd = find_child_box(moof, b"mfhd").expect("mfhd");
        u32::from_be_bytes([mfhd[12], mfhd[13], mfhd[14], mfhd[15]])
    }

    fn parse_tfdt_v1(traf: &[u8]) -> u64 {
        let tfdt = find_child_box(traf, b"tfdt").expect("tfdt");
        assert_eq!(tfdt[8], 1, "tfdt must be v1");
        u64::from_be_bytes([
            tfdt[12], tfdt[13], tfdt[14], tfdt[15], tfdt[16], tfdt[17], tfdt[18], tfdt[19],
        ])
    }

    /// Minimal valid H.264 High profile (profile_idc=100, 4:2:0, 8-bit) Annex-B SPS + PPS.
    fn sample_h264_annexb_extradata() -> Vec<u8> {
        // SPS: NAL hdr 0x67, profile_idc=100 (0x64), compat=0x00, level=31 (0x1F),
        // ue(sps_id=0)=1, ue(chroma=1)=010, ue(bd_luma_m8=0)=1, ue(bd_chroma_m8=0)=1 -> 0b10101100 = 0xAC
        vec![
            0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x1F, 0xAC, 0xD9, 0x40,
            0x00, 0x00, 0x00, 0x01, 0x68, 0xEE, 0x3C, 0xB0,
        ]
    }

    /// Minimal valid HEVC Main10 Annex-B VPS + SPS + PPS (4:2:0, 10-bit).
    fn sample_hevc_annexb_extradata() -> Vec<u8> {
        // VPS (type 32 -> 0x40, 0x01)
        let vps: &[u8] = &[0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00];
        // SPS (type 33 -> 0x42, 0x01):
        //   vps_id(4)=0, max_sub_layers_m1(3)=0, temporal_id_nesting(1)=1 -> 0x01
        //   profile_space(2)=0, tier(1)=0, profile_idc(5)=2 (Main10) -> 0x02
        //   profile_compat_flags(32) = 0x20000000
        //   constraint_flags(48) = 0x900000000000
        //   level_idc(8) = 120 (Level 4.0)
        //   ue(sps_id=0)=1, ue(chroma=1)=010, ue(w=1920), ue(h=1080), conf_win=0,
        //   ue(bd_luma_m8=2)=011, ue(bd_chroma_m8=2)=011
        // Build SPS bit-exact:
        //   sps_id=0: 1 (1b)
        //   chroma=1: 010 (3b)
        //   w=16 (ue=16 -> 17=0b10001 -> 000010001, 9b)
        //   h=16 (ue=16 -> 000010001, 9b)
        //   conf_win=0 (1b)
        //   bd_luma_m8=2 (ue=2 -> 011, 3b)
        //   bd_chroma_m8=2 (ue=2 -> 011, 3b)
        //   pad 3 zeros -> total 32 bits:
        //   1_010_0000 | 10001_000 | 010001_0_0 | 11_011_000
        //   = 0xA0, 0x88, 0x44, 0xD8
        let sps: &[u8] = &[
            0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x00, 0x90, 0x00, 0x00, 0x00, 0x00, 0x00,
            0x78, 0xA0, 0x88, 0x44, 0xD8,
        ];
        // PPS (type 34 -> 0x44, 0x01)
        let pps: &[u8] = &[0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40];

        let mut out = Vec::new();
        for nal in [vps, sps, pps] {
            out.extend_from_slice(&[0, 0, 0, 1]);
            out.extend_from_slice(nal);
        }
        out
    }

    fn make_h264_track() -> TrackConfig {
        let mut t = TrackConfig::video(Codec::H264, 1280, 720, 90_000);
        t.default_sample_duration = 3_750;
        t.codec_config = sample_h264_annexb_extradata();
        t
    }

    fn make_aac_track() -> TrackConfig {
        let mut t = TrackConfig::audio(Codec::Aac, 48_000, 2);
        t.default_sample_duration = 1024;
        t.avg_bitrate = 192_000;
        t.max_bitrate = 192_000;
        t.codec_config = vec![0x11, 0x90]; // AAC-LC 48kHz stereo ASC
        t
    }

    /// Exact byte-for-byte mirror of Go `TestGolden32ByteHeaderLayout`.
    #[test]
    fn golden_32_byte_header_matches_go() {
        let h = Header {
            frame_type: TYPE_PART,
            flags: FLAG_IDR | FLAG_FINAL_PART | FLAG_VIDEO,
            stream_epoch: 7,
            seg_index: 30,
            part_index: 3,
            start_us: 120_000_000,
            duration_us: 500_000,
            payload_len: 65_536,
        };
        let want: [u8; HEADER_SIZE] = [
            0x47, 0x46, 0x12, 0x29, 0x00, 0x00, 0x00, 0x07, 0x00, 0x00, 0x00, 0x1E, 0x00, 0x03,
            0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x07, 0x27, 0x0E, 0x00, 0x00, 0x07, 0xA1, 0x20,
            0x00, 0x01, 0x00, 0x00,
        ];
        assert_eq!(h.encode(), want);
    }

    #[test]
    fn cmaf_writer_emits_valid_init_parts_seg_done_and_eos_immediately() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 5,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 1,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(make_h264_track()).unwrap();
        assert!(writer.set_track(make_aac_track()).is_err());

        let mut wire = Vec::new();
        writer.emit_init(&mut wire).unwrap();

        // Annex-B IDR sample -> must normalize to 4-byte length-prefixed AVCC.
        let idr_annexb = [0x00, 0x00, 0x00, 0x01, 0x65, 0xAA, 0xBB, 0xCC];
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 22_500,
                is_keyframe: true,
                data: &idr_annexb,
            })
            .unwrap();
        writer.flush_fragment(&mut wire, Some(22_500)).unwrap();

        let immediate = parse_wire_frames(&wire);
        assert_eq!(
            immediate.iter().map(|(h, _)| h.frame_type).collect::<Vec<_>>(),
            vec![TYPE_INIT, TYPE_PART]
        );
        // Verify init segment boxes: ftyp + moov -> trak -> mdia -> minf -> stbl -> stsd -> avc1 -> avcC.
        let init_bytes = &immediate[0].1;
        let ftyp = find_box(init_bytes, b"ftyp").expect("ftyp");
        assert_eq!(&ftyp[8..12], b"iso5");
        let moov = find_box(init_bytes, b"moov").expect("moov");
        let trak = find_child_box(moov, b"trak").expect("trak");
        let mdia = find_child_box(trak, b"mdia").expect("mdia");
        let minf = find_child_box(mdia, b"minf").expect("minf");
        let stbl = find_child_box(minf, b"stbl").expect("stbl");
        let stsd = find_child_box(stbl, b"stsd").expect("stsd");
        let avc1 = find_box(&stsd[16..], b"avc1").expect("avc1");
        let avcc = find_box(&avc1[86..], b"avcC").expect("avcC");
        assert_eq!(avcc[8], 1); // configurationVersion
        assert_eq!(avcc[9], 100); // High profile_idc
        assert_eq!(avcc[12] & 0x03, 3); // 4-byte NAL length

        // Verify PART 0 header & mdat payload (Annex-B -> 4-byte length-prefixed).
        assert_eq!(immediate[1].0.seg_index, 0);
        assert_eq!(immediate[1].0.part_index, 0);
        assert_eq!(immediate[1].0.start_us, 0);
        assert_eq!(immediate[1].0.duration_us, 250_000);
        assert_ne!(immediate[1].0.flags & FLAG_IDR, 0);
        let p0 = &immediate[1].1;
        let moof0 = find_box(p0, b"moof").expect("moof0");
        let mdat0 = find_box(p0, b"mdat").expect("mdat0");
        assert_eq!(&mdat0[8..], &[0, 0, 0, 4, 0x65, 0xAA, 0xBB, 0xCC]);
        // Verify trun data_offset points directly to mdat[8..].
        let traf0 = find_child_box(moof0, b"traf").unwrap();
        let trun0 = find_child_box(traf0, b"trun").unwrap();
        let data_off = i32::from_be_bytes([trun0[16], trun0[17], trun0[18], trun0[19]]) as usize;
        assert_eq!(data_off, moof0.len() + 8);

        // Part 1 in seg 0 (non-IDR).
        writer
            .push_sample(SampleInput {
                dts: 22_500,
                pts: 22_500,
                duration: 45_000,
                is_keyframe: false,
                data: &[0, 0, 0, 3, 0x41, 0x11, 0x22],
            })
            .unwrap();
        writer.flush_fragment(&mut wire, None).unwrap();

        // Part 0 in seg 1 (4.0s IDR -> emits SEG_DONE(0) before PART(1, 0)).
        writer
            .push_sample(SampleInput {
                dts: 360_000,
                pts: 360_000,
                duration: 45_000,
                is_keyframe: true,
                data: &[0, 0, 0, 3, 0x65, 0x33, 0x44],
            })
            .unwrap();
        writer.flush_fragment(&mut wire, None).unwrap();
        writer.finish(&mut wire).unwrap();

        let all = parse_wire_frames(&wire);
        assert_eq!(
            all.iter().map(|(h, _)| h.frame_type).collect::<Vec<_>>(),
            vec![
                TYPE_INIT,
                TYPE_PART,
                TYPE_PART,
                TYPE_SEG_DONE,
                TYPE_PART,
                TYPE_SEG_DONE,
                TYPE_EOS,
            ]
        );
        assert_eq!(
            all.iter().map(|(h, _)| h.seg_index).collect::<Vec<_>>(),
            vec![NO_SEGMENT, 0, 0, 0, 1, 1, NO_SEGMENT]
        );
        assert_eq!(all[3].0.duration_us, 750_000);
        assert_eq!(all[5].0.start_us, 4_000_000);
        assert_eq!(all[5].0.duration_us, 500_000);
    }

    #[test]
    fn early_grid_idr_starts_the_next_video_segment_without_retiming() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 96_000,
            start_sequence: 0,
            start_segment: 24,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(make_h264_track()).unwrap();
        let mut wire = Vec::new();
        writer.emit_init(&mut wire).unwrap();

        for (ticks, sync) in [(0, true), (180_000, true), (355_500, false)] {
            writer
                .push_sample(SampleInput {
                    dts: ticks,
                    pts: ticks,
                    duration: 900,
                    is_keyframe: sync,
                    data: &[0, 0, 0, 2, 0x41, 0x01],
                })
                .unwrap();
            writer.flush_fragment(&mut wire, None).unwrap();
            assert_eq!(writer.current_seg, Some(24));
        }

        wire.clear();
        writer
            .push_sample(SampleInput {
                dts: 358_176,
                pts: 358_176,
                duration: 45_000,
                is_keyframe: true,
                data: &[0, 0, 0, 2, 0x65, 0x02],
            })
            .unwrap();
        writer.flush_fragment(&mut wire, None).unwrap();

        assert_eq!(wire[2] & 0x0F, TYPE_SEG_DONE);
        assert_eq!(writer.current_seg, Some(25));
        assert_eq!(writer.current_seg_start_us, 99_979_733);
        assert_eq!(wire[HEADER_SIZE + 2] & 0x0F, TYPE_PART);
        assert_ne!(wire[HEADER_SIZE + 3] & FLAG_IDR, 0);
        assert_eq!(writer.resolve_seg_index(99_990_000, false), 25);
        assert_eq!(writer.resolve_seg_index(100_479_733, false), 25);
        writer.cfg.track_flags = FLAG_AUDIO;
        assert_eq!(writer.resolve_seg_index(99_979_733, true), 24);
    }

    #[test]
    fn bounded_video_grid_keeps_tail_idrs_in_the_final_slot() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 5000,
            start_sequence: 0,
            start_segment: 1,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.last_grid_segment = Some(2);
        writer.current_seg = Some(1);
        assert_eq!(writer.resolve_seg_index(8_975_000, true), 2);
        writer.current_seg = Some(2);
        assert_eq!(writer.resolve_seg_index(12_975_000, true), 2);
        assert_eq!(writer.resolve_seg_index(13_000_000, true), 2);
    }

    #[test]
    fn cmaf_writer_rebases_tfdt_and_sequence_on_seek_anchor() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 9,
            grid_duration_ms: 4000,
            anchor_start_ms: 24_000,
            start_sequence: 7,
            start_segment: 6,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(make_h264_track()).unwrap();
        let mut wire = Vec::new();
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 45_000,
                is_keyframe: true,
                data: &[0, 0, 0, 4, 0x65, 1, 2, 3],
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        assert_eq!(frames[1].0.frame_type, TYPE_PART);
        assert_eq!(frames[1].0.seg_index, 6);
        assert_eq!(frames[1].0.start_us, 24_000_000);
        let moof = find_box(&frames[1].1, b"moof").unwrap();
        assert_eq!(parse_mfhd_seq(moof), 7);
        let traf = find_child_box(moof, b"traf").unwrap();
        assert_eq!(parse_tfdt_v1(traf), 24 * 90_000);
    }

    #[test]
    fn cmaf_writer_aligns_variable_hybrid_audio_schedule() {
        let schedule = vec![
            goby_helper_wire::SegmentWindow {
                start_ms: 40_000,
                end_ms: 43_200,
            },
            goby_helper_wire::SegmentWindow {
                start_ms: 43_200,
                end_ms: 47_900,
            },
            goby_helper_wire::SegmentWindow {
                start_ms: 47_900,
                end_ms: 50_500,
            },
        ];
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 12,
            grid_duration_ms: 4000,
            anchor_start_ms: 40_000,
            start_sequence: 11,
            start_segment: 10,
            schedule,
            track_flags: FLAG_AUDIO,
        });
        writer.set_track(make_aac_track()).unwrap();
        let mut wire = Vec::new();

        for (dts, dur, tag) in [
            (0i64, 3_200 * 48u32, b"aud0"),
            (3_200 * 48, 4_700 * 48, b"aud1"),
            (7_900 * 48, 2_600 * 48, b"aud2"),
        ] {
            writer
                .push_sample(SampleInput {
                    dts,
                    pts: dts,
                    duration: dur,
                    is_keyframe: true,
                    data: tag,
                })
                .unwrap();
            writer.flush_fragment(&mut wire, None).unwrap();
        }
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        let part_segs: Vec<u32> = frames
            .iter()
            .filter(|(h, _)| h.frame_type == TYPE_PART)
            .map(|(h, _)| h.seg_index)
            .collect();
        let done_segs: Vec<u32> = frames
            .iter()
            .filter(|(h, _)| h.frame_type == TYPE_SEG_DONE)
            .map(|(h, _)| h.seg_index)
            .collect();
        assert_eq!(part_segs, vec![10, 11, 12]);
        assert_eq!(done_segs, vec![10, 11, 12]);
        for (h, _) in frames.iter().filter(|(h, _)| h.frame_type == TYPE_PART) {
            assert_ne!(h.flags & FLAG_AUDIO, 0);
            assert_eq!(h.flags & FLAG_FINAL_PART, 0);
        }
    }

    #[test]
    fn cmaf_writer_uses_canonical_chunked_sequence_stride() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(make_h264_track()).unwrap();
        let mut wire = Vec::new();
        for (dts, dur, idr) in [(0, 22_500, true), (22_500, 45_000, false), (360_000, 22_500, true)]
        {
            writer
                .push_sample(SampleInput {
                    dts,
                    pts: dts,
                    duration: dur,
                    is_keyframe: idr,
                    data: &[0, 0, 0, 2, 0x65, 0xAA],
                })
                .unwrap();
            writer.flush_fragment(&mut wire, None).unwrap();
        }
        writer.finish(&mut wire).unwrap();

        let seqs: Vec<u32> = parse_wire_frames(&wire)
            .into_iter()
            .filter(|(h, _)| h.frame_type == TYPE_PART)
            .map(|(_, payload)| parse_mfhd_seq(find_box(&payload, b"moof").unwrap()))
            .collect();
        assert_eq!(seqs, vec![1, 2, CHUNKED_SEQUENCE_STRIDE + 1]);
    }

    #[test]
    fn cmaf_writer_with_arena_writes_contiguous_payloads_and_40b_descriptors() {
        use std::io::{Read, Seek, SeekFrom};

        let cfg = MediaFrameConfig {
            stream_epoch: 11,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        };

        let run = |arena: Option<File>| -> Vec<u8> {
            let mut w = CmafWriter::with_arena(cfg.clone(), arena);
            w.set_track(make_h264_track()).unwrap();
            let mut wire = Vec::new();
            w.emit_init(&mut wire).unwrap();
            for (dts, dur, idr, payload) in [
                (0, 22_500, true, &b"\x00\x00\x00\x05\x65zero"[..]),
                (22_500, 45_000, false, &b"\x00\x00\x00\x04\x41one"[..]),
                (360_000, 45_000, true, &b"\x00\x00\x00\x05\x65seg1"[..]),
            ] {
                w.push_sample(SampleInput {
                    dts,
                    pts: dts,
                    duration: dur,
                    is_keyframe: idr,
                    data: payload,
                })
                .unwrap();
                w.flush_fragment(&mut wire, None).unwrap();
            }
            w.finish(&mut wire).unwrap();
            wire
        };

        let inline_wire = run(None);
        let expected_payloads: Vec<(u8, u32, Vec<u8>)> = parse_wire_frames(&inline_wire)
            .into_iter()
            .filter(|(h, _)| h.frame_type == TYPE_INIT || h.frame_type == TYPE_PART)
            .map(|(h, p)| {
                assert_eq!(h.flags & FLAG_ARENA_OFFSET, 0);
                (h.frame_type, h.seg_index, p)
            })
            .collect();

        let tmp_path = std::env::temp_dir().join(format!(
            "goby-mediaframe-cmaf-arena-test-{}.bin",
            std::process::id()
        ));
        let arena_w = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&tmp_path)
            .unwrap();
        let mut arena_r = arena_w.try_clone().unwrap();
        let _ = std::fs::remove_file(&tmp_path);

        let arena_wire = run(Some(arena_w));
        let mut off = 0usize;
        let mut expected_arena_off = 0u64;
        let mut got_payloads = Vec::new();
        while off < arena_wire.len() {
            let hdr = &arena_wire[off..off + HEADER_SIZE];
            assert_eq!(&hdr[0..2], b"GF");
            let ftype = hdr[2] & 0x0F;
            let flags = hdr[3];
            let seg = u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]);
            let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
            off += HEADER_SIZE;
            if ftype == TYPE_INIT || ftype == TYPE_PART {
                assert_ne!(flags & FLAG_ARENA_OFFSET, 0);
                let desc = u64::from_be_bytes(arena_wire[off..off + 8].try_into().unwrap());
                off += 8;
                assert_eq!(desc, expected_arena_off);
                expected_arena_off += plen as u64;
                arena_r.seek(SeekFrom::Start(desc)).unwrap();
                let mut payload = vec![0u8; plen];
                arena_r.read_exact(&mut payload).unwrap();
                got_payloads.push((ftype, seg, payload));
            } else {
                assert_eq!(flags & FLAG_ARENA_OFFSET, 0);
                assert_eq!(plen, 0);
            }
        }
        assert_eq!(off, arena_wire.len());
        assert_eq!(got_payloads, expected_payloads);
    }

    #[test]
    fn hevc_annexb_builds_hvcc_strips_inband_param_sets_and_writes_hdr_metadata() {
        let mut track = TrackConfig::video(Codec::Hevc, 3840, 2160, 90_000);
        track.bit_depth = 10;
        track.pixel_aspect = Some((1, 1));
        track.color_info = Some(VideoColorInfo {
            primaries: 9,  // BT.2020
            transfer: 16,  // SMPTE ST 2084 (PQ)
            matrix: 9,     // BT.2020 NCL
            full_range: false,
        });
        track.mastering_display = Some([0x11; 24]);
        track.content_light_level = Some([0x03, 0xE8, 0x01, 0x90]); // 1000 / 400 nits
        track.codec_config = sample_hevc_annexb_extradata();

        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(track).unwrap();

        // Annex-B keyframe with in-band VPS/SPS/PPS + IDR slice (NAL type 19 -> 0x26, 0x01).
        let mut pkt = sample_hevc_annexb_extradata();
        pkt.extend_from_slice(&[0, 0, 0, 1, 0x26, 0x01, 0xDE, 0xAD, 0xBE, 0xEF]);

        let mut wire = Vec::new();
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 3750, // B-frame positive CTS offset
                duration: 3750,
                is_keyframe: true,
                data: &pkt,
            })
            .unwrap();
        // Follow-up sample with negative CTS offset -> forces trun v1 signed CTO.
        writer
            .push_sample(SampleInput {
                dts: 3750,
                pts: 1875,
                duration: 3750,
                is_keyframe: false,
                data: &[0, 0, 1, 0x02, 0x01, 0xCA, 0xFE],
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        let moov = find_box(&frames[0].1, b"moov").unwrap();
        let stsd = find_child_box(
            find_child_box(
                find_child_box(find_child_box(moov, b"trak").unwrap(), b"mdia").unwrap(),
                b"minf",
            )
            .unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let hvc1 = find_box(&stsd[16..], b"hvc1").expect("hvc1");
        let hvcc = find_box(&hvc1[86..], b"hvcC").expect("hvcC");
        assert_eq!(hvcc[8], 1); // version
        assert_eq!(hvcc[9] & 0x1F, 2); // Main10 profile_idc = 2
        assert_eq!(hvcc[20], 120); // level 4.0
        assert_eq!(hvcc[24] & 0x03, 1); // chroma 4:2:0
        assert_eq!(hvcc[25] & 0x07, 2); // 10-bit luma (minus8 = 2)
        assert_eq!(hvcc[26] & 0x07, 2); // 10-bit chroma (minus8 = 2)
        assert_eq!(hvcc[29] & 0x03, 3); // 4-byte NAL length
        assert_eq!(hvcc[30], 3); // 3 NAL arrays (VPS, SPS, PPS)

        let colr = find_box(&hvc1[86..], b"colr").expect("colr");
        assert_eq!(&colr[8..12], b"nclx");
        assert_eq!(u16::from_be_bytes([colr[12], colr[13]]), 9);
        assert_eq!(u16::from_be_bytes([colr[14], colr[15]]), 16);
        assert_eq!(u16::from_be_bytes([colr[16], colr[17]]), 9);
        assert_eq!(colr[18], 0x00);
        assert!(find_box(&hvc1[86..], b"pasp").is_some());
        assert_eq!(&find_box(&hvc1[86..], b"mdcv").unwrap()[8..], &[0x11; 24]);
        assert_eq!(
            &find_box(&hvc1[86..], b"clli").unwrap()[8..],
            &[0x03, 0xE8, 0x01, 0x90]
        );

        // Verify mdat stripped VPS/SPS/PPS and kept only IDR + P-slice as 4-byte length-prefixed!
        let part_payload = &frames[1].1;
        let moof = find_box(part_payload, b"moof").unwrap();
        let mdat = find_box(part_payload, b"mdat").unwrap();
        assert_eq!(
            &mdat[8..],
            &[
                0, 0, 0, 6, 0x26, 0x01, 0xDE, 0xAD, 0xBE, 0xEF, 0, 0, 0, 4, 0x02, 0x01, 0xCA, 0xFE,
            ]
        );
        // Verify trun version=1 and signed negative CTO on sample 1 (-1875).
        let traf = find_child_box(moof, b"traf").unwrap();
        let trun = find_child_box(traf, b"trun").unwrap();
        assert_eq!(trun[8], 1, "negative CTO must emit trun v1");
        let flags = u32::from_be_bytes([0, trun[9], trun[10], trun[11]]);
        assert_ne!(flags & TRUN_FLAG_SAMPLE_CTO_PRESENT, 0);
        let cto0 = i32::from_be_bytes([trun[32], trun[33], trun[34], trun[35]]);
        let cto1 = i32::from_be_bytes([trun[44], trun[45], trun[46], trun[47]]);
        assert_eq!(cto0, 3750);
        assert_eq!(cto1, -1875);
    }

    #[test]
    fn av1_raw_obu_builds_av1c_and_strips_temporal_delimiter() {
        let seq_hdr_obu: &[u8] = &[0x0A, 0x04, 0x1A, 0x00, 0x30, 0x20];
        let td_obu: &[u8] = &[0x12, 0x00]; // OBU_TEMPORAL_DELIMITER (type=2, size=0)
        let frame_obu: &[u8] = &[0x32, 0x02, 0xAA, 0xBB]; // OBU_FRAME (type=6, size=2)

        let mut track = TrackConfig::video(Codec::Av1, 1920, 1080, 90_000);
        // Leave codec_config EMPTY to also verify lazy extraction from first keyframe!
        track.color_info = Some(VideoColorInfo {
            primaries: 9,
            transfer: 16,
            matrix: 9,
            full_range: false,
        });

        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(track).unwrap();
        let mut wire = Vec::new();
        writer.emit_init(&mut wire).unwrap();
        assert!(!writer.init_emitted(), "lazy init must wait for first packet");

        let mut sample = Vec::new();
        sample.extend_from_slice(td_obu);
        sample.extend_from_slice(seq_hdr_obu);
        sample.extend_from_slice(frame_obu);

        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 3000,
                is_keyframe: true,
                data: &sample,
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        assert_eq!(frames[0].0.frame_type, TYPE_INIT);
        let moov = find_box(&frames[0].1, b"moov").unwrap();
        let stsd = find_child_box(
            find_child_box(
                find_child_box(find_child_box(moov, b"trak").unwrap(), b"mdia").unwrap(),
                b"minf",
            )
            .unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let av01 = find_box(&stsd[16..], b"av01").expect("av01");
        let av1c = find_box(&av01[86..], b"av1C").expect("av1C");
        assert_eq!(av1c[8], 0x81);
        assert_eq!(av1c[9], 0x08); // profile=0, level=8
        assert_eq!(av1c[10], 0x4C); // high_bd=1 (0x40) | sub_x=1 (0x08) | sub_y=1 (0x04)
        assert_eq!(&av1c[12..], seq_hdr_obu);

        // TD OBU must be stripped from mdat sample payload.
        let mdat = find_box(&frames[1].1, b"mdat").unwrap();
        let mut want_sample = Vec::new();
        want_sample.extend_from_slice(seq_hdr_obu);
        want_sample.extend_from_slice(frame_obu);
        assert_eq!(&mdat[8..], &want_sample);
    }

    #[test]
    fn opus_audio_track_writes_dops_and_exact_mdat_offset() {
        let mut opus_head = Vec::new();
        opus_head.extend_from_slice(b"OpusHead");
        opus_head.push(1); // version
        opus_head.push(2); // channels
        opus_head.extend_from_slice(&312u16.to_le_bytes()); // pre_skip
        opus_head.extend_from_slice(&48_000u32.to_le_bytes()); // input_sr
        opus_head.extend_from_slice(&0u16.to_le_bytes()); // gain
        opus_head.push(0); // mapping_family

        let mut opus_track = TrackConfig::audio(Codec::Opus, 48_000, 2);
        opus_track.codec_config = opus_head;
        opus_track.default_sample_duration = 960;

        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 3,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_AUDIO,
        });
        writer.set_track(opus_track).unwrap();

        let mut wire = Vec::new();
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 960,
                is_keyframe: true,
                data: b"opus-pkt-0",
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        let moov = find_box(&frames[0].1, b"moov").unwrap();
        let trak = find_child_box(moov, b"trak").unwrap();
        let stsd_a = find_child_box(
            find_child_box(find_child_box(trak, b"mdia").unwrap(), b"minf").unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let opus_entry = find_box(&stsd_a[16..], b"Opus").expect("Opus");
        let dops = find_box(&opus_entry[36..], b"dOps").expect("dOps");
        assert_eq!(dops[8], 0); // dOps v0
        assert_eq!(dops[9], 2); // 2 channels
        assert_eq!(u16::from_be_bytes([dops[10], dops[11]]), 312); // BE pre_skip
        assert_eq!(
            u32::from_be_bytes([dops[12], dops[13], dops[14], dops[15]]),
            48_000
        );

        let part = &frames[1].1;
        let moof = find_box(part, b"moof").unwrap();
        let mdat = find_box(part, b"mdat").unwrap();
        let traf = find_child_box(moof, b"traf").unwrap();
        let trun = find_child_box(traf, b"trun").unwrap();
        let off = i32::from_be_bytes([trun[16], trun[17], trun[18], trun[19]]) as usize;
        assert_eq!(off, moof.len() + 8);
        assert_eq!(&part[off..off + 10], b"opus-pkt-0");
        assert_eq!(mdat.len(), 8 + 10);
    }

    #[test]
    fn aac_adts_synthesizes_2byte_asc_inside_esds_and_strips_adts() {
        let mut track = TrackConfig::audio(Codec::Aac, 48_000, 2);
        track.default_sample_duration = 1024;
        track.avg_bitrate = 128_000;
        track.max_bitrate = 128_000;

        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_AUDIO,
        });
        writer.set_track(track).unwrap();

        let payload = [0xDE, 0xAD, 0xBE, 0xEF];
        let frame_len = 7 + payload.len();
        let mut adts_pkt = vec![
            0xFF,
            0xF1,
            (1 << 6) | (3 << 2) | (2 >> 2),
            ((2 & 0x03) << 6) | ((frame_len >> 11) as u8 & 0x03),
            ((frame_len >> 3) & 0xFF) as u8,
            (((frame_len & 0x07) as u8) << 5) | 0x1F,
            0xFC,
        ];
        adts_pkt.extend_from_slice(&payload);

        let mut wire = Vec::new();
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 1024,
                is_keyframe: true,
                data: &adts_pkt,
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        let moov = find_box(&frames[0].1, b"moov").unwrap();
        let stsd = find_child_box(
            find_child_box(
                find_child_box(find_child_box(moov, b"trak").unwrap(), b"mdia").unwrap(),
                b"minf",
            )
            .unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let mp4a = find_box(&stsd[16..], b"mp4a").expect("mp4a");
        let esds = find_box(&mp4a[36..], b"esds").expect("esds");
        let dsi_pos = esds
            .windows(4)
            .position(|w| w == [0x05, 0x02, 0x11, 0x90])
            .expect("esds must contain 2-byte AAC-LC 48kHz stereo ASC [0x11, 0x90]");
        assert!(dsi_pos >= 12);
        assert!(esds.len() < 64);

        let mdat = find_box(&frames[1].1, b"mdat").unwrap();
        assert_eq!(&mdat[8..], &payload);
    }

    #[test]
    fn bframe_pts_rebasing_keeps_video_aligned_with_seek_anchor() {
        let mut vwriter = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 24_000,
            start_sequence: 0,
            start_segment: 6,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        vwriter.set_track(make_h264_track()).unwrap();
        let mut vwire = Vec::new();
        for (dts, pts, key) in [(-7500i64, 0i64, true), (-3750, 7500, false), (0, 3750, false)] {
            vwriter
                .push_sample(SampleInput {
                    dts,
                    pts,
                    duration: 3750,
                    is_keyframe: key,
                    data: &[0, 0, 0, 2, 0x65, 0xAA],
                })
                .unwrap();
        }
        vwriter.finish(&mut vwire).unwrap();
        let vframes = parse_wire_frames(&vwire);
        assert_eq!(vframes[1].0.frame_type, TYPE_PART);
        assert_eq!(vframes[1].0.seg_index, 6);
        assert_eq!(vframes[1].0.start_us, 24_000_000);
        let vmoof = find_box(&vframes[1].1, b"moof").unwrap();
        let vtraf = find_child_box(vmoof, b"traf").unwrap();
        let vtfdt = parse_tfdt_v1(vtraf);
        assert_eq!(vtfdt, 24 * 90_000 - 7500);
        assert_eq!(vtfdt + 7500, 24 * 90_000);
    }

    #[test]
    fn resolve_seg_index_does_not_underflow_when_cap_precedes_start_segment() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 20_000,
            start_sequence: 0,
            start_segment: 5,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.last_grid_segment = Some(3);
        writer.set_track(make_h264_track()).unwrap();
        let mut wire = Vec::new();
        for (dts, key) in [(0i64, true), (360_000, true)] {
            writer
                .push_sample(SampleInput {
                    dts,
                    pts: dts,
                    duration: 3750,
                    is_keyframe: key,
                    data: &[0, 0, 0, 2, 0x65, 0xAA],
                })
                .unwrap();
            writer.flush_fragment(&mut wire, None).unwrap();
        }
        writer.finish(&mut wire).unwrap();
        let frames = parse_wire_frames(&wire);
        assert!(frames
            .iter()
            .filter(|(h, _)| h.frame_type == TYPE_PART)
            .all(|(h, _)| h.seg_index == 3));
    }

    #[test]
    fn hevc_standalone_param_set_packet_is_skipped_from_trun() {
        let mut track = TrackConfig::video(Codec::Hevc, 1920, 1080, 90_000);
        track.default_sample_duration = 3750;

        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(track).unwrap();

        let ps_only = sample_hevc_annexb_extradata();
        let idr_only = [0, 0, 0, 1, 0x26, 0x01, 0xDE, 0xAD, 0xBE, 0xEF];

        let mut wire = Vec::new();
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 0,
                is_keyframe: true,
                data: &ps_only,
            })
            .unwrap();
        assert!(!writer.has_buffered_samples());
        assert!(writer.init_ready());

        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 3750,
                is_keyframe: true,
                data: &idr_only,
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        let moof = find_box(&frames[1].1, b"moof").unwrap();
        let traf = find_child_box(moof, b"traf").unwrap();
        let trun = find_child_box(traf, b"trun").unwrap();
        let sample_count = u32::from_be_bytes([trun[12], trun[13], trun[14], trun[15]]);
        assert_eq!(sample_count, 1, "trun must contain only the real IDR sample");
        let mdat = find_box(&frames[1].1, b"mdat").unwrap();
        assert_eq!(&mdat[8..], &[0, 0, 0, 6, 0x26, 0x01, 0xDE, 0xAD, 0xBE, 0xEF]);
    }

    #[test]
    fn standalone_init_supports_ac3_eac3_flac_and_dolby_vision_dvh1() {
        // Dolby Vision HEVC dvh1 + dvvC
        let mut dv_track = TrackConfig::video(Codec::Hevc, 3840, 2160, 90_000);
        dv_track.codec_config = sample_hevc_annexb_extradata();
        dv_track.sample_entry_type = Some(*b"dvh1");
        dv_track.dv_config_box_type = Some(*b"dvvC");
        dv_track.dv_config = Some(vec![1, 0, 16, 0x35, 0x10, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]);
        let dv_init = build_init_segment(&dv_track).expect("dv init");
        let moov = find_box(&dv_init, b"moov").unwrap();
        let stsd = find_child_box(
            find_child_box(
                find_child_box(find_child_box(moov, b"trak").unwrap(), b"mdia").unwrap(),
                b"minf",
            )
            .unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let dvh1 = find_box(&stsd[16..], b"dvh1").expect("dvh1");
        assert!(find_box(&dvh1[86..], b"hvcC").is_some());
        let dvvc = find_box(&dvh1[86..], b"dvvC").expect("dvvC");
        assert_eq!(dvvc.len(), 8 + 24);

        // AC-3 dac3
        let mut ac3_track = TrackConfig::audio(Codec::Ac3, 48_000, 6);
        ac3_track.codec_config = vec![0x0C, 0x11, 0x40];
        let ac3_init = build_init_segment(&ac3_track).expect("ac3 init");
        assert!(find_box(&ac3_init, b"moov").is_some());

        // E-AC-3 dec3
        let mut eac3_track = TrackConfig::audio(Codec::Eac3, 48_000, 6);
        eac3_track.codec_config = vec![0x0F, 0x00, 0x20, 0x0E, 0x00];
        let eac3_init = build_init_segment(&eac3_track).expect("eac3 init");
        assert!(find_box(&eac3_init, b"moov").is_some());

        // FLAC dfLa from raw 34-byte STREAMINFO (48kHz, 2ch, 16-bit)
        let mut streaminfo = [0u8; 34];
        let packed: u32 = (48_000u32 << 12) | (1u32 << 9) | (15u32 << 4);
        streaminfo[10..14].copy_from_slice(&packed.to_be_bytes());
        let mut flac_track = TrackConfig::audio(Codec::Flac, 0, 0);
        flac_track.timescale = 48_000;
        flac_track.codec_config = streaminfo.to_vec();
        let flac_init = build_init_segment(&flac_track).expect("flac init");
        let fmoov = find_box(&flac_init, b"moov").unwrap();
        let fstsd = find_child_box(
            find_child_box(
                find_child_box(find_child_box(fmoov, b"trak").unwrap(), b"mdia").unwrap(),
                b"minf",
            )
            .unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let flac_entry = find_box(&fstsd[16..], b"fLaC").expect("fLaC");
        let dfla = find_box(&flac_entry[36..], b"dfLa").expect("dfLa");
        assert_eq!(dfla.len(), 8 + 4 + 4 + 34);
    }

    #[test]
    fn standalone_segment_writer_emits_styp_and_bounded_fragments() {
        let mut w = StandaloneSegmentWriter::new(make_h264_track(), 3, true).unwrap();
        w.set_fragment_budget(40, 1024);
        let mut out = Vec::new();
        for i in 0..4u32 {
            let mut pkt = vec![0, 0, 0, 20, if i == 0 { 0x65 } else { 0x41 }];
            pkt.resize(24, i as u8);
            w.push_sample(
                SampleInput {
                    dts: (i as i64) * 3750,
                    pts: (i as i64) * 3750,
                    duration: 3750,
                    is_keyframe: i == 0,
                    data: &pkt,
                },
                &mut out,
            )
            .unwrap();
        }
        let stats = w.finish(&mut out, Some(4 * 3750)).unwrap();
        assert_eq!(stats.bytes_written as usize, out.len());
        assert_eq!(stats.sample_count, 4);
        assert!(stats.fragment_count >= 2, "expected bounded multi-fragment split");
        assert_eq!(stats.next_sequence_number, 3 + stats.fragment_count);
        assert!(find_box(&out, b"styp").is_some());
        let moof = find_box(&out, b"moof").expect("moof");
        assert_eq!(parse_mfhd_seq(moof), 3);
        let traf = find_child_box(moof, b"traf").unwrap();
        let trun = find_child_box(traf, b"trun").unwrap();
        let data_off = i32::from_be_bytes([trun[16], trun[17], trun[18], trun[19]]) as usize;
        assert_eq!(data_off, moof.len() + 8);
    }

    #[test]
    fn non_idr_tail_part_past_grid_stays_in_current_video_segment() {
        // Simulates a single-segment or batch-ending natural-GOP video segment
        // whose final non-IDR chunk crosses the nominal 4s grid boundary without
        // an IDR keyframe: it must stay in segment 0 and never open an orphan
        // non-IDR segment 1.
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 2,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(make_h264_track()).unwrap();
        let mut wire = Vec::new();
        writer.emit_init(&mut wire).unwrap();

        // IDR at t=0s (seg 0)
        writer
            .push_sample(SampleInput {
                dts: 0,
                pts: 0,
                duration: 3_750,
                is_keyframe: true,
                data: &[0, 0, 0, 3, 0x65, 0x01, 0x02],
            })
            .unwrap();
        writer.flush_fragment(&mut wire, Some(360_000)).unwrap();

        // Non-IDR tail part at t=4.04s (363_600 ticks @ 90kHz) — must stay in seg 0.
        writer
            .push_sample(SampleInput {
                dts: 363_600,
                pts: 363_600,
                duration: 3_750,
                is_keyframe: false,
                data: &[0, 0, 0, 3, 0x41, 0x03, 0x04],
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let frames = parse_wire_frames(&wire);
        let seg_dones: Vec<u32> = frames
            .iter()
            .filter(|(h, _)| h.frame_type == TYPE_SEG_DONE)
            .map(|(h, _)| h.seg_index)
            .collect();
        assert_eq!(seg_dones, vec![0], "must emit SEG_DONE only for seg 0");
        assert_eq!(frames.last().unwrap().0.frame_type, TYPE_EOS);
        let part_segs: Vec<u32> = frames
            .iter()
            .filter(|(h, _)| h.frame_type == TYPE_PART)
            .map(|(h, _)| h.seg_index)
            .collect();
        assert_eq!(part_segs, vec![0, 0], "non-IDR tail part must not start seg 1");
    }

    #[test]
    fn shared_bitstream_and_annexb_helpers_handle_exp_golomb_epb_and_start_codes() {
        // Exp-Golomb: ue(0)=1, ue(1)=010, ue(2)=011, se(1)=ue(1)=010, se(-1)=ue(2)=011, flag=1
        // Bits: 1_010_011_0 | 10_011_1_00 = 0xA6, 0x9C
        let mut br = BitReader::new(&[0xA6, 0x9C]);
        assert_eq!(br.read_ue(), Some(0));
        assert_eq!(br.read_ue(), Some(1));
        assert_eq!(br.read_ue(), Some(2));
        assert_eq!(br.read_se(), Some(1));
        assert_eq!(br.read_se(), Some(-1));
        assert_eq!(br.read_flag(), Some(true));
        assert_eq!(br.skip_bits(2), Some(()));
        assert_eq!(br.read_bits(1), None);

        // Overflowing 32+ leading zeros must safely return None.
        let mut zero_br = BitReader::new(&[0u8; 8]);
        assert_eq!(zero_br.read_ue(), None);

        // Emulation prevention byte stripping.
        assert_eq!(
            strip_emulation_prevention(&[0x00, 0x00, 0x03, 0x01, 0x00, 0x00, 0x03, 0x00, 0xAA]),
            vec![0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0xAA]
        );

        // 3-byte and 4-byte Annex-B start code scanning.
        let stream = [0x99, 0x00, 0x00, 0x01, 0x67, 0x00, 0x00, 0x00, 0x01, 0x68];
        assert_eq!(find_annexb_start_code(&stream, 0), Some((1, 3)));
        assert_eq!(find_annexb_start_code(&stream, 4), Some((5, 4)));
        assert_eq!(find_annexb_start_code(&stream, 9), None);
    }

    #[test]
    fn init_segment_emits_compliant_edts_elst_when_media_time_offset_is_positive() {
        // 1. Default media_time_offset == 0 omits edts.
        let no_edts_init = build_init_segment(&make_h264_track()).expect("init without edts");
        let moov0 = find_box(&no_edts_init, b"moov").unwrap();
        let trak0 = find_child_box(moov0, b"trak").unwrap();
        assert!(find_child_box(trak0, b"edts").is_none());

        // 2. Positive v0 media_time_offset emits edts -> elst v0 with segment_duration=0, rate=1.0.
        let mut t_v0 = make_h264_track();
        t_v0.timescale = 24_000;
        t_v0.media_time_offset = 2_002;
        let init_v0 = build_init_segment(&t_v0).expect("init with v0 elst");
        let trak_v0 = find_child_box(find_box(&init_v0, b"moov").unwrap(), b"trak").unwrap();
        let edts_v0 = find_child_box(trak_v0, b"edts").expect("edts box");
        let elst_v0 = find_child_box(edts_v0, b"elst").expect("elst box");
        assert_eq!(elst_v0.len(), 8 + 4 + 4 + 12);
        assert_eq!(elst_v0[8], 0, "elst version 0");
        assert_eq!(u32::from_be_bytes([elst_v0[12], elst_v0[13], elst_v0[14], elst_v0[15]]), 1);
        assert_eq!(u32::from_be_bytes([elst_v0[16], elst_v0[17], elst_v0[18], elst_v0[19]]), 0);
        assert_eq!(i32::from_be_bytes([elst_v0[20], elst_v0[21], elst_v0[22], elst_v0[23]]), 2_002);
        assert_eq!(i16::from_be_bytes([elst_v0[24], elst_v0[25]]), 1);
        assert_eq!(i16::from_be_bytes([elst_v0[26], elst_v0[27]]), 0);

        // 3. Large >i32::MAX media_time_offset upgrades cleanly to elst v1.
        let mut t_v1 = make_h264_track();
        t_v1.media_time_offset = (i32::MAX as i64) + 1234;
        let init_v1 = build_init_segment(&t_v1).expect("init with v1 elst");
        let trak_v1 = find_child_box(find_box(&init_v1, b"moov").unwrap(), b"trak").unwrap();
        let elst_v1 = find_child_box(find_child_box(trak_v1, b"edts").unwrap(), b"elst").unwrap();
        assert_eq!(elst_v1.len(), 8 + 4 + 4 + 20);
        assert_eq!(elst_v1[8], 1, "elst version 1");
        assert_eq!(u64::from_be_bytes(elst_v1[16..24].try_into().unwrap()), 0);
        assert_eq!(
            i64::from_be_bytes(elst_v1[24..32].try_into().unwrap()),
            (i32::MAX as i64) + 1234
        );
        assert_eq!(i16::from_be_bytes([elst_v1[32], elst_v1[33]]), 1);
        assert_eq!(i16::from_be_bytes([elst_v1[34], elst_v1[35]]), 0);
    }

    #[test]
    fn long_natural_gop_parts_do_not_collide_with_next_segment_sequence_number() {
        let mut writer = CmafWriter::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        writer.set_track(make_h264_track()).unwrap();
        let mut wire = Vec::new();
        // 80 parts (40s natural GOP at 500ms/part) in segment 0, followed by IDR starting seg 10.
        for i in 0..80u32 {
            let dts = (i as i64) * 45_000;
            writer
                .push_sample(SampleInput {
                    dts,
                    pts: dts,
                    duration: 45_000,
                    is_keyframe: i == 0,
                    data: &[0, 0, 0, 2, if i == 0 { 0x65 } else { 0x41 }, 0xAA],
                })
                .unwrap();
            writer.flush_fragment(&mut wire, None).unwrap();
        }
        writer
            .push_sample(SampleInput {
                dts: 80 * 45_000,
                pts: 80 * 45_000,
                duration: 45_000,
                is_keyframe: true,
                data: &[0, 0, 0, 2, 0x65, 0xBB],
            })
            .unwrap();
        writer.finish(&mut wire).unwrap();

        let seqs: Vec<u32> = parse_wire_frames(&wire)
            .into_iter()
            .filter(|(h, _)| h.frame_type == TYPE_PART)
            .map(|(_, payload)| parse_mfhd_seq(find_box(&payload, b"moof").unwrap()))
            .collect();
        assert_eq!(seqs.len(), 81);
        assert!(seqs.windows(2).all(|w| w[0] < w[1]), "sequence numbers must be strictly increasing");
        assert!(seqs[79] < CHUNKED_SEQUENCE_STRIDE + 1, "80-part GOP must stay below seg 1 base seq");
    }

    #[test]
    fn avcc_and_hvcc_reject_oversized_parameter_sets_without_u16_truncation() {
        // Annex-B H.264 with >65535-byte SPS must fail cleanly rather than truncating length to u16.
        let mut bad_h264 = vec![0, 0, 0, 1, 0x67, 0x64, 0x00, 0x1F];
        bad_h264.resize(4 + 66_000, 0xAA);
        bad_h264.extend_from_slice(&[0, 0, 0, 1, 0x68, 0xEE, 0x3C, 0xB0]);
        let mut t = TrackConfig::video(Codec::H264, 1280, 720, 90_000);
        t.codec_config = bad_h264;
        assert!(build_init_segment(&t).is_err());

        // Annex-B HEVC with >65535-byte PPS must fail cleanly rather than truncating length to u16.
        let mut bad_hevc = vec![
            0, 0, 0, 1, 0x42, 0x01, // SPS NAL header
            0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0xB0, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
            0x00, 0x78, 0xA0, 0x03, 0xC0, 0x80, 0x10, 0xE5, 0x8D, 0xAE, 0x49, 0x32,
            0, 0, 0, 1, 0x44, 0x01, // PPS NAL header
        ];
        bad_hevc.resize(bad_hevc.len() + 66_000, 0xBB);
        let mut th = TrackConfig::video(Codec::Hevc, 1920, 1080, 90_000);
        th.codec_config = bad_hevc;
        assert!(build_init_segment(&th).is_err());
    }

    fn extract_dec3_from_init(init: &[u8]) -> Vec<u8> {
        let moov = find_box(init, b"moov").expect("moov");
        let stsd = find_child_box(
            find_child_box(
                find_child_box(find_child_box(moov, b"trak").unwrap(), b"mdia").unwrap(),
                b"minf",
            )
            .unwrap(),
            b"stbl",
        )
        .and_then(|s| find_child_box(s, b"stsd"))
        .unwrap();
        let ec3 = find_box(&stsd[16..], b"ec-3").expect("ec-3");
        let dec3 = find_box(&ec3[36..], b"dec3").expect("dec3");
        dec3[8..].to_vec()
    }

    fn make_eac3_syncframe(
        strmtyp: u8,
        substream_id: u8,
        words: u16,
        fscod: u8,
        numblkscod: u8,
        acmod: u8,
        lfeon: u8,
        bsid: u8,
        chanmap: Option<u16>,
    ) -> Vec<u8> {
        assert!(words >= 4);
        let frmsiz = words - 1;
        let mut frame = vec![0u8; (words as usize) * 2];
        frame[0] = 0x0B;
        frame[1] = 0x77;
        frame[2] = ((strmtyp & 0x03) << 6)
            | ((substream_id & 0x07) << 3)
            | (((frmsiz >> 8) & 0x07) as u8);
        frame[3] = (frmsiz & 0xFF) as u8;
        frame[4] = ((fscod & 0x03) << 6)
            | ((numblkscod & 0x03) << 4)
            | ((acmod & 0x07) << 1)
            | (lfeon & 0x01);
        // BSI starting at byte 5:
        // bsid(5) | dialnorm(5)=0 | compre(1)=0 | [if strmtyp==1: chanmape(1) | chanmap(16)]
        let mut bits: u64 = ((bsid as u64) & 0x1F) << 59;
        // dialnorm(5)=0, compre(1)=0 -> next bit is bit 52 (offset 11 from MSB)
        if strmtyp == 1 {
            if let Some(cm) = chanmap {
                bits |= 1u64 << 52; // chanmape = 1
                bits |= (cm as u64) << 36; // chanmap(16)
            }
        }
        let bsi_bytes = bits.to_be_bytes();
        let copy_len = bsi_bytes.len().min(frame.len() - 5);
        frame[5..5 + copy_len].copy_from_slice(&bsi_bytes[..copy_len]);
        frame
    }

    #[test]
    fn eac3_dec3_parses_51_71_atmos_and_half_rate_24khz() {
        // 1. 5.1 E-AC-3 @ 48 kHz, 6 blocks, 768 words (1536 bytes) = 384 kbps.
        let pkt_51 = make_eac3_syncframe(0, 0, 768, 0, 3, 7, 1, 16, None);
        let t51 = TrackConfig::audio(Codec::Eac3, 48_000, 6);
        let init_51 = build_init_segment_with_fallback(&t51, Some(&pkt_51)).expect("5.1 init");
        let dec3_51 = extract_dec3_from_init(&init_51);
        assert_eq!(dec3_51.len(), 5);
        let hdr51 = u16::from_be_bytes([dec3_51[0], dec3_51[1]]);
        assert_eq!(hdr51 >> 3, 384, "5.1 data_rate must be 384 kbps");
        assert_eq!(hdr51 & 0x07, 0, "num_ind_sub must be 0");
        assert_eq!((dec3_51[2] >> 6) & 0x03, 0, "fscod=0 (48kHz)");
        assert_eq!((dec3_51[2] >> 1) & 0x1F, 16, "bsid=16");
        assert_eq!((dec3_51[3] >> 1) & 0x07, 7, "acmod=7 (3/2)");
        assert_eq!(dec3_51[3] & 0x01, 1, "lfeon=1");
        assert_eq!((dec3_51[4] >> 1) & 0x0F, 0, "num_dep_sub=0");

        // 2. 7.1 E-AC-3 / Atmos: 5.1 independent (768 words) + dependent substream (768 words)
        //    carrying chanmap with Lrs/Rrs (0x0200 -> chan_loc 0x080) and Lc/Rc (0x0400 -> 0x100).
        let mut pkt_71 = make_eac3_syncframe(0, 0, 768, 0, 3, 7, 1, 16, None);
        pkt_71.extend_from_slice(&make_eac3_syncframe(
            1,
            0,
            768,
            0,
            3,
            2,
            0,
            16,
            Some(0x0200), // Lrs/Rrs pair
        ));
        let t71 = TrackConfig::audio(Codec::Eac3, 48_000, 8);
        let init_71 = build_init_segment_with_fallback(&t71, Some(&pkt_71)).expect("7.1 init");
        let dec3_71 = extract_dec3_from_init(&init_71);
        assert_eq!(dec3_71.len(), 6, "7.1 dec3 with dependent substream must be 6 bytes");
        let hdr71 = u16::from_be_bytes([dec3_71[0], dec3_71[1]]);
        assert_eq!(hdr71 >> 3, 768, "7.1 total data_rate must sum both substreams (768 kbps)");
        assert_eq!(hdr71 & 0x07, 0, "num_ind_sub=0 (1 independent substream)");
        assert_eq!((dec3_71[4] >> 1) & 0x0F, 1, "num_dep_sub=1");
        let chan_loc = (((dec3_71[4] & 0x01) as u16) << 8) | (dec3_71[5] as u16);
        assert_eq!(chan_loc, 0x080, "chan_loc must signal Lrs/Rrs pair (0x080)");

        // 2b. Dependent substream without chanmape falls back to standard 7.1 Lrs/Rrs (0x080).
        let mut pkt_71_fallback = make_eac3_syncframe(0, 0, 512, 0, 3, 7, 1, 16, None);
        pkt_71_fallback.extend_from_slice(&make_eac3_syncframe(1, 0, 512, 0, 3, 2, 0, 16, None));
        let init_71_fb =
            build_init_segment_with_fallback(&t71, Some(&pkt_71_fallback)).expect("7.1 fb init");
        let dec3_71_fb = extract_dec3_from_init(&init_71_fb);
        assert_eq!(dec3_71_fb.len(), 6);
        assert_eq!(u16::from_be_bytes([dec3_71_fb[0], dec3_71_fb[1]]) >> 3, 512);
        assert_eq!((dec3_71_fb[4] >> 1) & 0x0F, 1);
        assert_eq!(
            (((dec3_71_fb[4] & 0x01) as u16) << 8) | (dec3_71_fb[5] as u16),
            0x080
        );

        // 3. 24 kHz half-rate E-AC-3 (fscod=3, fscod2=0, 6 blocks, 768 words = 192 kbps, NOT 384!).
        let pkt_24k = make_eac3_syncframe(0, 0, 768, 3, 0, 2, 0, 16, None);
        let t24k = TrackConfig::audio(Codec::Eac3, 24_000, 2);
        let init_24k = build_init_segment_with_fallback(&t24k, Some(&pkt_24k)).expect("24k init");
        let dec3_24k = extract_dec3_from_init(&init_24k);
        assert_eq!(dec3_24k.len(), 5);
        let hdr24 = u16::from_be_bytes([dec3_24k[0], dec3_24k[1]]);
        assert_eq!(hdr24 >> 3, 192, "24kHz half-rate data_rate must be 192 kbps (not 384)");
        assert_eq!((dec3_24k[2] >> 6) & 0x03, 3, "half-rate dec3 must preserve fscod=3");
        assert_eq!((dec3_24k[3] >> 1) & 0x07, 2, "acmod=2 (stereo)");
        assert_eq!(dec3_24k[3] & 0x01, 0, "lfeon=0");
    }
}
