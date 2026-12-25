use std::collections::{HashMap, VecDeque};
use std::fs::File;
use std::os::unix::io::{FromRawFd, RawFd};
use std::os::unix::net::UnixStream;
use std::process::ExitCode;
use std::sync::mpsc;
use std::sync::{Arc, Condvar, Mutex, OnceLock};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::value::RawValue;

use crate::cancel::CancelState;
use crate::slab::{JobInput, JobOutput, SlabMapping};
use crate::wire::{
    parse_seek_spec, resolve_run_meta, CtrlReader, HelloPayload, IncomingMessage, JobResult,
    OutgoingMessage, SlabRange, SocketControlWriter, WireError,
};

/// Inherited anonymous AF_UNIX control socket passed by the Go host on fd 3.
pub const CONTROL_FD: RawFd = 3;

/// Default idle TTL (seconds) before a stateful worker thread evicts pinned
/// VRAM and session caches while keeping the lightweight device context warm.
/// Overridable via `GOBY_HELPER_IDLE_VRAM_TTL_SECS` (0 disables idle eviction).
pub const DEFAULT_IDLE_VRAM_TTL_SECS: u64 = 60;

pub fn resolve_idle_vram_ttl() -> Duration {
    static CACHED_TTL: OnceLock<Duration> = OnceLock::new();
    *CACHED_TTL.get_or_init(|| match std::env::var("GOBY_HELPER_IDLE_VRAM_TTL_SECS") {
        Ok(raw) => match raw.trim().parse::<u64>() {
            Ok(secs) => Duration::from_secs(secs),
            Err(_) => Duration::from_secs(DEFAULT_IDLE_VRAM_TTL_SECS),
        },
        Err(_) => Duration::from_secs(DEFAULT_IDLE_VRAM_TTL_SECS),
    })
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DispatchOutcome {
    Dispatched,
    Busy,
    Shutdown,
}

pub struct PendingJob {
    pub id: u64,
    pub kind: String,
    pub job_id: String,
    pub stream_key: String,
    pub fds: Vec<String>,
    pub slab: SlabRange,
    pub spec: Option<Box<RawValue>>,
    pub files: Vec<File>,
    pub cancel: Arc<CancelState>,
}

struct SingleSlotState {
    shutdown: bool,
    busy: bool,
    active_job_id: u64,
    last_stream_key: String,
    pending: Option<PendingJob>,
    /// Persistent `CancelState` for the single worker thread so cached
    /// `AvFormatInput` instances (whose libav `interrupt_callback` holds a raw
    /// pointer to this `CancelState`) remain valid across consecutive jobs.
    cancel: Arc<CancelState>,
}

/// Strictly single-session mailbox (`1 Process = 1 Fault Domain`) bridging the
/// non-blocking control reader thread and the single-threaded job executor.
pub struct SingleSlotDispatcher {
    state: Mutex<SingleSlotState>,
    work_ready: Condvar,
}

impl Default for SingleSlotDispatcher {
    fn default() -> Self {
        Self::new()
    }
}

impl SingleSlotDispatcher {
    pub fn new() -> Self {
        Self {
            state: Mutex::new(SingleSlotState {
                shutdown: false,
                busy: false,
                active_job_id: 0,
                last_stream_key: String::new(),
                pending: None,
                cancel: Arc::new(CancelState::new()),
            }),
            work_ready: Condvar::new(),
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub fn dispatch(
        &self,
        id: u64,
        kind: String,
        job_id: String,
        stream_key: String,
        fds: Vec<String>,
        slab: SlabRange,
        spec: Option<Box<RawValue>>,
        files: Vec<File>,
    ) -> DispatchOutcome {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if g.shutdown {
            drop(files);
            return DispatchOutcome::Shutdown;
        }
        if g.busy || g.pending.is_some() {
            drop(files);
            return DispatchOutcome::Busy;
        }

        let cancel = Arc::clone(&g.cancel);
        cancel.set_canceled(false);
        cancel.clear_seek();
        cancel.set_active_job_id(id);
        g.active_job_id = id;
        g.busy = true;
        g.pending = Some(PendingJob {
            id,
            kind,
            job_id,
            stream_key,
            fds,
            slab,
            spec,
            files,
            cancel,
        });
        self.work_ready.notify_one();
        DispatchOutcome::Dispatched
    }

    pub fn cancel_job(&self, id: u64) {
        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if id == 0 || (g.busy && g.active_job_id == id && g.cancel.active_job_id() == id) {
            g.cancel.set_canceled(true);
        }
    }

    /// Delivers an in-band `OpSeek` request (with an optional new `"arena"` FD)
    /// to the active job's `CancelState` mailbox without canceling or tearing
    /// down the running job. Returns `true` if delivered to a matching live job.
    pub fn seek_job(
        &self,
        id: u64,
        fds: Vec<String>,
        spec: Option<Box<RawValue>>,
        files: Vec<File>,
    ) -> bool {
        let seek_spec = match parse_seek_spec(spec.as_deref()) {
            Ok(s) => s,
            Err(_) => {
                drop(files);
                return false;
            }
        };
        let (in_f, out_f, arena_file) = match split_job_fds(fds, files) {
            Ok(triple) => triple,
            Err(_) => return false,
        };
        drop(in_f);
        drop(out_f);

        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if g.shutdown {
            drop(arena_file);
            return false;
        }
        if g.busy && (id == 0 || (g.active_job_id == id && g.cancel.active_job_id() == id)) {
            return g.cancel.request_seek(seek_spec, arena_file);
        }
        drop(arena_file);
        false
    }

    pub fn is_shutdown(&self) -> bool {
        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.shutdown
    }

    pub fn mark_shutdown(&self) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.shutdown = true;
        g.cancel.set_shutdown(true);
        g.cancel.set_canceled(true);
        self.work_ready.notify_one();
    }

    pub fn trigger_shutdown(&self, ctrl_writer: Option<&SocketControlWriter>) {
        self.mark_shutdown();
        if let Some(w) = ctrl_writer {
            w.shutdown_both();
        }
    }

    #[cfg(test)]
    pub fn take_job(&self) -> Option<PendingJob> {
        self.take_job_with_idle_eviction(Duration::ZERO, || {})
    }

    /// Waits for the next job. When `idle_ttl` is non-zero and the worker
    /// remains idle past `idle_ttl`, drops the lock and invokes `on_idle` once
    /// to evict pinned session/GPU caches while keeping the process warm.
    pub fn take_job_with_idle_eviction<F: FnMut()>(
        &self,
        idle_ttl: Duration,
        mut on_idle: F,
    ) -> Option<PendingJob> {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        let idle_since = Instant::now();
        let mut evicted_for_current_idle = false;
        loop {
            if let Some(job) = g.pending.take() {
                return Some(job);
            }
            if g.shutdown {
                return None;
            }
            if idle_ttl.is_zero() || evicted_for_current_idle {
                g = self.work_ready.wait(g).unwrap_or_else(|e| e.into_inner());
                continue;
            }
            let elapsed = idle_since.elapsed();
            if elapsed >= idle_ttl {
                drop(g);
                on_idle();
                evicted_for_current_idle = true;
                g = self.state.lock().unwrap_or_else(|e| e.into_inner());
                if !g.busy && g.pending.is_none() {
                    g.last_stream_key.clear();
                }
                continue;
            }
            let rem = idle_ttl - elapsed;
            let (next_g, wait_res) = self
                .work_ready
                .wait_timeout(g, rem)
                .unwrap_or_else(|e| e.into_inner());
            g = next_g;
            if wait_res.timed_out() && g.pending.is_none() && !g.shutdown {
                drop(g);
                on_idle();
                evicted_for_current_idle = true;
                g = self.state.lock().unwrap_or_else(|e| e.into_inner());
                if !g.busy && g.pending.is_none() {
                    g.last_stream_key.clear();
                }
            }
        }
    }

    pub fn finish_job(&self, _job_id: u64, stream_key: &str) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.active_job_id = 0;
        g.cancel.set_active_job_id(0);
        g.cancel.clear_seek();
        g.busy = false;
        if !stream_key.is_empty() {
            g.last_stream_key = stream_key.to_string();
        }
    }
}

struct ConcurrentState {
    shutdown: bool,
    max_concurrent: usize,
    active: HashMap<u64, Arc<CancelState>>,
    queue: VecDeque<PendingJob>,
}

/// Bounded multi-slot dispatcher for stateless CPU jobs (`probe`, `analyze_video`,
/// `build_bif`, `detect_markers`, `extract_subs`, `resize_image`, `subset_font`),
/// tracking per-job `CancelState` so cancelling one job never disturbs peers.
pub struct ConcurrentDispatcher {
    state: Mutex<ConcurrentState>,
    work_ready: Condvar,
}

impl ConcurrentDispatcher {
    pub fn new(max_concurrent: usize) -> Self {
        Self {
            state: Mutex::new(ConcurrentState {
                shutdown: false,
                max_concurrent: max_concurrent.max(1),
                active: HashMap::new(),
                queue: VecDeque::new(),
            }),
            work_ready: Condvar::new(),
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub fn dispatch(
        &self,
        id: u64,
        kind: String,
        job_id: String,
        stream_key: String,
        fds: Vec<String>,
        slab: SlabRange,
        spec: Option<Box<RawValue>>,
        files: Vec<File>,
    ) -> DispatchOutcome {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if g.shutdown {
            drop(files);
            return DispatchOutcome::Shutdown;
        }
        if g.active.len() >= g.max_concurrent {
            drop(files);
            return DispatchOutcome::Busy;
        }
        let cancel = Arc::new(CancelState::new());
        cancel.set_active_job_id(id);
        g.active.insert(id, Arc::clone(&cancel));
        g.queue.push_back(PendingJob {
            id,
            kind,
            job_id,
            stream_key,
            fds,
            slab,
            spec,
            files,
            cancel,
        });
        self.work_ready.notify_one();
        DispatchOutcome::Dispatched
    }

    pub fn remove_queued(&self, id: u64) -> bool {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        let Some(pos) = g.queue.iter().position(|job| job.id == id) else {
            return false;
        };
        let _ = g.queue.remove(pos);
        g.active.remove(&id);
        true
    }

    pub fn active_count(&self) -> usize {
        self.state
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .active
            .len()
    }

    pub fn cancel_job(&self, id: u64) {
        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if id == 0 {
            for c in g.active.values() {
                c.set_canceled(true);
            }
        } else if let Some(c) = g.active.get(&id) {
            c.set_canceled(true);
        }
    }

    pub fn is_shutdown(&self) -> bool {
        self.state.lock().unwrap_or_else(|e| e.into_inner()).shutdown
    }

    pub fn trigger_shutdown(&self, ctrl_writer: Option<&SocketControlWriter>) {
        {
            let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
            g.shutdown = true;
            for c in g.active.values() {
                c.set_shutdown(true);
                c.set_canceled(true);
            }
            self.work_ready.notify_all();
        }
        if let Some(w) = ctrl_writer {
            w.shutdown_both();
        }
    }

    pub fn take_job(&self) -> Option<PendingJob> {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            if let Some(job) = g.queue.pop_front() {
                return Some(job);
            }
            if g.shutdown {
                return None;
            }
            g = self.work_ready.wait(g).unwrap_or_else(|e| e.into_inner());
        }
    }

    pub fn finish_job(&self, id: u64) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.active.remove(&id);
    }
}

/// Metadata advertised in the initial `OutgoingMessage::Ready` handshake.
#[derive(Debug, Clone)]
pub struct ReadyInfo {
    pub hw_backend: String,
    pub hw_device: String,
    pub hw_context_warm: bool,
    pub libav_version: String,
    pub supported_jobs: Vec<String>,
    pub max_concurrent_jobs: u32,
    pub slab_bytes: usize,
}

pub fn emit_ready(ctrl_writer: &SocketControlWriter, info: ReadyInfo) -> Result<(), WireError> {
    let ready = OutgoingMessage::Ready {
        pid: std::process::id(),
        hw_backend: info.hw_backend,
        hw_device: info.hw_device,
        hw_context_warm: info.hw_context_warm,
        libav_version: info.libav_version,
        supported_jobs: info.supported_jobs,
        max_concurrent_jobs: info.max_concurrent_jobs,
        slab_bytes: info.slab_bytes,
    };
    ctrl_writer.write_message(&ready)
}

#[allow(clippy::too_many_arguments)]
pub fn emit_job_done(
    ctrl_writer: &SocketControlWriter,
    id: u64,
    job_id: &str,
    canceled: bool,
    encode_ms: i64,
    frames: i64,
    slab_out_offset: usize,
    slab_out_len: usize,
    result: Option<serde_json::Value>,
) {
    let msg = OutgoingMessage::Done {
        id,
        job_id: job_id.to_string(),
        canceled,
        encode_ms,
        frames,
        slab_out_offset,
        slab_out_len,
        result,
    };
    let _ = ctrl_writer.write_message(&msg);
}

pub fn emit_job_error(
    ctrl_writer: &SocketControlWriter,
    id: u64,
    job_id: &str,
    code: &str,
    message: &str,
    fallback_ok: bool,
) {
    let msg = OutgoingMessage::Err {
        id,
        job_id: job_id.to_string(),
        code: code.to_string(),
        message: message.to_string(),
        fallback_ok,
    };
    let _ = ctrl_writer.write_message(&msg);
}

/// Validates and splits SCM_RIGHTS file descriptors by their declared
/// `"in"`, `"out"`, and optional `"arena"` roles.
pub fn split_job_fds(
    fds: Vec<String>,
    files: Vec<File>,
) -> Result<(Option<File>, Option<File>, Option<File>), String> {
    if fds.len() != files.len() {
        let msg = format!(
            "fd role count ({}) does not match received SCM_RIGHTS fd count ({})",
            fds.len(),
            files.len()
        );
        drop(files);
        return Err(msg);
    }

    let mut in_file: Option<File> = None;
    let mut out_file: Option<File> = None;
    let mut arena_file: Option<File> = None;
    for (role, file) in fds.into_iter().zip(files.into_iter()) {
        match role.as_str() {
            "in" => {
                if in_file.is_some() {
                    return Err("duplicate 'in' fd role".to_string());
                }
                in_file = Some(file);
            }
            "out" => {
                if out_file.is_some() {
                    return Err("duplicate 'out' fd role".to_string());
                }
                out_file = Some(file);
            }
            "arena" => {
                if arena_file.is_some() {
                    return Err("duplicate 'arena' fd role".to_string());
                }
                arena_file = Some(file);
            }
            other => {
                return Err(format!("unknown fd role '{}'", other));
            }
        }
    }
    Ok((in_file, out_file, arena_file))
}

fn attach_hello_slab(hello: &HelloPayload, files: Vec<File>) -> Option<Arc<SlabMapping>> {
    if hello.slab_bytes == 0 || hello.fds.len() != files.len() {
        drop(files);
        return None;
    }
    for (role, file) in hello.fds.iter().zip(files.into_iter()) {
        if role == "slab" {
            return SlabMapping::from_file(&file, hello.slab_bytes).ok();
        }
    }
    None
}

fn resolve_job_io(
    fds: Vec<String>,
    files: Vec<File>,
    slab_range: SlabRange,
    slab_map: Option<&Arc<SlabMapping>>,
) -> Result<(Option<JobInput>, Option<JobOutput>, Option<File>), String> {
    let (in_file, out_file, arena_file) = split_job_fds(fds, files)?;

    if in_file.is_none() && out_file.is_none() && slab_range.has_input() && slab_range.has_output()
    {
        let in_end = slab_range
            .in_offset
            .checked_add(slab_range.in_len)
            .ok_or_else(|| "slab input range overflow".to_string())?;
        let out_end = slab_range
            .out_offset
            .checked_add(slab_range.out_cap)
            .ok_or_else(|| "slab output range overflow".to_string())?;
        if slab_range.in_offset < out_end && slab_range.out_offset < in_end {
            return Err(format!(
                "slab input range [{}..{}) overlaps output range [{}..{})",
                slab_range.in_offset, in_end, slab_range.out_offset, out_end
            ));
        }
    }

    let job_in = if let Some(f) = in_file {
        if slab_range.has_input() {
            return Err("cannot specify both 'in' fd and slab input range".to_string());
        }
        Some(JobInput::File(f))
    } else if slab_range.has_input() {
        let Some(map) = slab_map else {
            return Err("slab input requested without negotiated slab mapping".to_string());
        };
        Some(JobInput::Slab(
            map.slice(slab_range.in_offset, slab_range.in_len)?,
        ))
    } else {
        None
    };

    let job_out = if let Some(f) = out_file {
        if slab_range.has_output() {
            return Err("cannot specify both 'out' fd and slab output range".to_string());
        }
        Some(JobOutput::File(f))
    } else if slab_range.has_output() {
        let Some(map) = slab_map else {
            return Err("slab output requested without negotiated slab mapping".to_string());
        };
        Some(JobOutput::Slab(
            map.writer(slab_range.out_offset, slab_range.out_cap)?,
        ))
    } else {
        None
    };

    Ok((job_in, job_out, arena_file))
}

/// Worker-thread job handler implemented by each specialized helper binary.
/// Constructed inside the single stateful worker thread so `!Send` state
/// (such as GPU device/filter caches or `AudioSessionCache`) stays strictly
/// thread-affine.
pub trait HelperHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: Option<&RawValue>,
        input: Option<JobInput>,
        output: Option<&mut JobOutput>,
        arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>);

    fn on_idle(&mut self) {}

    fn after_job(&mut self, _idle_ttl: Duration) {}
}

