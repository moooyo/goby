use std::fs::File;
use std::ptr;

use goby_audio::{AudioPipe, FileIdentity};
use goby_helper_wire::JobStartPayload;
use goby_libav::{ffi, AvCodecCtx, AvFormatInput};
use goby_placebo::{AssOverlayRenderer, OutputPoolKey, OutputPoolKind, RenderRequest};

use crate::hw::{HwDecodeOpaque, PersistentHwState};
use crate::video::verify_placebo_codec_ctx_agreement;

/// Warm direct `libplacebo` video rendering state preserved inside
/// `CachedStreamSession` across consecutive seeks, replacing the legacy
/// 26-field `CachedVideoGraph` and 22-field `VideoGraphKey`.
pub struct CachedPlaceboVideoState {
    pub req: RenderRequest,
    pub output_key: OutputPoolKey,
    pub dst_sar: ffi::AVRational,
    pub ass: Option<AssOverlayRenderer>,
}

/// Exact matching key for a resident stateful `CachedStreamSession`.
/// Every field that changes demuxer, decoder, render target, video encoder,
/// subtitle overlay, or audio pipeline configuration is included so mismatched
/// jobs always rebuild cleanly.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StreamSessionKey {
    pub stream_key: String,
    pub input_url: String,
    pub file_id: Option<FileIdentity>,
    pub video_stream_index: Option<i32>,
    pub audio_stream_index: Option<i32>,
    pub video_codec: String,
    pub audio_codec: String,
    pub target_width: i32,
    pub target_height: i32,
    pub video_bitrate_bps: i64,
    pub target_bit_depth: i32,
    pub audio_channels: i32,
    pub audio_bitrate_bps: i64,
    pub audio_sample_rate: i32,
    pub source_codec: String,
    pub source_bit_depth: i32,
    pub source_hdr: String,
    pub preserve_hdr: bool,
    pub decode_backend: String,
    pub filter_backend: String,
    pub encode_backend: String,
    pub filter_graph: String,
    pub burn_subtitle_path: String,
    pub burn_subtitle_fonts_dir: String,
    pub burn_subtitle_codec: String,
    pub burn_subtitle_stream_index: Option<i32>,
    pub threads: i32,
    pub grid_duration_ms: i64,
}

impl StreamSessionKey {
    /// Returns `Some(key)` when `job` is eligible for resident stateful
    /// `CachedStreamSession` reuse (local seekable CMAF VOD transcode with a
    /// non-empty `stream_key`, non-interlaced, and no absolute-time subtitle burn-in).
    pub fn from_job(job: &JobStartPayload, in_file: Option<&File>) -> Option<Self> {
        Self::from_job_with_options(job, in_file, false)
    }

    /// Returns `Some(key)` when `job` is eligible for resident stateful
    /// `CachedStreamSession` reuse. When `allow_direct_placebo_reuse` is true
    /// (direct `libplacebo` path where `pl_renderer_flush_cache` resets temporal
    /// state cleanly on seek and `libass` / bitmap overlays evaluate by absolute
    /// frame timestamp), interlaced and subtitle-burned streams are also eligible.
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
            audio_stream_index: job.audio_stream_index,
            video_codec: job.video_codec.to_ascii_lowercase(),
            audio_codec: job.audio_codec.to_ascii_lowercase(),
            target_width: job.target_width,
            target_height: job.target_height,
            video_bitrate_bps: job.video_bitrate_bps,
            target_bit_depth: job.target_bit_depth,
            audio_channels: job.audio_channels,
            audio_bitrate_bps: job.audio_bitrate_bps,
            audio_sample_rate: job.audio_sample_rate,
            source_codec: job.source_codec.to_ascii_lowercase(),
            source_bit_depth: job.source_bit_depth,
            source_hdr: job.source_hdr.to_ascii_lowercase(),
            preserve_hdr: job.preserve_hdr,
            decode_backend: job.decode_backend.to_ascii_lowercase(),
            filter_backend: job.filter_backend.to_ascii_lowercase(),
            encode_backend: job.encode_backend.to_ascii_lowercase(),
            filter_graph: job.filter_graph.clone(),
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

/// Resident stateful transcode session kept warm inside `PersistentHwState`
/// across consecutive seeks for the same stream on the direct `libplacebo`
/// pipeline.
///
/// Reuses the already-opened seekable demuxer (`AvFormatInput`), video decoder
/// (`vdec_ctx`), direct `libplacebo` render parameters & `AssOverlayRenderer`
/// (`placebo`), video encoder (`venc_ctx`), and audio pipeline (`audio`) so
/// seeks perform an in-place `av_seek_frame` + `avcodec_flush_buffers` +
/// `pl_renderer_flush_cache` + monotonic encoder PTS epoch jump with zero
/// `avformat_open_input` or `avcodec_open2` overhead.
///
/// Field declaration order enforces safe libav & libplacebo teardown:
/// `placebo` (including `AssOverlayRenderer` `pl_tex` on `hw.pl_ctx`) and
/// `venc_ctx` drop before decoders and `ifmt`, and `_vdec_opaque` drops last.
pub struct CachedStreamSession {
    pub key: StreamSessionKey,
    pub placebo: Option<CachedPlaceboVideoState>,
    pub venc_ctx: Option<AvCodecCtx>,
    pub venc_last_internal_pts: i64,
    pub venc_name: &'static str,
    pub venc_use_hw: bool,
    pub dec_frames_epoch: u64,
    pub pl_output_pool_epoch: u64,
    pub audio: AudioPipe,
    pub vdec_ctx: AvCodecCtx,
    pub vidx: i32,
    pub in_vstream: *mut ffi::AVStream,
    pub ifmt: AvFormatInput,
    pub _vdec_opaque: Box<HwDecodeOpaque>,
}

impl CachedStreamSession {
    /// Returns true if this cached session matches `key`, its decoder and
    /// placebo output pool epochs are current, and its typed output pool,
    /// active hardware device, and open video encoder agree.
    pub fn matches(&self, key: &StreamSessionKey, hw: &PersistentHwState) -> bool {
        if self.key != *key
            || self.dec_frames_epoch != hw.dec_frames_epoch()
            || self.pl_output_pool_epoch != hw.pl_output_pool_epoch()
            || !self.ifmt.is_seekable()
            || self.in_vstream.is_null()
            || !self.audio.can_reuse_for_session()
        {
            return false;
        }
        let Some(ref placebo) = self.placebo else {
            return false;
        };
        let Some(ref venc_ctx) = self.venc_ctx else {
            return false;
        };
        if OutputPoolKind::from_encode_backend(&key.encode_backend) != Some(placebo.output_key.kind)
        {
            return false;
        }
        if self.venc_use_hw != placebo.output_key.kind.is_hardware() {
            return false;
        }
        unsafe {
            verify_placebo_codec_ctx_agreement(
                &placebo.output_key,
                hw,
                self.venc_name,
                venc_ctx.as_ptr(),
            )
            .is_ok()
        }
    }

