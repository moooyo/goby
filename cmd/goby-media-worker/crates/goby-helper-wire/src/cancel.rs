use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

/// Shared lock-free cancellation & shutdown flags checked by AVIO callbacks
/// and job execution loops.
#[derive(Debug, Default)]
pub struct CancelState {
    canceled: AtomicBool,
    shutdown: AtomicBool,
    active_job_id: AtomicU64,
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
}
