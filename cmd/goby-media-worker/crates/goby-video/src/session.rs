use std::fs::File;

use goby_helper_wire::JobStartPayload;
use goby_libav::{ffi, AvBufferRef, AvCodecCtx, AvFormatInput, FileIdentity, SwsScaler};
use goby_placebo::{GpuBitmapOverlayCache, GpuMonoOverlayCache, OutputPoolKey, RenderRequest};
use goby_sub_render::AssOverlayRenderer;

use crate::hw_device::{is_hw_backend_name, HwDecodeOpaque, PersistentHwState};
use crate::video::{verify_cached_session_backend, verify_placebo_codec_ctx_agreement};

/// Precomputed 10-bit PQ/HLG -> 8-bit BT.709 SDR tone-mapping tables.
/// Keeps non-Vulkan CPU HDR fallback strictly zero-`libavfilter` while avoiding
/// per-pixel transcendental math on the hot frame loop and surviving across
/// sequential windows/seeks inside `CachedCpuVideoState`.
pub struct HdrTonemapLuts {
    /// Maps 10-bit limited-range Y (`[0..1023]`) to 8-bit BT.709 limited-range Y (`[16..235]`).
    pub y_lut: [u8; 1024],
    /// Fixed-point 8.8 chroma attenuation factor (`256 == 1.0`) per 10-bit Y level
    /// so bright HDR highlights desaturate smoothly instead of clipping.
    pub chroma_scale: [u16; 1024],
    pub is_hlg: bool,
}

/// Warm direct `libplacebo` video rendering state preserved inside
/// `CachedStreamSession` across consecutive windows and seeks, retaining both
/// `libass` and resident GPU subtitle overlay atlas textures (`bmp_cache` /
/// `mono_cache`) to avoid per-window Vulkan texture churn.
pub struct CachedPlaceboVideoState {
    pub req: RenderRequest,
    pub output_key: OutputPoolKey,
    pub dst_sar: ffi::AVRational,
    pub ass: Option<AssOverlayRenderer>,
    pub bmp_cache: GpuBitmapOverlayCache,
    pub mono_cache: GpuMonoOverlayCache,
    pub hdr_mdcv: Option<[u8; 24]>,
    pub hdr_clli: Option<[u8; 4]>,
}

impl CachedPlaceboVideoState {
    /// Destroys resident GPU subtitle overlay atlas textures before GPU pool or
    /// Vulkan device teardown (`clear_placebo_tex_pool` / `pl_vulkan_destroy`).
    pub fn clear_gpu_overlays(&mut self) {
        self.bmp_cache.destroy_gpu_resources();
        self.mono_cache.destroy_gpu_resources();
    }
}

/// Warm CPU video processing state (`SwsScaler`, `HdrTonemapLuts`,
/// `hw_upload_frames`, `AssOverlayRenderer`) preserved inside
/// `CachedStreamSession` across consecutive windows/seeks with all per-frame
/// scratch `AVFrame`s cleared.
pub struct CachedCpuVideoState {
    pub out_w: i32,
    pub out_h: i32,
    pub sw_out_fmt: ffi::AVPixelFormat,
    pub enc_pix_fmt: ffi::AVPixelFormat,
    pub dst_sar: ffi::AVRational,
    pub deinterlace: bool,
    pub hdr_tonemap: bool,
    pub preserve_hdr: bool,
    pub hw_upload_frames: Option<AvBufferRef>,
    pub scaler: SwsScaler,
    pub tonemap_luts: Option<HdrTonemapLuts>,
    pub ass: Option<AssOverlayRenderer>,
    pub hdr_mdcv: Option<[u8; 24]>,
    pub hdr_clli: Option<[u8; 4]>,
}

/// Cached frame processor carried across windows inside `CachedStreamSession`.
pub enum CachedVideoProcessor {
    Placebo(CachedPlaceboVideoState),
    Cpu(CachedCpuVideoState),
}

/// Verifies that an open encoder `AVCodecContext` matches a cached CPU video
/// processor's backend, dimensions, pixel format, and optional HW frames pool.
pub(crate) unsafe fn verify_cpu_codec_ctx_agreement(
    cpu: &CachedCpuVideoState,
    encode_backend: &str,
    venc_use_hw: bool,
    venc_name: &str,
    enc_ctx: *const ffi::AVCodecContext,
) -> Result<(), String> {
    let want_hw = is_hw_backend_name(encode_backend);
    if venc_use_hw != want_hw {
        return Err(format!(
            "cached CPU session hw_encode={} disagrees with requested encode_backend '{}'",
            venc_use_hw, encode_backend
        ));
    }
    if enc_ctx.is_null() {
        return Err(format!(
            "cached CPU encoder '{}' has null AVCodecContext",
            venc_name
        ));
    }
    let ep = &*enc_ctx;
    if ep.width != cpu.out_w || ep.height != cpu.out_h {
        return Err(format!(
            "cached CPU encoder '{}' geometry {}x{} disagrees with processor {}x{}",
            venc_name, ep.width, ep.height, cpu.out_w, cpu.out_h
        ));
    }
    if ep.pix_fmt != cpu.enc_pix_fmt {
        return Err(format!(
            "cached CPU encoder '{}' pix_fmt {} disagrees with processor pix_fmt {}",
            venc_name, ep.pix_fmt as i32, cpu.enc_pix_fmt as i32
        ));
    }
    match cpu.hw_upload_frames {
        Some(ref hwf) => {
            if ep.hw_frames_ctx.is_null() || (*ep.hw_frames_ctx).data != (*hwf.as_ptr()).data {
                return Err(format!(
                    "cached CPU encoder '{}' hw_frames_ctx disagrees with processor upload pool",
                    venc_name
                ));
            }
        }
        None => {
            if !ep.hw_frames_ctx.is_null() {
                return Err(format!(
                    "cached CPU encoder '{}' unexpectedly carries hw_frames_ctx without upload pool",
                    venc_name
                ));
            }
        }
    }
    Ok(())
}