impl HelperHandler for () {
    fn execute(
        &mut self,
        _kind: &str,
        _spec: Option<&RawValue>,
        _input: Option<JobInput>,
        _output: Option<&mut JobOutput>,
        _arena_file: Option<File>,
        _cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        (
            String::new(),
            JobResult::error("unsupported", true, "no stateful handler configured"),
            None,
        )
    }
}

/// Pure function signature for stateless CPU jobs that can execute concurrently
/// on any worker thread inside `goby-cpu-worker`.
pub type StatelessJobFn = fn(
    &str,
    Option<&RawValue>,
    Option<JobInput>,
    Option<&mut JobOutput>,
    Option<File>,
    &Arc<CancelState>,
) -> (String, JobResult, Option<serde_json::Value>);

/// Parameterized execution policy passed to `run_worker_main`.
pub enum DispatchPolicy<H: HelperHandler = ()> {
    /// Strictly single-slot worker (`1 Process = 1 Fault Domain`, e.g. `goby-video-worker`).
    /// Eagerly constructs `H` on the worker thread so GPU/Vulkan contexts are warm
    /// before emitting `Ready`.
    SingleSlot {
        init_handler: Box<dyn FnOnce(HelloPayload) -> (H, ReadyInfo) + Send + 'static>,
    },
    /// Lane-multiplexed CPU worker (`goby-cpu-worker`): emits `Ready` immediately
    /// (with optional resident `SlabMapping`), runs jobs concurrently on
    /// lazily-spawned threads up to `max_concurrent_jobs`, and runs `on_idle`
    /// periodically so long-lived caches (e.g. `AudioSessionPool`) expire even
    /// while the control socket is idle.
    MultiplexedCpu {
        build_ready: Box<dyn FnOnce(&HelloPayload, usize) -> ReadyInfo>,
        on_idle: Box<dyn FnMut(Duration)>,
        run_stateless: StatelessJobFn,
    },
}

