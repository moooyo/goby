use std::collections::VecDeque;
use std::ffi::c_int;
use std::fs::File;
use std::sync::Mutex;
use std::time::{Duration, Instant};

use goby_helper_wire::JobStartPayload;
use goby_libav::{
    ffi, AvAudioFifo, AvChannelLayout, AvCodecCtx, AvFormatInput, AvFrame, AvSamplesBuf,
    FileIdentity, SwrCtx,
};

/// Default maximum number of warm concurrent audio sessions retained in an
/// `AudioSessionCache` / `AudioSessionPool`.
pub const DEFAULT_AUDIO_SESSION_POOL_CAPACITY: usize = 64;
/// Minimum allowed `GOBY_AUDIO_SESSION_POOL_CAP` override.
pub const MIN_AUDIO_SESSION_POOL_CAPACITY: usize = 16;
/// Maximum allowed `GOBY_AUDIO_SESSION_POOL_CAP` override.
pub const MAX_AUDIO_SESSION_POOL_CAPACITY: usize = 256;

/// Resolves the `AudioSessionPool` slot cap from `GOBY_AUDIO_SESSION_POOL_CAP`,
/// clamped to `[MIN_AUDIO_SESSION_POOL_CAPACITY, MAX_AUDIO_SESSION_POOL_CAPACITY]`
/// and defaulting to `DEFAULT_AUDIO_SESSION_POOL_CAPACITY`.
pub fn resolve_audio_session_pool_capacity() -> usize {
    resolve_audio_session_pool_capacity_from(
        std::env::var("GOBY_AUDIO_SESSION_POOL_CAP").ok().as_deref(),
    )
}

