use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::time::Duration;

/// Bounded ring-queue capacity between stdin reader thread and AVIOContext reader (4 MiB).
pub const INPUT_QUEUE_CAP: usize = 4 * 1024 * 1024;

/// Overflow stash threshold before pausing stdin POLLIN backpressure (256 KiB).
pub const INPUT_STASH_CAP: usize = 256 * 1024;

/// Shared lock-free cancellation & shutdown flags checked by AVIO callbacks,
/// the input queue, and transcode loops.
#[derive(Debug, Default)]
pub struct CancelState {
    canceled: AtomicBool,
    shutdown: AtomicBool,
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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PushOutcome {
    Pushed(usize),
    Aborted,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReadOutcome {
    Data(usize),
    Eof,
    Canceled,
}

struct QueueInner {
    buf: VecDeque<u8>,
    cap: usize,
    eof: bool,
    discard: bool,
}

/// Bounded thread-safe input byte queue connecting the non-blocking stdin reader
/// thread to libavformat's blocking `AVIOContext` read callback.
pub struct InputQueue {
    inner: Mutex<QueueInner>,
    not_empty: Condvar,
    not_full: Condvar,
    cancel: Arc<CancelState>,
}

impl InputQueue {
    pub fn new(cap: usize, cancel: Arc<CancelState>) -> Self {
        Self {
            inner: Mutex::new(QueueInner {
                buf: VecDeque::with_capacity(cap.min(64 * 1024)),
                cap,
                eof: false,
                discard: true,
            }),
            not_empty: Condvar::new(),
            not_full: Condvar::new(),
            cancel,
        }
    }

    pub fn reset(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.buf.clear();
        g.eof = false;
        g.discard = false;
        self.not_full.notify_all();
    }

    pub fn discard(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.discard = true;
        g.buf.clear();
        self.not_full.notify_all();
        self.not_empty.notify_all();
    }

    pub fn set_eof(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.eof = true;
        self.not_empty.notify_all();
    }

    pub fn push_nonblock(&self, data: &[u8]) -> PushOutcome {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if g.discard || self.cancel.is_canceled_or_shutdown() {
            return PushOutcome::Aborted;
        }
        let avail = g.cap.saturating_sub(g.buf.len());
        if avail == 0 {
            return PushOutcome::Pushed(0);
        }
        let take = data.len().min(avail);
        g.buf.extend(&data[..take]);
        self.not_empty.notify_one();
        PushOutcome::Pushed(take)
    }

    pub fn wait_space(&self, timeout: Duration) -> bool {
        let g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if g.buf.len() < g.cap || g.discard || self.cancel.is_canceled_or_shutdown() {
            return true;
        }
        let (g, _) = self
            .not_full
            .wait_timeout(g, timeout)
            .unwrap_or_else(|e| e.into_inner());
        g.buf.len() < g.cap || g.discard || self.cancel.is_canceled_or_shutdown()
    }

    pub fn read_into(&self, dst: &mut [u8]) -> ReadOutcome {
        if dst.is_empty() {
            return ReadOutcome::Data(0);
        }
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        while g.buf.is_empty() && !g.eof && !g.discard && !self.cancel.is_canceled_or_shutdown() {
            g = self
                .not_empty
                .wait(g)
                .unwrap_or_else(|e| e.into_inner());
        }
        if self.cancel.is_canceled_or_shutdown() {
            return ReadOutcome::Canceled;
        }
        if g.buf.is_empty() {
            return ReadOutcome::Eof;
        }

        let take = dst.len().min(g.buf.len());
        let (front, back) = g.buf.as_slices();
        let first = front.len().min(take);
        dst[..first].copy_from_slice(&front[..first]);
        if take > first {
            dst[first..take].copy_from_slice(&back[..(take - first)]);
        }
        g.buf.drain(..take);
        self.not_full.notify_one();
        ReadOutcome::Data(take)
    }
}

/// Overflow stash owned exclusively by the stdin reader thread so `stdin_reader`
/// never blocks on a full `InputQueue` and can always process `MsgJobCancel`,
/// `MsgPing`, and `MsgShutdown` immediately.
#[derive(Default)]
pub struct InputStash {
    chunks: VecDeque<(Vec<u8>, usize)>,
    bytes: usize,
    pending_eof: bool,
}

impl InputStash {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn clear(&mut self) {
        self.chunks.clear();
        self.bytes = 0;
        self.pending_eof = false;
    }

    pub fn is_empty(&self) -> bool {
        self.chunks.is_empty()
    }

    pub fn bytes(&self) -> usize {
        self.bytes
    }

    pub fn set_pending_eof(&mut self) {
        self.pending_eof = true;
    }

    pub fn append(&mut self, data: Vec<u8>, off: usize) {
        if off >= data.len() {
            return;
        }
        self.bytes += data.len() - off;
        self.chunks.push_back((data, off));
    }

    /// Drains stashed input chunks into `q` without blocking.
    /// Returns `true` once the stash is completely drained or discarded due to cancel/shutdown.
    pub fn flush_into(&mut self, q: &InputQueue) -> bool {
        while let Some((data, off)) = self.chunks.front_mut() {
            match q.push_nonblock(&data[*off..]) {
                PushOutcome::Aborted => {
                    self.clear();
                    return true;
                }
                PushOutcome::Pushed(n) => {
                    *off += n;
                    self.bytes -= n;
                    if *off < data.len() {
                        return false;
                    }
                    self.chunks.pop_front();
                }
            }
        }
        if self.pending_eof {
            self.pending_eof = false;
            q.set_eof();
        }
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::thread;

    #[test]
    fn queue_starts_in_discard_mode_until_reset() {
        let cancel = Arc::new(CancelState::new());
        let q = InputQueue::new(16, cancel);
        assert_eq!(q.push_nonblock(b"abc"), PushOutcome::Aborted);

        q.reset();
        assert_eq!(q.push_nonblock(b"abcdef"), PushOutcome::Pushed(6));
        q.set_eof();

        let mut out = [0u8; 4];
        assert_eq!(q.read_into(&mut out), ReadOutcome::Data(4));
        assert_eq!(&out, b"abcd");
        assert_eq!(q.read_into(&mut out), ReadOutcome::Data(2));
        assert_eq!(&out[..2], b"ef");
        assert_eq!(q.read_into(&mut out), ReadOutcome::Eof);
    }

    #[test]
    fn stash_buffers_overflow_and_delivers_in_order_with_eof() {
        let cancel = Arc::new(CancelState::new());
        let q = InputQueue::new(8, cancel);
        q.reset();

        let mut stash = InputStash::new();
        let chunk1 = b"0123456789".to_vec();
        match q.push_nonblock(&chunk1) {
            PushOutcome::Pushed(n) => {
                assert_eq!(n, 8);
                stash.append(chunk1, n);
            }
            PushOutcome::Aborted => panic!("unexpected abort"),
        }
        stash.append(b"ABCDEF".to_vec(), 0);
        stash.set_pending_eof();
        assert_eq!(stash.bytes(), 8);
        assert!(!stash.flush_into(&q));

        let mut got = Vec::new();
        let mut buf = [0u8; 5];
        loop {
            stash.flush_into(&q);
            match q.read_into(&mut buf) {
                ReadOutcome::Data(n) => got.extend_from_slice(&buf[..n]),
                ReadOutcome::Eof => break,
                ReadOutcome::Canceled => panic!("unexpected cancel"),
            }
        }
        assert_eq!(got, b"0123456789ABCDEF");
        assert!(stash.is_empty());
        assert_eq!(stash.bytes(), 0);
    }

    #[test]
    fn cancel_unblocks_waiting_reader_immediately() {
        let cancel = Arc::new(CancelState::new());
        let q = Arc::new(InputQueue::new(64, Arc::clone(&cancel)));
        q.reset();

        let q_reader = Arc::clone(&q);
        let handle = thread::spawn(move || {
            let mut buf = [0u8; 16];
            q_reader.read_into(&mut buf)
        });

        thread::sleep(Duration::from_millis(20));
        cancel.set_canceled(true);
        q.discard();

        assert_eq!(handle.join().unwrap(), ReadOutcome::Canceled);
    }
}
