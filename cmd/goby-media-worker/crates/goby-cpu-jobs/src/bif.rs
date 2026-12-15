use std::ffi::c_int;
use std::fs::File;
use std::io::{self, Write};
use std::ptr;
use std::sync::Arc;

use serde::Deserialize;

use goby_helper_wire::{deserialize_null_default, CancelState, JobResult, WireError};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, ffi, rational, AvCodecCtx, AvFrame, AvPacket,
    OpenInput, SwsScaler,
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

/// Matches FFmpeg's `#define FF_QP2LAMBDA 118` (not included in bindgen allowlist).
const QP2LAMBDA: c_int = 118;
const MJPEG_QSCALE: c_int = 8;

#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
pub struct BuildBifSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub interval_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub width: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub max_frames: i32,
}

pub fn parse_build_bif_spec(spec: serde_json::Value) -> Result<BuildBifSpec, WireError> {
    if spec.is_null() {
        return Err(WireError::Io(io::Error::new(
            io::ErrorKind::InvalidData,
            "empty build_bif spec",
        )));
    }
    Ok(serde_json::from_value(spec)?)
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

/// Encodes JPEG thumbnail frames into a spec-compliant Roku BIF v0 binary archive
/// matching `internal/kernel/bif/bif.go` byte-for-byte.
pub fn encode_bif_v0<W: Write>(
    w: &mut W,
    interval_ms: u32,
    frames: &[Vec<u8>],
) -> io::Result<()> {
    let eff_interval = if interval_ms == 0 { 1000 } else { interval_ms };
    let index_bytes = (frames.len() as u64 + 1) * (BIF_INDEX_ENTRY_SIZE as u64);
    let mut cur_offset = (BIF_HEADER_SIZE as u64) + index_bytes;
    let mut offsets = Vec::with_capacity(frames.len() + 1);

    for frame in frames {
        if cur_offset > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif archive offset exceeds uint32",
            ));
        }
        offsets.push(cur_offset as u32);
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
    offsets.push(cur_offset as u32);

    let mut hdr = [0u8; BIF_HEADER_SIZE];
    hdr[0..8].copy_from_slice(&BIF_MAGIC);
    hdr[8..12].copy_from_slice(&0u32.to_le_bytes());
    hdr[12..16].copy_from_slice(&(frames.len() as u32).to_le_bytes());
    hdr[16..20].copy_from_slice(&eff_interval.to_le_bytes());
    w.write_all(&hdr)?;

    let mut idx_buf = Vec::with_capacity(index_bytes as usize);
    for (i, &off) in offsets.iter().take(frames.len()).enumerate() {
        idx_buf.extend_from_slice(&(i as u32).to_le_bytes());
        idx_buf.extend_from_slice(&off.to_le_bytes());
    }
    idx_buf.extend_from_slice(&BIF_SENTINEL_TIMESTAMP.to_le_bytes());
    idx_buf.extend_from_slice(&offsets[frames.len()].to_le_bytes());
    w.write_all(&idx_buf)?;

    for frame in frames {
        if !frame.is_empty() {
            w.write_all(frame)?;
        }
    }
    Ok(())
}

fn compute_thumbnail_height(src_w: i32, src_h: i32, sar: ffi::AVRational, target_w: i32) -> i32 {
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

struct ThumbnailPipeline {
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
        let (frame_w, frame_h, frame_sar, color_space, color_range) = unsafe {
            let f = &*first_frame;
            let par = &*(*in_vstream).codecpar;
            (
                f.width,
                f.height,
                f.sample_aspect_ratio,
                if f.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                    f.colorspace
                } else {
                    par.color_space
                },
                if f.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                    f.color_range
                } else {
                    par.color_range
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

    fn encode_frame(&mut self, decoded: *mut ffi::AVFrame) -> Option<Vec<u8>> {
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

        let mut jpeg_out: Option<Vec<u8>> = None;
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
                jpeg_out = Some(slice.to_vec());
            }
            self.enc_pkt.unref();
        }
        jpeg_out
    }
}

