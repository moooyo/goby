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

#[derive(Debug, Default)]
struct SeekMailbox {
    last_seek_epoch: u64,
    pending: Option<SeekRequest>,
}

/// Shared lock-free cancellation, shutdown, and in-band seek mailbox checked
/// by AVIO callbacks and job execution loops.
#[derive(Debug, Default)]
pub struct CancelState {
    canceled: AtomicBool,
    shutdown: AtomicBool,
    active_job_id: AtomicU64,
    has_seek: AtomicBool,
    pending_seek: Mutex<SeekMailbox>,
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
    ///
    /// Rejects any request whose `seek_epoch <= last_seek_epoch` so out-of-order
    /// seeks can never overwrite a newer pending or already-consumed seek.
    /// Returns `true` if accepted.
    pub fn request_seek(&self, spec: SeekSpec, arena_file: Option<File>) -> bool {
        let mut g = self.pending_seek.lock().unwrap_or_else(|e| e.into_inner());
        if spec.seek_epoch <= g.last_seek_epoch {
            drop(arena_file);
            return false;
        }
        g.last_seek_epoch = spec.seek_epoch;
        g.pending = Some(SeekRequest { spec, arena_file });
        self.has_seek.store(true, Ordering::SeqCst);
        true
    }

    /// Takes the pending in-band seek request, if any, and resets `has_seek`
    /// while preserving `last_seek_epoch` so late stale seeks remain rejected.
    pub fn take_seek(&self) -> Option<SeekRequest> {
        if !self.has_seek.load(Ordering::SeqCst) {
            return None;
        }
        let mut g = self.pending_seek.lock().unwrap_or_else(|e| e.into_inner());
        let req = g.pending.take();
        self.has_seek.store(false, Ordering::SeqCst);
        req
    }

    /// Clears any unconsumed seek request (dropping any attached arena FD) and
    /// resets `last_seek_epoch` for the next job reusing this `CancelState`.
    pub fn clear_seek(&self) {
        let mut g = self.pending_seek.lock().unwrap_or_else(|e| e.into_inner());
        g.pending = None;
        g.last_seek_epoch = 0;
        self.has_seek.store(false, Ordering::SeqCst);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn seek_spec(epoch: u64, start_ms: i64) -> SeekSpec {
        SeekSpec {
            start_ms,
            seek_epoch: epoch,
            ..Default::default()
        }
    }

    #[test]
    fn request_seek_enforces_strictly_monotonic_epoch() {
        let cancel = CancelState::new();

        // Epoch 0 is never greater than the initial last_seek_epoch (0).
        assert!(!cancel.request_seek(seek_spec(0, 1000), None));
        assert!(!cancel.has_seek());

        // Accept epoch 2.
        assert!(cancel.request_seek(seek_spec(2, 8000), None));
        assert!(cancel.has_seek());

        // Out-of-order epoch 1 and duplicate epoch 2 must be ignored without overwriting epoch 2.
        assert!(!cancel.request_seek(seek_spec(1, 4000), None));
        assert!(!cancel.request_seek(seek_spec(2, 9000), None));
        let req = cancel.take_seek().expect("epoch 2 preserved");
        assert_eq!(req.spec.seek_epoch, 2);
        assert_eq!(req.spec.start_ms, 8000);
        assert!(!cancel.has_seek());

        // Stale epochs arriving after consumption remain rejected.
        assert!(!cancel.request_seek(seek_spec(1, 4000), None));
        assert!(!cancel.request_seek(seek_spec(2, 8000), None));
        assert!(!cancel.has_seek());
        assert!(cancel.take_seek().is_none());

        // Strictly newer epoch 3 is accepted.
        assert!(cancel.request_seek(seek_spec(3, 12000), None));
        let req3 = cancel.take_seek().expect("epoch 3 accepted");
        assert_eq!(req3.spec.seek_epoch, 3);
        assert_eq!(req3.spec.start_ms, 12000);

        // clear_seek resets last_seek_epoch so a new job on a reused CancelState starts fresh.
        cancel.clear_seek();
        assert!(cancel.request_seek(seek_spec(1, 4000), None));
        let req1 = cancel.take_seek().expect("epoch 1 accepted after clear_seek");
        assert_eq!(req1.spec.seek_epoch, 1);
    }
}