fn resolve_audio_session_pool_capacity_from(raw: Option<&str>) -> usize {
    match raw.and_then(|s| s.trim().parse::<usize>().ok()) {
        Some(v) => v.clamp(
            MIN_AUDIO_SESSION_POOL_CAPACITY,
            MAX_AUDIO_SESSION_POOL_CAPACITY,
        ),
        None => DEFAULT_AUDIO_SESSION_POOL_CAPACITY,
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

/// Exact matching key for warm encoder, resampler, FIFO, and scratch-buffer
/// reuse across consecutive `audio_cmaf` windows/seeks on the same stream.
/// Covers every parameter that configures `aenc_ctx` or `SwrCtx` (including
/// downmix matrix activation).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AudioEncoderKey {
    pub codec: String,
    pub bitrate_bps: i64,
    pub channels: i32,
    pub sample_rate: i32,
    pub sample_fmt: ffi::AVSampleFormat,
    pub in_channels: i32,
    pub in_sample_rate: i32,
    pub in_sample_fmt: ffi::AVSampleFormat,
    pub downmix_stereo: bool,
    pub threads: i32,
}

/// Warm output-side audio transcode state kept alongside `adec_ctx` + `ifmt`.
///
/// Field declaration order enforces safe libav teardown:
/// `enc_frame` -> `conv_buf` -> `fifo` -> `swr` -> `swr_in_layout` -> `aenc_ctx`.
pub struct CachedAudioEncoderState {
    pub enc_key: AudioEncoderKey,
    pub enc_frame: Option<AvFrame>,
    pub enc_frame_cap: c_int,
    pub conv_buf: Option<AvSamplesBuf>,
    pub conv_cap: c_int,
    pub fifo: Option<AvAudioFifo>,
    pub swr: Option<SwrCtx>,
    pub swr_in_layout: Option<AvChannelLayout>,
    pub swr_in_sample_rate: c_int,
    pub swr_in_sample_fmt: ffi::AVSampleFormat,
    pub aenc_ctx: Option<AvCodecCtx>,
    /// True once any frame (or EOF flush) has been submitted to `aenc_ctx`.
    /// A used encoder is only reused when it advertises `AV_CODEC_CAP_ENCODER_FLUSH`
    /// and is flushed via `avcodec_flush_buffers`.
    pub aenc_used: bool,
}

// SAFETY: Every libav/libswresample handle inside `CachedAudioEncoderState`
// (`AvFrame`, `AvSamplesBuf`, `AvAudioFifo`, `SwrCtx`, `AvChannelLayout`, and
// software audio `AvCodecCtx`) is exclusively owned with no thread-local
// affinity and no shared mutable aliasing. Transferring exclusive ownership
// between worker threads under `Mutex` synchronization is sound.
unsafe impl Send for CachedAudioEncoderState {}

/// Resident audio demuxer + decoder (+ optional warm encoder/resampler/FIFO)
/// session kept warm across consecutive `audio_cmaf` jobs for the same stream.
///
/// Field declaration order enforces safe libav teardown:
/// `encoder` (`enc_frame` -> `conv_buf` -> `fifo` -> `swr` -> `aenc_ctx`)
/// -> `adec_ctx` -> `ifmt`.
pub struct CachedAudioSession {
    pub key: AudioSessionKey,
    pub encoder: Option<CachedAudioEncoderState>,
    pub adec_ctx: AvCodecCtx,
    pub audio_idx: c_int,
    pub ifmt: AvFormatInput,
    pub last_used: Instant,
}

// SAFETY: `CachedAudioSession` exclusively owns its `AvFormatInput` (with
// thread-safe `Arc<CancelSlot>` and `AtomicU64` AVIO opaques), software audio
// `AvCodecCtx`, and optional `CachedAudioEncoderState`. No raw pointer inside
// aliases state outside this struct, and FFmpeg software audio demuxers/codecs
// have no thread-local affinity. Exclusive checkout/return through
// `AudioSessionCache`'s `Mutex` ensures single-thread access at any instant.
unsafe impl Send for CachedAudioSession {}

impl CachedAudioSession {
    /// Returns true if this cached audio session matches `key` and remains seekable.
    pub fn matches(&self, key: &AudioSessionKey) -> bool {
        self.key == *key && self.ifmt.is_seekable() && self.audio_idx >= 0
    }
}

/// Thread-safe multi-slot bounded LRU pool of warm `CachedAudioSession`s,
/// decoupled from GPU device state so `goby-cpu-worker` can execute concurrent
/// `audio_cmaf` transcodes across worker threads while keeping per-stream
/// demuxer, decoder, resampler, FIFO, scratch buffer, and flushable encoder
/// contexts warm.
pub struct AudioSessionCache {
    /// Ordered from LRU (front) to MRU (back).
    slots: Mutex<VecDeque<CachedAudioSession>>,
    max_slots: usize,
}

/// Alias highlighting multi-slot concurrent pooling semantics.
pub type AudioSessionPool = AudioSessionCache;

impl Default for AudioSessionCache {
    fn default() -> Self {
        Self::new()
    }
}

impl AudioSessionCache {
    /// Creates a pool using `GOBY_AUDIO_SESSION_POOL_CAP` (bounded `[16, 256]`)
    /// or `DEFAULT_AUDIO_SESSION_POOL_CAPACITY` (64).
    pub fn new() -> Self {
        Self::with_capacity(resolve_audio_session_pool_capacity())
    }

    /// Creates a bounded LRU pool retaining up to `max_slots` idle warm sessions.
    pub fn with_capacity(max_slots: usize) -> Self {
        Self {
            slots: Mutex::new(VecDeque::with_capacity(max_slots.min(64))),
            max_slots,
        }
    }

    pub fn capacity(&self) -> usize {
        self.max_slots
    }

    pub fn len(&self) -> usize {
        self.slots.lock().unwrap_or_else(|e| e.into_inner()).len()
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    pub fn is_populated(&self) -> bool {
        !self.is_empty()
    }

    /// Drops all idle sessions currently retained in the pool.
    pub fn invalidate(&self) {
        let evicted: Vec<CachedAudioSession> = {
            let mut slots = self.slots.lock().unwrap_or_else(|e| e.into_inner());
            slots.drain(..).collect()
        };
        drop(evicted);
    }

    /// Exclusively checks out a warm session matching `key`, leaving all other
    /// streams' cached sessions untouched in the pool.
    pub fn take_matching(&self, key: &AudioSessionKey) -> Option<CachedAudioSession> {
        let mut slots = self.slots.lock().unwrap_or_else(|e| e.into_inner());
        let idx = slots.iter().rposition(|sess| sess.matches(key))?;
        slots.remove(idx)
    }

    /// Stores `sess` as the most-recently-used entry, replacing any existing
    /// idle entry for the same `stream_key` and evicting the least-recently-used
    /// entry whenever capacity is exceeded.
    pub fn store(&self, sess: CachedAudioSession) {
        if self.max_slots == 0 {
            drop(sess);
            return;
        }
        let mut evicted: Vec<CachedAudioSession> = Vec::new();
        {
            let mut slots = self.slots.lock().unwrap_or_else(|e| e.into_inner());
            let mut i = 0;
            while i < slots.len() {
                if slots[i].key.stream_key == sess.key.stream_key {
                    if let Some(old) = slots.remove(i) {
                        evicted.push(old);
                    }
                } else {
                    i += 1;
                }
            }
            slots.push_back(sess);
            while slots.len() > self.max_slots {
                if let Some(oldest) = slots.pop_front() {
                    evicted.push(oldest);
                }
            }
        }
        // Drop replaced/evicted libav contexts outside the pool mutex.
        drop(evicted);
    }

    /// Alias for [`Self::store`] preserved for caller compatibility.
    pub fn put(&self, sess: CachedAudioSession) {
        self.store(sess);
    }

    /// Evicts all idle sessions whose `last_used.elapsed() >= ttl`.
    pub fn evict_expired(&self, ttl: Duration) {
        if ttl.is_zero() {
            return;
        }
        let mut evicted: Vec<CachedAudioSession> = Vec::new();
        {
            let mut slots = self.slots.lock().unwrap_or_else(|e| e.into_inner());
            let mut i = 0;
            while i < slots.len() {
                if slots[i].last_used.elapsed() >= ttl {
                    if let Some(expired) = slots.remove(i) {
                        evicted.push(expired);
                    }
                } else {
                    i += 1;
                }
            }
        }
        drop(evicted);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::Path;
    use std::ptr;
    use std::sync::Arc;
    use std::thread;

    use goby_helper_wire::CancelState;
    use goby_libav::OpenInput;

    struct TempFileGuard(std::path::PathBuf);
    impl Drop for TempFileGuard {
        fn drop(&mut self) {
            let _ = std::fs::remove_file(&self.0);
        }
    }

    fn write_tiny_wav(path: &Path) {
        let sample_rate: u32 = 44_100;
        let channels: u16 = 2;
        let bits_per_sample: u16 = 16;
        let total_frames: u32 = sample_rate / 5; // 200ms
        let block_align = channels * (bits_per_sample / 8);
        let byte_rate = sample_rate * (block_align as u32);
        let data_bytes = total_frames * (block_align as u32);
        let riff_size = 36 + data_bytes;

        let mut buf = Vec::with_capacity((44 + data_bytes) as usize);
        buf.extend_from_slice(b"RIFF");
        buf.extend_from_slice(&riff_size.to_le_bytes());
        buf.extend_from_slice(b"WAVE");
        buf.extend_from_slice(b"fmt ");
        buf.extend_from_slice(&16u32.to_le_bytes());
        buf.extend_from_slice(&1u16.to_le_bytes());
        buf.extend_from_slice(&channels.to_le_bytes());
        buf.extend_from_slice(&sample_rate.to_le_bytes());
        buf.extend_from_slice(&byte_rate.to_le_bytes());
        buf.extend_from_slice(&block_align.to_le_bytes());
        buf.extend_from_slice(&bits_per_sample.to_le_bytes());
        buf.extend_from_slice(b"data");
        buf.extend_from_slice(&data_bytes.to_le_bytes());
        buf.resize(44 + data_bytes as usize, 0);
        std::fs::write(path, &buf).expect("write tiny wav");
    }

    fn open_test_session(
        path: &Path,
        stream_key: &str,
        last_used: Instant,
    ) -> (AudioSessionKey, CachedAudioSession) {
        let url = path.to_string_lossy().into_owned();
        let job = JobStartPayload {
            job_id: format!("job-{}", stream_key),
            stream_key: stream_key.to_string(),
            mode: "audio_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: url.clone(),
            audio_stream_index: Some(0),
            threads: 1,
            ..Default::default()
        };
        let key = AudioSessionKey::from_job(&job, None).expect("session key");
        let cancel = Arc::new(CancelState::new());
        let mut ifmt =
            AvFormatInput::open(OpenInput::new(&url, "", None), &cancel).expect("open tiny wav");
        let audio_idx: c_int = 0;
        let dec_ctx = unsafe {
            let st = *(*ifmt.as_mut_ptr()).streams;
            let codec_id = (*(*st).codecpar).codec_id;
            let dec = ffi::avcodec_find_decoder(codec_id);
            assert!(!dec.is_null(), "pcm decoder must exist");
            let mut ctx = AvCodecCtx::alloc(dec).expect("alloc dec ctx");
            assert!(ffi::avcodec_parameters_to_context(ctx.as_mut_ptr(), (*st).codecpar) >= 0);
            assert!(ffi::avcodec_open2(ctx.as_mut_ptr(), dec, ptr::null_mut()) >= 0);
            ctx
        };
        let sess = CachedAudioSession {
            key: key.clone(),
            encoder: None,
            adec_ctx: dec_ctx,
            audio_idx,
            ifmt,
            last_used,
        };
        (key, sess)
    }

    #[test]
    fn audio_session_pool_is_send_and_sync() {
        fn assert_send<T: Send>() {}
        fn assert_send_sync<T: Send + Sync>() {}

        assert_send::<CachedAudioEncoderState>();
        assert_send::<CachedAudioSession>();
        assert_send_sync::<AudioSessionCache>();
        assert_send_sync::<AudioSessionPool>();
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
        let _guard = TempFileGuard(tmp_path.clone());
        std::fs::write(&tmp_path, b"test-audio").expect("write temp audio");
        let tmp_file = File::open(&tmp_path).expect("open temp audio");
        let fd_key = AudioSessionKey::from_job(&fd_job, Some(&tmp_file))
            .expect("fd mode with regular File must be audio-session-eligible");
        assert!(fd_key.file_id.is_some());
    }

    #[test]
    fn audio_session_pool_multi_stream_lru_eviction_and_replace() {
        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-pool-lru-{}.wav",
            std::process::id()
        ));
        let _guard = TempFileGuard(wav_path.clone());
        write_tiny_wav(&wav_path);

        let pool = AudioSessionPool::with_capacity(2);
        assert_eq!(pool.capacity(), 2);
        assert!(pool.is_empty());

        let (k_a, s_a) = open_test_session(&wav_path, "stream-a", Instant::now());
        let (k_b, s_b) = open_test_session(&wav_path, "stream-b", Instant::now());
        let (k_c, s_c) = open_test_session(&wav_path, "stream-c", Instant::now());

        pool.store(s_a);
        pool.store(s_b);
        assert_eq!(pool.len(), 2);
        assert!(pool.is_populated());

        // Checking out stream-a must leave stream-b untouched in the pool.
        let taken_a = pool
            .take_matching(&k_a)
            .expect("stream-a must hit the pool");
        assert_eq!(pool.len(), 1);
        // Miss for unknown stream must not evict stream-b.
        assert!(pool.take_matching(&k_c).is_none());
        assert_eq!(pool.len(), 1);

        // Returning stream-a makes LRU order [stream-b (oldest), stream-a (newest)].
        pool.store(taken_a);
        assert_eq!(pool.len(), 2);

        // Storing stream-c exceeds capacity (2) and must evict stream-b (LRU),
        // keeping stream-a and stream-c.
        pool.store(s_c);
        assert_eq!(pool.len(), 2);
        assert!(pool.take_matching(&k_b).is_none(), "stream-b must be evicted");
        let taken_a2 = pool
            .take_matching(&k_a)
            .expect("stream-a must still be warm");
        pool.store(taken_a2);

        // Replacing an existing stream_key must not evict peers or grow past capacity.
        let (_, s_a_new) = open_test_session(&wav_path, "stream-a", Instant::now());
        pool.store(s_a_new);
        assert_eq!(pool.len(), 2);
        assert!(pool.take_matching(&k_c).is_some(), "stream-c must remain warm");
        assert!(pool.take_matching(&k_a).is_some(), "stream-a must remain warm");
        assert!(pool.is_empty());

        // Re-populate and verify invalidate() drains everything.
        let (_, s_x) = open_test_session(&wav_path, "stream-x", Instant::now());
        pool.store(s_x);
        assert!(pool.is_populated());
        pool.invalidate();
        assert!(!pool.is_populated());
        assert_eq!(pool.len(), 0);
    }

    #[test]
    fn audio_session_pool_ttl_eviction_removes_only_expired_sessions() {
        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-pool-ttl-{}.wav",
            std::process::id()
        ));
        let _guard = TempFileGuard(wav_path.clone());
        write_tiny_wav(&wav_path);

        let pool = AudioSessionPool::with_capacity(4);
        let (old_ts, ttl) = match Instant::now().checked_sub(Duration::from_secs(30)) {
            Some(ts) => (ts, Duration::from_secs(5)),
            None => {
                let ts = Instant::now();
                thread::sleep(Duration::from_millis(30));
                (ts, Duration::from_millis(15))
            }
        };
        let (k_old, s_old) = open_test_session(&wav_path, "stream-old", old_ts);
        let (k_fresh, mut s_fresh) = open_test_session(&wav_path, "stream-fresh", Instant::now());
        s_fresh.last_used = Instant::now();

        pool.store(s_old);
        pool.store(s_fresh);
        assert_eq!(pool.len(), 2);

        // Zero TTL disables eviction.
        pool.evict_expired(Duration::ZERO);
        assert_eq!(pool.len(), 2);

        // TTL evicts only stream-old.
        pool.evict_expired(ttl);
        assert_eq!(pool.len(), 1);
        assert!(pool.take_matching(&k_old).is_none());
        assert!(pool.take_matching(&k_fresh).is_some());
    }

    #[test]
    fn audio_session_pool_concurrent_multithreaded_checkout_and_return() {
        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-pool-mt-{}.wav",
            std::process::id()
        ));
        let _guard = TempFileGuard(wav_path.clone());
        write_tiny_wav(&wav_path);

        let pool = Arc::new(AudioSessionPool::with_capacity(8));
        let mut handles = Vec::new();

        for idx in 0..4usize {
            let pool = Arc::clone(&pool);
            let path = wav_path.clone();
            handles.push(thread::spawn(move || {
                let sk = format!("concurrent-stream-{}", idx);
                let (key, initial) = open_test_session(&path, &sk, Instant::now());
                pool.store(initial);

                for iter in 0..16usize {
                    let mut sess = pool
                        .take_matching(&key)
                        .expect("own stream session must remain available under concurrent peers");
                    sess.ifmt.reset_for_seek();
                    let seek_rc = unsafe {
                        ffi::av_seek_frame(
                            sess.ifmt.as_mut_ptr(),
                            -1,
                            ((iter % 4) as i64) * 20_000,
                            ffi::AVSEEK_FLAG_BACKWARD as c_int,
                        )
                    };
                    assert!(seek_rc >= 0, "av_seek_frame failed: {}", seek_rc);
                    sess.last_used = Instant::now();
                    pool.store(sess);
                    pool.evict_expired(Duration::from_secs(60));
                }
            }));
        }

        for h in handles {
            h.join().expect("worker thread must not panic");
        }
        assert_eq!(pool.len(), 4);
    }

    #[test]
    fn audio_session_pool_capacity_defaults_to_64_and_clamps_env_override() {
        assert_eq!(DEFAULT_AUDIO_SESSION_POOL_CAPACITY, 64);
        assert_eq!(resolve_audio_session_pool_capacity_from(None), 64);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("")), 64);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("invalid")), 64);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("4")), 16);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("16")), 16);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("128")), 128);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("256")), 256);
        assert_eq!(resolve_audio_session_pool_capacity_from(Some("999")), 256);
    }
}
