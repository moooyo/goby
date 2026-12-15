//! Unified 32-byte big-endian mediaframe.v1 producer for goby-media-engine.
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

use std::fs::File;
use std::io::{self, Write};

pub const HEADER_SIZE: usize = 32;
pub const VERSION_1: u8 = 1;
pub const MAGIC: [u8; 2] = *b"GF";
#[allow(dead_code)]
pub const FRAMING_MEDIAFRAME_V1: &str = "mediaframe.v1";
pub const FRAMING_RAW_FMP4: &str = "raw_fmp4";

/// Matches Go StreamSplitter's 20ms lip-sync deadband before rebasing fragment tfdt.
const TIMESTAMP_REBASE_DEADBAND_US: i64 = 20_000;

/// Canonical per-segment `mfhd.sequence_number` stride for chunked deterministic-grid
/// CMAF streams (`seg_index * 64 + 1 + part_index`), guaranteeing identical strictly
/// monotonic fragment sequence numbers across sequential and random-seek transcodes.
pub const CHUNKED_SEQUENCE_STRIDE: u32 = 64;

pub const NO_SEGMENT: u32 = 0xFFFF_FFFF;
pub const NO_PART: u16 = 0xFFFF;

pub const TYPE_INIT: u8 = 0x1;
pub const TYPE_PART: u8 = 0x2;
pub const TYPE_SEG_DONE: u8 = 0x3;
pub const TYPE_EOS: u8 = 0x4;
#[allow(dead_code)]
pub const TYPE_ERROR: u8 = 0x5;
#[allow(dead_code)]
pub const TYPE_HEARTBEAT: u8 = 0x6;

pub const FLAG_IDR: u8 = 0x01;
#[allow(dead_code)]
pub const FLAG_DISCONT: u8 = 0x02;
#[allow(dead_code)]
pub const FLAG_CACHED: u8 = 0x04;
pub const FLAG_FINAL_PART: u8 = 0x08;
pub const FLAG_AUDIO: u8 = 0x10;
pub const FLAG_VIDEO: u8 = 0x20;
pub const FLAG_ARENA_OFFSET: u8 = 0x40;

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

/// Captures raw fMP4 boxes produced by libavformat inside `file_avio_write`,
/// applies canonical seek-anchor tfdt rebasing and monotonic mfhd sequencing
/// in-place, and emits structured 32-byte `mediaframe.v1` frames (`INIT`,
/// `PART`, `SEG_DONE`, `EOS`) immediately without 1-chunk buffering so Go
/// receives the first chunk as soon as it finishes encoding.
pub struct MediaFrameMuxSink {
    cfg: MediaFrameConfig,
    arena: Option<File>,
    arena_offset: u64,
    buf: Vec<u8>,
    init_acc: Vec<u8>,
    init_emitted: bool,
    pending_moof: Option<Vec<u8>>,
    timescale: u32,
    default_sample_duration: u32,
    anchor_us: i64,
    rebase_decided: bool,
    rebase_delta_ticks: i128,
    next_seq: u32,
    current_seg: Option<u32>,
    current_seg_start_us: i64,
    current_seg_dur_us: u64,
    next_part_index: u16,
    finished: bool,
}

