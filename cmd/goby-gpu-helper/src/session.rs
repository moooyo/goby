use std::ffi::c_int;
use std::fs::File;
use std::os::unix::fs::MetadataExt;
use std::ptr;
use std::time::Instant;

use crate::audio::AudioPipe;
use crate::av::{ffi, AvCodecCtx, AvFormatInput};
use crate::hw::{CachedVideoGraph, HwDecodeOpaque};
use crate::wire::JobStartPayload;

/// File identity fingerprint so a cached `AvFormatInput` is automatically
/// invalidated if the underlying local media file is replaced or modified.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FileIdentity {
    pub dev: u64,
    pub ino: u64,
    pub size: u64,
    pub mtime_sec: i64,
    pub mtime_nsec: i64,
}

impl FileIdentity {
    pub fn from_file(f: &File) -> Option<Self> {
        let meta = f.metadata().ok()?;
        Some(Self {
            dev: meta.dev(),
            ino: meta.ino(),
            size: meta.len(),
            mtime_sec: meta.mtime(),
            mtime_nsec: meta.mtime_nsec(),
        })
    }

    pub fn from_path(path: &str) -> Option<Self> {
        if path.is_empty() {
            return None;
        }
        let meta = std::fs::metadata(path).ok()?;
        Some(Self {
            dev: meta.dev(),
            ino: meta.ino(),
            size: meta.len(),
            mtime_sec: meta.mtime(),
            mtime_nsec: meta.mtime_nsec(),
        })
    }
}

/// Exact matching key for a resident stateful `CachedStreamSession`.
/// Every field that changes demuxer, decoder, filter graph, video encoder, or
/// audio pipeline configuration is included so mismatched jobs always rebuild cleanly.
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
    pub vaapi_vulkan_reverse_hwmap: bool,
    pub decode_backend: String,
    pub filter_backend: String,
    pub encode_backend: String,
    pub filter_graph: String,
    pub threads: i32,
    pub grid_duration_ms: i64,
}