/// Exact matching key for a resident stateful video-only `CachedStreamSession`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StreamSessionKey {
    pub stream_key: String,
    pub input_url: String,
    pub file_id: Option<FileIdentity>,
    pub video_stream_index: Option<i32>,
    pub video_codec: String,
    pub target_width: i32,
    pub target_height: i32,
    pub video_bitrate_bps: i64,
    pub target_bit_depth: i32,
    pub source_codec: String,
    pub source_bit_depth: i32,
    pub source_hdr: String,
    pub source_interlaced: bool,
    pub preserve_hdr: bool,
    pub decode_backend: String,
    pub filter_backend: String,
    pub encode_backend: String,
    pub burn_subtitle_path: String,
    pub burn_subtitle_fonts_dir: String,
    pub burn_subtitle_codec: String,
    pub burn_subtitle_stream_index: Option<i32>,
    pub threads: i32,
    pub grid_duration_ms: i64,
}

impl StreamSessionKey {
    pub fn from_job(job: &JobStartPayload, in_file: Option<&File>) -> Option<Self> {
        Self::from_job_with_options(job, in_file, false)
    }

    pub fn from_job_with_options(
        job: &JobStartPayload,
        in_file: Option<&File>,
        allow_direct_placebo_reuse: bool,
    ) -> Option<Self> {
        if job.stream_key.is_empty() {
            return None;
        }
        if !job.mode.eq_ignore_ascii_case("window_cmaf") {
            return None;
        }
        let is_local_or_fd = job.input_mode.eq_ignore_ascii_case("local_file")
            || (job.input_mode.eq_ignore_ascii_case("fd")
                && in_file
                    .and_then(|f| f.metadata().ok())
                    .map(|m| m.is_file())
                    .unwrap_or(false));
        if !is_local_or_fd {
            return None;
        }
        if !allow_direct_placebo_reuse
            && (job.source_interlaced
                || !job.burn_subtitle_path.is_empty()
                || !job.burn_subtitle_codec.trim().is_empty())
        {
            return None;
        }
        let file_id = in_file
            .and_then(FileIdentity::from_file)
            .or_else(|| FileIdentity::from_path(&job.input_url));
        Some(Self {
            stream_key: job.stream_key.clone(),
            input_url: job.input_url.clone(),
            file_id,
            video_stream_index: job.video_stream_index,
            video_codec: job.video_codec.to_ascii_lowercase(),
            target_width: job.target_width,
            target_height: job.target_height,
            video_bitrate_bps: job.video_bitrate_bps,
            target_bit_depth: job.target_bit_depth,
            source_codec: job.source_codec.to_ascii_lowercase(),
            source_bit_depth: job.source_bit_depth,
            source_hdr: job.source_hdr.to_ascii_lowercase(),
            source_interlaced: job.source_interlaced,
            preserve_hdr: job.preserve_hdr,
            decode_backend: job.decode_backend.to_ascii_lowercase(),
            filter_backend: job.filter_backend.to_ascii_lowercase(),
            encode_backend: job.encode_backend.to_ascii_lowercase(),
            burn_subtitle_path: job.burn_subtitle_path.clone(),
            burn_subtitle_fonts_dir: job.burn_subtitle_fonts_dir.clone(),
            burn_subtitle_codec: job.burn_subtitle_codec.to_ascii_lowercase(),
            burn_subtitle_stream_index: job.burn_subtitle_stream_index,
            threads: job.threads,
            grid_duration_ms: if job.grid_duration_ms > 0 {
                job.grid_duration_ms
            } else {
                4000
            },
        })
    }
}

/// Resident stateful video-only transcode session kept warm inside
/// `PersistentHwState` across consecutive seeks for the same stream.
///
/// Field declaration order enforces safe libav & libplacebo teardown:
/// `processor` and `venc_ctx` drop before `vdec_ctx` and `ifmt`, and
/// `_vdec_opaque` drops last.
pub struct CachedStreamSession {
    pub key: StreamSessionKey,
    pub processor: Option<CachedVideoProcessor>,
    pub venc_ctx: Option<AvCodecCtx>,
    pub venc_last_internal_pts: i64,
    pub venc_name: &'static str,
    pub venc_use_hw: bool,
    pub dec_frames_epoch: u64,
    pub pl_output_pool_epoch: u64,
    pub vdec_ctx: AvCodecCtx,
    pub vidx: i32,
    pub in_vstream: *mut ffi::AVStream,
    pub ifmt: AvFormatInput,
    pub _vdec_opaque: Box<HwDecodeOpaque>,
}

