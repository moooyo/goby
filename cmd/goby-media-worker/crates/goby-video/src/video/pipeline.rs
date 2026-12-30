use std::ffi::{c_int, c_void};
use std::fs::File;
use std::ptr;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{mpsc, Arc};

use goby_helper_wire::{CancelState, JobResult, JobStartPayload, SeekRequest};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, to_cstring, AvCodecCtx,
    AvFormatInput, AvFrame, AvPacket, OpenInput,
};
use goby_mediaframe::{CmafFileOutput, MediaFrameConfig};
use goby_placebo::OutputPoolKind;

use crate::hw_device::{
    hw_get_format, is_hw_backend_name, parse_hw_backend_type, HwDecodeOpaque, PersistentHwState,
};
use crate::session::{CachedStreamSession, StreamSessionKey};

use super::bitmap_sub::{BitmapCue, BitmapSubtitleBurner};
use super::color::{
    has_bitmap_subtitle_burn, is_dolby_vision_source, is_hdr10_compat_dolby_vision,
    should_preserve_hdr,
};
use super::encoder::{resolve_video_encoder_name, FrameProcessor, VideoEncPipe};
use super::placebo_route::can_use_direct_placebo_pipeline;

/// Half-millisecond boundary tolerance applied symmetrically at window start
/// trim, window `duration_ms` stop, and grid IDR forcing so integer-millisecond
/// natural-GOP boundaries (e.g. 23.976fps 4170.833ms rounded to 4171ms) neither
/// clip the start keyframe nor leak the next segment's first frame.
pub(super) const SUB_MS_BOUNDARY_TOL_US: i64 = 500;

#[inline]
pub(super) fn is_frame_before_window_start(frame_us: i64, target_start_us: i64) -> bool {
    frame_us < target_start_us.saturating_sub(SUB_MS_BOUNDARY_TOL_US)
}

#[inline]
pub(super) fn is_rel_us_past_duration(rel_us: i64, duration_ms: i64) -> bool {
    duration_ms > 0 && rel_us.saturating_add(SUB_MS_BOUNDARY_TOL_US) >= duration_ms.saturating_mul(1000)
}

/// Validates whether `(decode_backend, encode_backend)` can be paired on the
/// warm `PersistentHwState`, supporting hybrid hardware pairings (e.g. Vulkan
/// Video decode -> VA-API/NVENC/QSV encode, VA-API decode -> QSV encode, or
/// software decode -> HW encode) while rejecting genuinely unsupported pairs.
pub(crate) fn validate_hw_backend_pair(
    hw: &PersistentHwState,
    decode_backend: &str,
    encode_backend: &str,
    burn_bitmap: bool,
    direct_placebo_eligible: bool,
) -> Result<(bool, bool, ffi::AVHWDeviceType), JobResult> {
    let use_hw_encode = is_hw_backend_name(encode_backend);
    let want_hw_decode =
        (!burn_bitmap || direct_placebo_eligible) && is_hw_backend_name(decode_backend);
    let effective_decode = if want_hw_decode {
        decode_backend
    } else {
        "software"
    };
    if !hw.supports_backend_pair(effective_decode, encode_backend) {
        if use_hw_encode && !hw.supports_hw_encode_backend(encode_backend) {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!(
                    "requested encode_backend '{}' unavailable on warm helper (active '{}')",
                    encode_backend, hw.hw_backend
                ),
            ));
        }
        return Err(JobResult::error(
            "unsupported",
            true,
            format!(
                "requested decode_backend '{}' unavailable on warm helper (active '{}')",
                decode_backend, hw.hw_backend
            ),
        ));
    }
    let dec_hw_type = if want_hw_decode {
        parse_hw_backend_type(decode_backend)
    } else {
        ffi::AV_HWDEVICE_TYPE_NONE
    };
    Ok((use_hw_encode, want_hw_decode, dec_hw_type))
}

/// Bounded ring capacity between Stage 1 (Demux+Decode) and Stage 2 (Render).
/// Preserves generous headroom inside the 32-surface hardware decode pool.
const PIPELINE_Q1_CAPACITY: usize = 3;

/// Bounded ring capacity between Stage 2 (Render) and Stage 3 (Encode+CMAF).
/// Preserves generous headroom inside the 16-surface hardware encode pool.
const PIPELINE_Q2_CAPACITY: usize = 3;

/// Pre-allocated `AvFrame` free-list ring capacity for Stage 1 <-> Stage 2.
/// Covers `Q1[3]` + Stage 1 active decode slot + Stage 2 active render + 1 VA-API overlap slot.
const Q1_FRAME_RING_SIZE: usize = 6;

/// Pre-allocated `AvFrame` free-list ring capacity for Stage 2 <-> Stage 3.
/// Covers `Q2[3]` + Stage 2 render slot + Stage 3 encode slot + headroom.
const Q2_FRAME_RING_SIZE: usize = 6;

/// Uniquely owned `AvFrame` transferred between pipeline stages.
///
/// SAFETY: `AVFrame` owns its struct allocation exclusively and uses thread-safe
/// atomic reference counting (`AVBufferRef` + mutex-protected `AVBufferPool`)
/// for underlying pixel/HW-surface buffers.
struct SendAvFrame(AvFrame);
unsafe impl Send for SendAvFrame {}

/// Unrefs `frame` immediately (releasing any underlying HW surface / pixel
/// buffer back to its pool) and returns the empty `AVFrame` shell to the
/// non-blocking return ring. Never blocks on shutdown or ring overflow.
#[inline]
fn recycle_av_frame(mut frame: AvFrame, ret_tx: &mpsc::SyncSender<SendAvFrame>) {
    frame.unref();
    let _ = ret_tx.try_send(SendAvFrame(frame));
}

/// Acquires a recycled empty `AvFrame` shell from the return ring without
/// blocking, falling back to `AvFrame::alloc()` only if the ring is momentarily
/// empty.
#[inline]
fn acquire_recycled_frame(ret_rx: Option<&mpsc::Receiver<SendAvFrame>>) -> Option<AvFrame> {
    if let Some(rx) = ret_rx {
        if let Ok(SendAvFrame(frame)) = rx.try_recv() {
            return Some(frame);
        }
    }
    AvFrame::alloc()
}

fn preseed_frame_ring(ret_tx: &mpsc::SyncSender<SendAvFrame>, count: usize) {
    for _ in 0..count {
        if let Some(frame) = AvFrame::alloc() {
            if ret_tx.try_send(SendAvFrame(frame)).is_err() {
                break;
            }
        }
    }
}

struct SeekBarrier {
    start_ms: i64,
    start_seg: u32,
    end_seg: u32,
    seek_epoch: u64,
    seek_anchor_ms: i64,
    grid_ms: i64,
    arena_file: Option<File>,
}

impl SeekBarrier {
    fn into_output(self, out: File, cancel: &Arc<CancelState>) -> CmafFileOutput {
        let framing = MediaFrameConfig {
            stream_epoch: self.seek_epoch as u32,
            grid_duration_ms: self.grid_ms,
            anchor_start_ms: self.seek_anchor_ms,
            start_sequence: 0,
            start_segment: self.start_seg,
            schedule: Vec::new(),
            track_flags: goby_mediaframe::FLAG_VIDEO,
        };
        CmafFileOutput::new(out, self.arena_file, framing, cancel).with_end_segment(self.end_seg)
    }
}

struct DecodedFrameMsg {
    frame: SendAvFrame,
    frame_us: i64,
    rel_us: i64,
    bitmap_cue: Option<Arc<BitmapCue>>,
}

struct RenderedFrameMsg {
    frame: SendAvFrame,
    rel_us: i64,
}

enum Stage1Event {
    Frame(DecodedFrameMsg),
    SeekReset(SeekBarrier),
}

enum Stage2Event {
    Frame(RenderedFrameMsg),
    SeekReset(SeekBarrier),
}

enum DemuxDecodeEvent {
    Frame {
        frame: AvFrame,
        frame_us: i64,
        bitmap_cue: Option<Arc<BitmapCue>>,
    },
    SeekPending,
    Eof,
    Stopped,
}

/// Single unified packet-demux, pre-roll trim, video decode, interleaved bitmap
/// subtitle decode, and EOF flush state machine shared by cold-init (frame 0)
/// and Stage 1 of the 3-stage scoped pipeline.
struct VideoDemuxDecoder<'a> {
    ifmt: &'a mut AvFormatInput,
    vdec_ctx: &'a mut AvCodecCtx,
    sub_burner: Option<&'a mut BitmapSubtitleBurner>,
    vidx: i32,
    pre_roll_ms: i64,
    timing: DemuxTimingState,
    pkt: AvPacket,
    vdec_frame: AvFrame,
    has_pending_pkt: bool,
    flushing: bool,
    eof: bool,
    emitted_frames: i64,
}

// SAFETY: Exclusive `&mut` borrows (`ifmt`, `vdec_ctx`, `sub_burner`) and
// uniquely owned `AvPacket`/`AvFrame` guarantee only Stage 1 accesses these
// libav contexts while moved into the scoped thread.
unsafe impl Send for VideoDemuxDecoder<'_> {}