    /// Re-attaches a fresh output `AVFormatContext` stream 0 (video) from the
    /// already-open `venc_ctx`, avoiding `avcodec_open2`.
    pub fn attach_video_out_stream(
        &self,
        ofmt: *mut ffi::AVFormatContext,
        video_codec: &str,
        hvc1_tag: u32,
    ) -> Option<*mut ffi::AVStream> {
        let enc = self.venc_ctx.as_ref()?;
        let out_stream = unsafe { ffi::avformat_new_stream(ofmt, ptr::null()) };
        if out_stream.is_null() {
            return None;
        }
        let par_err = unsafe {
            ffi::avcodec_parameters_from_context((*out_stream).codecpar, enc.as_ptr())
        };
        if par_err < 0 {
            return None;
        }
        unsafe {
            (*out_stream).time_base = (*enc.as_ptr()).time_base;
            if video_codec.eq_ignore_ascii_case("hevc") || video_codec.eq_ignore_ascii_case("h265")
            {
                (*(*out_stream).codecpar).codec_tag = hvc1_tag;
            } else {
                (*(*out_stream).codecpar).codec_tag = 0;
            }
        }
        Some(out_stream)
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
            audio_codec: "aac".to_string(),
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

        // Changing target resolution must bust the key.
        job.target_height = 1080;
        let k3 = StreamSessionKey::from_job(&job, None).expect("eligible");
        assert_ne!(k1, k3);

        // Ineligible modes: non-window_cmaf, empty stream_key, interlaced, subtitle burn-in, remote URL.
        let mut bad = sample_job();
        bad.mode = "audio_cmaf".to_string();
        assert!(StreamSessionKey::from_job(&bad, None).is_none());
        bad.mode = "window_cmaf".to_string();
        bad.stream_key.clear();
        assert!(StreamSessionKey::from_job(&bad, None).is_none());

        let mut bad2 = sample_job();
        bad2.source_interlaced = true;
        assert!(StreamSessionKey::from_job(&bad2, None).is_none());
        assert!(
            StreamSessionKey::from_job_with_options(&bad2, None, true).is_some(),
            "interlaced stream must be session-eligible when direct placebo reuse is enabled"
        );

        let mut bad3 = sample_job();
        bad3.burn_subtitle_path = "/tmp/sub.srt".to_string();
        assert!(StreamSessionKey::from_job(&bad3, None).is_none());
        assert!(
            StreamSessionKey::from_job_with_options(&bad3, None, true).is_some(),
            "text subtitle stream must be session-eligible when direct placebo reuse is enabled"
        );

        let mut bad4 = sample_job();
        bad4.input_mode = "demux_stream".to_string();
        assert!(StreamSessionKey::from_job(&bad4, None).is_none());

        // Pure os.Root FD passing ("fd") is eligible when backed by a regular file,
        // and rejected if no file descriptor is attached.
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
