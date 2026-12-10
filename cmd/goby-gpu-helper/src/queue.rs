use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex};

/// Bounded ring-queue capacity between data-socket reader thread and AVIOContext reader (4 MiB).
pub const INPUT_QUEUE_CAP: usize = 4 * 1024 * 1024;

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
    demux_job_seq: u64,
    input_eofs_seen: u64,
    discard_until_eof_seq: u64,
}

/// Bounded thread-safe input byte queue connecting the dedicated data-socket
/// reader thread to libavformat's blocking `AVIOContext` read callback.
///
/// Because control frames (`MsgJobCancel`, `MsgPing`, `MsgShutdown`) arrive on
/// a separate Unix domain socket thread, `push_blocking` can backpressure
/// directly on `not_full` with zero head-of-line blocking and no overflow stash.
/// Monotonic per-job `MsgInputEOF` sequence counters guarantee stale trailing
/// bytes from a canceled/early-stopped job are discarded cleanly up to that
/// job's `MsgInputEOF` without ever dropping the next job's leading chunks.
pub struct InputQueue {
    inner: Mutex<QueueInner>,
    not_empty: Condvar,
    not_full: Condvar,
    eof_done: Condvar,
    cancel: Arc<CancelState>,
}

impl InputQueue {
    pub fn new(cap: usize, cancel: Arc<CancelState>) -> Self {
        Self {
            inner: Mutex::new(QueueInner {
                buf: VecDeque::with_capacity(cap.min(64 * 1024)),
                cap,
                demux_job_seq: 0,
                input_eofs_seen: 0,
                discard_until_eof_seq: 0,
            }),
            not_empty: Condvar::new(),
            not_full: Condvar::new(),
            eof_done: Condvar::new(),
            cancel,
        }
    }

    /// Waits for any prior canceled/early-stopped `demux_stream` job's
    /// terminating `MsgInputEOF` to be drained by the data-socket reader, then
    /// assigns a monotonic sequence number if the new job uses `demux_stream`.
    pub fn begin_job(&self, expects_demux_input: bool) -> u64 {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        while g.input_eofs_seen < g.discard_until_eof_seq && !self.cancel.is_shutdown() {
            g = self.eof_done.wait(g).unwrap_or_else(|e| e.into_inner());
        }
        if expects_demux_input {
            g.demux_job_seq += 1;
            g.demux_job_seq
        } else {
            0
        }
    }

    /// Aborts any active `demux_stream` input immediately on `MsgJobCancel`,
    /// waking both blocked `push_blocking` and `read_into` waiters and
    /// discarding trailing chunks until that job's `MsgInputEOF` arrives.
    pub fn cancel_active_job(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if g.demux_job_seq > g.discard_until_eof_seq {
            g.discard_until_eof_seq = g.demux_job_seq;
        }
        g.buf.clear();
        self.not_full.notify_all();
        self.not_empty.notify_all();
    }