impl<'a> VideoDemuxDecoder<'a> {
    #[allow(clippy::too_many_arguments)]
    fn new(
        ifmt: &'a mut AvFormatInput,
        vdec_ctx: &'a mut AvCodecCtx,
        sub_burner: Option<&'a mut BitmapSubtitleBurner>,
        vidx: i32,
        pre_roll_ms: i64,
        timing: DemuxTimingState,
        initial_emitted: i64,
    ) -> Result<Self, JobResult> {
        let (Some(pkt), Some(vdec_frame)) = (AvPacket::alloc(), AvFrame::alloc()) else {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate demux/decode packet and frame buffers",
            ));
        };
        Ok(Self {
            ifmt,
            vdec_ctx,
            sub_burner,
            vidx,
            pre_roll_ms,
            timing,
            pkt,
            vdec_frame,
            has_pending_pkt: false,
            flushing: false,
            eof: false,
            emitted_frames: initial_emitted,
        })
    }

    fn ifmt_mut_ptr(&mut self) -> *mut ffi::AVFormatContext {
        self.ifmt.as_mut_ptr()
    }

    fn compute_rel_us_and_advance(
        &mut self,
        frame_us: i64,
        step_us: i64,
        duration_ms: i64,
    ) -> Option<i64> {
        let rel_us =
            self.timing
                .compute_rel_us(frame_us, self.emitted_frames, step_us, av_nopts());
        if is_rel_us_past_duration(rel_us, duration_ms) {
            return None;
        }
        self.emitted_frames += 1;
        Some(rel_us)
    }

    /// Repositions the demuxer, flushes the video decoder & optional bitmap
    /// subtitle decoder, and resets `DemuxTimingState` for an in-place `OpSeek`.
    fn apply_seek(
        &mut self,
        seek: SeekRequest,
        default_grid_ms: i64,
        initial_duration_ms: i64,
    ) -> Result<(SeekBarrier, i64), JobResult> {
        if !self.ifmt.is_seekable() {
            return Err(JobResult::error(
                "seek_failed",
                true,
                "in-place OpSeek requires a seekable input stream",
            ));
        }

        self.pkt.unref();
        self.vdec_frame.unref();
        self.has_pending_pkt = false;
        self.flushing = false;
        self.eof = false;
        self.emitted_frames = 0;

        self.ifmt.reset_for_seek();

        let nopts = av_nopts();
        let start_time = unsafe { (*self.ifmt.as_mut_ptr()).start_time };
        let base_us = if start_time != nopts { start_time } else { 0 };
        let start_ms = seek.spec.start_ms.max(0);
        let pre_roll_ms = if seek.spec.pre_roll_ms > 0 {
            seek.spec.pre_roll_ms
        } else {
            self.pre_roll_ms
        };
        let seek_ms = if pre_roll_ms > 0 {
            start_ms.saturating_sub(pre_roll_ms)
        } else {
            start_ms
        };

        let serr = unsafe {
            ffi::av_seek_frame(
                self.ifmt.as_mut_ptr(),
                -1,
                base_us + seek_ms * 1000,
                ffi::AVSEEK_FLAG_BACKWARD as c_int,
            )
        };
        if serr < 0 {
            return Err(JobResult::error(
                "seek_failed",
                true,
                format!("in-place OpSeek av_seek_frame failed: {}", av_err_string(serr)),
            ));
        }

        unsafe {
            ffi::avcodec_flush_buffers(self.vdec_ctx.as_mut_ptr());
        }
        if let Some(ref mut b) = self.sub_burner {
            b.flush();
        }

        let trim_enabled = start_ms > 0;
        let target_start_us = base_us + start_ms * 1000;
        self.timing = DemuxTimingState {
            in_vstream_tb: self.timing.in_vstream_tb,
            is_seekable: true,
            trim_enabled,
            first_ts_seen: start_time != nopts || start_ms > 0,
            base_us,
            target_start_us,
            rel_origin_set: trim_enabled,
            rel_origin_us: target_start_us,
        };

        let grid_ms = if seek.spec.segment_grid_ms > 0 {
            seek.spec.segment_grid_ms
        } else if default_grid_ms > 0 {
            default_grid_ms
        } else {
            4000
        };
        let start_seg = if seek.spec.start_seg >= 0 {
            seek.spec.start_seg as u32
        } else {
            (start_ms / grid_ms) as u32
        };
        let seek_anchor_ms = if seek.spec.seek_anchor_ms > 0 {
            seek.spec.seek_anchor_ms
        } else {
            start_ms
        };
        let new_duration_ms = if seek.spec.duration_ms > 0 {
            seek.spec.duration_ms
        } else if seek.spec.segment_count > 0 {
            (seek.spec.segment_count as i64).saturating_mul(grid_ms)
        } else if seek.spec.total_duration_ms > start_ms {
            seek.spec.total_duration_ms - start_ms
        } else {
            initial_duration_ms
        };

        Ok((
            SeekBarrier {
                start_ms,
                start_seg,
                end_seg: if seek.spec.segment_count > 0 {
                    start_seg.saturating_add(seek.spec.segment_count as u32)
                } else {
                    0
                },
                seek_epoch: seek.spec.seek_epoch,
                seek_anchor_ms,
                grid_ms,
                arena_file: seek.arena_file,
            },
            new_duration_ms,
        ))
    }

    /// Advances the demuxer and decoder until the next non-trimmed visible
    /// video frame is produced, an in-band `OpSeek` arrives, container + DPB
    /// flush reaches EOF, or `should_stop()` triggers early shutdown.
    fn next_frame(
        &mut self,
        should_stop: &impl Fn() -> bool,
        cancel: &CancelState,
        ret_q1_rx: Option<&mpsc::Receiver<SendAvFrame>>,
    ) -> Result<DemuxDecodeEvent, JobResult> {
        if self.eof {
            return Ok(DemuxDecodeEvent::Eof);
        }
        let nopts = av_nopts();
        let eagain = av_err_eagain();
        let eof = av_err_eof();

        loop {
            // 1. Drain any ready decoded frames before reading/sending more packets.
            loop {
                if should_stop() {
                    return Ok(DemuxDecodeEvent::Stopped);
                }
                if cancel.has_seek() {
                    return Ok(DemuxDecodeEvent::SeekPending);
                }
                let rerr = unsafe {
                    ffi::avcodec_receive_frame(
                        self.vdec_ctx.as_mut_ptr(),
                        self.vdec_frame.as_mut_ptr(),
                    )
                };
                if rerr == eagain {
                    break;
                }
                if rerr == eof {
                    self.eof = true;
                    return Ok(DemuxDecodeEvent::Eof);
                }
                if rerr < 0 {
                    if self.flushing {
                        self.eof = true;
                        return Ok(DemuxDecodeEvent::Eof);
                    }
                    return Err(JobResult::error(
                        "video_decode_failed",
                        true,
                        format!("avcodec_receive_frame failed: {}", av_err_string(rerr)),
                    ));
                }

                let frame_us = unsafe {
                    stamp_and_extract_frame_us(
                        self.vdec_frame.as_mut_ptr(),
                        self.timing.in_vstream_tb,
                        nopts,
                    )
                };
                if self.timing.trim_enabled
                    && frame_us != nopts
                    && is_frame_before_window_start(frame_us, self.timing.target_start_us)
                {
                    self.vdec_frame.unref();
                    continue;
                }

                let bitmap_cue = if frame_us != nopts {
                    self.sub_burner
                        .as_deref_mut()
                        .and_then(|b| b.active_cue_snapshot(frame_us))
                } else {
                    None
                };

                let Some(next_buf) = acquire_recycled_frame(ret_q1_rx) else {
                    self.vdec_frame.unref();
                    return Err(JobResult::error(
                        "oom",
                        false,
                        "failed to allocate decoded AvFrame",
                    ));
                };
                let owned_frame = std::mem::replace(&mut self.vdec_frame, next_buf);
                return Ok(DemuxDecodeEvent::Frame {
                    frame: owned_frame,
                    frame_us,
                    bitmap_cue,
                });
            }

            if self.flushing {
                self.eof = true;
                return Ok(DemuxDecodeEvent::Eof);
            }

            // 2. Resend a previously EAGAIN-stalled packet once the output queue is drained.
            if self.has_pending_pkt {
                if should_stop() {
                    self.pkt.unref();
                    self.has_pending_pkt = false;
                    return Ok(DemuxDecodeEvent::Stopped);
                }
                if cancel.has_seek() {
                    self.pkt.unref();
                    self.has_pending_pkt = false;
                    return Ok(DemuxDecodeEvent::SeekPending);
                }
                let serr = unsafe {
                    ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), self.pkt.as_ptr())
                };
                if serr == eagain {
                    // Decoder refused send_packet immediately after draining receive_frame:
                    // drop wedged packet instead of spinning infinitely.
                    self.pkt.unref();
                    self.has_pending_pkt = false;
                } else if serr < 0 {
                    let (pts, size) = unsafe { ((*self.pkt.as_ptr()).pts, (*self.pkt.as_ptr()).size) };
                    self.pkt.unref();
                    self.has_pending_pkt = false;
                    return Err(JobResult::error(
                        "video_decode_failed",
                        true,
                        format!(
                            "avcodec_send_packet failed at pts={pts}, bytes={size}, emitted={}: {}",
                            self.emitted_frames,
                            av_err_string(serr)
                        ),
                    ));
                } else {
                    self.pkt.unref();
                    self.has_pending_pkt = false;
                    continue;
                }
            }

            // 3. Demux packets until one video packet is fed (or EOF triggers flush).
            loop {
                if should_stop() {
                    return Ok(DemuxDecodeEvent::Stopped);
                }
                if cancel.has_seek() {
                    return Ok(DemuxDecodeEvent::SeekPending);
                }
                let err = unsafe {
                    ffi::av_read_frame(self.ifmt.as_mut_ptr(), self.pkt.as_mut_ptr())
                };
                if err == eof {
                    self.flushing = true;
                    unsafe {
                        let _ = ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), ptr::null());
                    }
                    break;
                }
                if err < 0 {
                    if cancel.is_canceled_or_shutdown() || should_stop() {
                        return Ok(DemuxDecodeEvent::Stopped);
                    }
                    return Err(JobResult::error(
                        "read_failed",
                        false,
                        format!("av_read_frame failed: {}", av_err_string(err)),
                    ));
                }

                let stream_idx = unsafe { (*self.pkt.as_ptr()).stream_index };
                if stream_idx == self.vidx {
                    unsafe {
                        self.timing
                            .observe_packet_ts(self.pkt.as_ptr(), self.pre_roll_ms, nopts);
                    }
                    let serr = unsafe {
                        ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), self.pkt.as_ptr())
                    };
                    if serr == eagain {
                        self.has_pending_pkt = true;
                        break;
                    }
                    if serr < 0 {
                        let (pts, size) =
                            unsafe { ((*self.pkt.as_ptr()).pts, (*self.pkt.as_ptr()).size) };
                        self.pkt.unref();
                        return Err(JobResult::error(
                            "video_decode_failed",
                            true,
                            format!(
                                "avcodec_send_packet failed at pts={pts}, bytes={size}, emitted={}: {}",
                                self.emitted_frames,
                                av_err_string(serr)
                            ),
                        ));
                    }
                    self.pkt.unref();
                    break;
                } else if let Some(burner) = self
                    .sub_burner
                    .as_deref_mut()
                    .filter(|b| stream_idx == b.stream_index())
                {
                    let sub_tb = burner.stream_time_base();
                    burner.decode_packet(self.pkt.as_ptr(), sub_tb);
                    self.pkt.unref();
                } else {
                    self.pkt.unref();
                }
            }
        }
    }
}

/// 1-frame VA-API GPU overlap slot held on Stage 2 so frame N+1 can be
/// submitted via `pl_gpu_flush` while the GPU finishes writing frame N.
/// Keeps `src` alive until `wait_vaapi_frame(dst)` completes so the decoder
/// cannot recycle `src`'s VA-API surface while Vulkan is still sampling it.
struct PendingVaapiFrame {
    src: AvFrame,
    dst: AvFrame,
    rel_us: i64,
}

#[derive(Clone, Copy)]
struct DemuxTimingState {
    in_vstream_tb: ffi::AVRational,
    is_seekable: bool,
    trim_enabled: bool,
    first_ts_seen: bool,
    base_us: i64,
    target_start_us: i64,
    rel_origin_set: bool,
    rel_origin_us: i64,
}

impl DemuxTimingState {
    unsafe fn observe_packet_ts(&mut self, pkt: *const ffi::AVPacket, pre_roll_ms: i64, nopts: i64) {
        // Never overwrite an explicit seek target/origin with the backward-seeked
        // pre-roll keyframe PTS when container `start_time == AV_NOPTS_VALUE`.
        if self.first_ts_seen || (self.is_seekable && self.trim_enabled) {
            return;
        }
        let pkt_ts = if (*pkt).pts != nopts {
            (*pkt).pts
        } else {
            (*pkt).dts
        };
        if pkt_ts != nopts {
            self.first_ts_seen = true;
            self.base_us = ffi::av_rescale_q(pkt_ts, self.in_vstream_tb, rational(1, 1_000_000));
            self.target_start_us = if !self.is_seekable && pre_roll_ms > 0 {
                self.base_us + pre_roll_ms * 1000
            } else {
                self.base_us
            };
            self.rel_origin_us = self.target_start_us;
        }
    }

    fn compute_rel_us(
        &mut self,
        frame_us: i64,
        emitted_frames: i64,
        step_us: i64,
        nopts: i64,
    ) -> i64 {
        let eff_frame_us = if frame_us != nopts {
            frame_us
        } else {
            (if self.rel_origin_set {
                self.rel_origin_us
            } else {
                self.target_start_us
            }) + emitted_frames * step_us
        };
        if !self.rel_origin_set {
            self.rel_origin_set = true;
            self.rel_origin_us = self.target_start_us.min(eff_frame_us);
        }
        (eff_frame_us - self.rel_origin_us).max(0)
    }
}

unsafe fn stamp_and_extract_frame_us(
    frame: *mut ffi::AVFrame,
    in_vstream_tb: ffi::AVRational,
    nopts: i64,
) -> i64 {
    let fts = if (*frame).best_effort_timestamp != nopts {
        (*frame).best_effort_timestamp
    } else {
        (*frame).pts
    };
    (*frame).pts = fts;
    if fts != nopts {
        ffi::av_rescale_q(fts, in_vstream_tb, rational(1, 1_000_000))
    } else {
        nopts
    }
}

pub fn resolve_chunk_duration_ms(grid_ms: i64, chunk_ms: i64) -> i64 {
    let grid = if grid_ms <= 0 { 4000 } else { grid_ms };
    if chunk_ms < 0 {
        return 0;
    }
    if chunk_ms == 0 {
        return if grid >= 2000 { 500 } else { 0 };
    }
    if chunk_ms < grid {
        chunk_ms
    } else {
        0
    }
}

pub fn resolve_first_chunk_duration_ms(chunk_ms: i64) -> i64 {
    if chunk_ms >= 400 {
        (chunk_ms / 2).clamp(200, 250)
    } else {
        chunk_ms
    }
}

fn attach_video_track_and_emit_init(
    cmaf: &mut CmafFileOutput,
    vp: &mut VideoEncPipe<'_>,
    vcodec: &str,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    let vcfg = vp.track_config(vcodec)?;
    cmaf.set_track(vcfg)
        .map_err(|e| JobResult::error("mux_init_failed", true, e))?;
    if let Err(e) = cmaf.emit_init() {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(vp.enc.encoded_frames));
        }
        return Err(JobResult::error(
            "mux_header_failed",
            true,
            format!("emit CMAF video init failed: {}", e),
        ));
    }
    Ok(())
}