impl MediaFrameMuxSink {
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
            buf: Vec::with_capacity(64 * 1024),
            init_acc: Vec::with_capacity(4096),
            init_emitted: false,
            pending_moof: None,
            timescale: 90_000,
            default_sample_duration: 0,
            anchor_us: anchor_ms * 1000,
            rebase_decided: false,
            rebase_delta_ticks: 0,
            next_seq,
            current_seg: None,
            current_seg_start_us: 0,
            current_seg_dur_us: 0,
            next_part_index: 0,
            finished: false,
        }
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
        let grid_us = self.cfg.grid_duration_ms.max(1000) * 1000;
        let slot = (start_us.max(0) / grid_us) as u32;
        if self.cfg.track_flags & FLAG_VIDEO == 0 {
            return slot;
        }
        // The encoder forces a closed GOP at each grid boundary, but rebasing
        // the first DTS to the seek anchor can shift the next IDR slightly
        // before the boundary. Never split the GOP at a later non-IDR part.
        let Some(current) = self.current_seg else {
            return slot.max(self.cfg.start_segment);
        };
        // Allow one frame at 12 fps; an unrelated mid-grid IDR stays in place.
        // Do not change tfdt, advance on a non-IDR early, or move backwards
        // if a very short next part still falls before the nominal boundary.
        if is_idr && slot == current {
            let next_grid_us = (i64::from(current) + 1).saturating_mul(grid_us);
            if next_grid_us.saturating_sub(start_us) <= 83_334 {
                return current.saturating_add(1);
            }
        }
        current.max(slot)
    }

    /// Feeds raw fMP4 bytes from libavformat and writes completed mediaframe.v1
    /// frames into `out`.
    pub fn push_bytes<W: Write>(&mut self, data: &[u8], out: &mut W) -> io::Result<()> {
        self.buf.extend_from_slice(data);
        self.drain_boxes(out)
    }

    /// Flushes any trailing boxes, emits `TYPE_SEG_DONE` for the last active
    /// segment (if any), and emits terminal `TYPE_EOS`.
    pub fn finish<W: Write>(&mut self, out: &mut W) -> io::Result<()> {
        if self.finished {
            return Ok(());
        }
        self.finished = true;
        self.drain_boxes(out)?;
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

    fn drain_boxes<W: Write>(&mut self, out: &mut W) -> io::Result<()> {
        let mut cursor = 0usize;
        while self.buf.len() - cursor >= 8 {
            let slice = &self.buf[cursor..];
            let sz32 = u32::from_be_bytes([slice[0], slice[1], slice[2], slice[3]]) as usize;
            let box_type = [slice[4], slice[5], slice[6], slice[7]];
            let box_size = if sz32 == 1 {
                if slice.len() < 16 {
                    break;
                }
                u64::from_be_bytes([
                    slice[8], slice[9], slice[10], slice[11], slice[12], slice[13], slice[14],
                    slice[15],
                ]) as usize
            } else if sz32 == 0 {
                break;
            } else {
                sz32
            };
            if box_size < 8 || slice.len() < box_size {
                break;
            }

            let box_bytes = slice[..box_size].to_vec();
            cursor += box_size;

            match &box_type {
                b"ftyp" | b"styp" => {
                    if !self.init_emitted {
                        self.init_acc.extend_from_slice(&box_bytes);
                    }
                }
                b"moov" => {
                    if !self.init_emitted {
                        if let Some((ts, def_dur)) = parse_moov_timing(&box_bytes) {
                            if ts > 0 {
                                self.timescale = ts;
                            }
                            self.default_sample_duration = def_dur;
                        }
                        self.init_acc.extend_from_slice(&box_bytes);
                        let init_payload = std::mem::take(&mut self.init_acc);
                        let hdr = Header {
                            frame_type: TYPE_INIT,
                            flags: self.cfg.track_flags,
                            stream_epoch: self.cfg.stream_epoch,
                            seg_index: NO_SEGMENT,
                            part_index: NO_PART,
                            start_us: 0,
                            duration_us: 0,
                            payload_len: init_payload.len() as u32,
                        };
                        self.write_payload_frame(out, hdr, &[&init_payload])?;
                        self.init_emitted = true;
                    }
                }
                b"moof" => {
                    self.pending_moof = Some(box_bytes);
                }
                b"mdat" => {
                    if let Some(mut moof) = self.pending_moof.take() {
                        let meta = parse_moof_meta(&moof, self.timescale, self.default_sample_duration);
                        let raw_us = meta.start_us;
                        if !self.rebase_decided {
                            self.rebase_decided = true;
                            if self.anchor_us > 0 {
                                let delta_us = self.anchor_us - raw_us;
                                if delta_us.abs() > TIMESTAMP_REBASE_DEADBAND_US {
                                    let anchor_ticks =
                                        (self.anchor_us as i128) * (self.timescale as i128) / 1_000_000;
                                    self.rebase_delta_ticks =
                                        anchor_ticks - (meta.start_ticks as i128);
                                }
                            }
                        }

                        let effective_ticks = if self.rebase_delta_ticks != 0 {
                            (meta.start_ticks as i128 + self.rebase_delta_ticks)
                                .clamp(0, u64::MAX as i128) as u64
                        } else {
                            meta.start_ticks
                        };
                        let start_us = if self.timescale > 0 {
                            ((effective_ticks as u128) * 1_000_000u128 / (self.timescale as u128))
                                as i64
                        } else {
                            raw_us
                        };

                        let seg_index = self.resolve_seg_index(start_us, meta.is_idr);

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
                        self.current_seg_dur_us =
                            self.current_seg_dur_us.saturating_add(meta.duration_us as u64);

                        let seq = if self.cfg.start_sequence == 0 {
                            seg_index
                                .saturating_mul(CHUNKED_SEQUENCE_STRIDE)
                                .saturating_add(1)
                                .saturating_add(part_index as u32)
                        } else {
                            let s = self.next_seq.max(1);
                            self.next_seq = s.saturating_add(1);
                            s
                        };
                        let _ = patch_moof_in_place(&mut moof, seq, self.rebase_delta_ticks);

                        self.write_part(
                            out,
                            seg_index,
                            part_index,
                            start_us,
                            meta.duration_us,
                            meta.is_idr,
                            &moof,
                            &box_bytes,
                        )?;
                    }
                }
                _ => {
                    // Ignore trailing mfra/free/skip boxes cleanly.
                }
            }
        }
        if cursor > 0 {
            self.buf.drain(..cursor);
        }
        Ok(())
    }

    fn write_payload_frame<W: Write>(
        &mut self,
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

        if let Some(ref mut arena_file) = self.arena {
            let offset = self.arena_offset;
            for c in chunks {
                if !c.is_empty() {
                    arena_file.write_all(c)?;
                }
            }
            self.arena_offset = self
                .arena_offset
                .checked_add(total_len as u64)
                .ok_or_else(|| {
                    io::Error::new(io::ErrorKind::InvalidData, "arena offset overflow")
                })?;
            hdr.flags |= FLAG_ARENA_OFFSET;
            let mut frame = [0u8; HEADER_SIZE + 8];
            frame[..HEADER_SIZE].copy_from_slice(&hdr.encode());
            frame[HEADER_SIZE..].copy_from_slice(&offset.to_be_bytes());
            out.write_all(&frame)?;
            out.flush()
        } else {
            out.write_all(&hdr.encode())?;
            for c in chunks {
                if !c.is_empty() {
                    out.write_all(c)?;
                }
            }
            Ok(())
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn write_part<W: Write>(
        &mut self,
        out: &mut W,
        seg_index: u32,
        part_index: u16,
        start_us: i64,
        duration_us: u32,
        is_idr: bool,
        moof: &[u8],
        mdat: &[u8],
    ) -> io::Result<()> {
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
            payload_len: (moof.len() + mdat.len()) as u32,
        };
        self.write_payload_frame(out, hdr, &[moof, mdat])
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

struct MoofMeta {
    start_ticks: u64,
    start_us: i64,
    duration_us: u32,
    is_idr: bool,
}

fn find_child_box_range(parent: &[u8], child_type: &[u8; 4]) -> Option<(usize, usize)> {
    let mut off = 8usize;
    while off + 8 <= parent.len() {
        let sz = u32::from_be_bytes([
            parent[off],
            parent[off + 1],
            parent[off + 2],
            parent[off + 3],
        ]) as usize;
        if sz < 8 || off + sz > parent.len() {
            break;
        }
        if &parent[off + 4..off + 8] == child_type {
            return Some((off, off + sz));
        }
        off += sz;
    }
    None
}

/// Rewrites `mfhd.sequence_number` and (when `rebase_delta_ticks != 0`) shifts
/// `traf/tfdt.baseMediaDecodeTime` in-place inside `moof`, returning the
/// resulting baseMediaDecodeTime in track timescale ticks.
fn patch_moof_in_place(moof: &mut [u8], seq: u32, rebase_delta_ticks: i128) -> Option<u64> {
    if let Some((m_start, m_end)) = find_child_box_range(moof, b"mfhd") {
        if m_end - m_start >= 16 {
            moof[m_start + 12..m_start + 16].copy_from_slice(&seq.to_be_bytes());
        }
    }
    let (t_start, t_end) = find_child_box_range(moof, b"traf")?;
    let (d_rel_start, d_rel_end) = find_child_box_range(&moof[t_start..t_end], b"tfdt")?;
    let d_start = t_start + d_rel_start;
    let d_len = d_rel_end - d_rel_start;
    if d_len < 16 {
        return None;
    }
    let version = moof[d_start + 8];
    if version == 0 && d_len >= 16 {
        let cur = u32::from_be_bytes([
            moof[d_start + 12],
            moof[d_start + 13],
            moof[d_start + 14],
            moof[d_start + 15],
        ]) as u64;
        let next = if rebase_delta_ticks != 0 {
            let shifted = (cur as i128 + rebase_delta_ticks).clamp(0, u32::MAX as i128) as u32;
            moof[d_start + 12..d_start + 16].copy_from_slice(&shifted.to_be_bytes());
            shifted as u64
        } else {
            cur
        };
        return Some(next);
    }
    if version == 1 && d_len >= 20 {
        let cur = u64::from_be_bytes([
            moof[d_start + 12],
            moof[d_start + 13],
            moof[d_start + 14],
            moof[d_start + 15],
            moof[d_start + 16],
            moof[d_start + 17],
            moof[d_start + 18],
            moof[d_start + 19],
        ]);
        let next = if rebase_delta_ticks != 0 {
            let shifted = (cur as i128 + rebase_delta_ticks).clamp(0, u64::MAX as i128) as u64;
            moof[d_start + 12..d_start + 20].copy_from_slice(&shifted.to_be_bytes());
            shifted
        } else {
            cur
        };
        return Some(next);
    }
    None
}

fn find_child_box<'a>(container: &'a [u8], want: &[u8; 4]) -> Option<&'a [u8]> {
    let mut off = 8usize;
    while off + 8 <= container.len() {
        let sz = u32::from_be_bytes([
            container[off],
            container[off + 1],
            container[off + 2],
            container[off + 3],
        ]) as usize;
        if sz < 8 || off + sz > container.len() {
            break;
        }
        if &container[off + 4..off + 8] == want {
            return Some(&container[off..off + sz]);
        }
        off += sz;
    }
    None
}

/// Extracts (timescale, default_sample_duration) from moov/trak/mdia/mdhd and moov/mvex/trex.
fn parse_moov_timing(moov: &[u8]) -> Option<(u32, u32)> {
    let mut timescale = 0u32;
    if let Some(trak) = find_child_box(moov, b"trak") {
        if let Some(mdia) = find_child_box(trak, b"mdia") {
            if let Some(mdhd) = find_child_box(mdia, b"mdhd") {
                if mdhd.len() >= 24 {
                    let version = mdhd[8];
                    if version == 0 && mdhd.len() >= 24 {
                        timescale = u32::from_be_bytes([mdhd[20], mdhd[21], mdhd[22], mdhd[23]]);
                    } else if version == 1 && mdhd.len() >= 32 {
                        timescale = u32::from_be_bytes([mdhd[28], mdhd[29], mdhd[30], mdhd[31]]);
                    }
                }
            }
        }
    }
    let mut def_dur = 0u32;
    if let Some(mvex) = find_child_box(moov, b"mvex") {
        if let Some(trex) = find_child_box(mvex, b"trex") {
            if trex.len() >= 24 {
                def_dur = u32::from_be_bytes([trex[20], trex[21], trex[22], trex[23]]);
            }
        }
    }
    if timescale > 0 || def_dur > 0 {
        Some((timescale, def_dur))
    } else {
        None
    }
}

/// Extracts (start_us, duration_us, is_idr) from the first traf inside moof.
fn parse_moof_meta(moof: &[u8], timescale: u32, trex_def_dur: u32) -> MoofMeta {
    let ts = timescale.max(1) as u64;
    let mut start_ticks = 0u64;
    let mut dur_ticks = 0u64;
    let mut tfhd_def_dur = trex_def_dur;
    let mut tfhd_def_flags = 0u32;
    let mut is_idr = false;

    if let Some(traf) = find_child_box(moof, b"traf") {
        if let Some(tfhd) = find_child_box(traf, b"tfhd") {
            if tfhd.len() >= 16 {
                let flags = u32::from_be_bytes([0, tfhd[9], tfhd[10], tfhd[11]]);
                let mut pos = 16usize;
                if flags & 0x000001 != 0 {
                    pos += 8; // base_data_offset
                }
                if flags & 0x000002 != 0 {
                    pos += 4; // sample_description_index
                }
                if flags & 0x000008 != 0 && pos + 4 <= tfhd.len() {
                    tfhd_def_dur = u32::from_be_bytes([
                        tfhd[pos],
                        tfhd[pos + 1],
                        tfhd[pos + 2],
                        tfhd[pos + 3],
                    ]);
                    pos += 4;
                }
                if flags & 0x000010 != 0 {
                    pos += 4; // default_sample_size
                }
                if flags & 0x000020 != 0 && pos + 4 <= tfhd.len() {
                    tfhd_def_flags = u32::from_be_bytes([
                        tfhd[pos],
                        tfhd[pos + 1],
                        tfhd[pos + 2],
                        tfhd[pos + 3],
                    ]);
                }
            }
        }
        if let Some(tfdt) = find_child_box(traf, b"tfdt") {
            if tfdt.len() >= 16 {
                let version = tfdt[8];
                if version == 0 && tfdt.len() >= 16 {
                    start_ticks =
                        u32::from_be_bytes([tfdt[12], tfdt[13], tfdt[14], tfdt[15]]) as u64;
                } else if version == 1 && tfdt.len() >= 20 {
                    start_ticks = u64::from_be_bytes([
                        tfdt[12], tfdt[13], tfdt[14], tfdt[15], tfdt[16], tfdt[17], tfdt[18],
                        tfdt[19],
                    ]);
                }
            }
        }
        if let Some(trun) = find_child_box(traf, b"trun") {
            if trun.len() >= 16 {
                let flags = u32::from_be_bytes([0, trun[9], trun[10], trun[11]]);
                let sample_count =
                    u32::from_be_bytes([trun[12], trun[13], trun[14], trun[15]]) as usize;
                let mut pos = 16usize;
                if flags & 0x000001 != 0 {
                    pos += 4; // data_offset
                }
                let mut first_sample_flags = tfhd_def_flags;
                let has_first_flags = (flags & 0x000004) != 0;
                if has_first_flags && pos + 4 <= trun.len() {
                    first_sample_flags = u32::from_be_bytes([
                        trun[pos],
                        trun[pos + 1],
                        trun[pos + 2],
                        trun[pos + 3],
                    ]);
                    pos += 4;
                }
                let has_dur = (flags & 0x000100) != 0;
                let has_size = (flags & 0x000200) != 0;
                let has_flags = (flags & 0x000400) != 0;
                let has_cto = (flags & 0x000800) != 0;

                for i in 0..sample_count {
                    if has_dur {
                        if pos + 4 > trun.len() {
                            break;
                        }
                        dur_ticks += u32::from_be_bytes([
                            trun[pos],
                            trun[pos + 1],
                            trun[pos + 2],
                            trun[pos + 3],
                        ]) as u64;
                        pos += 4;
                    } else {
                        dur_ticks += tfhd_def_dur as u64;
                    }
                    if has_size {
                        pos += 4;
                    }
                    if has_flags {
                        if pos + 4 <= trun.len() && i == 0 && !has_first_flags {
                            first_sample_flags = u32::from_be_bytes([
                                trun[pos],
                                trun[pos + 1],
                                trun[pos + 2],
                                trun[pos + 3],
                            ]);
                        }
                        pos += 4;
                    }
                    if has_cto {
                        pos += 4;
                    }
                }
                // ISO BMFF sample_is_non_sync_sample bit = 0x0001_0000.
                is_idr = sample_count > 0 && (first_sample_flags & 0x0001_0000) == 0;
            }
        }
    }

    let start_us = ((start_ticks as u128 * 1_000_000) / ts as u128) as i64;
    let duration_us = (((dur_ticks as u128 * 1_000_000) / ts as u128).min(u32::MAX as u128)) as u32;
    MoofMeta {
        start_ticks,
        start_us,
        duration_us,
        is_idr,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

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
            0x47, 0x46, 0x12, 0x29,
            0x00, 0x00, 0x00, 0x07,
            0x00, 0x00, 0x00, 0x1E,
            0x00, 0x03, 0x00, 0x00,
            0x00, 0x00, 0x00, 0x00, 0x07, 0x27, 0x0E, 0x00,
            0x00, 0x07, 0xA1, 0x20,
            0x00, 0x01, 0x00, 0x00,
        ];
        assert_eq!(h.encode(), want);
    }

    fn make_box(fourcc: &[u8; 4], body: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(8 + body.len());
        out.extend_from_slice(&((8 + body.len()) as u32).to_be_bytes());
        out.extend_from_slice(fourcc);
        out.extend_from_slice(body);
        out
    }

    fn make_moof(tfdt_ticks: u64, sample_dur: u32, is_idr: bool) -> Vec<u8> {
        let mut tfdt_body = Vec::new();
        tfdt_body.extend_from_slice(&[1, 0, 0, 0]); // v1
        tfdt_body.extend_from_slice(&tfdt_ticks.to_be_bytes());
        let tfdt = make_box(b"tfdt", &tfdt_body);

        let mut trun_body = Vec::new();
        // flags: 0x000104 = first_sample_flags | sample_duration
        trun_body.extend_from_slice(&[0, 0x00, 0x01, 0x04]);
        trun_body.extend_from_slice(&1u32.to_be_bytes()); // sample_count = 1
        let sample_flags: u32 = if is_idr { 0x0200_0000 } else { 0x0101_0000 };
        trun_body.extend_from_slice(&sample_flags.to_be_bytes());
        trun_body.extend_from_slice(&sample_dur.to_be_bytes());
        let trun = make_box(b"trun", &trun_body);

        let mut mfhd_body = Vec::new();
        mfhd_body.extend_from_slice(&[0, 0, 0, 0]); // v0 flags=0
        mfhd_body.extend_from_slice(&1u32.to_be_bytes()); // initial seq=1
        let mfhd = make_box(b"mfhd", &mfhd_body);

        let mut traf_body = Vec::new();
        traf_body.extend_from_slice(&tfdt);
        traf_body.extend_from_slice(&trun);
        let traf = make_box(b"traf", &traf_body);
        let mut moof_body = Vec::new();
        moof_body.extend_from_slice(&mfhd);
        moof_body.extend_from_slice(&traf);
        make_box(b"moof", &moof_body)
    }

    #[test]
    fn mux_sink_frames_init_parts_seg_done_and_eos() {
        let mut mdhd_body = vec![0u8; 16]; // v0
        mdhd_body[12..16].copy_from_slice(&90_000u32.to_be_bytes());
        let mdhd = make_box(b"mdhd", &mdhd_body);
        let mdia = make_box(b"mdia", &mdhd);
        let trak = make_box(b"trak", &mdia);
        let ftyp = make_box(b"ftyp", b"iso5");
        let moov = make_box(b"moov", &trak);

        let moof0 = make_moof(0, 22_500, true); // 0s, 250ms, IDR -> seg 0 part 0
        let mdat0 = make_box(b"mdat", b"aaaa");
        let moof1 = make_moof(22_500, 45_000, false); // 0.25s, 500ms -> seg 0 part 1
        let mdat1 = make_box(b"mdat", b"bbbb");
        let moof2 = make_moof(360_000, 45_000, true); // 4.0s, 500ms, IDR -> seg 1 part 0
        let mdat2 = make_box(b"mdat", b"cccc");

        let mut sink = MediaFrameMuxSink::new(MediaFrameConfig {
            stream_epoch: 5,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 1,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });

        let parse_frames = |wire: &[u8]| -> Vec<Header> {
            let mut off = 0usize;
            let mut frames = Vec::new();
            while off < wire.len() {
                let hdr = &wire[off..off + HEADER_SIZE];
                assert_eq!(&hdr[0..2], b"GF");
                assert_eq!(hdr[2] >> 4, VERSION_1);
                let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]);
                frames.push(Header {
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
                });
                off += HEADER_SIZE + plen as usize;
            }
            assert_eq!(off, wire.len());
            frames
        };

        // Pushing only ftyp+moov+moof0+mdat0 must emit TYPE_INIT and TYPE_PART immediately
        // without waiting for a 2nd fragment or finish() (zero 1-chunk TTFS delay).
        let mut wire = Vec::new();
        for chunk in [&ftyp, &moov, &moof0, &mdat0] {
            sink.push_bytes(chunk, &mut wire).unwrap();
        }
        let immediate = parse_frames(&wire);
        assert_eq!(
            immediate.iter().map(|f| f.frame_type).collect::<Vec<_>>(),
            vec![TYPE_INIT, TYPE_PART]
        );
        assert_eq!(immediate[1].seg_index, 0);
        assert_eq!(immediate[1].part_index, 0);
        assert_eq!(immediate[1].start_us, 0);
        assert_eq!(immediate[1].duration_us, 250_000);
        assert_ne!(immediate[1].flags & FLAG_IDR, 0);
        assert_eq!(immediate[1].flags & FLAG_FINAL_PART, 0);

        // Push 2nd fragment in seg 0 -> emitted immediately without SEG_DONE.
        for chunk in [&moof1, &mdat1] {
            sink.push_bytes(chunk, &mut wire).unwrap();
        }
        let after_second = parse_frames(&wire);
        assert_eq!(
            after_second.iter().map(|f| f.frame_type).collect::<Vec<_>>(),
            vec![TYPE_INIT, TYPE_PART, TYPE_PART]
        );
        assert_eq!(after_second[2].seg_index, 0);
        assert_eq!(after_second[2].part_index, 1);
        assert_eq!(after_second[2].flags & (FLAG_IDR | FLAG_FINAL_PART), 0);

        // Push 1st fragment in seg 1 -> emits SEG_DONE(seg 0) immediately before PART(seg 1, p0).
        for chunk in [&moof2, &mdat2] {
            sink.push_bytes(chunk, &mut wire).unwrap();
        }
        let after_seg1 = parse_frames(&wire);
        assert_eq!(
            after_seg1.iter().map(|f| f.frame_type).collect::<Vec<_>>(),
            vec![TYPE_INIT, TYPE_PART, TYPE_PART, TYPE_SEG_DONE, TYPE_PART]
        );
        assert_eq!(after_seg1[3].seg_index, 0);
        assert_eq!(after_seg1[3].start_us, 0);
        assert_eq!(after_seg1[3].duration_us, 750_000);
        assert_eq!(after_seg1[4].seg_index, 1);
        assert_eq!(after_seg1[4].part_index, 0);
        assert_ne!(after_seg1[4].flags & FLAG_IDR, 0);
        assert_eq!(after_seg1[4].flags & FLAG_FINAL_PART, 0);

        // finish() emits SEG_DONE(seg 1) followed by terminal EOS.
        sink.finish(&mut wire).unwrap();
        let all = parse_frames(&wire);
        assert_eq!(
            all.iter().map(|f| f.frame_type).collect::<Vec<_>>(),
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
            all.iter().map(|f| f.seg_index).collect::<Vec<_>>(),
            vec![NO_SEGMENT, 0, 0, 0, 1, 1, NO_SEGMENT]
        );
        assert_eq!(all[5].start_us, 4_000_000);
        assert_eq!(all[5].duration_us, 500_000);
    }

    #[test]
    fn early_grid_idr_starts_the_next_video_segment_without_retiming() {
        let mut sink = MediaFrameMuxSink::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 96_000,
            start_sequence: 0,
            start_segment: 24,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        let mut wire = Vec::new();
        let mdat = make_box(b"mdat", b"sample");
        for (ticks, sync) in [(0, true), (180_000, true), (355_500, false)] {
            sink.push_bytes(&make_moof(ticks, 900, sync), &mut wire).unwrap();
            sink.push_bytes(&mdat, &mut wire).unwrap();
            assert_eq!(sink.current_seg, Some(24));
        }
        wire.clear();
        sink.push_bytes(&make_moof(358_176, 45_000, true), &mut wire).unwrap();
        sink.push_bytes(&mdat, &mut wire).unwrap();
        assert_eq!(wire[2] & 0x0f, TYPE_SEG_DONE);
        assert_eq!(sink.current_seg, Some(25));
        assert_eq!(sink.current_seg_start_us, 99_979_733);
        assert_eq!(wire[HEADER_SIZE + 2] & 0x0f, TYPE_PART);
        assert_ne!(wire[HEADER_SIZE + 3] & FLAG_IDR, 0);
        assert_eq!(sink.resolve_seg_index(99_990_000, false), 25);
        assert_eq!(sink.resolve_seg_index(100_479_733, false), 25);
        sink.cfg.track_flags = FLAG_AUDIO;
        assert_eq!(sink.resolve_seg_index(99_979_733, true), 24);
    }

    #[test]
    fn mux_sink_rebases_tfdt_and_sequence_on_seek_anchor() {
        let mut mdhd_body = vec![0u8; 16];
        mdhd_body[12..16].copy_from_slice(&90_000u32.to_be_bytes());
        let mdhd = make_box(b"mdhd", &mdhd_body);
        let mdia = make_box(b"mdia", &mdhd);
        let trak = make_box(b"trak", &mdia);
        let ftyp = make_box(b"ftyp", b"iso5");
        let moov = make_box(b"moov", &trak);

        // Encoder starts at tfdt=0 for a seek to 24_000ms (seg 6).
        let moof0 = make_moof(0, 45_000, true);
        let mdat0 = make_box(b"mdat", b"seekdata");

        let mut sink = MediaFrameMuxSink::new(MediaFrameConfig {
            stream_epoch: 9,
            grid_duration_ms: 4000,
            anchor_start_ms: 24_000,
            start_sequence: 7,
            start_segment: 6,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        let mut wire = Vec::new();
        for chunk in [&ftyp, &moov, &moof0, &mdat0] {
            sink.push_bytes(chunk, &mut wire).unwrap();
        }
        sink.finish(&mut wire).unwrap();

        // Skip INIT frame and inspect PART frame header + rebased moof bytes.
        let init_len = u32::from_be_bytes([wire[28], wire[29], wire[30], wire[31]]) as usize;
        let part_off = HEADER_SIZE + init_len;
        let hdr = &wire[part_off..part_off + HEADER_SIZE];
        assert_eq!(hdr[2] & 0x0F, TYPE_PART);
        assert_eq!(u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]), 6);
        assert_eq!(
            i64::from_be_bytes([
                hdr[16], hdr[17], hdr[18], hdr[19], hdr[20], hdr[21], hdr[22], hdr[23]
            ]),
            24_000_000
        );
        let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
        let payload = &wire[part_off + HEADER_SIZE..part_off + HEADER_SIZE + plen];
        let moof_sz = u32::from_be_bytes([payload[0], payload[1], payload[2], payload[3]]) as usize;
        let rebased_moof = &payload[..moof_sz];
        let meta = parse_moof_meta(rebased_moof, 90_000, 0);
        assert_eq!(meta.start_ticks, 24 * 90_000);
        let (ms, me) = find_child_box_range(rebased_moof, b"mfhd").unwrap();
        assert_eq!(
            u32::from_be_bytes([
                rebased_moof[ms + 12],
                rebased_moof[ms + 13],
                rebased_moof[ms + 14],
                rebased_moof[ms + 15]
            ]),
            7
        );
        assert!(me > ms);
    }

    #[test]
    fn mux_sink_aligns_variable_hybrid_audio_schedule() {
        let mut mdhd_body = vec![0u8; 16];
        mdhd_body[12..16].copy_from_slice(&48_000u32.to_be_bytes());
        let mdhd = make_box(b"mdhd", &mdhd_body);
        let mdia = make_box(b"mdia", &mdhd);
        let trak = make_box(b"trak", &mdia);
        let ftyp = make_box(b"ftyp", b"iso5");
        let moov = make_box(b"moov", &trak);

        // Variable MKV keyframe schedule starting at segment 10:
        // slot 0 -> [40_000, 43_200), slot 1 -> [43_200, 47_900), slot 2 -> [47_900, 50_500)
        let schedule = vec![
            goby_helper_wire::SegmentWindow { start_ms: 40_000, end_ms: 43_200 },
            goby_helper_wire::SegmentWindow { start_ms: 43_200, end_ms: 47_900 },
            goby_helper_wire::SegmentWindow { start_ms: 47_900, end_ms: 50_500 },
        ];

        // Encoder starts at tfdt=0; sink rebases to 40_000ms and maps to segs 10, 11, 12.
        let moof0 = make_moof(0, 3_200 * 48, true);
        let mdat0 = make_box(b"mdat", b"aud0");
        let moof1 = make_moof(3_200 * 48, 4_700 * 48, true);
        let mdat1 = make_box(b"mdat", b"aud1");
        let moof2 = make_moof(7_900 * 48, 2_600 * 48, true);
        let mdat2 = make_box(b"mdat", b"aud2");

        let mut sink = MediaFrameMuxSink::new(MediaFrameConfig {
            stream_epoch: 12,
            grid_duration_ms: 4000,
            anchor_start_ms: 40_000,
            start_sequence: 11,
            start_segment: 10,
            schedule,
            track_flags: FLAG_AUDIO,
        });
        let mut wire = Vec::new();
        for chunk in [&ftyp, &moov, &moof0, &mdat0, &moof1, &mdat1, &moof2, &mdat2] {
            sink.push_bytes(chunk, &mut wire).unwrap();
        }
        sink.finish(&mut wire).unwrap();

        let mut off = 0usize;
        let mut part_segs = Vec::new();
        let mut part_flags = Vec::new();
        let mut done_segs = Vec::new();
        while off < wire.len() {
            let hdr = &wire[off..off + HEADER_SIZE];
            let ftype = hdr[2] & 0x0F;
            let seg = u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]);
            let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
            if ftype == TYPE_PART {
                part_segs.push(seg);
                part_flags.push(hdr[3]);
            } else if ftype == TYPE_SEG_DONE {
                done_segs.push(seg);
            }
            off += HEADER_SIZE + plen;
        }
        assert_eq!(part_segs, vec![10, 11, 12]);
        assert_eq!(done_segs, vec![10, 11, 12]);
        for fl in part_flags {
            assert_ne!(fl & FLAG_AUDIO, 0);
            assert_eq!(fl & FLAG_FINAL_PART, 0);
        }
    }

    #[test]
    fn mux_sink_uses_canonical_chunked_sequence_stride() {
        let mut mdhd_body = vec![0u8; 16];
        mdhd_body[12..16].copy_from_slice(&90_000u32.to_be_bytes());
        let mdhd = make_box(b"mdhd", &mdhd_body);
        let mdia = make_box(b"mdia", &mdhd);
        let trak = make_box(b"trak", &mdia);
        let ftyp = make_box(b"ftyp", b"iso5");
        let moov = make_box(b"moov", &trak);

        let moof0 = make_moof(0, 22_500, true); // seg 0 part 0 -> seq 1
        let mdat0 = make_box(b"mdat", b"aaaa");
        let moof1 = make_moof(22_500, 45_000, false); // seg 0 part 1 -> seq 2
        let mdat1 = make_box(b"mdat", b"bbbb");
        let moof2 = make_moof(360_000, 22_500, true); // seg 1 part 0 -> seq 65
        let mdat2 = make_box(b"mdat", b"cccc");

        let mut sink = MediaFrameMuxSink::new(MediaFrameConfig {
            stream_epoch: 1,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        });
        let mut wire = Vec::new();
        for chunk in [&ftyp, &moov, &moof0, &mdat0, &moof1, &mdat1, &moof2, &mdat2] {
            sink.push_bytes(chunk, &mut wire).unwrap();
        }
        sink.finish(&mut wire).unwrap();

        let mut off = 0usize;
        let mut seqs = Vec::new();
        while off < wire.len() {
            let hdr = &wire[off..off + HEADER_SIZE];
            let ftype = hdr[2] & 0x0F;
            let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
            if ftype == TYPE_PART {
                let payload = &wire[off + HEADER_SIZE..off + HEADER_SIZE + plen];
                let moof_sz =
                    u32::from_be_bytes([payload[0], payload[1], payload[2], payload[3]]) as usize;
                let moof = &payload[..moof_sz];
                let (ms, _) = find_child_box_range(moof, b"mfhd").unwrap();
                let seq = u32::from_be_bytes([
                    moof[ms + 12],
                    moof[ms + 13],
                    moof[ms + 14],
                    moof[ms + 15],
                ]);
                seqs.push(seq);
            }
            off += HEADER_SIZE + plen;
        }
        assert_eq!(seqs, vec![1, 2, 65]);
    }

    #[test]
    fn mux_sink_with_arena_writes_contiguous_payloads_and_40b_descriptors() {
        use std::io::{Read, Seek, SeekFrom};

        let mut mdhd_body = vec![0u8; 16];
        mdhd_body[12..16].copy_from_slice(&90_000u32.to_be_bytes());
        let mdhd = make_box(b"mdhd", &mdhd_body);
        let mdia = make_box(b"mdia", &mdhd);
        let trak = make_box(b"trak", &mdia);
        let ftyp = make_box(b"ftyp", b"iso5");
        let moov = make_box(b"moov", &trak);

        let moof0 = make_moof(0, 22_500, true);
        let mdat0 = make_box(b"mdat", b"part-zero-bytes");
        let moof1 = make_moof(22_500, 45_000, false);
        let mdat1 = make_box(b"mdat", b"part-one-bytes");
        let moof2 = make_moof(360_000, 45_000, true);
        let mdat2 = make_box(b"mdat", b"seg-one-part-zero");

        let cfg = MediaFrameConfig {
            stream_epoch: 11,
            grid_duration_ms: 4000,
            anchor_start_ms: 0,
            start_sequence: 0,
            start_segment: 0,
            schedule: Vec::new(),
            track_flags: FLAG_VIDEO,
        };

        // Run inline baseline first to compare exact payloads.
        let mut inline_sink = MediaFrameMuxSink::new(cfg.clone());
        let mut inline_wire = Vec::new();
        for chunk in [&ftyp, &moov, &moof0, &mdat0, &moof1, &mdat1, &moof2, &mdat2] {
            inline_sink.push_bytes(chunk, &mut inline_wire).unwrap();
        }
        inline_sink.finish(&mut inline_wire).unwrap();

        let mut expected_payloads: Vec<(u8, u32, Vec<u8>)> = Vec::new();
        {
            let mut off = 0usize;
            while off < inline_wire.len() {
                let hdr = &inline_wire[off..off + HEADER_SIZE];
                let ftype = hdr[2] & 0x0F;
                let seg = u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]);
                let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                assert_eq!(hdr[3] & FLAG_ARENA_OFFSET, 0);
                if ftype == TYPE_INIT || ftype == TYPE_PART {
                    expected_payloads.push((
                        ftype,
                        seg,
                        inline_wire[off + HEADER_SIZE..off + HEADER_SIZE + plen].to_vec(),
                    ));
                }
                off += HEADER_SIZE + plen;
            }
        }

        // Run Arena mode with an unlinked temp file.
        let tmp_path = std::env::temp_dir().join(format!(
            "goby-mediaframe-arena-test-{}.bin",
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

        let mut arena_sink = MediaFrameMuxSink::with_arena(cfg, Some(arena_w));
        let mut arena_wire = Vec::new();
        for chunk in [&ftyp, &moov, &moof0, &mdat0, &moof1, &mdat1, &moof2, &mdat2] {
            arena_sink.push_bytes(chunk, &mut arena_wire).unwrap();
        }
        arena_sink.finish(&mut arena_wire).unwrap();

        // Parse 40-byte arena descriptors and verify exact byte parity + contiguity.
        let mut off = 0usize;
        let mut expected_arena_off = 0u64;
        let mut got_payloads: Vec<(u8, u32, Vec<u8>)> = Vec::new();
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
                let desc = u64::from_be_bytes([
                    arena_wire[off],
                    arena_wire[off + 1],
                    arena_wire[off + 2],
                    arena_wire[off + 3],
                    arena_wire[off + 4],
                    arena_wire[off + 5],
                    arena_wire[off + 6],
                    arena_wire[off + 7],
                ]);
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
}