    /// Marks `job_seq` finished on the worker thread, discarding any unconsumed
    /// buffered bytes and instructing the data-socket reader to drop any still-
    /// in-flight chunks up to `job_seq`'s `MsgInputEOF`.
    pub fn finish_job(&self, job_seq: u64) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if job_seq > 0 {
            if job_seq > g.discard_until_eof_seq {
                g.discard_until_eof_seq = job_seq;
            }
            g.buf.clear();
        }
        self.not_full.notify_all();
        self.not_empty.notify_all();
    }

    /// Wakes all waiting threads during helper shutdown.
    pub fn shutdown(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.buf.clear();
        self.not_full.notify_all();
        self.not_empty.notify_all();
        self.eof_done.notify_all();
    }

    /// Records one `MsgInputEOF` delimiter received from the data socket.
    pub fn on_input_eof(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.input_eofs_seen += 1;
        self.not_empty.notify_all();
        self.eof_done.notify_all();
    }

    /// Pushes a data-socket `MsgInputChunk` payload into the bounded queue,
    /// blocking while full until space opens, the active job is discarded, or
    /// shutdown is triggered.
    pub fn push_blocking(&self, data: &[u8]) -> PushOutcome {
        if data.is_empty() {
            return PushOutcome::Pushed(0);
        }
        let mut offset = 0;
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        while offset < data.len() {
            while g.buf.len() >= g.cap
                && g.input_eofs_seen >= g.discard_until_eof_seq
                && !self.cancel.is_shutdown()
            {
                g = self.not_full.wait(g).unwrap_or_else(|e| e.into_inner());
            }
            if self.cancel.is_shutdown() || g.input_eofs_seen < g.discard_until_eof_seq {
                return PushOutcome::Aborted;
            }
            let avail = g.cap - g.buf.len();
            let take = (data.len() - offset).min(avail);
            g.buf.extend(&data[offset..offset + take]);
            offset += take;
            self.not_empty.notify_one();
        }
        PushOutcome::Pushed(offset)
    }

    /// Reads buffered bytes for `job_seq` into `dst`, blocking until data,
    /// EOF for `job_seq`, or cancel/shutdown.
    pub fn read_into(&self, job_seq: u64, dst: &mut [u8]) -> ReadOutcome {
        if dst.is_empty() {
            return ReadOutcome::Data(0);
        }
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        while g.buf.is_empty()
            && g.input_eofs_seen < job_seq
            && g.discard_until_eof_seq < job_seq
            && !self.cancel.is_canceled_or_shutdown()
        {
            g = self.not_empty.wait(g).unwrap_or_else(|e| e.into_inner());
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::thread;
    use std::time::Duration;

    #[test]
    fn sequential_jobs_read_and_eof_cleanly() {
        let cancel = Arc::new(CancelState::new());
        let q = InputQueue::new(16, cancel);

        let seq1 = q.begin_job(true);
        assert_eq!(seq1, 1);
        assert_eq!(q.push_blocking(b"abcdef"), PushOutcome::Pushed(6));
        q.on_input_eof();

        let mut out = [0u8; 4];
        assert_eq!(q.read_into(seq1, &mut out), ReadOutcome::Data(4));
        assert_eq!(&out, b"abcd");
        assert_eq!(q.read_into(seq1, &mut out), ReadOutcome::Data(2));
        assert_eq!(&out[..2], b"ef");
        assert_eq!(q.read_into(seq1, &mut out), ReadOutcome::Eof);
        q.finish_job(seq1);

        // Next job's chunks may even arrive on data socket before begin_job runs!
        assert_eq!(q.push_blocking(b"XYZ"), PushOutcome::Pushed(3));
        q.on_input_eof();
        let seq2 = q.begin_job(true);
        assert_eq!(seq2, 2);
        assert_eq!(q.read_into(seq2, &mut out), ReadOutcome::Data(3));
        assert_eq!(&out[..3], b"XYZ");
        assert_eq!(q.read_into(seq2, &mut out), ReadOutcome::Eof);
        q.finish_job(seq2);
    }

    #[test]
    fn early_cancel_discards_stale_chunks_until_eof_then_accepts_next_job() {
        let cancel = Arc::new(CancelState::new());
        let q = Arc::new(InputQueue::new(8, Arc::clone(&cancel)));

        let seq1 = q.begin_job(true);
        assert_eq!(q.push_blocking(b"12345678"), PushOutcome::Pushed(8));

        // Data-socket writer blocks because queue is full (8/8).
        let q_writer = Arc::clone(&q);
        let writer = thread::spawn(move || {
            let r1 = q_writer.push_blocking(b"STALE");
            q_writer.on_input_eof(); // Job 1 terminating EOF
            let r2 = q_writer.push_blocking(b"JOB2");
            q_writer.on_input_eof(); // Job 2 terminating EOF
            (r1, r2)
        });

        thread::sleep(Duration::from_millis(20));
        cancel.set_canceled(true);
        q.cancel_active_job();
        q.finish_job(seq1);

        let (r1, r2) = writer.join().unwrap();
        assert_eq!(r1, PushOutcome::Aborted);
        assert_eq!(r2, PushOutcome::Pushed(4));

        cancel.set_canceled(false);
        let seq2 = q.begin_job(true);
        assert_eq!(seq2, 2);
        let mut out = [0u8; 8];
        assert_eq!(q.read_into(seq2, &mut out), ReadOutcome::Data(4));
        assert_eq!(&out[..4], b"JOB2");
        assert_eq!(q.read_into(seq2, &mut out), ReadOutcome::Eof);
        q.finish_job(seq2);
    }

    #[test]
    fn cancel_unblocks_waiting_reader_immediately() {
        let cancel = Arc::new(CancelState::new());
        let q = Arc::new(InputQueue::new(64, Arc::clone(&cancel)));
        let seq = q.begin_job(true);

        let q_reader = Arc::clone(&q);
        let handle = thread::spawn(move || {
            let mut buf = [0u8; 16];
            q_reader.read_into(seq, &mut buf)
        });

        thread::sleep(Duration::from_millis(20));
        cancel.set_canceled(true);
        q.cancel_active_job();

        assert_eq!(handle.join().unwrap(), ReadOutcome::Canceled);
    }
}