impl StreamSessionKey {
    /// Returns `Some(key)` when `job` is eligible for resident stateful
    /// `CachedStreamSession` reuse (local seekable CMAF VOD transcode with a
    /// non-empty `stream_key`, non-interlaced, and no absolute-time subtitle burn-in).
    pub fn from_job(job: &JobStartPayload, in_file: Option<&File>, output_fmt: &str) -> Option<Self> {
        if job.stream_key.is_empty() {
            return None;
        }
        if output_fmt != "mp4" || !job.mode.eq_ignore_ascii_case("window_cmaf") {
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
        if job.source_interlaced
            || !job.burn_subtitle_path.is_empty()
            || !job.burn_subtitle_codec.trim().is_empty()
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
            vaapi_vulkan_reverse_hwmap: job.vaapi_vulkan_reverse_hwmap,
            decode_backend: job.decode_backend.to_ascii_lowercase(),
            filter_backend: job.filter_backend.to_ascii_lowercase(),
            encode_backend: job.encode_backend.to_ascii_lowercase(),
            filter_graph: job.filter_graph.clone(),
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
/// across consecutive seeks for the same stream.
///
/// Reuses the already-opened seekable demuxer (`AvFormatInput`), video decoder
/// (`vdec_ctx`), configured filter graph (`vgraph`), video encoder (`venc_ctx`),
/// and audio pipeline (`audio`) so seeks perform an in-place `av_seek_frame` +
/// `avcodec_flush_buffers` + monotonic encoder PTS epoch jump with zero
/// `avformat_open_input` or `avcodec_open2` overhead.
///
/// Field declaration order enforces safe libav teardown: encoders and filter
/// graphs drop before decoders and `ifmt`, and `_vdec_opaque` drops last.
pub struct CachedStreamSession {
    pub key: StreamSessionKey,
    pub venc_ctx: Option<AvCodecCtx>,
    pub venc_last_internal_pts: i64,
    pub venc_name: &'static str,
    pub venc_use_hw: bool,
    pub vgraph: Option<CachedVideoGraph>,
    pub dec_frames_epoch: u64,
    pub audio: AudioPipe,
    pub vdec_ctx: AvCodecCtx,
    pub vidx: i32,
    pub in_vstream: *mut ffi::AVStream,
    pub ifmt: AvFormatInput,
    pub _vdec_opaque: Box<HwDecodeOpaque>,
}

impl CachedStreamSession {
    /// Returns true if this cached session matches `key` and its decoder
    /// hardware frames epoch is still current.
    pub fn matches(&self, key: &StreamSessionKey, current_dec_epoch: u64) -> bool {
        self.key == *key
            && self.dec_frames_epoch == current_dec_epoch
            && self.ifmt.is_seekable()
            && !self.in_vstream.is_null()
            && self.vgraph.is_some()
            && self.venc_ctx.is_some()
            && self.audio.can_reuse_for_session()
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

/// Exact matching key for a resident `CachedAudioSession` reused across
/// consecutive seekable `audio_cmaf` windows/seeks for the same stream.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AudioSessionKey {
    pub stream_key: String,
    pub input_url: String,
    pub input_format: String,
    pub file_id: Option<FileIdentity>,
    pub audio_stream_index: Option<i32>,
    pub threads: i32,
}

impl AudioSessionKey {
    /// Returns `Some(key)` when `job` is eligible for resident `CachedAudioSession`
    /// reuse (seekable `local_file` or regular-file `fd` `audio_cmaf` job with a
    /// non-empty `stream_key`).
    pub fn from_job(job: &JobStartPayload, in_file: Option<&File>) -> Option<Self> {
        if job.stream_key.is_empty() {
            return None;
        }
        if !job.mode.eq_ignore_ascii_case("audio_cmaf") {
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
        let file_id = in_file
            .and_then(FileIdentity::from_file)
            .or_else(|| FileIdentity::from_path(&job.input_url));
        Some(Self {
            stream_key: job.stream_key.clone(),
            input_url: job.input_url.clone(),
            input_format: job.input_format.to_ascii_lowercase(),
            file_id,
            audio_stream_index: job.audio_stream_index,
            threads: job.threads,
        })
    }
}

/// Resident audio demuxer + decoder session kept warm inside `PersistentHwState`
/// across consecutive `audio_cmaf` jobs for the same stream.
///
/// Field declaration order enforces safe libav teardown: `adec_ctx` drops before `ifmt`.
pub struct CachedAudioSession {
    pub key: AudioSessionKey,
    pub adec_ctx: AvCodecCtx,
    pub audio_idx: c_int,
    pub ifmt: AvFormatInput,
    pub last_used: Instant,
}

impl CachedAudioSession {
    /// Returns true if this cached audio session matches `key` and remains seekable.
    pub fn matches(&self, key: &AudioSessionKey) -> bool {
        self.key == *key && self.ifmt.is_seekable() && self.audio_idx >= 0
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
        let k1 = StreamSessionKey::from_job(&job, None, "mp4").expect("eligible");
        job.start_ms = 24000;
        job.job_id = "j2".to_string();
        let k2 = StreamSessionKey::from_job(&job, None, "mp4").expect("eligible");
        assert_eq!(k1, k2, "start_ms and job_id must not bust session key");

        // Changing target resolution must bust the key.
        job.target_height = 1080;
        let k3 = StreamSessionKey::from_job(&job, None, "mp4").expect("eligible");
        assert_ne!(k1, k3);

        // Ineligible modes: progressive, empty stream_key, interlaced, subtitle burn-in, remote URL.
        let mut bad = sample_job();
        assert!(StreamSessionKey::from_job(&bad, None, "matroska").is_none());
        bad.stream_key.clear();
        assert!(StreamSessionKey::from_job(&bad, None, "mp4").is_none());

        let mut bad2 = sample_job();
        bad2.source_interlaced = true;
        assert!(StreamSessionKey::from_job(&bad2, None, "mp4").is_none());

        let mut bad3 = sample_job();
        bad3.burn_subtitle_path = "/tmp/sub.srt".to_string();
        assert!(StreamSessionKey::from_job(&bad3, None, "mp4").is_none());

        let mut bad4 = sample_job();
        bad4.input_mode = "demux_stream".to_string();
        assert!(StreamSessionKey::from_job(&bad4, None, "mp4").is_none());

        // Pure os.Root FD passing ("fd") is eligible when backed by a regular file,
        // and rejected if no file descriptor is attached.
        let mut fd_job = sample_job();
        fd_job.input_mode = "fd".to_string();
        fd_job.input_url.clear();
        assert!(StreamSessionKey::from_job(&fd_job, None, "mp4").is_none());
        let tmp_path = std::env::temp_dir().join(format!("goby-session-fd-test-{}.bin", std::process::id()));
        std::fs::write(&tmp_path, b"test-media").expect("write temp media");
        let tmp_file = File::open(&tmp_path).expect("open temp media");
        let fd_key = StreamSessionKey::from_job(&fd_job, Some(&tmp_file), "mp4")
            .expect("fd mode with regular File must be session-eligible");
        assert!(fd_key.file_id.is_some());
        drop(tmp_file);
        let _ = std::fs::remove_file(&tmp_path);
    }

    #[test]
    fn audio_session_key_eligibility_and_equality() {
        let mut job = JobStartPayload {
            job_id: "a1".to_string(),
            stream_key: "asset-42-audio-en".to_string(),
            mode: "audio_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: "/tmp/movie.mkv".to_string(),
            audio_stream_index: Some(1),
            audio_codec: "aac".to_string(),
            threads: 2,
            ..Default::default()
        };
        let k1 = AudioSessionKey::from_job(&job, None).expect("eligible audio_cmaf");

        // Seeking, changing job_id, or changing output audio codec/bitrate must not bust demux/decoder key.
        job.start_ms = 48_000;
        job.job_id = "a2".to_string();
        job.audio_codec = "opus".to_string();
        job.audio_bitrate_bps = 128_000;
        let k2 = AudioSessionKey::from_job(&job, None).expect("eligible audio_cmaf");
        assert_eq!(k1, k2);

        // Switching audio track index must bust the key.
        job.audio_stream_index = Some(2);
        let k3 = AudioSessionKey::from_job(&job, None).expect("eligible audio_cmaf");
        assert_ne!(k1, k3);

        // Ineligible cases: empty stream_key, non-audio_cmaf mode, non-seekable input_mode, fd without file.
        let mut bad = job.clone();
        bad.stream_key.clear();
        assert!(AudioSessionKey::from_job(&bad, None).is_none());

        let mut bad_mode = job.clone();
        bad_mode.mode = "window_cmaf".to_string();
        assert!(AudioSessionKey::from_job(&bad_mode, None).is_none());

        let mut bad_input = job.clone();
        bad_input.input_mode = "demux_stream".to_string();
        assert!(AudioSessionKey::from_job(&bad_input, None).is_none());

        let mut fd_job = job.clone();
        fd_job.input_mode = "fd".to_string();
        fd_job.input_url.clear();
        assert!(AudioSessionKey::from_job(&fd_job, None).is_none());

        let tmp_path = std::env::temp_dir().join(format!(
            "goby-audio-session-fd-test-{}.bin",
            std::process::id()
        ));
        std::fs::write(&tmp_path, b"test-audio").expect("write temp audio");
        let tmp_file = File::open(&tmp_path).expect("open temp audio");
        let fd_key = AudioSessionKey::from_job(&fd_job, Some(&tmp_file))
            .expect("fd mode with regular File must be audio-session-eligible");
        assert!(fd_key.file_id.is_some());
        drop(tmp_file);
        let _ = std::fs::remove_file(&tmp_path);
    }
}