/// Tier 3: video-only `window_cmaf` execution (SW & zero-copy GPU VA-API /
/// NVENC / QSV / VideoToolbox / Vulkan + direct `libplacebo` HDR/subtitle GPU).
pub fn run_window_cmaf(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    in_file: Option<File>,
    out_file: File,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let burn_bitmap = has_bitmap_subtitle_burn(job);
    if !job.burn_subtitle_codec.trim().is_empty() && !burn_bitmap {
        return JobResult::error(
            "invalid_stream",
            true,
            "bitmap subtitle burn-in requires non-negative burn_subtitle_stream_index",
        );
    }
    let preserve_hdr = should_preserve_hdr(job);
    let direct_placebo_eligible = can_use_direct_placebo_pipeline(job, hw);
    let allow_vk_hdr = direct_placebo_eligible;
    if is_dolby_vision_source(&job.source_hdr)
        && !preserve_hdr
        && !allow_vk_hdr
        && !is_hdr10_compat_dolby_vision(job)
    {
        return JobResult::error(
            "unsupported",
            false,
            "dolby vision profile 5 tone-mapping requires vulkan libplacebo filter",
        );
    }
    if job.filter_backend.eq_ignore_ascii_case("vulkan") && !allow_vk_hdr {
        return JobResult::error(
            "unsupported",
            true,
            "vulkan libplacebo filter requested but unavailable on helper",
        );
    }

    let vcodec = if job.video_codec.is_empty() {
        "h264"
    } else {
        job.video_codec.as_str()
    };
    let (use_hw_encode, want_hw_decode, dec_hw_type) = match validate_hw_backend_pair(
        hw,
        &job.decode_backend,
        &job.encode_backend,
        burn_bitmap,
        direct_placebo_eligible,
    ) {
        Ok(v) => v,
        Err(res) => return res,
    };

    let Some(enc_name) = resolve_video_encoder_name(vcodec, &job.encode_backend) else {
        return JobResult::error(
            "unsupported",
            true,
            format!(
                "unsupported video_codec '{}' for backend '{}'",
                vcodec, job.encode_backend
            ),
        );
    };
    let has_enc = unsafe {
        let n = to_cstring(enc_name).unwrap();
        !ffi::avcodec_find_encoder_by_name(n.as_ptr()).is_null()
            || (enc_name == "libsvtav1" && {
                let fb = to_cstring("libaom-av1").unwrap();
                !ffi::avcodec_find_encoder_by_name(fb.as_ptr()).is_null()
            })
    };
    if !has_enc {
        return JobResult::error(
            "unsupported",
            true,
            format!("video encoder '{}' not compiled into libavcodec", enc_name),
        );
    }

    // Both direct libplacebo and direct CPU pipelines are zero-libavfilter and
    // safely seekable across consecutive windows (including interlaced + subtitle burn-in).
    let session_key = StreamSessionKey::from_job_with_options(job, in_file.as_ref(), true);

    let grid_ms = if job.grid_duration_ms > 0 {
        job.grid_duration_ms
    } else {
        4000
    };
    let start_seg = if job.start_segment >= 0 {
        job.start_segment as u32
    } else {
        (job.start_ms.max(0) / grid_ms) as u32
    };
    let framing = MediaFrameConfig {
        stream_epoch: job.stream_epoch,
        grid_duration_ms: grid_ms,
        anchor_start_ms: job.start_ms,
        start_sequence: 0,
        start_segment: start_seg,
        schedule: Vec::new(),
        track_flags: goby_mediaframe::FLAG_VIDEO,
    };

    let out_file_dup = out_file.try_clone().ok();
    let mut cmaf = CmafFileOutput::new(out_file, arena_file, framing, cancel)
        .with_end_segment(job.end_segment.max(0) as u32);

    let mut reused_session = false;
    let mut header_written = false;
    let mut vp = VideoEncPipe::new(hw);

    let (mut ifmt, vidx, in_vstream, mut vdec_ctx, hw_dec_op) =
        if let Some(mut sess) = session_key.as_ref().and_then(|k| hw.take_cached_stream(k)) {
            let mut attached = false;
            match (sess.processor.take(), sess.venc_ctx.take()) {
                (Some(cached_proc), Some(venc_ctx)) => {
                    if vp
                        .attach_cached_session(
                            job,
                            sess.in_vstream,
                            cached_proc,
                            venc_ctx,
                            sess.dec_frames_epoch,
                            sess.pl_output_pool_epoch,
                            sess.venc_last_internal_pts,
                            sess.venc_name,
                            sess.venc_use_hw,
                        )
                        .is_ok()
                    {
                        sess.ifmt.reset_for_seek();
                        unsafe {
                            ffi::avcodec_flush_buffers(sess.vdec_ctx.as_mut_ptr());
                        }
                        if attach_video_track_and_emit_init(&mut cmaf, &mut vp, vcodec, cancel)
                            .is_ok()
                        {
                            header_written = true;
                            reused_session = true;
                            attached = true;
                        }
                    }
                }
                (Some(cached_proc), None) => {
                    // Split-session warm reuse: prior window drained a non-flushable
                    // encoder, so reuse the open demuxer, decoder, and warm
                    // libplacebo/CPU processor while reopening only `venc_ctx` on
                    // the first decoded frame of this window.
                    sess.ifmt.reset_for_seek();
                    unsafe {
                        ffi::avcodec_flush_buffers(sess.vdec_ctx.as_mut_ptr());
                    }
                    vp.stash_warm_processor(cached_proc);
                    reused_session = true;
                    attached = true;
                }
                _ => {}
            }
            if attached {
                drop(in_file);
                (
                    sess.ifmt,
                    sess.vidx,
                    sess.in_vstream,
                    sess.vdec_ctx,
                    sess._vdec_opaque,
                )
            } else {
                return if cancel.is_canceled_or_shutdown() {
                    JobResult::canceled(0)
                } else {
                    JobResult::error(
                        "mux_header_failed",
                        true,
                        "reused stream session failed writing output header",
                    )
                };
            }
        } else {
            let mut ifmt = match AvFormatInput::open_bounded_playback(
                OpenInput::new(&job.input_url, &job.input_format, in_file),
                goby_libav::AVIO_BUF_SIZE,
                job.video_stream_index,
                Some(ffi::AVMEDIA_TYPE_VIDEO),
                cancel,
            ) {
                Ok(i) => i,
                Err(res) => return res,
            };
            ifmt.hint_access_pattern(false);

            let vidx = job.video_stream_index.unwrap_or_else(|| unsafe {
                ffi::av_find_best_stream(
                    ifmt.as_mut_ptr(),
                    ffi::AVMEDIA_TYPE_VIDEO,
                    -1,
                    -1,
                    ptr::null_mut(),
                    0,
                )
            });
            let nb_streams = unsafe { (*ifmt.as_mut_ptr()).nb_streams };
            if vidx < 0 || (vidx as u32) >= nb_streams {
                return JobResult::error(
                    "invalid_stream",
                    true,
                    format!("video_stream_index {} is not a valid video stream", vidx),
                );
            }
            let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
            if unsafe { (*(*in_vstream).codecpar).codec_type } != ffi::AVMEDIA_TYPE_VIDEO {
                return JobResult::error(
                    "invalid_stream",
                    true,
                    format!("video_stream_index {} is not a valid video stream", vidx),
                );
            }

            let vdec_id = unsafe { (*(*in_vstream).codecpar).codec_id };
            let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
            if vdec.is_null() {
                return JobResult::error(
                    "unsupported",
                    true,
                    format!("video decoder not found for codec_id {}", vdec_id as i32),
                );
            }

            let mut hw_dec_op = Box::new(HwDecodeOpaque {
                hw_pix_fmt: ffi::AV_PIX_FMT_NONE,
                hw: hw as *const PersistentHwState,
            });
            let mut vdec_ctx = match AvCodecCtx::alloc(vdec) {
                Some(c) => c,
                None => {
                    return JobResult::error("oom", false, "failed to alloc video decoder context")
                }
            };
            let err = unsafe {
                ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
            };
            if err < 0 {
                return JobResult::error(
                    "video_dec_init_failed",
                    true,
                    "video parameters_to_context failed",
                );
            }
            unsafe {
                (*vdec_ctx.as_mut_ptr()).thread_count = if job.threads > 0 { job.threads } else { 2 };
            }

            if want_hw_decode {
                if let Some(hw_dev) = hw.decode_device_ref_for_backend(&job.decode_backend) {
                    unsafe {
                        let mut i = 0;
                        loop {
                            let cfg = ffi::avcodec_get_hw_config(vdec, i);
                            if cfg.is_null() {
                                break;
                            }
                            if ((*cfg).methods
                                & (ffi::AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX as c_int))
                                != 0
                                && (*cfg).device_type == dec_hw_type
                            {
                                hw_dec_op.hw_pix_fmt = (*cfg).pix_fmt;
                                break;
                            }
                            i += 1;
                        }
                        if hw_dec_op.hw_pix_fmt != ffi::AV_PIX_FMT_NONE {
                            let ctx = vdec_ctx.as_mut_ptr();
                            (*ctx).hw_device_ctx = ffi::av_buffer_ref(hw_dev.as_ptr());
                            (*ctx).opaque = (&*hw_dec_op as *const HwDecodeOpaque) as *mut c_void;
                            (*ctx).get_format = Some(hw_get_format);
                            (*ctx).extra_hw_frames = 16;
                        }
                    }
                }
            }

            let open_err =
                unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
            if open_err < 0 {
                return JobResult::error(
                    "video_dec_open_failed",
                    true,
                    format!("open video decoder failed: {}", av_err_string(open_err)),
                );
            }

            (ifmt, vidx, in_vstream, vdec_ctx, hw_dec_op)
        };

    let res = run_window_cmaf_body(
        job,
        hw,
        vcodec,
        enc_name,
        use_hw_encode,
        burn_bitmap,
        reused_session,
        header_written,
        &mut ifmt,
        &mut cmaf,
        out_file_dup,
        vidx,
        in_vstream,
        &mut vdec_ctx,
        &mut vp,
        cancel,
    );

    let mut cached_session = false;
    if (res.ok || res.canceled) && !cancel.is_shutdown() {
        if let Some(key) = session_key {
            if ifmt.is_seekable() {
                if let Some((
                    cached_proc,
                    venc_ctx,
                    dec_epoch,
                    pl_pool_epoch,
                    last_pts,
                    vname,
                    vhw,
                )) = vp.take_for_session()
                {
                    hw.return_cached_stream(CachedStreamSession {
                        key,
                        processor: Some(cached_proc),
                        venc_ctx,
                        venc_last_internal_pts: last_pts,
                        venc_name: vname,
                        venc_use_hw: vhw,
                        dec_frames_epoch: dec_epoch,
                        pl_output_pool_epoch: pl_pool_epoch,
                        vdec_ctx,
                        vidx,
                        in_vstream,
                        ifmt,
                        _vdec_opaque: hw_dec_op,
                    });
                    cached_session = true;
                }
            }
        }
    }
    if !cached_session {
        // Destroy cached libplacebo textures before local `vdec_ctx` and its
        // AVHWFramesContext drop at function exit.
        hw.clear_placebo_tex_pool();
    }

    res
}

#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_body(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    burn_bitmap: bool,
    reused_session: bool,
    mut header_written: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    out_file_dup: Option<File>,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let mut sub_burner = if burn_bitmap {
        let (vw, vh) = unsafe {
            let par = (*in_vstream).codecpar;
            ((*par).width, (*par).height)
        };
        let req_idx = job.burn_subtitle_stream_index.unwrap_or(-1) as c_int;
        match BitmapSubtitleBurner::open(ifmt.as_mut_ptr(), req_idx, vw, vh) {
            Ok(b) => Some(b),
            Err(res) => return res,
        }
    } else {
        None
    };

    let sub_idx = sub_burner.as_ref().map(|b| b.stream_index());
    unsafe {
        let fmt = ifmt.as_mut_ptr();
        let nb = (*fmt).nb_streams as usize;
        if !(*fmt).streams.is_null() {
            for i in 0..nb {
                let st = *(*fmt).streams.add(i);
                if !st.is_null() {
                    let keep = i as c_int == vidx || sub_idx == Some(i as c_int);
                    (*st).discard = if keep {
                        ffi::AVDISCARD_DEFAULT
                    } else {
                        ffi::AVDISCARD_ALL
                    };
                }
            }
        }
    }

    let nopts = av_nopts();
    let is_seekable = ifmt.is_seekable();
    let in_vstream_tb = unsafe { (*in_vstream).time_base };
    let start_time = unsafe { (*ifmt.as_mut_ptr()).start_time };
    let base_us = if start_time != nopts { start_time } else { 0 };
    let mut trim_enabled = false;
    let mut target_start_us = base_us;

    if is_seekable && (job.start_ms > 0 || reused_session) {
        let mut seek_ms = job.start_ms.max(0);
        if job.pre_roll_ms > 0 {
            seek_ms = if job.pre_roll_ms < seek_ms {
                seek_ms - job.pre_roll_ms
            } else {
                0
            };
        }
        if seek_ms > 0 || reused_session {
            let serr = unsafe {
                ffi::av_seek_frame(
                    ifmt.as_mut_ptr(),
                    -1,
                    base_us + seek_ms * 1000,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                )
            };
            if serr < 0 && reused_session {
                return JobResult::error(
                    "seek_failed",
                    true,
                    format!("in-place av_seek_frame failed: {}", av_err_string(serr)),
                );
            }
            if let Some(ref mut b) = sub_burner {
                b.flush();
            }
            hw.flush_placebo_cache();
        }
        trim_enabled = job.start_ms > 0;
        target_start_us = base_us + job.start_ms.max(0) * 1000;
    } else if !is_seekable && job.pre_roll_ms > 0 {
        trim_enabled = true;
        target_start_us = base_us + job.pre_roll_ms * 1000;
    }

    let timing = DemuxTimingState {
        in_vstream_tb,
        is_seekable,
        trim_enabled,
        first_ts_seen: start_time != nopts || (is_seekable && job.start_ms > 0),
        base_us,
        target_start_us,
        rel_origin_set: trim_enabled,
        rel_origin_us: target_start_us,
    };

    let Some(mut venc_pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate video encoder packet buffer");
    };

    loop {
        let loop_res = run_window_cmaf_unified(
            job,
            hw,
            vcodec,
            enc_name,
            use_hw_encode,
            ifmt,
            cmaf,
            out_file_dup.as_ref(),
            vidx,
            in_vstream,
            vdec_ctx,
            vp,
            sub_burner.as_mut(),
            &mut header_written,
            timing,
            cancel,
        );
        if let Err(err_res) = loop_res {
            return err_res;
        }
        if cancel.is_canceled_or_shutdown() {
            break;
        }
        // If an in-band OpSeek arrived while Stage 2/3 were draining tail frames
        // (or immediately before EOF drain), skip `avcodec_send_frame(NULL)` and
        // `cmaf.finish()` so non-flushable warm encoders stay live across the seek.
        if cancel.has_seek() {
            continue;
        }

        if vp.initialized {
            vp.enc.enc_drained = true;
            unsafe {
                let _ = ffi::avcodec_send_frame(
                    vp.enc.enc_ctx.as_mut().unwrap().as_mut_ptr(),
                    ptr::null(),
                );
            }
            let derr = vp.enc.drain_encoder(cmaf, venc_pkt.as_mut_ptr(), cancel);
            if derr < 0 && !cancel.is_canceled_or_shutdown() {
                if cmaf.write_failed() {
                    return JobResult::error(
                        "output_write_failed",
                        false,
                        "output pipe write failed",
                    );
                }
                return JobResult::error(
                    "video_flush_failed",
                    false,
                    format!("video flush failed: {}", av_err_string(derr)),
                );
            }
            if derr >= 0 && !cancel.is_canceled_or_shutdown() {
                vp.enc.try_reset_drained_encoder();
            }
        }
        break;
    }

    if header_written && !cancel.is_canceled_or_shutdown() {
        let _ = cmaf.finish();
    }

    let frames = vp.enc.encoded_frames;
    if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(frames)
    } else if cmaf.write_failed() {
        JobResult::error("output_write_failed", false, "output pipe write failed")
    } else if !header_written {
        JobResult::error(
            "no_frames",
            true,
            "no video frames produced in requested window",
        )
    } else {
        JobResult::success(frames)
    }
}

