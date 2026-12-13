use std::cell::RefCell;
use std::ffi::c_int;
use std::fs::File;
use std::os::unix::fs::MetadataExt;
use std::time::{Duration, Instant};

use goby_helper_wire::JobStartPayload;
use goby_libav::{AvCodecCtx, AvFormatInput};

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

/// Resident audio demuxer + decoder session kept warm across consecutive
/// `audio_cmaf` jobs for the same stream.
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

/// Single-threaded cache for one warm `CachedAudioSession` (`1 Process = 1 Session`),
/// decoupled from GPU device state so `goby-cpu-helper` can reuse audio demuxers
/// and decoders without linking any GPU or video code.
pub struct AudioSessionCache {
    slot: RefCell<Option<CachedAudioSession>>,
}

impl Default for AudioSessionCache {
    fn default() -> Self {
        Self::new()
    }
}

impl AudioSessionCache {
    pub fn new() -> Self {
        Self {
            slot: RefCell::new(None),
        }
    }

    pub fn invalidate(&self) {
        self.slot.borrow_mut().take();
    }

    pub fn take_matching(&self, key: &AudioSessionKey) -> Option<CachedAudioSession> {
        let mut slot = self.slot.borrow_mut();
        if let Some(sess) = slot.as_ref() {
            if sess.matches(key) {
                return slot.take();
            }
        }
        // Drop any mismatched audio session immediately so its open file descriptor
        // and decoder context are reclaimed before opening a different stream.
        slot.take();
        None
    }

    pub fn put(&self, sess: CachedAudioSession) {
        *self.slot.borrow_mut() = Some(sess);
    }

    pub fn evict_expired(&self, ttl: Duration) {
        if ttl.is_zero() {
            return;
        }
        let mut slot = self.slot.borrow_mut();
        if let Some(sess) = slot.as_ref() {
            if sess.last_used.elapsed() >= ttl {
                slot.take();
            }
        }
    }

    pub fn is_populated(&self) -> bool {
        self.slot.borrow().is_some()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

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
