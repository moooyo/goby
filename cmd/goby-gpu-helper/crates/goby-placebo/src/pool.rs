use crate::config::OutputPoolKey;

/// Phase-1 skeleton for the pooled GPU encoder output surface ring keyed by
/// the 4-field `OutputPoolKey` (VA-API/QSV DMA-BUF targets & CUDA/Vulkan targets).
#[derive(Debug)]
pub struct OutputSurfacePool {
    key: OutputPoolKey,
    capacity: usize,
    next_slot: usize,
}

impl OutputSurfacePool {
    pub fn new(key: OutputPoolKey, capacity: usize) -> Self {
        Self {
            key,
            capacity: capacity.max(1),
            next_slot: 0,
        }
    }

    pub fn key(&self) -> OutputPoolKey {
        self.key
    }

    pub fn matches(&self, key: &OutputPoolKey) -> bool {
        self.key == *key
    }

    pub fn capacity(&self) -> usize {
        self.capacity
    }

    pub fn acquire_slot_index(&mut self) -> usize {
        let idx = self.next_slot % self.capacity;
        self.next_slot = (idx + 1) % self.capacity;
        idx
    }
}