impl CachedStreamSession {
    pub fn matches(&self, key: &StreamSessionKey, hw: &PersistentHwState) -> bool {
        if self.key != *key
            || self.dec_frames_epoch != hw.dec_frames_epoch()
            || !self.ifmt.is_seekable()
            || self.in_vstream.is_null()
        {
            return false;
        }
        match self.processor.as_ref() {
            Some(CachedVideoProcessor::Placebo(placebo)) => {
                if self.pl_output_pool_epoch != hw.pl_output_pool_epoch() {
                    return false;
                }
                if verify_cached_session_backend(
                    &key.encode_backend,
                    &placebo.output_key,
                    self.venc_use_hw,
                )
                .is_err()
                {
                    return false;
                }
                // When `venc_ctx` is `None`, the prior window drained a non-flushable
                // encoder (e.g. libx264/VA-API/NVENC) while keeping the demuxer, HW
                // decoder, and warm libplacebo/libass renderer alive for the next window.
                if let Some(ref venc_ctx) = self.venc_ctx {
                    unsafe {
                        if verify_placebo_codec_ctx_agreement(
                            &placebo.output_key,
                            hw,
                            self.venc_name,
                            venc_ctx.as_ptr(),
                        )
                        .is_err()
                        {
                            return false;
                        }
                    }
                }
                true
            }
            Some(CachedVideoProcessor::Cpu(cpu)) => {
                if self.venc_use_hw != is_hw_backend_name(&key.encode_backend) {
                    return false;
                }
                if let Some(ref venc_ctx) = self.venc_ctx {
                    unsafe {
                        if verify_cpu_codec_ctx_agreement(
                            cpu,
                            &key.encode_backend,
                            self.venc_use_hw,
                            self.venc_name,
                            venc_ctx.as_ptr(),
                        )
                        .is_err()
                        {
                            return false;
                        }
                    }
                }
                true
            }
            None => false,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_job() -> JobStartPayload {
        JobStartPayload {
            job_id: "j1".to_string(),
            stream_key: "asset-42-720p".to_string(),
            mode: "window_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: "/tmp/movie.mp4".to_string(),
            video_codec: "h264".to_string(),
            target_width: 1280,
            target_height: 720,
            grid_duration_ms: 4000,
            ..Default::default()
        }
    }

    #[test]
    fn stream_session_key_eligibility_and_equality() {
        let mut job = sample_job();
        let k1 = StreamSessionKey::from_job(&job, None).expect("eligible");
        job.start_ms = 24000;
        job.job_id = "j2".to_string();
        let k2 = StreamSessionKey::from_job(&job, None).expect("eligible");
        assert_eq!(k1, k2, "start_ms and job_id must not bust session key");

        job.target_height = 1080;
        let k3 = StreamSessionKey::from_job(&job, None).expect("eligible");
        assert_ne!(k1, k3);

        let mut bad = sample_job();
        bad.mode = "audio_cmaf".to_string();
        assert!(StreamSessionKey::from_job(&bad, None).is_none());
        bad.mode = "window_cmaf".to_string();
        bad.stream_key.clear();
        assert!(StreamSessionKey::from_job(&bad, None).is_none());

        let mut bad2 = sample_job();
        bad2.source_interlaced = true;
        assert!(StreamSessionKey::from_job(&bad2, None).is_none());
        assert!(StreamSessionKey::from_job_with_options(&bad2, None, true).is_some());

        let mut bad3 = sample_job();
        bad3.burn_subtitle_path = "/tmp/sub.ass".to_string();
        assert!(StreamSessionKey::from_job(&bad3, None).is_none());
        assert!(StreamSessionKey::from_job_with_options(&bad3, None, true).is_some());

        let mut bad4 = sample_job();
        bad4.input_mode = "demux_stream".to_string();
        assert!(StreamSessionKey::from_job(&bad4, None).is_none());

        let mut fd_job = sample_job();
        fd_job.input_mode = "fd".to_string();
        fd_job.input_url.clear();
        assert!(StreamSessionKey::from_job(&fd_job, None).is_none());
        let tmp_path =
            std::env::temp_dir().join(format!("goby-session-fd-test-{}.bin", std::process::id()));
        std::fs::write(&tmp_path, b"test-media").expect("write temp media");
        let tmp_file = File::open(&tmp_path).expect("open temp media");
        let fd_key = StreamSessionKey::from_job(&fd_job, Some(&tmp_file))
            .expect("fd mode with regular File must be session-eligible");
        assert!(fd_key.file_id.is_some());
        drop(tmp_file);
        let _ = std::fs::remove_file(&tmp_path);
    }
}