/// Shared MJPEG thumbnail collector used by both standalone `build_bif` and
/// single-pass `analyze_video`.
pub(crate) struct BifCollector {
    width: i32,
    max_frames: usize,
    pipeline: Option<ThumbnailPipeline>,
    frames: Vec<Vec<u8>>,
    total_bytes: usize,
    capped: bool,
}

impl BifCollector {
    pub(crate) fn new(width: i32, max_frames: usize) -> Self {
        Self {
            width,
            max_frames,
            pipeline: None,
            frames: Vec::new(),
            total_bytes: 0,
            capped: false,
        }
    }

    pub(crate) fn is_full(&self) -> bool {
        self.capped || self.frames.len() >= self.max_frames
    }

    pub(crate) fn len(&self) -> usize {
        self.frames.len()
    }

    pub(crate) fn push_decoded_frame(
        &mut self,
        frame: *mut ffi::AVFrame,
        in_vstream: *const ffi::AVStream,
    ) -> Result<(), JobResult> {
        if self.is_full() {
            return Ok(());
        }
        if self.pipeline.is_none() {
            self.pipeline = Some(ThumbnailPipeline::init(frame, in_vstream, self.width)?);
        }
        if let Some(ref mut pipe) = self.pipeline {
            if let Some(jpeg) = pipe.encode_frame(frame) {
                if self.total_bytes.saturating_add(jpeg.len()) > MAX_ARCHIVE_BYTES {
                    self.capped = true;
                    return Ok(());
                }
                self.total_bytes += jpeg.len();
                self.frames.push(jpeg);
            }
        }
        Ok(())
    }

    pub(crate) fn into_frames(self) -> Vec<Vec<u8>> {
        self.frames
    }
}

pub(crate) fn collect_bif_from_decoder(
    dec: &mut KeyframeVideoDecoder,
    interval_ms: i64,
    max_frames: i32,
    bif: &mut BifCollector,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    let duration_ms = dec.duration_ms();
    if dec.is_seekable() && duration_ms > 0 {
        let num_targets = ((duration_ms / interval_ms) + 1)
            .max(1)
            .min(max_frames as i64);
        for idx in 0..num_targets {
            if bif.is_full() {
                break;
            }
            let target_ms = idx * interval_ms;
            match dec.seek_and_decode_next(target_ms, idx > 0, cancel)? {
                false => {
                    if idx == 0 {
                        break;
                    }
                    continue;
                }
                true => {}
            }
            let frame_ptr = dec.current_frame_mut();
            let vstream = dec.in_vstream();
            bif.push_decoded_frame(frame_ptr, vstream)?;
            dec.unref_frame();
        }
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
                    bif.push_decoded_frame(frame_ptr, vstream)?;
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
    in_file: Option<File>,
    mut out_file: File,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let (interval_ms, width, max_frames) =
        normalize_bif_params(spec.interval_ms, spec.width, spec.max_frames);

    let mut dec = match KeyframeVideoDecoder::open(
        OpenInput::new(&spec.input_url, &spec.input_format, in_file),
        1,
        cancel,
    ) {
        Ok(d) => d,
        Err(res) => return res,
    };

    let mut bif = BifCollector::new(width, max_frames as usize);
    if let Err(res) = collect_bif_from_decoder(&mut dec, interval_ms, max_frames, &mut bif, cancel)
    {
        return res;
    }

    let frames = bif.into_frames();
    if let Err(e) = encode_bif_v0(&mut out_file, interval_ms as u32, &frames) {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(frames.len() as i64);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to write BIF archive: {}", e),
        );
    }
    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(frames.len() as i64);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to flush BIF archive: {}", e),
        );
    }

    JobResult::success(frames.len() as i64)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn encode_bif_v0_layout_matches_roku_spec_byte_for_byte() {
        let f0 = vec![0xFF, 0xD8, 0x01, 0xFF, 0xD9];
        let f1 = vec![0xFF, 0xD8, 0x02, 0x03, 0xFF, 0xD9];
        let mut out = Vec::new();
        encode_bif_v0(&mut out, 10_000, &[f0.clone(), f1.clone()]).unwrap();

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
}
