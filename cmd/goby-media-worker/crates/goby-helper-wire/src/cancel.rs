use std::fs::File;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Mutex;

use crate::job_specs_gen::SeekSpec;

/// In-band seek request delivered to an active video transcode job without
/// canceling or tearing down its live encoder context.
#[derive(Debug)]
pub struct SeekRequest {
    pub spec: SeekSpec,
    pub arena_file: Option<File>,
}

/// Shared lock-free cancellation, shutdown, and in-band seek mailbox checked
/// by AVIO callbacks and job execution loops.
#[derive(Debug, Default)]
pub struct CancelState {
    canceled: AtomicBool,
    shutdown: AtomicBool,
    active_job_id: AtomicU64,
    has_seek: AtomicBool,
    pending_seek: Mutex<Option<SeekRequest>>,
}

impl CancelState {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn set_canceled(&self, v: bool) {
        self.canceled.store(v, Ordering::SeqCst);
    }

    pub fn set_shutdown(&self, v: bool) {
        self.shutdown.store(v, Ordering::SeqCst);
    }

    pub fn set_active_job_id(&self, id: u64) {
        self.active_job_id.store(id, Ordering::SeqCst);
    }

    pub fn active_job_id(&self) -> u64 {
        self.active_job_id.load(Ordering::SeqCst)
    }

    pub fn is_canceled(&self) -> bool {
        self.canceled.load(Ordering::SeqCst)
    }

    pub fn is_shutdown(&self) -> bool {
        self.shutdown.load(Ordering::SeqCst)
    }

    pub fn is_canceled_or_shutdown(&self) -> bool {
        self.is_canceled() || self.is_shutdown()
    }

    /// Lock-free hot-path check reporting whether an in-band `OpSeek` request is
    /// waiting in the mailbox. Uses `SeqCst` so pipeline Stage 1/2/3 Dekker
    /// handoffs establish a total order against `stage1_done`.
    #[inline]
    pub fn has_seek(&self) -> bool {
        self.has_seek.load(Ordering::SeqCst)
    }

    /// Posts (or coalesces/replaces) an in-band seek request for the active job
    /// without marking the job canceled.
    pub fn request_seek(&self, spec: SeekSpec, arena_file: Option<File>) {
        let mut g = self.pending_seek.lock().unwrap_or_else(|e| e.into_inner());
        *g = Some(SeekRequest { spec, arena_file });
        self.has_seek.store(true, Ordering::SeqCst);
    }

    /// Takes the pending in-band seek request, if any, and resets `has_seek`.
    pub fn take_seek(&self) -> Option<SeekRequest> {
        if !self.has_seek.load(Ordering::SeqCst) {
            return None;
        }
        let mut g = self.pending_seek.lock().unwrap_or_else(|e| e.into_inner());
        let req = g.take();
        self.has_seek.store(false, Ordering::SeqCst);
        req
    }

    /// Clears any unconsumed seek request (and drops any attached arena FD).
    pub fn clear_seek(&self) {
        let mut g = self.pending_seek.lock().unwrap_or_else(|e| e.into_inner());
        *g = None;
        self.has_seek.store(false, Ordering::SeqCst);
    }
}