/// Unified `ColdInit -> Streaming` 3-stage bounded-ring video transcode
/// pipeline handling all jobs (including interleaved PGS / VobSub / DVB bitmap
/// subtitle burn-in, recycled `AvFrame` free-list rings, and in-place `OpSeek`
/// repositioning without reopening the live encoder):
/// `Stage 1 (Demux + Decode + BitmapSub) -> Q1[3] -> Stage 2 (Render + Overlays) -> Q2[3] -> Stage 3 (Encode + CMAF)`.
#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_unified(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    out_file_dup: Option<&File>,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    sub_burner: Option<&mut BitmapSubtitleBurner>,
    header_written: &mut bool,
    timing: DemuxTimingState,
    cancel: &Arc<CancelState>,
) -> Result<(), JobResult> {
    let mut demux_dec = VideoDemuxDecoder::new(
        ifmt,
        vdec_ctx,
        sub_burner,
        vidx,
        job.pre_roll_ms,
        timing,
        vp.enc.encoded_frames,
    )?;

    let default_grid_ms = if job.grid_duration_ms > 0 {
        job.grid_duration_ms
    } else {
        4000
    };
    let mut active_start_ms = job.start_ms;
    let mut active_duration_ms = job.duration_ms;

    // Cold-init transition: decode frame 0 on the owning thread so `vp.init()`,
    // `OutputSurfacePool`, `venc_ctx`, and CMAF `TYPE_INIT` complete cleanly
    // before spawning the 3-stage scope. Frame 0 itself is forwarded directly
    // into Stage 1 -> Stage 2 -> Stage 3 alongside all subsequent frames.
    let initial_frame = if !vp.initialized {
        let stop_cold = || cancel.is_canceled_or_shutdown();
        loop {
            if let Some(seek_req) = cancel.take_seek() {
                let (barrier, new_dur_ms) =
                    demux_dec.apply_seek(seek_req, default_grid_ms, job.duration_ms)?;
                active_start_ms = barrier.start_ms;
                active_duration_ms = new_dur_ms;
                if let Some(out_tmpl) = out_file_dup {
                    let new_out = out_tmpl.try_clone().map_err(|e| {
                        JobResult::error(
                            "io_error",
                            false,
                            format!("clone output fd for cold-init seek failed: {}", e),
                        )
                    })?;
                    *cmaf = barrier.into_output(new_out, cancel);
                }
                hw.flush_placebo_cache();
                continue;
            }
            match demux_dec.next_frame(&stop_cold, cancel, None)? {
                DemuxDecodeEvent::SeekPending => continue,
                DemuxDecodeEvent::Eof => return Ok(()),
                DemuxDecodeEvent::Stopped => return Err(JobResult::canceled(vp.enc.encoded_frames)),
                DemuxDecodeEvent::Frame {
                    frame,
                    frame_us,
                    bitmap_cue,
                } => {
                    vp.init(
                        job,
                        demux_dec.ifmt_mut_ptr(),
                        in_vstream,
                        frame.as_ptr(),
                        enc_name,
                        use_hw_encode,
                    )?;
                    attach_video_track_and_emit_init(cmaf, vp, vcodec, cancel)?;
                    *header_written = true;

                    let step_us = vp.enc.framerate_step_us();
                    match demux_dec.compute_rel_us_and_advance(frame_us, step_us, active_duration_ms)
                    {
                        Some(rel_us) => {
                            break Some(DecodedFrameMsg {
                                frame: SendAvFrame(frame),
                                frame_us,
                                rel_us,
                                bitmap_cue,
                            })
                        }
                        None => {
                            drop(frame);
                            return Ok(());
                        }
                    }
                }
            }
        }
    } else {
        None
    };

    if !vp.initialized || cancel.is_canceled_or_shutdown() {
        return Ok(());
    }

    let step_us = vp.enc.framerate_step_us();
    let seek_track_cfg = vp.track_config(vcodec)?;
    let expected_frames_addr = match vp.processor.as_ref().and_then(|p| p.placebo_output_key()) {
        Some(key) => vp
            .enc
            .expected_hw_frames_addr(&key)
            .map_err(|err| JobResult::error("filter_failed", true, err))?,
        None => None,
    };

    // Guard `hw_get_format` while Stage 1 runs on a scoped thread so a rare
    // mid-stream resolution change never mutates `!Sync` `PlGpuContext`.
    let _stage1_guard = hw.enter_async_stage1();

    // Disjoint borrows: Stage 2 exclusively owns `processor` + `filter_failed`
    // on the calling thread; Stage 3 exclusively owns `enc` + `cmaf`.
    let VideoEncPipe {
        processor,
        enc,
        filter_failed,
        ..
    } = vp;

    let stop = AtomicBool::new(false);
    let (q1_tx, q1_rx) = mpsc::sync_channel::<Stage1Event>(PIPELINE_Q1_CAPACITY);
    let (q2_tx, q2_rx) = mpsc::sync_channel::<Stage2Event>(PIPELINE_Q2_CAPACITY);
    let (ret_q1_tx, ret_q1_rx) = mpsc::sync_channel::<SendAvFrame>(Q1_FRAME_RING_SIZE);
    let (ret_q2_tx, ret_q2_rx) = mpsc::sync_channel::<SendAvFrame>(Q2_FRAME_RING_SIZE);
    preseed_frame_ring(&ret_q1_tx, Q1_FRAME_RING_SIZE);
    preseed_frame_ring(&ret_q2_tx, Q2_FRAME_RING_SIZE);

    let initial_duration_ms = job.duration_ms;
    let job_chunk_ms = job.chunk_duration_ms;

    let (stage1_res, stage2_res, stage3_res) = std::thread::scope(|scope| {
        // -------------------------------------------------------------------
        // Stage 1 (Thread 1): Demux + Video Decode + Interleaved Bitmap Sub
        // -------------------------------------------------------------------
        let stop_s1 = &stop;
        let cancel_s1 = cancel.as_ref();
        let mut stage1_duration_ms = active_duration_ms;
        let s1_handle = scope.spawn(move || -> Result<(), JobResult> {
            let should_stop =
                || stop_s1.load(Ordering::Acquire) || cancel_s1.is_canceled_or_shutdown();
            let mut stage1_result: Result<(), JobResult> = Ok(());
            let mut q1_closed = false;

            if let Some(first_msg) = initial_frame {
                if cancel_s1.has_seek() {
                    drop(first_msg);
                } else if should_stop() || q1_tx.send(Stage1Event::Frame(first_msg)).is_err() {
                    drop(q1_tx);
                    drop(ret_q1_rx);
                    return Ok(());
                }
            }

            loop {
                while !should_stop() {
                    if let Some(seek_req) = cancel_s1.take_seek() {
                        match demux_dec.apply_seek(seek_req, default_grid_ms, initial_duration_ms) {
                            Ok((barrier, new_dur_ms)) => {
                                stage1_duration_ms = new_dur_ms;
                                if q1_tx.send(Stage1Event::SeekReset(barrier)).is_err() {
                                    q1_closed = true;
                                    break;
                                }
                                continue;
                            }
                            Err(err) => {
                                stop_s1.store(true, Ordering::Release);
                                stage1_result = Err(err);
                                break;
                            }
                        }
                    }

                    match demux_dec.next_frame(&should_stop, cancel_s1, Some(&ret_q1_rx)) {
                        Ok(DemuxDecodeEvent::SeekPending) => continue,
                        Ok(DemuxDecodeEvent::Frame {
                            frame,
                            frame_us,
                            bitmap_cue,
                        }) => {
                            let Some(rel_us) = demux_dec.compute_rel_us_and_advance(
                                frame_us,
                                step_us,
                                stage1_duration_ms,
                            ) else {
                                drop(frame);
                                if cancel_s1.has_seek() {
                                    continue;
                                }
                                break;
                            };
                            if q1_tx
                                .send(Stage1Event::Frame(DecodedFrameMsg {
                                    frame: SendAvFrame(frame),
                                    frame_us,
                                    rel_us,
                                    bitmap_cue,
                                }))
                                .is_err()
                            {
                                q1_closed = true;
                                break;
                            }
                        }
                        Ok(DemuxDecodeEvent::Eof) => {
                            if cancel_s1.has_seek() {
                                continue;
                            }
                            break;
                        }
                        Ok(DemuxDecodeEvent::Stopped) => break,
                        Err(err) => {
                            stop_s1.store(true, Ordering::Release);
                            stage1_result = Err(err);
                            break;
                        }
                    }
                }

                // Re-check for a late OpSeek before exiting Stage 1 so an in-band
                // seek arriving right at window EOF is serviced immediately without
                // respawning the 3-stage scope. If an OpSeek arrives after Stage 1
                // exits while Stage 2/3 drain tail frames, Stage 2/3 drop obsolete
                // frames promptly and `run_window_cmaf_body` re-enters on live `vp.enc`.
                if stage1_result.is_ok()
                    && !q1_closed
                    && !should_stop()
                    && cancel_s1.has_seek()
                {
                    continue;
                }
                break;
            }

            drop(q1_tx);
            drop(ret_q1_rx);
            stage1_result
        });

        // -------------------------------------------------------------------
        // Stage 3 (Thread 3): Encode + CMAF Arena write
        // -------------------------------------------------------------------
        let stop_s3 = &stop;
        let cancel_s3 = cancel.as_ref();
        let mut stage3_start_ms = active_start_ms;
        let s3_handle = scope.spawn(move || -> Result<(), JobResult> {
            let should_stop =
                || stop_s3.load(Ordering::Acquire) || cancel_s3.is_canceled_or_shutdown();
            let Some(mut enc_pkt) = AvPacket::alloc() else {
                stop_s3.store(true, Ordering::Release);
                drop(q2_rx);
                drop(ret_q2_tx);
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate encoder packet buffer",
                ));
            };

            let mut stage3_result: Result<(), JobResult> = Ok(());
            while let Ok(ev) = q2_rx.recv() {
                if should_stop() {
                    if let Stage2Event::Frame(msg) = ev {
                        recycle_av_frame(msg.frame.0, &ret_q2_tx);
                    }
                    break;
                }
                match ev {
                    Stage2Event::SeekReset(barrier) => {
                        enc.reset_for_in_place_seek(barrier.grid_ms, job_chunk_ms);
                        stage3_start_ms = barrier.start_ms;
                        let Some(out_tmpl) = out_file_dup else {
                            stop_s3.store(true, Ordering::Release);
                            stage3_result = Err(JobResult::error(
                                "seek_failed",
                                true,
                                "in-place OpSeek requires a cloned output fd",
                            ));
                            break;
                        };
                        let new_out = match out_tmpl.try_clone() {
                            Ok(f) => f,
                            Err(e) => {
                                stop_s3.store(true, Ordering::Release);
                                stage3_result = Err(JobResult::error(
                                    "io_error",
                                    false,
                                    format!("clone output fd for in-place seek failed: {}", e),
                                ));
                                break;
                            }
                        };
                        *cmaf = barrier.into_output(new_out, cancel);
                        if let Err(e) = cmaf.set_track(seek_track_cfg.clone()) {
                            stop_s3.store(true, Ordering::Release);
                            stage3_result = Err(JobResult::error("mux_init_failed", true, e));
                            break;
                        }
                        if let Err(e) = cmaf.emit_init() {
                            stop_s3.store(true, Ordering::Release);
                            stage3_result = if cancel_s3.is_canceled_or_shutdown() {
                                Err(JobResult::canceled(enc.encoded_frames))
                            } else {
                                Err(JobResult::error(
                                    "mux_header_failed",
                                    true,
                                    format!("emit CMAF video init after seek failed: {}", e),
                                ))
                            };
                            break;
                        }
                    }
                    Stage2Event::Frame(msg) => {
                        let RenderedFrameMsg {
                            frame: SendAvFrame(mut dst_frame),
                            rel_us,
                        } = msg;
                        if cancel_s3.has_seek() {
                            // Discard pre-seek / obsolete tail frame immediately so Q2
                            // drains without wasting encoder work, allowing Stage 1 (or
                            // `run_window_cmaf_body` re-entry) to service OpSeek on the
                            // warm encoder without delay.
                            recycle_av_frame(dst_frame, &ret_q2_tx);
                            continue;
                        }

                        let eerr = enc.encode_and_mux_rendered_frame(
                            stage3_start_ms,
                            cmaf,
                            dst_frame.as_mut_ptr(),
                            rel_us,
                            enc_pkt.as_mut_ptr(),
                            cancel_s3,
                        );
                        // Immediately unref surface and recycle AvFrame shell back to Stage 2.
                        recycle_av_frame(dst_frame, &ret_q2_tx);

                        if eerr < 0 {
                            stop_s3.store(true, Ordering::Release);
                            if cancel_s3.is_canceled_or_shutdown() {
                                stage3_result = Err(JobResult::canceled(enc.encoded_frames));
                            } else if cmaf.write_failed() {
                                stage3_result = Err(JobResult::error(
                                    "output_write_failed",
                                    false,
                                    "output pipe write failed",
                                ));
                            } else {
                                stage3_result = Err(JobResult::error(
                                    "video_encode_failed",
                                    false,
                                    format!("video encode failed: {}", av_err_string(eerr)),
                                ));
                            }
                            break;
                        }
                    }
                }
            }

            // Drop receiver immediately so any buffered frames return to
            // OutputSurfacePool and Stage 2 wakes promptly if blocked on send.
            drop(q2_rx);
            drop(ret_q2_tx);
            stage3_result
        });

        // -------------------------------------------------------------------
        // Stage 2 (Main / Owning Thread): libplacebo or CPU Render + Subtitles
        // -------------------------------------------------------------------
        let should_stop_s2 = || stop.load(Ordering::Acquire) || cancel.is_canceled_or_shutdown();
        let mut stage2_result: Result<(), JobResult> = Ok(());

        let Some(proc_ref) = processor.as_mut() else {
            *filter_failed = true;
            stop.store(true, Ordering::Release);
            drop(q2_tx);
            drop(q1_rx);
            drop(ret_q1_tx);
            drop(ret_q2_rx);
            let s1 = s1_handle.join().expect("stage 1 thread panicked");
            let s3 = s3_handle.join().expect("stage 3 thread panicked");
            return (
                s1,
                Err(JobResult::error(
                    "filter_failed",
                    true,
                    "video frame processor not initialized",
                )),
                s3,
            );
        };

        let use_vaapi_async = matches!(
            proc_ref,
            FrameProcessor::Placebo(ref p) if p.output_key.kind == OutputPoolKind::Vaapi
        );
        let mut pending_vaapi: Option<PendingVaapiFrame> = None;

        while let Ok(ev) = q1_rx.recv() {
            if should_stop_s2() {
                if let Stage1Event::Frame(msg) = ev {
                    recycle_av_frame(msg.frame.0, &ret_q1_tx);
                }
                break;
            }
            match ev {
                Stage1Event::SeekReset(barrier) => {
                    // Synchronize and discard any in-flight pre-seek VA-API frame
                    // before flushing libplacebo render history and forwarding the barrier.
                    if let Some(prev) = pending_vaapi.take() {
                        if let Some(ref pl_ctx) = hw.pl_ctx {
                            unsafe {
                                goby_placebo::wait_vaapi_frame(pl_ctx, prev.dst.as_ptr());
                            }
                        }
                        recycle_av_frame(prev.src, &ret_q1_tx);
                        drop(prev.dst);
                    }
                    if matches!(proc_ref, FrameProcessor::Placebo(_)) {
                        hw.flush_placebo_cache();
                    }
                    if q2_tx.send(Stage2Event::SeekReset(barrier)).is_err() {
                        stop.store(true, Ordering::Release);
                        break;
                    }
                }
                Stage1Event::Frame(msg) => {
                    let DecodedFrameMsg {
                        frame: SendAvFrame(mut src_frame),
                        frame_us,
                        rel_us,
                        bitmap_cue,
                    } = msg;

                    if cancel.has_seek() {
                        // Fast-drain pre-seek / obsolete tail frames so Stage 2 drops
                        // stale work immediately and Stage 1 (or `run_window_cmaf_body`
                        // re-entry) services OpSeek on the live warm encoder.
                        recycle_av_frame(src_frame, &ret_q1_tx);
                        continue;
                    }

                    match proc_ref {
                        FrameProcessor::Placebo(p) if use_vaapi_async => {
                            let render_res = unsafe {
                                p.render_frame_ex(
                                    hw,
                                    job,
                                    expected_frames_addr,
                                    bitmap_cue.as_deref(),
                                    src_frame.as_mut_ptr(),
                                    frame_us,
                                    false,
                                )
                            };
                            let dst_frame = match render_res {
                                Ok(f) => f,
                                Err(err) => {
                                    recycle_av_frame(src_frame, &ret_q1_tx);
                                    *filter_failed = true;
                                    stop.store(true, Ordering::Release);
                                    stage2_result =
                                        Err(JobResult::error("filter_failed", true, err));
                                    break;
                                }
                            };

                            if let Some(prev) = pending_vaapi.take() {
                                if let Some(ref pl_ctx) = hw.pl_ctx {
                                    unsafe {
                                        goby_placebo::wait_vaapi_frame(pl_ctx, prev.dst.as_ptr());
                                    }
                                }
                                recycle_av_frame(prev.src, &ret_q1_tx);
                                if q2_tx
                                    .send(Stage2Event::Frame(RenderedFrameMsg {
                                        frame: SendAvFrame(prev.dst),
                                        rel_us: prev.rel_us,
                                    }))
                                    .is_err()
                                {
                                    if let Some(ref pl_ctx) = hw.pl_ctx {
                                        unsafe {
                                            goby_placebo::wait_vaapi_frame(
                                                pl_ctx,
                                                dst_frame.as_ptr(),
                                            );
                                        }
                                    }
                                    recycle_av_frame(src_frame, &ret_q1_tx);
                                    drop(dst_frame);
                                    stop.store(true, Ordering::Release);
                                    break;
                                }
                            }

                            pending_vaapi = Some(PendingVaapiFrame {
                                src: src_frame,
                                dst: dst_frame,
                                rel_us,
                            });
                        }
                        FrameProcessor::Placebo(p) => {
                            let sync_gpu = if p.output_key.kind == OutputPoolKind::Vulkan {
                                unsafe {
                                    (*src_frame.as_ptr()).format == ffi::AV_PIX_FMT_VAAPI as c_int
                                }
                            } else {
                                true
                            };
                            let render_res = unsafe {
                                p.render_frame_ex(
                                    hw,
                                    job,
                                    expected_frames_addr,
                                    bitmap_cue.as_deref(),
                                    src_frame.as_mut_ptr(),
                                    frame_us,
                                    sync_gpu,
                                )
                            };
                            recycle_av_frame(src_frame, &ret_q1_tx);
                            match render_res {
                                Ok(dst_frame) => {
                                    if q2_tx
                                        .send(Stage2Event::Frame(RenderedFrameMsg {
                                            frame: SendAvFrame(dst_frame),
                                            rel_us,
                                        }))
                                        .is_err()
                                    {
                                        stop.store(true, Ordering::Release);
                                        break;
                                    }
                                }
                                Err(err) => {
                                    *filter_failed = true;
                                    stop.store(true, Ordering::Release);
                                    stage2_result =
                                        Err(JobResult::error("filter_failed", true, err));
                                    break;
                                }
                            }
                        }
                        FrameProcessor::Cpu(cp) => {
                            let Some(mut dst_frame) = acquire_recycled_frame(Some(&ret_q2_rx))
                            else {
                                recycle_av_frame(src_frame, &ret_q1_tx);
                                *filter_failed = true;
                                stop.store(true, Ordering::Release);
                                stage2_result = Err(JobResult::error(
                                    "oom",
                                    false,
                                    "failed to allocate CPU output AvFrame",
                                ));
                                break;
                            };
                            let proc_res = unsafe {
                                cp.process_frame(
                                    job,
                                    src_frame.as_mut_ptr(),
                                    bitmap_cue.as_deref(),
                                    frame_us,
                                    dst_frame.as_mut_ptr(),
                                )
                            };
                            recycle_av_frame(src_frame, &ret_q1_tx);
                            if let Err(err) = proc_res {
                                drop(dst_frame);
                                *filter_failed = true;
                                stop.store(true, Ordering::Release);
                                stage2_result =
                                    Err(JobResult::error("filter_failed", true, err));
                                break;
                            }
                            if q2_tx
                                .send(Stage2Event::Frame(RenderedFrameMsg {
                                    frame: SendAvFrame(dst_frame),
                                    rel_us,
                                }))
                                .is_err()
                            {
                                stop.store(true, Ordering::Release);
                                break;
                            }
                        }
                    }
                }
            }
        }

        // Flush the final 1-frame VA-API overlap slot (always synchronizing GPU
        // writes before dropping or forwarding surfaces).
        if let Some(prev) = pending_vaapi.take() {
            if let Some(ref pl_ctx) = hw.pl_ctx {
                unsafe {
                    goby_placebo::wait_vaapi_frame(pl_ctx, prev.dst.as_ptr());
                }
            }
            recycle_av_frame(prev.src, &ret_q1_tx);
            if stage2_result.is_ok() && !should_stop_s2() && !cancel.has_seek() {
                let _ = q2_tx.send(Stage2Event::Frame(RenderedFrameMsg {
                    frame: SendAvFrame(prev.dst),
                    rel_us: prev.rel_us,
                }));
            } else {
                drop(prev.dst);
            }
        }

        // Close Q2 (signals EOF to Stage 3) and drop Q1 receiver + return rings
        // (drains any buffered decoded frames and wakes Stage 1 if blocked on send).
        drop(q2_tx);
        drop(q1_rx);
        drop(ret_q1_tx);
        drop(ret_q2_rx);

        let s1 = s1_handle.join().expect("stage 1 thread panicked");
        let s3 = s3_handle.join().expect("stage 3 thread panicked");
        (s1, stage2_result, s3)
    });

    drop(_stage1_guard);

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(vp.enc.encoded_frames));
    }
    stage3_res?;
    stage2_res?;
    stage1_res?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;
    use std::os::fd::OwnedFd;
    use std::os::unix::net::UnixStream;
    use std::path::{Path, PathBuf};
    use std::sync::atomic::AtomicU64;

    use goby_libav::AvDict;
    use goby_mediaframe::{
        FLAG_FINAL_PART, FLAG_IDR, HEADER_SIZE, MAGIC, TYPE_EOS, TYPE_INIT, TYPE_PART,
        TYPE_SEG_DONE, VERSION_1,
    };

    static TEST_FILE_SEQ: AtomicU64 = AtomicU64::new(1);

    fn unique_temp_path(tag: &str, ext: &str) -> PathBuf {
        let seq = TEST_FILE_SEQ.fetch_add(1, Ordering::Relaxed);
        std::env::temp_dir().join(format!(
            "goby-video-3stage-{}-{}-{}.{}",
            tag,
            std::process::id(),
            seq,
            ext
        ))
    }

    struct TempFileGuard(PathBuf);
    impl Drop for TempFileGuard {
        fn drop(&mut self) {
            let _ = std::fs::remove_file(&self.0);
        }
    }

    #[derive(Debug)]
    struct ParsedMediaFrame {
        frame_type: u8,
        flags: u8,
        stream_epoch: u32,
        seg_index: u32,
        start_us: i64,
        duration_us: u32,
        payload: Vec<u8>,
    }

    fn parse_mediaframe_stream(bytes: &[u8]) -> Vec<ParsedMediaFrame> {
        let mut out = Vec::new();
        let mut off = 0usize;
        while off < bytes.len() {
            assert!(
                off + HEADER_SIZE <= bytes.len(),
                "truncated mediaframe header at offset {}",
                off
            );
            let h = &bytes[off..off + HEADER_SIZE];
            assert_eq!(&h[0..2], &MAGIC, "bad mediaframe magic");
            assert_eq!(h[2] >> 4, VERSION_1, "bad mediaframe version");
            let frame_type = h[2] & 0x0F;
            let flags = h[3];
            let stream_epoch = u32::from_be_bytes([h[4], h[5], h[6], h[7]]);
            let seg_index = u32::from_be_bytes([h[8], h[9], h[10], h[11]]);
            let start_us = i64::from_be_bytes([
                h[16], h[17], h[18], h[19], h[20], h[21], h[22], h[23],
            ]);
            let duration_us = u32::from_be_bytes([h[24], h[25], h[26], h[27]]);
            let payload_len = u32::from_be_bytes([h[28], h[29], h[30], h[31]]) as usize;
            off += HEADER_SIZE;
            assert!(
                off + payload_len <= bytes.len(),
                "truncated mediaframe payload (need {}, have {})",
                payload_len,
                bytes.len() - off
            );
            let payload = bytes[off..off + payload_len].to_vec();
            off += payload_len;
            out.push(ParsedMediaFrame {
                frame_type,
                flags,
                stream_epoch,
                seg_index,
                start_us,
                duration_us,
                payload,
            });
        }
        out
    }

    fn has_box_fourcc(payload: &[u8], fourcc: &[u8; 4]) -> bool {
        payload.windows(4).any(|w| w == fourcc)
    }

    /// Generates a valid H.264 MP4 synthetic test fixture using `libx264` +
    /// `libavformat` directly (zero external CLI dependency).
    /// Returns `false` if `libx264` is not compiled into `libavcodec`.
    fn write_synthetic_h264_mp4(
        path: &Path,
        width: i32,
        height: i32,
        fps: i32,
        num_frames: i32,
    ) -> bool {
        let enc_name = to_cstring("libx264").unwrap();
        let codec = unsafe { ffi::avcodec_find_encoder_by_name(enc_name.as_ptr()) };
        if codec.is_null() {
            return false;
        }
        let path_c = to_cstring(path.to_str().expect("utf8 path")).unwrap();
        let fmt_c = to_cstring("mp4").unwrap();

        unsafe {
            let mut ofmt: *mut ffi::AVFormatContext = ptr::null_mut();
            let rc = ffi::avformat_alloc_output_context2(
                &mut ofmt,
                ptr::null(),
                fmt_c.as_ptr(),
                path_c.as_ptr(),
            );
            assert!(rc >= 0 && !ofmt.is_null(), "avformat_alloc_output_context2 failed");

            let st = ffi::avformat_new_stream(ofmt, ptr::null());
            assert!(!st.is_null(), "avformat_new_stream failed");
            (*st).time_base = rational(1, fps * 1000);
            (*st).avg_frame_rate = rational(fps, 1);

            let mut enc_ctx = AvCodecCtx::alloc(codec).expect("alloc libx264 ctx");
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = width;
            (*ep).height = height;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, fps);
            (*ep).framerate = rational(fps, 1);
            (*ep).gop_size = fps;
            (*ep).max_b_frames = 0;
            (*ep).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;

            let mut opts = AvDict::new();
            opts.set("preset", "ultrafast");
            opts.set("tune", "zerolatency");
            assert!(
                ffi::avcodec_open2(ep, codec, opts.as_mut_ptr_ptr()) >= 0,
                "open synthetic libx264 encoder failed"
            );
            drop(opts);

            assert!(
                ffi::avcodec_parameters_from_context((*st).codecpar, ep) >= 0,
                "avcodec_parameters_from_context failed"
            );

            // AVIO_FLAG_WRITE == 2
            assert!(
                ffi::avio_open(&mut (*ofmt).pb, path_c.as_ptr(), 2) >= 0,
                "avio_open failed"
            );
            assert!(
                ffi::avformat_write_header(ofmt, ptr::null_mut()) >= 0,
                "avformat_write_header failed"
            );

            let mut frame = AvFrame::alloc().expect("alloc frame");
            let fp = frame.as_mut_ptr();
            (*fp).format = ffi::AV_PIX_FMT_YUV420P as c_int;
            (*fp).width = width;
            (*fp).height = height;
            assert!(ffi::av_frame_get_buffer(fp, 32) >= 0);

            let mut pkt = AvPacket::alloc().expect("alloc pkt");
            let eagain = av_err_eagain();
            let eof = av_err_eof();

            let drain_pkts = |ep: *mut ffi::AVCodecContext,
                              ofmt: *mut ffi::AVFormatContext,
                              st: *mut ffi::AVStream,
                              pkt: &mut AvPacket| {
                loop {
                    let rerr = ffi::avcodec_receive_packet(ep, pkt.as_mut_ptr());
                    if rerr == eagain || rerr == eof {
                        break;
                    }
                    assert!(rerr >= 0, "synthetic encode receive_packet failed: {}", rerr);
                    (*pkt.as_mut_ptr()).stream_index = (*st).index;
                    ffi::av_packet_rescale_ts(pkt.as_mut_ptr(), (*ep).time_base, (*st).time_base);
                    assert!(
                        ffi::av_interleaved_write_frame(ofmt, pkt.as_mut_ptr()) >= 0,
                        "av_interleaved_write_frame failed"
                    );
                    pkt.unref();
                }
            };

            for i in 0..num_frames {
                assert!(ffi::av_frame_make_writable(fp) >= 0);
                let y_ls = (*fp).linesize[0] as usize;
                let u_ls = (*fp).linesize[1] as usize;
                let v_ls = (*fp).linesize[2] as usize;
                let w = width as usize;
                let h = height as usize;
                for r in 0..h {
                    let row = std::slice::from_raw_parts_mut((*fp).data[0].add(r * y_ls), w);
                    for (c, px) in row.iter_mut().enumerate() {
                        *px = (24 + ((r + c + (i as usize) * 5) % 200)) as u8;
                    }
                }
                for r in 0..(h / 2) {
                    std::slice::from_raw_parts_mut((*fp).data[1].add(r * u_ls), w / 2)
                        .fill((96 + (i % 64)) as u8);
                    std::slice::from_raw_parts_mut((*fp).data[2].add(r * v_ls), w / 2)
                        .fill((160 - (i % 64)) as u8);
                }
                (*fp).pts = i as i64;
                (*fp).pict_type = if i % fps == 0 {
                    ffi::AV_PICTURE_TYPE_I
                } else {
                    ffi::AV_PICTURE_TYPE_NONE
                };
                assert!(ffi::avcodec_send_frame(ep, fp) >= 0);
                drain_pkts(ep, ofmt, st, &mut pkt);
            }

            assert!(ffi::avcodec_send_frame(ep, ptr::null()) >= 0);
            drain_pkts(ep, ofmt, st, &mut pkt);

            assert!(ffi::av_write_trailer(ofmt) >= 0);
            ffi::avio_closep(&mut (*ofmt).pb);
            ffi::avformat_free_context(ofmt);
        }
        true
    }

    fn base_test_job(input_path: &Path, start_ms: i64, duration_ms: i64) -> JobStartPayload {
        JobStartPayload {
            job_id: format!("test-{}-{}", start_ms, duration_ms),
            stream_key: "test-3stage-stream".to_string(),
            mode: "window_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: input_path.to_string_lossy().into_owned(),
            video_codec: "h264".to_string(),
            decode_backend: "software".to_string(),
            encode_backend: "software".to_string(),
            target_width: 160,
            target_height: 120,
            video_bitrate_bps: 800_000,
            grid_duration_ms: 2000,
            chunk_duration_ms: 500,
            start_ms,
            duration_ms,
            start_segment: (start_ms / 2000) as i32,
            threads: 2,
            ..Default::default()
        }
    }

    #[test]
    fn async_3stage_pipeline_produces_valid_multi_segment_cmaf_with_monotonic_pts() {
        let in_path = unique_temp_path("multiseg-in", "mp4");
        let out_path = unique_temp_path("multiseg-out", "mf");
        let _in_guard = TempFileGuard(in_path.clone());
        let _out_guard = TempFileGuard(out_path.clone());

        if !write_synthetic_h264_mp4(&in_path, 160, 120, 30, 150) {
            return;
        }

        let hw = PersistentHwState::software_only();
        let cancel = Arc::new(CancelState::new());
        let job = base_test_job(&in_path, 0, 4000);
        let out_file = File::create(&out_path).expect("create output file");

        let res = run_window_cmaf(&job, &hw, None, out_file, None, &cancel);
        assert!(res.ok, "expected ok result, got {:?}", res);
        assert!(!res.canceled);
        assert_eq!(res.frames, 120, "4s @ 30fps must encode exactly 120 frames");

        let bytes = std::fs::read(&out_path).expect("read mediaframe output");
        let frames = parse_mediaframe_stream(&bytes);
        assert!(frames.len() >= 6, "expected init + parts + seg_done + eos");

        assert_eq!(frames[0].frame_type, TYPE_INIT);
        assert!(has_box_fourcc(&frames[0].payload, b"ftyp"));
        assert!(has_box_fourcc(&frames[0].payload, b"moov"));

        let last = frames.last().unwrap();
        assert_eq!(last.frame_type, TYPE_EOS);
        assert_ne!(last.flags & FLAG_FINAL_PART, 0);

        let parts: Vec<&ParsedMediaFrame> =
            frames.iter().filter(|f| f.frame_type == TYPE_PART).collect();
        assert!(parts.len() >= 4, "expected chunked parts across 2 segments");
        let mut prev_start = i64::MIN;
        let mut seg0_idr = false;
        let mut seg1_idr = false;
        for part in &parts {
            assert!(has_box_fourcc(&part.payload, b"moof"));
            assert!(has_box_fourcc(&part.payload, b"mdat"));
            assert!(
                part.start_us > prev_start,
                "part start_us must be strictly monotonic: {} <= {}",
                part.start_us,
                prev_start
            );
            assert!(part.duration_us > 0);
            prev_start = part.start_us;
            if part.seg_index == 0 && (part.flags & FLAG_IDR) != 0 {
                seg0_idr = true;
            }
            if part.seg_index == 1 && (part.flags & FLAG_IDR) != 0 {
                seg1_idr = true;
            }
        }
        assert!(seg0_idr, "segment 0 must start with an IDR part");
        assert!(seg1_idr, "segment 1 must start with an IDR part");

        let seg_dones: Vec<u32> = frames
            .iter()
            .filter(|f| f.frame_type == TYPE_SEG_DONE)
            .map(|f| f.seg_index)
            .collect();
        assert_eq!(seg_dones, vec![0, 1], "expected TYPE_SEG_DONE for seg 0 and 1");
    }

    #[test]
    fn video_batch_keeps_folded_tail_frames_in_the_last_slot() {
        let in_path = unique_temp_path("folded-tail-in", "mp4");
        let _in_guard = TempFileGuard(in_path.clone());
        if !write_synthetic_h264_mp4(&in_path, 160, 120, 24, 198) {
            return;
        }

        for (start_ms, duration_ms, end_segment, expected_segments, expected_frames) in [
            (0, 8249, 2, &[0, 1][..], 198),
            (4000, 4249, 2, &[1][..], 102),
            (8000, 250, 3, &[2][..], 6),
        ] {
            let out_path = unique_temp_path("folded-tail-out", "mf");
            let _out_guard = TempFileGuard(out_path.clone());
            let hw = PersistentHwState::software_only();
            let cancel = Arc::new(CancelState::new());
            let mut job = base_test_job(&in_path, start_ms, duration_ms);
            job.grid_duration_ms = 4000;
            job.start_segment = (start_ms / job.grid_duration_ms) as i32;
            job.end_segment = end_segment;
            let out_file = File::create(&out_path).expect("create output file");
            let res = run_window_cmaf(&job, &hw, None, out_file, None, &cancel);
            assert!(res.ok, "expected ok result, got {res:?}");
            assert_eq!(res.frames, expected_frames);

            let wire = std::fs::read(&out_path).expect("read mediaframe output");
            let frames = parse_mediaframe_stream(&wire);
            let completed: Vec<_> = frames
                .iter()
                .filter(|f| f.frame_type == TYPE_SEG_DONE)
                .map(|f| f.seg_index)
                .collect();
            assert_eq!(completed, expected_segments);
            for seg in expected_segments {
                let part = frames
                    .iter()
                    .find(|f| f.frame_type == TYPE_PART && f.seg_index == *seg);
                assert_ne!(part.expect("first part").flags & FLAG_IDR, 0);
            }
            assert!(frames.iter().any(|f| {
                f.frame_type == TYPE_PART
                    && f.seg_index == *expected_segments.last().unwrap()
                    && f.start_us + i64::from(f.duration_us) >= 8_208_000
            }));
        }
    }

    #[test]
    fn async_3stage_pipeline_midstream_cancel_exits_cleanly_without_deadlock() {
        let in_path = unique_temp_path("cancel-in", "mp4");
        let _in_guard = TempFileGuard(in_path.clone());

        if !write_synthetic_h264_mp4(&in_path, 320, 240, 30, 300) {
            return;
        }

        let (mut rd_sock, wr_sock) = UnixStream::pair().expect("UnixStream::pair");
        let wr_fd: OwnedFd = wr_sock.into();
        let out_file = File::from(wr_fd);

        let cancel = Arc::new(CancelState::new());
        let cancel_reader = Arc::clone(&cancel);

        // Read mediaframe.v1 frames from the socket; cancel as soon as TYPE_INIT
        // and the first two TYPE_PART fragments arrive, then drain until EOF.
        let reader_handle = std::thread::spawn(move || {
            let mut hdr = [0u8; HEADER_SIZE];
            let mut saw_init = false;
            let mut part_count = 0usize;
            while rd_sock.read_exact(&mut hdr).is_ok() {
                assert_eq!(&hdr[0..2], &MAGIC);
                let frame_type = hdr[2] & 0x0F;
                let payload_len = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                if payload_len > 0 {
                    let mut sink = vec![0u8; payload_len];
                    if rd_sock.read_exact(&mut sink).is_err() {
                        break;
                    }
                }
                if frame_type == TYPE_INIT {
                    saw_init = true;
                } else if frame_type == TYPE_PART {
                    part_count += 1;
                    if part_count == 2 {
                        cancel_reader.set_canceled(true);
                    }
                }
            }
            (saw_init, part_count)
        });

        let hw = PersistentHwState::software_only();
        let mut job = base_test_job(&in_path, 0, 10_000);
        job.target_width = 320;
        job.target_height = 240;

        let res = run_window_cmaf(&job, &hw, None, out_file, None, &cancel);
        let (saw_init, part_count) = reader_handle.join().expect("reader thread panicked");

        assert!(saw_init, "expected TYPE_INIT before cancel");
        assert!(part_count >= 2, "expected >=2 TYPE_PART frames before cancel");
        assert!(res.canceled, "expected canceled result, got {:?}", res);
        assert!(!res.ok);
        assert!(
            res.frames > 0 && res.frames < 300,
            "expected partial mid-stream frame count, got {}",
            res.frames
        );
    }

    #[test]
    fn async_3stage_pipeline_consecutive_windows_and_warm_session_reuse() {
        let in_path = unique_temp_path("reuse-in", "mp4");
        let out1_path = unique_temp_path("reuse-out1", "mf");
        let out2_path = unique_temp_path("reuse-out2", "mf");
        let out3_path = unique_temp_path("reuse-warm-out", "mf");
        let _in_guard = TempFileGuard(in_path.clone());
        let _out1_guard = TempFileGuard(out1_path.clone());
        let _out2_guard = TempFileGuard(out2_path.clone());
        let _out3_guard = TempFileGuard(out3_path.clone());

        if !write_synthetic_h264_mp4(&in_path, 320, 240, 30, 300) {
            return;
        }

        // Part A: Two consecutive windows via `run_window_cmaf` sharing PersistentHwState.
        let hw = PersistentHwState::software_only();
        let cancel = Arc::new(CancelState::new());

        let mut job1 = base_test_job(&in_path, 0, 2000);
        job1.target_width = 320;
        job1.target_height = 240;
        let res1 = run_window_cmaf(
            &job1,
            &hw,
            None,
            File::create(&out1_path).expect("out1"),
            None,
            &cancel,
        );
        assert!(res1.ok, "window 1 failed: {:?}", res1);
        assert_eq!(res1.frames, 60);
        assert!(
            hw.cached_stream.borrow().is_some(),
            "CPU pipeline must cache warm stream session after window 1"
        );

        let mut job2 = base_test_job(&in_path, 2000, 2000);
        job2.target_width = 320;
        job2.target_height = 240;
        let res2 = run_window_cmaf(
            &job2,
            &hw,
            None,
            File::create(&out2_path).expect("out2"),
            None,
            &cancel,
        );
        assert!(res2.ok, "window 2 failed: {:?}", res2);
        assert_eq!(res2.frames, 60);

        let f1 = parse_mediaframe_stream(&std::fs::read(&out1_path).expect("read out1"));
        let f2 = parse_mediaframe_stream(&std::fs::read(&out2_path).expect("read out2"));
        assert!(f1.iter().any(|f| f.frame_type == TYPE_SEG_DONE && f.seg_index == 0));
        assert!(f2.iter().any(|f| f.frame_type == TYPE_SEG_DONE && f.seg_index == 1));
        assert_eq!(f1.last().unwrap().frame_type, TYPE_EOS);
        assert_eq!(f2.last().unwrap().frame_type, TYPE_EOS);

        let first_part2 = f2.iter().find(|f| f.frame_type == TYPE_PART).expect("part2");
        assert!(
            first_part2.start_us >= 1_950_000 && first_part2.start_us <= 2_100_000,
            "window 2 first part start_us should anchor near 2.0s, got {}",
            first_part2.start_us
        );

        // Part B: Direct warm-entry 3-stage pipeline reuse (`vp.initialized == true`
        // and `reused_session == true` before entering `run_window_cmaf_body`,
        // verifying cancel-preserved un-drained encoder reuse + epoch rebasing).
        let mut ifmt = AvFormatInput::open(
            OpenInput::new(in_path.to_str().unwrap(), "", None),
            &cancel,
        )
        .expect("open input");
        let vidx = unsafe {
            ffi::av_find_best_stream(
                ifmt.as_mut_ptr(),
                ffi::AVMEDIA_TYPE_VIDEO,
                -1,
                -1,
                ptr::null_mut(),
                0,
            )
        };
        assert!(vidx >= 0);
        let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
        let vdec = unsafe { ffi::avcodec_find_decoder((*(*in_vstream).codecpar).codec_id) };
        assert!(!vdec.is_null());
        let mut vdec_ctx = AvCodecCtx::alloc(vdec).expect("alloc vdec");
        unsafe {
            assert!(ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar) >= 0);
            assert!(ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) >= 0);
        }

        // Prime `vp` on a short canceled first window so `vp.initialized == true`
        // and `vp.enc.enc_drained == false` (matching OpSeek warm session reuse).
        let (mut rd_sock, wr_sock) = UnixStream::pair().expect("UnixStream::pair");
        let cancel_w1 = Arc::new(CancelState::new());
        let cancel_w1_reader = Arc::clone(&cancel_w1);
        let reader_h = std::thread::spawn(move || {
            let mut hdr = [0u8; HEADER_SIZE];
            while rd_sock.read_exact(&mut hdr).is_ok() {
                let frame_type = hdr[2] & 0x0F;
                let payload_len = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                if payload_len > 0 {
                    let mut sink = vec![0u8; payload_len];
                    if rd_sock.read_exact(&mut sink).is_err() {
                        break;
                    }
                }
                if frame_type == TYPE_PART {
                    cancel_w1_reader.set_canceled(true);
                }
            }
        });

        let mut vp = VideoEncPipe::new(&hw);
        let mut warm_job1 = base_test_job(&in_path, 0, 10_000);
        warm_job1.target_width = 320;
        warm_job1.target_height = 240;
        let mut cmaf1 = CmafFileOutput::new(
            File::from(OwnedFd::from(wr_sock)),
            None,
            MediaFrameConfig {
                stream_epoch: 1,
                grid_duration_ms: 2000,
                anchor_start_ms: 0,
                start_sequence: 0,
                start_segment: 0,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_VIDEO,
            },
            &cancel_w1,
        );
        let w1_res = run_window_cmaf_body(
            &warm_job1,
            &hw,
            "h264",
            "libx264",
            false,
            false,
            false,
            false,
            &mut ifmt,
            &mut cmaf1,
            None,
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            &cancel_w1,
        );
        // Close write end of UnixStream so `reader_h` observes EOF and exits.
        drop(cmaf1);
        reader_h.join().expect("warm cancel reader");
        assert!(w1_res.canceled, "expected warm w1 canceled, got {:?}", w1_res);
        assert!(vp.initialized, "warm vp must stay initialized after mid-stream cancel");
        assert!(
            !vp.enc.enc_drained,
            "mid-stream cancel must NOT drain encoder so it stays warm for reuse"
        );

        // Now reset demuxer/decoder/encoder epoch and run window 2 directly into
        // the 3-stage async pipeline (`vp.initialized == true`, `reused_session == true`).
        ifmt.reset_for_seek();
        unsafe {
            ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
            if let Some(mut tmp_pkt) = AvPacket::alloc() {
                let ep = vp.enc.enc_ctx.as_mut().unwrap().as_mut_ptr();
                while ffi::avcodec_receive_packet(ep, tmp_pkt.as_mut_ptr()) >= 0 {
                    tmp_pkt.unref();
                }
            }
        }
        let nopts = av_nopts();
        vp.enc.enc_epoch_base = vp
            .enc
            .enc_last_internal_pts
            .saturating_add(90_000)
            .max(90_000);
        vp.enc.enc_out_origin = 0;
        vp.enc.enc_origin_set = false;
        vp.enc.enc_last_internal_pts = vp.enc.enc_epoch_base;
        vp.enc.next_kf_rel_us = 0;
        vp.enc.last_enc_pts = nopts;
        vp.enc.encoded_frames = 0;
        vp.enc.first_chunk_flushed = false;
        vp.enc.next_chunk_flush_us = nopts;
        vp.enc.has_unflushed_video = false;

        let cancel_w2 = Arc::new(CancelState::new());
        let mut warm_job2 = base_test_job(&in_path, 2000, 2000);
        warm_job2.target_width = 320;
        warm_job2.target_height = 240;
        let mut cmaf2 = CmafFileOutput::new(
            File::create(&out3_path).expect("out3"),
            None,
            MediaFrameConfig {
                stream_epoch: 2,
                grid_duration_ms: 2000,
                anchor_start_ms: 2000,
                start_sequence: 0,
                start_segment: 1,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_VIDEO,
            },
            &cancel_w2,
        );
        attach_video_track_and_emit_init(&mut cmaf2, &mut vp, "h264", &cancel_w2)
            .expect("emit warm init");

        let w2_res = run_window_cmaf_body(
            &warm_job2,
            &hw,
            "h264",
            "libx264",
            false,
            false,
            true,
            true,
            &mut ifmt,
            &mut cmaf2,
            None,
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            &cancel_w2,
        );
        assert!(w2_res.ok, "warm 3-stage window 2 failed: {:?}", w2_res);
        assert_eq!(w2_res.frames, 60, "warm 3-stage window 2 must encode 60 frames");

        let f3 = parse_mediaframe_stream(&std::fs::read(&out3_path).expect("read out3"));
        assert_eq!(f3[0].frame_type, TYPE_INIT);
        assert!(f3.iter().any(|f| f.frame_type == TYPE_SEG_DONE && f.seg_index == 1));
        assert_eq!(f3.last().unwrap().frame_type, TYPE_EOS);
        let warm_parts: Vec<&ParsedMediaFrame> =
            f3.iter().filter(|f| f.frame_type == TYPE_PART).collect();
        assert!(!warm_parts.is_empty());
        assert!(
            warm_parts[0].start_us >= 1_950_000 && warm_parts[0].start_us <= 2_100_000,
            "warm window 2 start_us should anchor near 2.0s, got {}",
            warm_parts[0].start_us
        );
        let mut prev_start = i64::MIN;
        for p in &warm_parts {
            assert!(p.start_us > prev_start, "warm window 2 PTS must be strictly monotonic");
            prev_start = p.start_us;
        }
    }

    #[test]
    fn in_place_op_seek_reuses_live_encoder_without_reopen_and_emits_monotonic_cmaf() {
        let in_path = unique_temp_path("opseek-in", "mp4");
        let _in_guard = TempFileGuard(in_path.clone());

        // 20s @ 30fps (600 frames) so socket backpressure guarantees the job is
        // actively streaming when the reader fires an in-band OpSeek after 2 parts.
        if !write_synthetic_h264_mp4(&in_path, 320, 240, 30, 600) {
            return;
        }

        let (mut rd_sock, wr_sock) = UnixStream::pair().expect("UnixStream::pair");
        let out_file = File::from(OwnedFd::from(wr_sock));
        let out_dup = out_file.try_clone().expect("clone output socket fd");

        let cancel = Arc::new(CancelState::new());
        let cancel_reader = Arc::clone(&cancel);

        let reader_handle = std::thread::spawn(move || -> Vec<ParsedMediaFrame> {
            let mut parsed = Vec::new();
            let mut hdr = [0u8; HEADER_SIZE];
            let mut epoch1_parts = 0usize;
            let mut seek_sent = false;
            while rd_sock.read_exact(&mut hdr).is_ok() {
                assert_eq!(&hdr[0..2], &MAGIC, "bad mediaframe magic");
                assert_eq!(hdr[2] >> 4, VERSION_1, "bad mediaframe version");
                let frame_type = hdr[2] & 0x0F;
                let flags = hdr[3];
                let stream_epoch = u32::from_be_bytes([hdr[4], hdr[5], hdr[6], hdr[7]]);
                let seg_index = u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]);
                let start_us = i64::from_be_bytes([
                    hdr[16], hdr[17], hdr[18], hdr[19], hdr[20], hdr[21], hdr[22], hdr[23],
                ]);
                let duration_us = u32::from_be_bytes([hdr[24], hdr[25], hdr[26], hdr[27]]);
                let payload_len =
                    u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                let mut payload = vec![0u8; payload_len];
                if payload_len > 0 && rd_sock.read_exact(&mut payload).is_err() {
                    break;
                }
                if frame_type == TYPE_PART && stream_epoch == 1 {
                    epoch1_parts += 1;
                    if !seek_sent && epoch1_parts == 2 {
                        seek_sent = true;
                        cancel_reader.request_seek(
                            goby_helper_wire::SeekSpec {
                                start_ms: 8000,
                                start_seg: 4,
                                segment_count: 2,
                                seek_epoch: 2,
                                seek_anchor_ms: 8000,
                                total_duration_ms: 12_200,
                                segment_grid_ms: 2000,
                                duration_ms: 4200,
                                ..Default::default()
                            },
                            None,
                        );
                    }
                }
                parsed.push(ParsedMediaFrame {
                    frame_type,
                    flags,
                    stream_epoch,
                    seg_index,
                    start_us,
                    duration_us,
                    payload,
                });
            }
            parsed
        });

        let hw = PersistentHwState::software_only();
        let mut ifmt = AvFormatInput::open(
            OpenInput::new(in_path.to_str().unwrap(), "", None),
            &cancel,
        )
        .expect("open input");
        let vidx = unsafe {
            ffi::av_find_best_stream(
                ifmt.as_mut_ptr(),
                ffi::AVMEDIA_TYPE_VIDEO,
                -1,
                -1,
                ptr::null_mut(),
                0,
            )
        };
        assert!(vidx >= 0);
        let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
        let vdec = unsafe { ffi::avcodec_find_decoder((*(*in_vstream).codecpar).codec_id) };
        assert!(!vdec.is_null());
        let mut vdec_ctx = AvCodecCtx::alloc(vdec).expect("alloc vdec");
        unsafe {
            assert!(
                ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
                    >= 0
            );
            assert!(ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) >= 0);
        }

        let mut job = base_test_job(&in_path, 0, 20_000);
        job.target_width = 320;
        job.target_height = 240;
        job.video_bitrate_bps = 1_500_000;
        job.chunk_duration_ms = 250;
        job.stream_epoch = 1;

        let mut cmaf = CmafFileOutput::new(
            out_file,
            None,
            MediaFrameConfig {
                stream_epoch: 1,
                grid_duration_ms: 2000,
                anchor_start_ms: 0,
                start_sequence: 0,
                start_segment: 0,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_VIDEO,
            },
            &cancel,
        );
        let mut vp = VideoEncPipe::new(&hw);

        let res = run_window_cmaf_body(
            &job,
            &hw,
            "h264",
            "libx264",
            false,
            false,
            false,
            false,
            &mut ifmt,
            &mut cmaf,
            Some(out_dup),
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            &cancel,
        );
        drop(cmaf);
        let frames = reader_handle.join().expect("reader thread panicked");

        assert!(res.ok, "in-place OpSeek job must succeed, got {:?}", res);
        assert!(!res.canceled);
        assert_eq!(
            vp.enc.open_count, 1,
            "encoder must be opened exactly ONCE across in-place OpSeek (zero reopen)"
        );
        assert!(
            vp.enc.enc_epoch_base > 0,
            "in-place OpSeek must advance enc_epoch_base"
        );
        assert!(
            vp.enc.enc_last_internal_pts > vp.enc.enc_epoch_base,
            "internal encoder PTS must advance monotonically past enc_epoch_base: {} <= {}",
            vp.enc.enc_last_internal_pts,
            vp.enc.enc_epoch_base
        );

        let epoch1: Vec<&ParsedMediaFrame> =
            frames.iter().filter(|f| f.stream_epoch == 1).collect();
        let epoch2: Vec<&ParsedMediaFrame> =
            frames.iter().filter(|f| f.stream_epoch == 2).collect();

        assert!(
            epoch1.iter().any(|f| f.frame_type == TYPE_INIT
                && has_box_fourcc(&f.payload, b"ftyp")
                && has_box_fourcc(&f.payload, b"moov")),
            "expected valid pre-seek TYPE_INIT in epoch 1"
        );
        let e1_parts: Vec<&ParsedMediaFrame> = epoch1
            .iter()
            .copied()
            .filter(|f| f.frame_type == TYPE_PART)
            .collect();
        assert!(
            e1_parts.len() >= 2,
            "expected >=2 pre-seek TYPE_PART frames in epoch 1, got {}",
            e1_parts.len()
        );
        for p in &e1_parts {
            assert!(has_box_fourcc(&p.payload, b"moof"));
            assert!(has_box_fourcc(&p.payload, b"mdat"));
        }

        assert!(!epoch2.is_empty(), "expected post-seek frames in epoch 2");
        assert_eq!(
            epoch2[0].frame_type, TYPE_INIT,
            "post-seek epoch 2 must begin with TYPE_INIT"
        );
        assert!(has_box_fourcc(&epoch2[0].payload, b"ftyp"));
        assert!(has_box_fourcc(&epoch2[0].payload, b"moov"));
        assert_eq!(
            epoch2.last().unwrap().frame_type,
            TYPE_EOS,
            "post-seek epoch 2 must terminate with TYPE_EOS"
        );

        let e2_parts: Vec<&ParsedMediaFrame> = epoch2
            .iter()
            .copied()
            .filter(|f| f.frame_type == TYPE_PART)
            .collect();
        assert!(
            e2_parts.len() >= 4,
            "expected chunked post-seek parts across segments 4 and 5, got {}",
            e2_parts.len()
        );
        assert_eq!(
            e2_parts[0].seg_index, 4,
            "first post-seek part must belong to segment 4"
        );
        assert_ne!(
            e2_parts[0].flags & FLAG_IDR,
            0,
            "first post-seek part must start with an IDR keyframe"
        );
        assert!(
            e2_parts[0].start_us >= 7_950_000 && e2_parts[0].start_us <= 8_100_000,
            "first post-seek part start_us must anchor near 8.0s, got {}",
            e2_parts[0].start_us
        );

        let mut prev_start = i64::MIN;
        let mut seg5_idr = false;
        for p in &e2_parts {
            assert!(has_box_fourcc(&p.payload, b"moof"));
            assert!(has_box_fourcc(&p.payload, b"mdat"));
            assert!(
                p.start_us > prev_start,
                "post-seek part start_us must be strictly monotonic: {} <= {}",
                p.start_us,
                prev_start
            );
            assert!(p.duration_us > 0);
            prev_start = p.start_us;
            if p.seg_index == 5 && (p.flags & FLAG_IDR) != 0 {
                seg5_idr = true;
            }
        }
        assert!(seg5_idr, "post-seek segment 5 must start with an IDR keyframe");

        let e2_seg_dones: Vec<u32> = epoch2
            .iter()
            .filter(|f| f.frame_type == TYPE_SEG_DONE)
            .map(|f| f.seg_index)
            .collect();
        assert_eq!(
            e2_seg_dones,
            vec![4, 5],
            "expected TYPE_SEG_DONE for post-seek segments 4 and 5"
        );
        assert!(e2_parts.iter().any(|f| {
            f.seg_index == 5 && f.start_us + i64::from(f.duration_us) >= 12_198_000
        }));
    }

    #[test]
    fn validate_hw_backend_pair_accepts_valid_hybrid_pairs_and_rejects_invalid() {
        let alloc_dummy = || {
            goby_libav::AvBufferRef::from_raw(unsafe { ffi::av_buffer_alloc(16) })
                .expect("av_buffer_alloc")
        };

        // 1. Software-only helper: only SW/SW allowed.
        let mut hw = PersistentHwState::software_only();
        assert_eq!(
            validate_hw_backend_pair(&hw, "software", "software", false, false).unwrap(),
            (false, false, ffi::AV_HWDEVICE_TYPE_NONE)
        );
        let err = validate_hw_backend_pair(&hw, "vulkan", "vaapi", false, true).unwrap_err();
        assert_eq!(err.code, "unsupported");

        // 2. VA-API helper with shared Vulkan: accepts vulkan->vaapi, vaapi->vulkan,
        //    software->vaapi, software->vulkan, vaapi->vaapi, vulkan->vulkan.
        hw.hw_backend = "vaapi".to_string();
        hw.hw_device_type = ffi::AV_HWDEVICE_TYPE_VAAPI;
        hw.hw_device_ctx = Some(alloc_dummy());
        hw.vulkan_ctx = Some(alloc_dummy());
        hw.pl_vulkan_shared = true;

        assert_eq!(
            validate_hw_backend_pair(&hw, "vulkan", "vaapi", false, true).unwrap(),
            (true, true, ffi::AV_HWDEVICE_TYPE_VULKAN)
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "vulkan", false, true).unwrap(),
            (true, true, ffi::AV_HWDEVICE_TYPE_VAAPI)
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "software", "vaapi", false, true).unwrap(),
            (true, false, ffi::AV_HWDEVICE_TYPE_NONE)
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "", "vulkan", false, true).unwrap(),
            (true, false, ffi::AV_HWDEVICE_TYPE_NONE)
        );
        // Bitmap burn without direct placebo falls back to SW decode -> still accepts HW encode.
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "vaapi", true, false).unwrap(),
            (true, false, ffi::AV_HWDEVICE_TYPE_NONE)
        );
        // Invalid pairs still return "unsupported".
        assert_eq!(
            validate_hw_backend_pair(&hw, "cuda", "vaapi", false, true)
                .unwrap_err()
                .code,
            "unsupported"
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "nvenc", false, true)
                .unwrap_err()
                .code,
            "unsupported"
        );

        // Unshared Vulkan disables hybrid Vulkan decode/encode.
        hw.pl_vulkan_shared = false;
        assert_eq!(
            validate_hw_backend_pair(&hw, "vulkan", "vaapi", false, true)
                .unwrap_err()
                .code,
            "unsupported"
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "vulkan", false, true)
                .unwrap_err()
                .code,
            "unsupported"
        );

        // 3. CUDA/NVENC helper with shared Vulkan: accepts vulkan->nvenc and sw->nvenc.
        hw.hw_backend = "nvenc".to_string();
        hw.hw_device_type = ffi::AV_HWDEVICE_TYPE_CUDA;
        hw.pl_vulkan_shared = true;
        assert_eq!(
            validate_hw_backend_pair(&hw, "vulkan", "nvenc", false, true).unwrap(),
            (true, true, ffi::AV_HWDEVICE_TYPE_VULKAN)
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "software", "nvenc", false, true).unwrap(),
            (true, false, ffi::AV_HWDEVICE_TYPE_NONE)
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "nvenc", false, true)
                .unwrap_err()
                .code,
            "unsupported"
        );

        // 4. QSV helper: vaapi->qsv requires vaapi_parent_ctx; vulkan->qsv works with shared Vulkan.
        hw.hw_backend = "qsv".to_string();
        hw.hw_device_type = ffi::AV_HWDEVICE_TYPE_QSV;
        hw.vaapi_parent_ctx = None;
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "qsv", false, true)
                .unwrap_err()
                .code,
            "unsupported"
        );
        assert_eq!(
            validate_hw_backend_pair(&hw, "vulkan", "qsv", false, true).unwrap(),
            (true, true, ffi::AV_HWDEVICE_TYPE_VULKAN)
        );
        hw.vaapi_parent_ctx = Some(alloc_dummy());
        assert_eq!(
            validate_hw_backend_pair(&hw, "vaapi", "qsv", false, true).unwrap(),
            (true, true, ffi::AV_HWDEVICE_TYPE_VAAPI)
        );
    }

    #[test]
    fn sub_ms_boundary_helpers_partition_natural_gop_windows_without_clip_or_leak() {
        // 23.976fps (24000/1001) natural GOP of 100 frames = 4170.833ms,
        // rounded to integer-ms window boundaries [0, 4171) and [4171, 8342).
        let frame_99_us = 4_129_125i64;
        let frame_100_us = 4_170_833i64;
        let frame_199_us = 8_299_958i64;
        let frame_200_us = 8_341_667i64;

        // Window 0: start_ms=0, duration_ms=4171
        assert!(!is_rel_us_past_duration(frame_99_us, 4171));
        assert!(
            is_rel_us_past_duration(frame_100_us, 4171),
            "next GOP keyframe at 4170.833ms must not leak into [0, 4171) window"
        );

        // Window 1: start_ms=4171, duration_ms=4171
        let target_start_us = 4_171_000i64;
        assert!(is_frame_before_window_start(frame_99_us, target_start_us));
        assert!(
            !is_frame_before_window_start(frame_100_us, target_start_us),
            "start GOP keyframe at 4170.833ms must not be clipped by 4171ms trim"
        );
        let mut timing = DemuxTimingState {
            in_vstream_tb: rational(1, 90_000),
            is_seekable: true,
            trim_enabled: true,
            first_ts_seen: true,
            base_us: 0,
            target_start_us,
            rel_origin_set: true,
            rel_origin_us: target_start_us,
        };
        let nopts = av_nopts();
        let rel_100 = timing.compute_rel_us(frame_100_us, 0, 41_708, nopts);
        assert_eq!(rel_100, 0);
        assert!(!is_rel_us_past_duration(rel_100, 4171));

        let rel_199 = timing.compute_rel_us(frame_199_us, 99, 41_708, nopts);
        assert!(!is_rel_us_past_duration(rel_199, 4171));

        let rel_200 = timing.compute_rel_us(frame_200_us, 100, 41_708, nopts);
        assert!(
            is_rel_us_past_duration(rel_200, 4171),
            "next GOP keyframe at 8341.667ms must not leak into [4171, 8342) window"
        );
    }

    #[test]
    fn bounded_duration_ms_batch_stops_cleanly_with_zero_over_encoding_and_no_cancel() {
        let in_path = unique_temp_path("batch-bound-in", "mp4");
        let out_path = unique_temp_path("batch-bound-out", "mf");
        let _in_guard = TempFileGuard(in_path.clone());
        let _out_guard = TempFileGuard(out_path.clone());

        // A 2s grid with a source offset of 4300ms must still start at slot 0.
        if !write_synthetic_h264_mp4(&in_path, 160, 120, 30, 300) {
            return;
        }

        let hw = PersistentHwState::software_only();
        let cancel = Arc::new(CancelState::new());
        let mut job = base_test_job(&in_path, 4300, 4000);
        job.start_segment = 0;
        let out_file = File::create(&out_path).expect("create output file");

        let res = run_window_cmaf(&job, &hw, None, out_file, None, &cancel);
        assert!(res.ok, "bounded batch must succeed cleanly, got {:?}", res);
        assert!(!res.canceled, "bounded batch must exit without OpCancel");
        assert_eq!(
            res.frames, 120,
            "4000ms batch @ 30fps must encode exactly 120 frames with zero over-encoding"
        );

        let frames = parse_mediaframe_stream(&std::fs::read(&out_path).expect("read output"));
        let seg_dones: Vec<u32> = frames
            .iter()
            .filter(|f| f.frame_type == TYPE_SEG_DONE)
            .map(|f| f.seg_index)
            .collect();
        assert_eq!(seg_dones, vec![0, 1], "segment IDs are relative to the window");
        assert_eq!(
            frames.last().unwrap().frame_type,
            TYPE_EOS,
            "bounded batch must terminate with TYPE_EOS"
        );
        assert!(
            frames
                .iter()
                .filter(|f| f.frame_type == TYPE_PART)
                .all(|f| f.seg_index < 2),
            "no frame may spill into the next batch"
        );
    }

    #[test]
    fn late_tail_drain_op_seek_skips_eof_drain_and_preserves_warm_encoder() {
        let in_path = unique_temp_path("tail-opseek-in", "mp4");
        let _in_guard = TempFileGuard(in_path.clone());

        // 6s @ 30fps (180 frames)
        if !write_synthetic_h264_mp4(&in_path, 320, 240, 30, 180) {
            return;
        }

        let (mut rd_sock, wr_sock) = UnixStream::pair().expect("UnixStream::pair");
        let out_file = File::from(OwnedFd::from(wr_sock));
        let out_dup = out_file.try_clone().expect("clone output socket fd");

        let reader_handle = std::thread::spawn(move || -> Vec<ParsedMediaFrame> {
            let mut parsed = Vec::new();
            let mut hdr = [0u8; HEADER_SIZE];
            while rd_sock.read_exact(&mut hdr).is_ok() {
                assert_eq!(&hdr[0..2], &MAGIC, "bad mediaframe magic");
                let frame_type = hdr[2] & 0x0F;
                let flags = hdr[3];
                let stream_epoch = u32::from_be_bytes([hdr[4], hdr[5], hdr[6], hdr[7]]);
                let seg_index = u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]);
                let start_us = i64::from_be_bytes([
                    hdr[16], hdr[17], hdr[18], hdr[19], hdr[20], hdr[21], hdr[22], hdr[23],
                ]);
                let duration_us = u32::from_be_bytes([hdr[24], hdr[25], hdr[26], hdr[27]]);
                let payload_len =
                    u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                let mut payload = vec![0u8; payload_len];
                if payload_len > 0 && rd_sock.read_exact(&mut payload).is_err() {
                    break;
                }
                parsed.push(ParsedMediaFrame {
                    frame_type,
                    flags,
                    stream_epoch,
                    seg_index,
                    start_us,
                    duration_us,
                    payload,
                });
            }
            parsed
        });

        let cancel = Arc::new(CancelState::new());
        let hw = PersistentHwState::software_only();
        let mut ifmt = AvFormatInput::open(
            OpenInput::new(in_path.to_str().unwrap(), "", None),
            &cancel,
        )
        .expect("open input");
        let vidx = unsafe {
            ffi::av_find_best_stream(
                ifmt.as_mut_ptr(),
                ffi::AVMEDIA_TYPE_VIDEO,
                -1,
                -1,
                ptr::null_mut(),
                0,
            )
        };
        assert!(vidx >= 0);
        let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
        let vdec = unsafe { ffi::avcodec_find_decoder((*(*in_vstream).codecpar).codec_id) };
        assert!(!vdec.is_null());
        let mut vdec_ctx = AvCodecCtx::alloc(vdec).expect("alloc vdec");
        unsafe {
            assert!(
                ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
                    >= 0
            );
            assert!(ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) >= 0);
        }

        let mut job = base_test_job(&in_path, 0, 400);
        job.target_width = 320;
        job.target_height = 240;
        job.chunk_duration_ms = 200;
        job.stream_epoch = 1;

        let mut cmaf = CmafFileOutput::new(
            out_file,
            None,
            MediaFrameConfig {
                stream_epoch: 1,
                grid_duration_ms: 2000,
                anchor_start_ms: 0,
                start_sequence: 0,
                start_segment: 0,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_VIDEO,
            },
            &cancel,
        );
        let mut vp = VideoEncPipe::new(&hw);
        let mut header_written = false;
        let in_vstream_tb = unsafe { (*in_vstream).time_base };
        let timing = DemuxTimingState {
            in_vstream_tb,
            is_seekable: true,
            trim_enabled: false,
            first_ts_seen: false,
            base_us: 0,
            target_start_us: 0,
            rel_origin_set: false,
            rel_origin_us: 0,
        };

        // 1. Run epoch-1 window through Stage 1..3 exit (no EOF drain yet).
        run_window_cmaf_unified(
            &job,
            &hw,
            "h264",
            "libx264",
            false,
            &mut ifmt,
            &mut cmaf,
            Some(&out_dup),
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            None,
            &mut header_written,
            timing,
            &cancel,
        )
        .expect("epoch-1 unified window");
        assert!(vp.initialized);
        assert!(header_written);
        assert_eq!(vp.enc.open_count, 1);
        assert!(!vp.enc.enc_drained);

        // 2. Deterministically enqueue a late OpSeek after Stage 1 exited (simulating
        //    arrival during Stage 2/3 tail drain right before EOF drain).
        cancel.request_seek(
            goby_helper_wire::SeekSpec {
                start_ms: 2000,
                start_seg: 1,
                segment_count: 1,
                seek_epoch: 2,
                seek_anchor_ms: 2000,
                total_duration_ms: 6000,
                segment_grid_ms: 2000,
                duration_ms: 2000,
                ..Default::default()
            },
            None,
        );
        assert!(cancel.has_seek());

        // 3. Re-enter `run_window_cmaf_body` on the live warm encoder: it must service
        //    the pending OpSeek without EOF-draining or reopening `vp.enc`.
        let res = run_window_cmaf_body(
            &job,
            &hw,
            "h264",
            "libx264",
            false,
            false,
            false,
            header_written,
            &mut ifmt,
            &mut cmaf,
            Some(out_dup),
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            &cancel,
        );
        drop(cmaf);
        let frames = reader_handle.join().expect("reader thread panicked");

        assert!(res.ok, "tail-drain OpSeek re-entry must succeed, got {:?}", res);
        assert!(!res.canceled);
        assert_eq!(
            vp.enc.open_count, 1,
            "warm encoder must survive late tail-drain OpSeek without reopening"
        );
        let epoch1: Vec<&ParsedMediaFrame> =
            frames.iter().filter(|f| f.stream_epoch == 1).collect();
        assert!(!epoch1.is_empty());
        assert_eq!(epoch1[0].frame_type, TYPE_INIT);
        assert!(
            epoch1.iter().all(|f| f.frame_type != TYPE_EOS),
            "superseded epoch 1 must not emit TYPE_EOS before epoch 2"
        );

        let epoch2: Vec<&ParsedMediaFrame> =
            frames.iter().filter(|f| f.stream_epoch == 2).collect();
        assert!(!epoch2.is_empty(), "expected post-seek frames in epoch 2");
        assert_eq!(epoch2[0].frame_type, TYPE_INIT);
        assert_eq!(epoch2.last().unwrap().frame_type, TYPE_EOS);
        let e2_parts: Vec<&ParsedMediaFrame> = epoch2
            .iter()
            .copied()
            .filter(|f| f.frame_type == TYPE_PART)
            .collect();
        assert!(!e2_parts.is_empty(), "expected post-seek parts in epoch 2");
        assert_eq!(e2_parts[0].seg_index, 1);
        assert!(
            e2_parts[0].start_us >= 1_950_000 && e2_parts[0].start_us <= 2_100_000,
            "epoch 2 must anchor near 2.0s, got {}",
            e2_parts[0].start_us
        );
    }
}