#[allow(clippy::too_many_arguments)]
fn emit_job_outcome(
    ctrl_writer: &SocketControlWriter,
    req_id: u64,
    job_id: &str,
    was_canceled: bool,
    t0: Instant,
    res: JobResult,
    slab_out: Option<(usize, usize, bool)>,
    result_json: Option<serde_json::Value>,
) {
    let elapsed_ms = t0.elapsed().as_millis() as i64;
    if was_canceled {
        emit_job_done(
            ctrl_writer,
            req_id,
            job_id,
            true,
            elapsed_ms,
            res.frames,
            0,
            0,
            None,
        );
    } else if matches!(slab_out, Some((_, _, true))) {
        emit_job_error(
            ctrl_writer,
            req_id,
            job_id,
            "slab_overflow",
            "job output exceeds resident slab slot capacity",
            true,
        );
    } else if res.ok {
        let (out_off, out_len) = match slab_out {
            Some((off, len, false)) if len > 0 => (off, len),
            _ => (0, 0),
        };
        emit_job_done(
            ctrl_writer,
            req_id,
            job_id,
            false,
            elapsed_ms,
            res.frames,
            out_off,
            out_len,
            result_json,
        );
    } else {
        let code = if res.code.is_empty() {
            "job_failed"
        } else {
            res.code.as_str()
        };
        let msg = if res.message.is_empty() {
            "job failed"
        } else {
            res.message.as_str()
        };
        emit_job_error(ctrl_writer, req_id, job_id, code, msg, res.fallback_ok);
    }
}

/// Executes one dispatched job inside `catch_unwind`, releases its slot, and
/// emits `OpDone` / `OpErr`. Returns `true` if the job panicked (unwound).
fn execute_job_common<RunFn, FinishFn>(
    pending: PendingJob,
    slab_map: Option<&Arc<SlabMapping>>,
    ctrl_writer: &Arc<SocketControlWriter>,
    run_fn: RunFn,
    finish_fn: FinishFn,
) -> bool
where
    RunFn: FnOnce(
        &str,
        Option<&RawValue>,
        Option<JobInput>,
        Option<&mut JobOutput>,
        Option<File>,
        &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>),
    FinishFn: FnOnce(u64, &str, bool),
{
    let cancel = pending.cancel;
    let t0 = Instant::now();
    let req_id = pending.id;
    let pending_job_id = pending.job_id;
    let stream_key = pending.stream_key;

    let (job_in, mut job_out, arena_file) =
        match resolve_job_io(pending.fds, pending.files, pending.slab, slab_map) {
            Ok(triple) => triple,
            Err(msg) => {
                finish_fn(req_id, &stream_key, false);
                emit_job_error(
                    ctrl_writer,
                    req_id,
                    &pending_job_id,
                    "invalid_request",
                    &msg,
                    false,
                );
                return false;
            }
        };

    if cancel.is_canceled_or_shutdown() {
        drop(job_in);
        drop(job_out);
        drop(arena_file);
        finish_fn(req_id, &stream_key, false);
        emit_job_done(
            ctrl_writer,
            req_id,
            &pending_job_id,
            true,
            t0.elapsed().as_millis() as i64,
            0,
            0,
            0,
            None,
        );
        return false;
    }

    let run_outcome = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        run_fn(
            &pending.kind,
            pending.spec.as_deref(),
            job_in,
            job_out.as_mut(),
            arena_file,
            &cancel,
        )
    }));
    let (job_id, res, result_json) = match run_outcome {
        Ok(v) => v,
        Err(payload) => {
            let msg = if let Some(s) = payload.downcast_ref::<&str>() {
                (*s).to_string()
            } else if let Some(s) = payload.downcast_ref::<String>() {
                s.clone()
            } else {
                "worker job panicked".to_string()
            };
            eprintln!(
                "goby-helper-wire: job {} ({}) panicked: {}",
                req_id, pending.kind, msg
            );
            (
                String::new(),
                JobResult::error("worker_panic", true, format!("worker job panicked: {}", msg)),
                None,
            )
        }
    };
    let effective_job_id = if job_id.is_empty() {
        pending_job_id
    } else {
        job_id
    };
    let slab_out = job_out.as_ref().and_then(JobOutput::slab_result);
    // Drop job_out (closing any output pipe FD) BEFORE emitting OpDone so the
    // Go host observes pipe EOF alongside the terminal control message.
    drop(job_out);

    // Snapshot cancel status BEFORE finish_fn releases the slot, because in
    // SingleSlotDispatcher the shared CancelState is reset by the next dispatch.
    // Never let cancellation mask a `worker_panic` error.
    let panicked = !res.ok && res.code == "worker_panic";
    let was_canceled = !panicked && (res.canceled || cancel.is_canceled());

    // Mark the slot idle (and poison SingleSlot on panic) BEFORE emitting
    // OpDone/OpErr so back-to-back requests never race into `busy` or reuse
    // unwound stateful hardware contexts.
    finish_fn(req_id, &stream_key, panicked);

    emit_job_outcome(
        ctrl_writer,
        req_id,
        &effective_job_id,
        was_canceled,
        t0,
        res,
        slab_out,
        result_json,
    );
    panicked
}

#[allow(clippy::too_many_arguments)]
fn run_ctrl_loop<DispatchFn, SeekFn, CancelFn, ShutdownFn, IsShutdownFn, IdleFn>(
    bin_name: &str,
    ctrl_read: &mut CtrlReader,
    ctrl_writer: &Arc<SocketControlWriter>,
    idle_poll: Option<Duration>,
    mut on_idle: IdleFn,
    mut on_run: DispatchFn,
    mut on_seek: SeekFn,
    mut on_cancel: CancelFn,
    mut on_shutdown: ShutdownFn,
    mut is_shutdown: IsShutdownFn,
) where
    IdleFn: FnMut(),
    DispatchFn: FnMut(
        u64,
        String,
        String,
        String,
        Vec<String>,
        SlabRange,
        Option<Box<RawValue>>,
        Vec<File>,
    ) -> DispatchOutcome,
    SeekFn: FnMut(u64, Vec<String>, Option<Box<RawValue>>, Vec<File>),
    CancelFn: FnMut(u64),
    ShutdownFn: FnMut(),
    IsShutdownFn: FnMut() -> bool,
{
    let mut last_idle_sweep = Instant::now();
    loop {
        if let Some(interval) = idle_poll {
            if last_idle_sweep.elapsed() >= interval {
                on_idle();
                last_idle_sweep = Instant::now();
            }
            let rem = interval.saturating_sub(last_idle_sweep.elapsed());
            match ctrl_read.poll_readable(rem) {
                Ok(true) => {}
                Ok(false) => {
                    on_idle();
                    last_idle_sweep = Instant::now();
                    continue;
                }
                Err(e) => {
                    if !is_shutdown() {
                        eprintln!("{}: ctrl socket poll error: {}", bin_name, e);
                    }
                    on_shutdown();
                    break;
                }
            }
        }

        let (msg, files) = match ctrl_read.read_message() {
            Ok(Some(m)) => m,
            Ok(None) => {
                on_shutdown();
                break;
            }
            Err(e) => {
                if !is_shutdown() {
                    eprintln!("{}: ctrl socket read error: {}", bin_name, e);
                }
                on_shutdown();
                break;
            }
        };

        match msg {
            IncomingMessage::Ping => {
                drop(files);
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Seek { id, fds, spec } => {
                on_seek(id, fds, spec, files);
            }
            IncomingMessage::Cancel { id } => {
                drop(files);
                on_cancel(id);
            }
            IncomingMessage::Run {
                id,
                kind,
                job_id,
                stream_key,
                fds,
                slab_in_offset,
                slab_in_len,
                slab_out_offset,
                slab_out_cap,
                spec,
            } => {
                let (job_id, stream_key) = resolve_run_meta(job_id, stream_key, spec.as_deref());
                let slab = SlabRange {
                    in_offset: slab_in_offset,
                    in_len: slab_in_len,
                    out_offset: slab_out_offset,
                    out_cap: slab_out_cap,
                };
                match on_run(id, kind, job_id.clone(), stream_key, fds, slab, spec, files) {
                    DispatchOutcome::Dispatched => {}
                    DispatchOutcome::Busy => {
                        emit_job_error(
                            ctrl_writer,
                            id,
                            &job_id,
                            "busy",
                            "worker slot busy",
                            true,
                        );
                    }
                    DispatchOutcome::Shutdown => return,
                }
            }
            IncomingMessage::Shutdown => {
                drop(files);
                on_shutdown();
                return;
            }
            IncomingMessage::Hello(_) => {
                drop(files);
                eprintln!(
                    "{}: ignoring unexpected post-hello Hello message",
                    bin_name
                );
            }
        }
    }
}

fn wait_for_hello(
    bin_name: &str,
    ctrl_read: &mut CtrlReader,
    ctrl_writer: &SocketControlWriter,
) -> Option<(HelloPayload, Vec<File>)> {
    loop {
        let (msg, files) = match ctrl_read.read_message() {
            Ok(Some(m)) => m,
            Ok(None) | Err(_) => return None,
        };
        match msg {
            IncomingMessage::Ping => {
                drop(files);
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Shutdown => {
                drop(files);
                return None;
            }
            IncomingMessage::Hello(hello) => return Some((hello, files)),
            other => {
                drop(files);
                eprintln!(
                    "{}: ignoring pre-hello ctrl message: {:?}",
                    bin_name, other
                );
            }
        }
    }
}

/// Unified resident helper control loop over inherited fd 3 parameterized by `DispatchPolicy`.
pub fn run_worker_main<H: HelperHandler + 'static>(
    bin_name: &'static str,
    policy: DispatchPolicy<H>,
) -> ExitCode {
    let ctrl_stream = unsafe { UnixStream::from_raw_fd(CONTROL_FD) };
    let ctrl_read_stream = match ctrl_stream.try_clone() {
        Ok(s) => s,
        Err(e) => {
            eprintln!(
                "{}: failed to clone inherited ctrl socket fd 3: {}",
                bin_name, e
            );
            return ExitCode::FAILURE;
        }
    };
    let mut ctrl_read = CtrlReader::new(ctrl_read_stream);
    let ctrl_writer = Arc::new(SocketControlWriter::new(ctrl_stream));

    let Some((hello, hello_files)) = wait_for_hello(bin_name, &mut ctrl_read, &ctrl_writer) else {
        return ExitCode::SUCCESS;
    };

    match policy {
        DispatchPolicy::SingleSlot { init_handler } => {
            drop(hello_files);
            let dispatcher = Arc::new(SingleSlotDispatcher::new());
            let (ready_tx, ready_rx) = mpsc::sync_channel(1);
            let worker = {
                let disp = Arc::clone(&dispatcher);
                let cw = Arc::clone(&ctrl_writer);
                match thread::Builder::new()
                    .name("worker".to_string())
                    .spawn(move || {
                        let (mut handler, ready_info) = init_handler(hello);
                        let ready_res = emit_ready(&cw, ready_info);
                        let ready_ok = ready_res.is_ok();
                        let _ = ready_tx.send(ready_res);
                        if !ready_ok {
                            return;
                        }
                        let idle_ttl = resolve_idle_vram_ttl();
                        while let Some(pending) =
                            disp.take_job_with_idle_eviction(idle_ttl, || handler.on_idle())
                        {
                            let panicked = execute_job_common(
                                pending,
                                None,
                                &cw,
                                |kind, spec, job_in, job_out, arena, cancel| {
                                    let out = handler
                                        .execute(kind, spec, job_in, job_out, arena, cancel);
                                    handler.after_job(idle_ttl);
                                    out
                                },
                                |req_id, stream_key, panicked| {
                                    disp.finish_job(req_id, stream_key);
                                    if panicked {
                                        disp.mark_shutdown();
                                    }
                                },
                            );
                            if panicked {
                                disp.trigger_shutdown(Some(&cw));
                                break;
                            }
                        }
                        drop(handler);
                    }) {
                    Ok(h) => h,
                    Err(e) => {
                        eprintln!("{}: failed to start worker thread: {}", bin_name, e);
                        return ExitCode::FAILURE;
                    }
                }
            };

            match ready_rx.recv() {
                Ok(Ok(())) => {}
                Ok(Err(e)) => {
                    eprintln!("{}: failed to emit Ready: {}", bin_name, e);
                    dispatcher.trigger_shutdown(Some(&ctrl_writer));
                    let _ = worker.join();
                    return ExitCode::FAILURE;
                }
                Err(_) => {
                    dispatcher.trigger_shutdown(Some(&ctrl_writer));
                    let _ = worker.join();
                    return ExitCode::FAILURE;
                }
            }

            run_ctrl_loop(
                bin_name,
                &mut ctrl_read,
                &ctrl_writer,
                None,
                || {},
                |id, kind, job_id, stream_key, fds, slab, spec, files| {
                    dispatcher.dispatch(id, kind, job_id, stream_key, fds, slab, spec, files)
                },
                |id, fds, spec, files| {
                    let _ = dispatcher.seek_job(id, fds, spec, files);
                },
                |id| dispatcher.cancel_job(id),
                || dispatcher.trigger_shutdown(Some(&ctrl_writer)),
                || dispatcher.is_shutdown(),
            );
            dispatcher.trigger_shutdown(Some(&ctrl_writer));
            let _ = worker.join();
            ExitCode::SUCCESS
        }

        DispatchPolicy::MultiplexedCpu {
            build_ready,
            mut on_idle,
            run_stateless,
        } => {
            let slab_map = attach_hello_slab(&hello, hello_files);
            let slab_bytes = slab_map.as_ref().map(|m| m.len()).unwrap_or(0);
            let requested_concurrency = hello.max_concurrent_jobs.clamp(1, 16) as usize;
            let idle_ttl = resolve_idle_vram_ttl();
            let idle_poll = if idle_ttl.is_zero() {
                None
            } else {
                Some(idle_ttl.min(Duration::from_secs(15)))
            };

            let mut ready_info = build_ready(&hello, slab_bytes);
            ready_info.max_concurrent_jobs = requested_concurrency as u32;
            ready_info.slab_bytes = slab_bytes;
            if let Err(e) = emit_ready(&ctrl_writer, ready_info) {
                eprintln!("{}: failed to emit Ready: {}", bin_name, e);
                return ExitCode::FAILURE;
            }

            let stateless_disp = Arc::new(ConcurrentDispatcher::new(requested_concurrency));
            let mut stateless_workers: Vec<thread::JoinHandle<()>> =
                Vec::with_capacity(requested_concurrency);

            run_ctrl_loop(
                bin_name,
                &mut ctrl_read,
                &ctrl_writer,
                idle_poll,
                || on_idle(idle_ttl),
                |id, kind, job_id, stream_key, fds, slab, spec, files| {
                    // Route all CPU jobs (including `transcode` / `audio_cmaf`)
                    // through `ConcurrentDispatcher` so `goby-cpu-worker` runs up
                    // to `max_concurrent_jobs` concurrent audio transcodes in parallel.
                    let outcome = stateless_disp.dispatch(
                        id,
                        kind,
                        job_id.clone(),
                        stream_key,
                        fds,
                        slab,
                        spec,
                        files,
                    );
                    if outcome == DispatchOutcome::Dispatched
                        && stateless_workers.len() < requested_concurrency
                        && stateless_workers.len() < stateless_disp.active_count()
                    {
                        let idx = stateless_workers.len();
                        let disp = Arc::clone(&stateless_disp);
                        let cw = Arc::clone(&ctrl_writer);
                        let sm = slab_map.clone();
                        match thread::Builder::new()
                            .name(format!("cpu-stateless-{}", idx))
                            .spawn(move || {
                                while let Some(pending) = disp.take_job() {
                                    let _ = execute_job_common(
                                        pending,
                                        sm.as_ref(),
                                        &cw,
                                        run_stateless,
                                        |rid, _, _| disp.finish_job(rid),
                                    );
                                }
                            }) {
                            Ok(handle) => {
                                stateless_workers.push(handle);
                            }
                            Err(e) => {
                                eprintln!(
                                    "{}: failed to spawn cpu-stateless-{} worker thread: {}",
                                    bin_name, idx, e
                                );
                                if stateless_workers.is_empty() {
                                    stateless_disp.remove_queued(id);
                                    emit_job_error(
                                        &ctrl_writer,
                                        id,
                                        &job_id,
                                        "spawn_failed",
                                        &format!("failed to spawn CPU worker thread: {}", e),
                                        true,
                                    );
                                }
                            }
                        }
                    }
                    outcome
                },
                |_id, _fds, _spec, files| {
                    drop(files);
                },
                |id| {
                    stateless_disp.cancel_job(id);
                },
                || {
                    stateless_disp.trigger_shutdown(Some(&ctrl_writer));
                },
                || stateless_disp.is_shutdown(),
            );

            stateless_disp.trigger_shutdown(Some(&ctrl_writer));
            for w in stateless_workers {
                let _ = w.join();
            }
            ExitCode::SUCCESS
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn raw_spec(json: &str) -> Option<Box<RawValue>> {
        Some(RawValue::from_string(json.to_string()).expect("valid raw json"))
    }

    #[test]
    fn dispatcher_reuses_cancel_state_and_ignores_stale_cancel() {
        let disp = SingleSlotDispatcher::new();

        assert_eq!(
            disp.dispatch(
                1,
                "transcode".to_string(),
                "j1".to_string(),
                "movie-a".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"stream_key":"movie-a"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j1 = disp.take_job().expect("job 1");
        assert_eq!(j1.id, 1);

        disp.cancel_job(1);
        assert!(j1.cancel.is_canceled());
        disp.finish_job(j1.id, &j1.stream_key);

        let cancel_ptr = Arc::as_ptr(&j1.cancel);
        assert_eq!(
            disp.dispatch(
                2,
                "transcode".to_string(),
                "j2".to_string(),
                "movie-b".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"stream_key":"movie-b"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j2 = disp.take_job().expect("job 2");
        assert_eq!(j2.id, 2);
        assert_eq!(Arc::as_ptr(&j2.cancel), cancel_ptr);
        assert!(!j2.cancel.is_canceled());

        // Stale cancel for already-finished job 1 must NOT cancel active job 2.
        disp.cancel_job(1);
        assert!(!j2.cancel.is_canceled());

        disp.trigger_shutdown(None);
        assert!(j2.cancel.is_shutdown());
        assert!(j2.cancel.is_canceled());
        disp.finish_job(j2.id, &j2.stream_key);
        assert!(disp.take_job().is_none());
    }

    #[test]
    fn dispatch_returns_immediately_when_busy_and_ctrl_loop_stays_non_blocking() {
        use std::io::{Read, Write};

        let disp = Arc::new(SingleSlotDispatcher::new());
        assert_eq!(
            disp.dispatch(
                1,
                "transcode".to_string(),
                "j1".to_string(),
                "movie-a".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"job_id":"j1","stream_key":"movie-a"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j1 = disp.take_job().expect("slot job");
        assert_eq!(j1.id, 1);

        assert_eq!(
            disp.dispatch(
                2,
                "transcode".to_string(),
                "j2".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"job_id":"j2"}"#),
                vec![],
            ),
            DispatchOutcome::Busy
        );
        assert!(!j1.cancel.is_canceled());

        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_read = child_sock.try_clone().expect("clone child_sock");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let reader_disp = Arc::clone(&disp);
        let reader_writer = Arc::clone(&child_writer);
        let reader_thread = thread::spawn(move || {
            let mut cr = CtrlReader::new(child_read);
            run_ctrl_loop(
                "test-helper",
                &mut cr,
                &reader_writer,
                None,
                || {},
                |id, kind, job_id, stream_key, fds, slab, spec, files| {
                    reader_disp.dispatch(id, kind, job_id, stream_key, fds, slab, spec, files)
                },
                |id, fds, spec, files| {
                    let _ = reader_disp.seek_job(id, fds, spec, files);
                },
                |id| reader_disp.cancel_job(id),
                || reader_disp.trigger_shutdown(Some(&reader_writer)),
                || reader_disp.is_shutdown(),
            );
        });

        let send_frame = |sock: &mut UnixStream, raw: &serde_json::Value| {
            let bytes = serde_json::to_vec(raw).expect("serialize frame");
            let mut frame = Vec::with_capacity(4 + bytes.len());
            frame.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
            frame.extend_from_slice(&bytes);
            sock.write_all(&frame).expect("write frame");
            sock.flush().expect("flush frame");
        };
        let recv_frame = |sock: &mut UnixStream| -> OutgoingMessage {
            let mut hdr = [0u8; 4];
            sock.read_exact(&mut hdr).expect("read reply len");
            let len = u32::from_be_bytes(hdr) as usize;
            let mut buf = vec![0u8; len];
            sock.read_exact(&mut buf).expect("read reply payload");
            serde_json::from_slice(&buf).expect("parse OutgoingMessage")
        };

        send_frame(
            &mut host_sock,
            &serde_json::json!({
                "op": "run",
                "id": 3,
                "kind": "transcode",
                "fds": [],
                "spec": {"job_id": "j3"}
            }),
        );
        assert_eq!(
            recv_frame(&mut host_sock),
            OutgoingMessage::Err {
                id: 3,
                job_id: "j3".to_string(),
                code: "busy".to_string(),
                message: "worker slot busy".to_string(),
                fallback_ok: true,
            }
        );

        send_frame(&mut host_sock, &serde_json::json!({"op": "ping"}));
        assert_eq!(recv_frame(&mut host_sock), OutgoingMessage::Pong);

        send_frame(&mut host_sock, &serde_json::json!({"op": "cancel", "id": 1}));
        send_frame(&mut host_sock, &serde_json::json!({"op": "shutdown"}));
        reader_thread.join().expect("ctrl loop thread join");

        assert!(j1.cancel.is_canceled());
        assert!(j1.cancel.is_shutdown());
        disp.finish_job(j1.id, &j1.stream_key);
    }

    #[test]
    fn worker_idle_vram_ttl_evicts_caches_once_and_keeps_slot_usable() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        let disp = Arc::new(SingleSlotDispatcher::new());
        assert_eq!(
            disp.dispatch(
                1,
                "transcode".to_string(),
                "j1".to_string(),
                "movie-warm".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"stream_key":"movie-warm"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j1 = disp.take_job().expect("slot job");
        disp.finish_job(j1.id, &j1.stream_key);

        let evictions = Arc::new(AtomicUsize::new(0));
        let ev_clone = Arc::clone(&evictions);
        let disp_clone = Arc::clone(&disp);
        let worker = thread::spawn(move || {
            let job = disp_clone.take_job_with_idle_eviction(Duration::from_millis(25), || {
                ev_clone.fetch_add(1, Ordering::SeqCst);
            });
            job.map(|j| j.id)
        });

        thread::sleep(Duration::from_millis(90));
        assert_eq!(evictions.load(Ordering::SeqCst), 1);

        {
            let g = disp.state.lock().unwrap();
            assert!(g.last_stream_key.is_empty());
        }

        assert_eq!(
            disp.dispatch(
                2,
                "transcode".to_string(),
                "j2".to_string(),
                "movie-next".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"stream_key":"movie-next"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        assert_eq!(worker.join().unwrap(), Some(2));
        disp.finish_job(2, "movie-next");
    }

    #[test]
    fn split_job_fds_supports_optional_arena_role_and_rejects_duplicates() {
        let f1 = File::open("/dev/null").expect("open /dev/null 1");
        let f2 = File::open("/dev/null").expect("open /dev/null 2");
        let f3 = File::open("/dev/null").expect("open /dev/null 3");
        let (in_f, out_f, arena_f) = split_job_fds(
            vec!["in".to_string(), "out".to_string(), "arena".to_string()],
            vec![f1, f2, f3],
        )
        .expect("3 roles should succeed");
        assert!(in_f.is_some());
        assert!(out_f.is_some());
        assert!(arena_f.is_some());

        let f4 = File::open("/dev/null").expect("open /dev/null 4");
        let f5 = File::open("/dev/null").expect("open /dev/null 5");
        let dup = split_job_fds(
            vec!["arena".to_string(), "arena".to_string()],
            vec![f4, f5],
        );
        assert!(dup.is_err());
    }

    #[test]
    fn concurrent_dispatcher_isolates_per_job_cancel_and_enforces_bound() {
        let disp = ConcurrentDispatcher::new(2);
        assert_eq!(
            disp.dispatch(
                10,
                "probe".to_string(),
                "j10".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                raw_spec("{}"),
                vec![]
            ),
            DispatchOutcome::Dispatched
        );
        assert_eq!(
            disp.dispatch(
                11,
                "resize_image".to_string(),
                "j11".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                raw_spec("{}"),
                vec![]
            ),
            DispatchOutcome::Dispatched
        );
        assert_eq!(
            disp.dispatch(
                12,
                "subset_font".to_string(),
                "j12".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                raw_spec("{}"),
                vec![]
            ),
            DispatchOutcome::Busy
        );

        let j10 = disp.take_job().expect("j10");
        let j11 = disp.take_job().expect("j11");
        assert_eq!(j10.id, 10);
        assert_eq!(j11.id, 11);

        disp.cancel_job(10);
        assert!(j10.cancel.is_canceled());
        assert!(!j11.cancel.is_canceled());

        disp.finish_job(10);
        assert_eq!(
            disp.dispatch(
                12,
                "subset_font".to_string(),
                "j12".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                raw_spec("{}"),
                vec![]
            ),
            DispatchOutcome::Dispatched
        );
        let j12 = disp.take_job().expect("j12");
        assert_eq!(j12.id, 12);

        disp.trigger_shutdown(None);
        assert!(j11.cancel.is_shutdown());
        assert!(j12.cancel.is_shutdown());
        disp.finish_job(11);
        disp.finish_job(12);
        assert!(disp.take_job().is_none());
    }

    #[test]
    fn single_slot_seek_job_delivers_in_band_without_canceling_and_ignores_stale_ids() {
        let disp = Arc::new(SingleSlotDispatcher::new());
        assert_eq!(
            disp.dispatch(
                5,
                "transcode".to_string(),
                "j5".to_string(),
                "movie-seek".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"job_id":"j5","stream_key":"movie-seek"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j5 = disp.take_job().expect("job 5");
        assert!(!j5.cancel.has_seek());

        // Stale job ID must be ignored.
        assert!(!disp.seek_job(
            4,
            vec![],
            raw_spec(r#"{"start_ms":4000,"start_seg":1,"seek_epoch":1}"#),
            vec![],
        ));
        assert!(!j5.cancel.has_seek());

        // Matching job ID with optional arena FD delivers seek WITHOUT canceling.
        let arena1 = File::open("/dev/null").expect("open /dev/null");
        assert!(disp.seek_job(
            5,
            vec!["arena".to_string()],
            raw_spec(r#"{"start_ms":8000,"start_seg":2,"segment_count":4,"seek_epoch":2,"seek_anchor_ms":8000,"segment_grid_ms":4000}"#),
            vec![arena1],
        ));
        assert!(!j5.cancel.is_canceled());
        assert!(j5.cancel.has_seek());

        // A second rapid seek coalesces/replaces the first in the mailbox.
        let arena2 = File::open("/dev/null").expect("open /dev/null");
        assert!(disp.seek_job(
            5,
            vec!["arena".to_string()],
            raw_spec(r#"{"start_ms":16000,"start_seg":4,"segment_count":2,"seek_epoch":3,"seek_anchor_ms":16000,"segment_grid_ms":4000}"#),
            vec![arena2],
        ));
        let req = j5.cancel.take_seek().expect("pending seek");
        assert!(!j5.cancel.has_seek());
        assert_eq!(req.spec.start_ms, 16000);
        assert_eq!(req.spec.start_seg, 4);
        assert_eq!(req.spec.segment_count, 2);
        assert_eq!(req.spec.seek_epoch, 3);
        assert!(req.arena_file.is_some());
        assert!(!j5.cancel.is_canceled());

        // Unconsumed seek is cleared on finish_job so next job never sees stale seek.
        assert!(disp.seek_job(
            5,
            vec![],
            raw_spec(r#"{"start_ms":20000,"start_seg":5,"seek_epoch":4}"#),
            vec![],
        ));
        assert!(j5.cancel.has_seek());
        disp.finish_job(j5.id, &j5.stream_key);
        assert!(!j5.cancel.has_seek());
    }

    #[test]
    fn ctrl_loop_routes_op_seek_to_active_job_without_canceling() {
        use std::io::Write;

        let disp = Arc::new(SingleSlotDispatcher::new());
        assert_eq!(
            disp.dispatch(
                9,
                "transcode".to_string(),
                "j9".to_string(),
                "movie-ctrl-seek".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"job_id":"j9","stream_key":"movie-ctrl-seek"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j9 = disp.take_job().expect("job 9");

        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_read = child_sock.try_clone().expect("clone child_sock");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let reader_disp = Arc::clone(&disp);
        let reader_writer = Arc::clone(&child_writer);
        let reader_thread = thread::spawn(move || {
            let mut cr = CtrlReader::new(child_read);
            run_ctrl_loop(
                "test-helper",
                &mut cr,
                &reader_writer,
                None,
                || {},
                |id, kind, job_id, stream_key, fds, slab, spec, files| {
                    reader_disp.dispatch(id, kind, job_id, stream_key, fds, slab, spec, files)
                },
                |id, fds, spec, files| {
                    let _ = reader_disp.seek_job(id, fds, spec, files);
                },
                |id| reader_disp.cancel_job(id),
                || reader_disp.trigger_shutdown(Some(&reader_writer)),
                || reader_disp.is_shutdown(),
            );
        });

        let send_frame = |sock: &mut UnixStream, raw: &serde_json::Value| {
            let bytes = serde_json::to_vec(raw).expect("serialize frame");
            let mut frame = Vec::with_capacity(4 + bytes.len());
            frame.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
            frame.extend_from_slice(&bytes);
            sock.write_all(&frame).expect("write frame");
            sock.flush().expect("flush frame");
        };

        send_frame(
            &mut host_sock,
            &serde_json::json!({
                "op": "seek",
                "id": 9,
                "spec": {
                    "start_ms": 12000,
                    "start_seg": 3,
                    "segment_count": 2,
                    "seek_epoch": 5,
                    "seek_anchor_ms": 12000,
                    "total_duration_ms": 60000,
                    "segment_grid_ms": 4000
                }
            }),
        );
        send_frame(&mut host_sock, &serde_json::json!({"op": "ping"}));
        let mut hdr = [0u8; 4];
        std::io::Read::read_exact(&mut host_sock, &mut hdr).expect("read pong hdr");
        let len = u32::from_be_bytes(hdr) as usize;
        let mut pong_buf = vec![0u8; len];
        std::io::Read::read_exact(&mut host_sock, &mut pong_buf).expect("read pong");
        assert_eq!(
            serde_json::from_slice::<OutgoingMessage>(&pong_buf).unwrap(),
            OutgoingMessage::Pong
        );

        assert!(!j9.cancel.is_canceled());
        let seek = j9.cancel.take_seek().expect("seek delivered via ctrl loop");
        assert_eq!(seek.spec.start_ms, 12000);
        assert_eq!(seek.spec.start_seg, 3);
        assert_eq!(seek.spec.seek_epoch, 5);

        send_frame(&mut host_sock, &serde_json::json!({"op": "shutdown"}));
        reader_thread.join().expect("ctrl loop join");
        disp.finish_job(j9.id, &j9.stream_key);
    }

    #[test]
    fn concurrent_dispatcher_allows_parallel_audio_transcode_jobs() {
        let disp = ConcurrentDispatcher::new(3);
        for id in 1..=3 {
            assert_eq!(
                disp.dispatch(
                    id,
                    "transcode".to_string(),
                    format!("ja-{}", id),
                    format!("audio-{}", id),
                    vec![],
                    SlabRange::default(),
                    raw_spec(r#"{"mode":"audio_cmaf"}"#),
                    vec![],
                ),
                DispatchOutcome::Dispatched
            );
        }
        assert_eq!(disp.active_count(), 3);
        assert_eq!(
            disp.dispatch(
                4,
                "transcode".to_string(),
                "ja-4".to_string(),
                "audio-4".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"mode":"audio_cmaf"}"#),
                vec![],
            ),
            DispatchOutcome::Busy
        );
        for id in 1..=3 {
            let j = disp.take_job().expect("audio job");
            assert_eq!(j.id, id);
            assert_eq!(j.kind, "transcode");
            disp.finish_job(j.id);
        }
    }

    #[test]
    fn ctrl_loop_dispatches_outer_envelope_job_id_and_stream_key_without_spec_parse() {
        use std::io::{Read, Write};

        let disp = Arc::new(SingleSlotDispatcher::new());
        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_read = child_sock.try_clone().expect("clone child_sock");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let reader_disp = Arc::clone(&disp);
        let reader_writer = Arc::clone(&child_writer);
        let reader_thread = thread::spawn(move || {
            let mut cr = CtrlReader::new(child_read);
            run_ctrl_loop(
                "test-helper",
                &mut cr,
                &reader_writer,
                None,
                || {},
                |id, kind, job_id, stream_key, fds, slab, spec, files| {
                    reader_disp.dispatch(id, kind, job_id, stream_key, fds, slab, spec, files)
                },
                |id, fds, spec, files| {
                    let _ = reader_disp.seek_job(id, fds, spec, files);
                },
                |id| reader_disp.cancel_job(id),
                || reader_disp.trigger_shutdown(Some(&reader_writer)),
                || reader_disp.is_shutdown(),
            );
        });

        let send_frame = |sock: &mut UnixStream, raw: &serde_json::Value| {
            let bytes = serde_json::to_vec(raw).expect("serialize frame");
            let mut frame = Vec::with_capacity(4 + bytes.len());
            frame.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
            frame.extend_from_slice(&bytes);
            sock.write_all(&frame).expect("write frame");
            sock.flush().expect("flush frame");
        };
        let recv_frame = |sock: &mut UnixStream| -> OutgoingMessage {
            let mut hdr = [0u8; 4];
            sock.read_exact(&mut hdr).expect("read reply len");
            let len = u32::from_be_bytes(hdr) as usize;
            let mut buf = vec![0u8; len];
            sock.read_exact(&mut buf).expect("read reply payload");
            serde_json::from_slice(&buf).expect("parse OutgoingMessage")
        };

        // 1. Dispatched job uses outer job_id & stream_key without parsing inner spec.
        send_frame(
            &mut host_sock,
            &serde_json::json!({
                "op": "run",
                "id": 21,
                "kind": "transcode",
                "job_id": "outer-j21",
                "stream_key": "outer-s21",
                "fds": [],
                "spec": {"job_id": "inner-ignored", "stream_key": "inner-ignored"}
            }),
        );
        let j21 = disp.take_job().expect("job 21");
        assert_eq!(j21.id, 21);
        assert_eq!(j21.job_id, "outer-j21");
        assert_eq!(j21.stream_key, "outer-s21");

        // 2. Busy rejection echoes outer job_id directly without parsing inner spec.
        send_frame(
            &mut host_sock,
            &serde_json::json!({
                "op": "run",
                "id": 22,
                "kind": "remux_segment",
                "job_id": "outer-j22",
                "fds": [],
                "spec": {"job_id": "inner-ignored"}
            }),
        );
        assert_eq!(
            recv_frame(&mut host_sock),
            OutgoingMessage::Err {
                id: 22,
                job_id: "outer-j22".to_string(),
                code: "busy".to_string(),
                message: "worker slot busy".to_string(),
                fallback_ok: true,
            }
        );

        send_frame(&mut host_sock, &serde_json::json!({"op": "shutdown"}));
        reader_thread.join().expect("ctrl loop join");
        disp.finish_job(j21.id, &j21.stream_key);
    }

    #[test]
    fn resolve_job_io_rejects_overlapping_and_overflowing_slab_ranges() {
        let tmp_path = std::env::temp_dir().join(format!(
            "goby-slab-overlap-test-{}-{}.bin",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let f = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&tmp_path)
            .expect("create temp slab");
        f.set_len(4096).expect("size temp slab");
        let slab = SlabMapping::from_file(&f, 4096).expect("map slab");
        let _ = std::fs::remove_file(&tmp_path);

        // Partial overlap: [0..1024) and [512..1536) must be rejected.
        let err = resolve_job_io(
            vec![],
            vec![],
            SlabRange {
                in_offset: 0,
                in_len: 1024,
                out_offset: 512,
                out_cap: 1024,
            },
            Some(&slab),
        )
        .err()
        .expect("overlapping slab ranges must fail");
        assert!(err.contains("overlaps"), "unexpected error: {}", err);

        // Identical ranges must be rejected.
        assert!(resolve_job_io(
            vec![],
            vec![],
            SlabRange {
                in_offset: 128,
                in_len: 256,
                out_offset: 128,
                out_cap: 256,
            },
            Some(&slab),
        )
        .is_err());

        // Overflowing end must be rejected cleanly.
        assert!(resolve_job_io(
            vec![],
            vec![],
            SlabRange {
                in_offset: usize::MAX - 10,
                in_len: 32,
                out_offset: 0,
                out_cap: 64,
            },
            Some(&slab),
        )
        .is_err());

        // Adjacent disjoint ranges: [0..1024) and [1024..2048) must succeed.
        let (job_in, job_out, _) = resolve_job_io(
            vec![],
            vec![],
            SlabRange {
                in_offset: 0,
                in_len: 1024,
                out_offset: 1024,
                out_cap: 1024,
            },
            Some(&slab),
        )
        .expect("adjacent disjoint slab ranges must succeed");
        assert!(job_in.is_some());
        assert!(job_out.is_some());
    }

    #[test]
    fn execute_job_common_preserves_job_id_and_snapshots_cancel_before_finish() {
        use std::io::Read;

        let recv_frame = |sock: &mut UnixStream| -> OutgoingMessage {
            let mut hdr = [0u8; 4];
            sock.read_exact(&mut hdr).expect("read reply len");
            let len = u32::from_be_bytes(hdr) as usize;
            let mut buf = vec![0u8; len];
            sock.read_exact(&mut buf).expect("read reply payload");
            serde_json::from_slice(&buf).expect("parse OutgoingMessage")
        };

        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));

        // 1. Pre-start resolve_job_io error preserves pending.job_id.
        let disp = SingleSlotDispatcher::new();
        disp.dispatch(
            1,
            "resize_image".to_string(),
            "job-bad-io".to_string(),
            String::new(),
            vec!["in".to_string()], // mismatched with 0 files
            SlabRange::default(),
            None,
            vec![],
        );
        let p1 = disp.take_job().expect("p1");
        execute_job_common(
            p1,
            None,
            &child_writer,
            |_, _, _, _, _, _| unreachable!("must fail in resolve_job_io"),
            |rid, sk, _| disp.finish_job(rid, sk),
        );
        match recv_frame(&mut host_sock) {
            OutgoingMessage::Err {
                id, job_id, code, ..
            } => {
                assert_eq!(id, 1);
                assert_eq!(job_id, "job-bad-io");
                assert_eq!(code, "invalid_request");
            }
            other => panic!("expected Err, got {:?}", other),
        }

        // 2. Pre-start cancellation preserves pending.job_id.
        disp.dispatch(
            2,
            "transcode".to_string(),
            "job-precancel".to_string(),
            "s2".to_string(),
            vec![],
            SlabRange::default(),
            None,
            vec![],
        );
        let p2 = disp.take_job().expect("p2");
        disp.cancel_job(2);
        execute_job_common(
            p2,
            None,
            &child_writer,
            |_, _, _, _, _, _| unreachable!("must short-circuit on pre-start cancel"),
            |rid, sk, _| disp.finish_job(rid, sk),
        );
        match recv_frame(&mut host_sock) {
            OutgoingMessage::Done {
                id,
                job_id,
                canceled,
                ..
            } => {
                assert_eq!(id, 2);
                assert_eq!(job_id, "job-precancel");
                assert!(canceled);
            }
            other => panic!("expected Done(canceled=true), got {:?}", other),
        }

        // 3. Cancel flag is snapshotted BEFORE finish_fn allows next dispatch to reset CancelState.
        disp.dispatch(
            3,
            "transcode".to_string(),
            "job-race".to_string(),
            "s3".to_string(),
            vec![],
            SlabRange::default(),
            None,
            vec![],
        );
        let p3 = disp.take_job().expect("p3");
        execute_job_common(
            p3,
            None,
            &child_writer,
            |_, _, _, _, _, cancel| {
                // Cancel happens during execution, handler returns ok=false/canceled=false
                // (relying on cancel.is_canceled()).
                cancel.set_canceled(true);
                (String::new(), JobResult::error("interrupted", false, "eof"), None)
            },
            |rid, sk, _| {
                disp.finish_job(rid, sk);
                // Immediately dispatch next job before emit_job_outcome runs:
                // this resets the shared SingleSlotDispatcher CancelState to false!
                assert_eq!(
                    disp.dispatch(
                        4,
                        "transcode".to_string(),
                        "job-next".to_string(),
                        "s4".to_string(),
                        vec![],
                        SlabRange::default(),
                        None,
                        vec![],
                    ),
                    DispatchOutcome::Dispatched
                );
            },
        );
        match recv_frame(&mut host_sock) {
            OutgoingMessage::Done {
                id,
                job_id,
                canceled,
                ..
            } => {
                assert_eq!(id, 3);
                assert_eq!(job_id, "job-race");
                assert!(
                    canceled,
                    "cancel state must be snapshotted before finish_fn resets shared CancelState"
                );
            }
            other => panic!("expected Done(canceled=true), got {:?}", other),
        }
    }

    #[test]
    fn ctrl_loop_invokes_on_idle_while_socket_is_quiet_and_removes_queued_on_spawn_fail() {
        use std::io::Write;
        use std::sync::atomic::{AtomicUsize, Ordering};

        let disp = ConcurrentDispatcher::new(1);
        assert_eq!(
            disp.dispatch(
                50,
                "probe".to_string(),
                "j50".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                None,
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        assert_eq!(disp.active_count(), 1);
        assert!(disp.remove_queued(50));
        assert_eq!(disp.active_count(), 0);
        assert!(!disp.remove_queued(50));

        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_read = child_sock.try_clone().expect("clone child_sock");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let idle_hits = Arc::new(AtomicUsize::new(0));
        let idle_hits_bg = Arc::clone(&idle_hits);
        let reader_thread = thread::spawn(move || {
            let mut cr = CtrlReader::new(child_read);
            run_ctrl_loop(
                "test-helper",
                &mut cr,
                &child_writer,
                Some(Duration::from_millis(20)),
                || {
                    idle_hits_bg.fetch_add(1, Ordering::SeqCst);
                },
                |_, _, _, _, _, _, _, _| DispatchOutcome::Dispatched,
                |_, _, _, _| {},
                |_| {},
                || {},
                || false,
            );
        });

        thread::sleep(Duration::from_millis(75));
        assert!(
            idle_hits.load(Ordering::SeqCst) >= 1,
            "on_idle should fire while control socket is idle"
        );

        let bytes = serde_json::to_vec(&serde_json::json!({"op": "shutdown"})).unwrap();
        let mut frame = Vec::with_capacity(4 + bytes.len());
        frame.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
        frame.extend_from_slice(&bytes);
        host_sock.write_all(&frame).unwrap();
        host_sock.flush().unwrap();
        reader_thread.join().expect("ctrl loop join");
    }

    #[test]
    fn execute_job_common_catches_panic_emits_err_and_keeps_worker_alive() {
        use std::io::Read;

        let recv_frame = |sock: &mut UnixStream| -> OutgoingMessage {
            let mut hdr = [0u8; 4];
            sock.read_exact(&mut hdr).expect("read reply len");
            let len = u32::from_be_bytes(hdr) as usize;
            let mut buf = vec![0u8; len];
            sock.read_exact(&mut buf).expect("read reply payload");
            serde_json::from_slice(&buf).expect("parse OutgoingMessage")
        };

        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let disp = Arc::new(ConcurrentDispatcher::new(1));

        let worker_disp = Arc::clone(&disp);
        let worker_cw = Arc::clone(&child_writer);
        let worker = thread::spawn(move || {
            while let Some(pending) = worker_disp.take_job() {
                execute_job_common(
                    pending,
                    None,
                    &worker_cw,
                    |kind, _, _, _, _, _| {
                        if kind == "panic_job" {
                            panic!("simulated parser panic");
                        }
                        ("ok-job".to_string(), JobResult::success(1), None)
                    },
                    |rid, _, _| worker_disp.finish_job(rid),
                );
            }
        });

        // 1. Dispatch a panicking job; worker must catch it, release the slot, and emit OpErr.
        assert_eq!(
            disp.dispatch(
                100,
                "panic_job".to_string(),
                "j-panic".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                None,
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        match recv_frame(&mut host_sock) {
            OutgoingMessage::Err {
                id,
                job_id,
                code,
                message,
                fallback_ok,
            } => {
                assert_eq!(id, 100);
                assert_eq!(job_id, "j-panic");
                assert_eq!(code, "worker_panic");
                assert!(message.contains("simulated parser panic"));
                assert!(fallback_ok);
            }
            other => panic!("expected Err(worker_panic), got {:?}", other),
        }
        assert_eq!(disp.active_count(), 0, "panicking job must release concurrency slot");

        // 2. Dispatch a follow-up job to prove the SAME worker thread survived and stays healthy.
        assert_eq!(
            disp.dispatch(
                101,
                "healthy_job".to_string(),
                "j-healthy".to_string(),
                String::new(),
                vec![],
                SlabRange::default(),
                None,
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        match recv_frame(&mut host_sock) {
            OutgoingMessage::Done {
                id,
                job_id,
                canceled,
                frames,
                ..
            } => {
                assert_eq!(id, 101);
                assert_eq!(job_id, "ok-job");
                assert!(!canceled);
                assert_eq!(frames, 1);
            }
            other => panic!("expected Done for follow-up job, got {:?}", other),
        }

        disp.trigger_shutdown(None);
        worker.join().expect("worker thread must exit cleanly");
    }

    #[test]
    fn single_slot_seek_job_rejects_out_of_order_seek_epochs() {
        let disp = SingleSlotDispatcher::new();
        assert_eq!(
            disp.dispatch(
                11,
                "transcode".to_string(),
                "j11".to_string(),
                "movie-epoch".to_string(),
                vec![],
                SlabRange::default(),
                raw_spec(r#"{"job_id":"j11","stream_key":"movie-epoch"}"#),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j11 = disp.take_job().expect("job 11");
        assert!(disp.seek_job(
            11,
            vec![],
            raw_spec(r#"{"start_ms":8000,"start_seg":2,"seek_epoch":4}"#),
            vec![],
        ));
        assert!(!disp.seek_job(
            11,
            vec![],
            raw_spec(r#"{"start_ms":4000,"start_seg":1,"seek_epoch":3}"#),
            vec![],
        ));
        let req = j11.cancel.take_seek().expect("epoch 4 preserved");
        assert_eq!(req.spec.seek_epoch, 4);
        assert_eq!(req.spec.start_ms, 8000);
        disp.finish_job(j11.id, &j11.stream_key);
    }

    #[test]
    fn single_slot_panic_is_never_masked_by_cancel_and_triggers_clean_shutdown() {
        use std::io::Read;

        let recv_frame = |sock: &mut UnixStream| -> OutgoingMessage {
            let mut hdr = [0u8; 4];
            sock.read_exact(&mut hdr).expect("read reply len");
            let len = u32::from_be_bytes(hdr) as usize;
            let mut buf = vec![0u8; len];
            sock.read_exact(&mut buf).expect("read reply payload");
            serde_json::from_slice(&buf).expect("parse OutgoingMessage")
        };

        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let disp = Arc::new(SingleSlotDispatcher::new());

        let worker_disp = Arc::clone(&disp);
        let worker_cw = Arc::clone(&child_writer);
        let worker = thread::spawn(move || {
            while let Some(pending) = worker_disp.take_job() {
                let panicked = execute_job_common(
                    pending,
                    None,
                    &worker_cw,
                    |_, _, _, _, _, cancel| {
                        // Simulate concurrent cancel right before unwinding.
                        cancel.set_canceled(true);
                        panic!("hw state invariant broken");
                    },
                    |rid, sk, panicked| {
                        worker_disp.finish_job(rid, sk);
                        if panicked {
                            worker_disp.mark_shutdown();
                        }
                    },
                );
                if panicked {
                    worker_disp.trigger_shutdown(Some(&worker_cw));
                    break;
                }
            }
        });

        assert_eq!(
            disp.dispatch(
                200,
                "transcode".to_string(),
                "j-hw-panic".to_string(),
                "hw-stream".to_string(),
                vec![],
                SlabRange::default(),
                None,
                vec![],
            ),
            DispatchOutcome::Dispatched
        );

        match recv_frame(&mut host_sock) {
            OutgoingMessage::Err {
                id,
                job_id,
                code,
                message,
                fallback_ok,
            } => {
                assert_eq!(id, 200);
                assert_eq!(job_id, "j-hw-panic");
                assert_eq!(
                    code, "worker_panic",
                    "concurrent cancel must never mask worker_panic"
                );
                assert!(message.contains("hw state invariant broken"));
                assert!(fallback_ok);
            }
            other => panic!("expected Err(worker_panic), got {:?}", other),
        }

        worker.join().expect("single-slot worker must exit after panic");
        assert!(disp.is_shutdown(), "SingleSlotDispatcher must shut down after panic");
        assert_eq!(
            disp.dispatch(
                201,
                "transcode".to_string(),
                "j-after-panic".to_string(),
                "hw-stream".to_string(),
                vec![],
                SlabRange::default(),
                None,
                vec![],
            ),
            DispatchOutcome::Shutdown
        );
    }
}
