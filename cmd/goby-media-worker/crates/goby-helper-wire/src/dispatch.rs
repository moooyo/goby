use std::collections::{HashMap, VecDeque};
use std::fs::File;
use std::os::unix::io::{FromRawFd, RawFd};
use std::os::unix::net::UnixStream;
use std::process::ExitCode;
use std::sync::mpsc;
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use crate::cancel::CancelState;
use crate::wire::{
    read_ctrl_message, HelloPayload, IncomingMessage, JobResult, OutgoingMessage,
    SocketControlWriter, WireError,
};

/// Inherited anonymous AF_UNIX control socket passed by the Go host on fd 3.
pub const CONTROL_FD: RawFd = 3;

/// Default idle TTL (seconds) before the single worker thread evicts pinned
/// VRAM and session caches while keeping the lightweight device context warm.
/// Overridable via `GOBY_HELPER_IDLE_VRAM_TTL_SECS` (0 disables idle eviction).
pub const DEFAULT_IDLE_VRAM_TTL_SECS: u64 = 60;

pub fn resolve_idle_vram_ttl() -> Duration {
    match std::env::var("GOBY_HELPER_IDLE_VRAM_TTL_SECS") {
        Ok(raw) => match raw.trim().parse::<u64>() {
            Ok(secs) => Duration::from_secs(secs),
            Err(_) => Duration::from_secs(DEFAULT_IDLE_VRAM_TTL_SECS),
        },
        Err(_) => Duration::from_secs(DEFAULT_IDLE_VRAM_TTL_SECS),
    }
}

fn extract_stream_key(spec: &serde_json::Value) -> String {
    spec.get("stream_key")
        .and_then(|v| v.as_str())
        .map(str::trim)
        .unwrap_or("")
        .to_string()
}

fn extract_job_id(spec: &serde_json::Value) -> String {
    spec.get("job_id")
        .and_then(|v| v.as_str())
        .map(str::trim)
        .unwrap_or("")
        .to_string()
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
    pub stream_key: String,
    pub fds: Vec<String>,
    pub spec: serde_json::Value,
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

    pub fn dispatch(
        &self,
        id: u64,
        kind: String,
        fds: Vec<String>,
        spec: serde_json::Value,
        files: Vec<File>,
    ) -> DispatchOutcome {
        let stream_key = extract_stream_key(&spec);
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
        cancel.set_active_job_id(id);
        g.active_job_id = id;
        g.busy = true;
        g.pending = Some(PendingJob {
            id,
            kind,
            stream_key,
            fds,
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

    pub fn is_shutdown(&self) -> bool {
        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.shutdown
    }

    pub fn trigger_shutdown(&self, ctrl_writer: Option<&SocketControlWriter>) {
        {
            let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
            g.shutdown = true;
            g.cancel.set_shutdown(true);
            g.cancel.set_canceled(true);
            self.work_ready.notify_one();
        }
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
        g.busy = false;
        if !stream_key.is_empty() {
            g.last_stream_key = stream_key.to_string();
        }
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
    };
    ctrl_writer.write_message(&ready)
}

pub fn emit_job_done(
    ctrl_writer: &SocketControlWriter,
    id: u64,
    job_id: &str,
    canceled: bool,
    encode_ms: i64,
    frames: i64,
    result: Option<serde_json::Value>,
) {
    let msg = OutgoingMessage::Done {
        id,
        job_id: job_id.to_string(),
        canceled,
        encode_ms,
        frames,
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

/// Worker-thread job handler implemented by each specialized helper binary.
/// Constructed inside the single worker thread so `!Send` state (such as GPU
/// device/filter caches) stays strictly thread-affine.
pub trait HelperHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: serde_json::Value,
        in_file: Option<File>,
        out_file: Option<File>,
        arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>);

    fn on_idle(&mut self) {}

    fn after_job(&mut self, _idle_ttl: Duration) {}
}

fn execute_pending<H: HelperHandler>(
    pending: PendingJob,
    handler: &mut H,
    idle_ttl: Duration,
    dispatcher: &SingleSlotDispatcher,
    ctrl_writer: &Arc<SocketControlWriter>,
) {
    let cancel = &pending.cancel;
    let t0 = Instant::now();
    let req_id = pending.id;
    let stream_key = pending.stream_key;

    let (in_file, out_file, arena_file) = match split_job_fds(pending.fds, pending.files) {
        Ok(triple) => triple,
        Err(msg) => {
            dispatcher.finish_job(req_id, &stream_key);
            emit_job_error(ctrl_writer, req_id, "", "invalid_request", &msg, false);
            return;
        }
    };

    if cancel.is_canceled_or_shutdown() {
        drop(in_file);
        drop(out_file);
        drop(arena_file);
        handler.after_job(idle_ttl);
        dispatcher.finish_job(req_id, &stream_key);
        emit_job_done(
            ctrl_writer,
            req_id,
            "",
            true,
            t0.elapsed().as_millis() as i64,
            0,
            None,
        );
        return;
    }

    let (job_id, res, result_json) =
        handler.execute(&pending.kind, pending.spec, in_file, out_file, arena_file, cancel);

    // Run post-job maintenance and mark the slot idle BEFORE emitting OpDone/OpErr
    // so the Go host never races a back-to-back seek into `busy: worker slot busy`.
    handler.after_job(idle_ttl);
    dispatcher.finish_job(req_id, &stream_key);

    let elapsed_ms = t0.elapsed().as_millis() as i64;
    if res.canceled || cancel.is_canceled() {
        emit_job_done(
            ctrl_writer,
            req_id,
            &job_id,
            true,
            elapsed_ms,
            res.frames,
            None,
        );
    } else if res.ok {
        emit_job_done(
            ctrl_writer,
            req_id,
            &job_id,
            false,
            elapsed_ms,
            res.frames,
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
        emit_job_error(
            ctrl_writer,
            req_id,
            &job_id,
            code,
            msg,
            res.fallback_ok,
        );
    }
}

fn ctrl_reader_main(
    bin_name: &str,
    mut ctrl_read: UnixStream,
    ctrl_writer: Arc<SocketControlWriter>,
    dispatcher: Arc<SingleSlotDispatcher>,
) {
    loop {
        let (msg, files) = match read_ctrl_message(&mut ctrl_read) {
            Ok(Some(m)) => m,
            Ok(None) => {
                dispatcher.trigger_shutdown(Some(&ctrl_writer));
                break;
            }
            Err(e) => {
                if !dispatcher.is_shutdown() {
                    eprintln!("{}: ctrl socket read error: {}", bin_name, e);
                }
                dispatcher.trigger_shutdown(Some(&ctrl_writer));
                break;
            }
        };

        match msg {
            IncomingMessage::Ping => {
                drop(files);
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Cancel { id } => {
                drop(files);
                dispatcher.cancel_job(id);
            }
            IncomingMessage::Run {
                id,
                kind,
                fds,
                spec,
            } => {
                let job_id = extract_job_id(&spec);
                match dispatcher.dispatch(id, kind, fds, spec, files) {
                    DispatchOutcome::Dispatched => {}
                    DispatchOutcome::Busy => {
                        emit_job_error(
                            &ctrl_writer,
                            id,
                            &job_id,
                            "busy",
                            "worker slot busy",
                            true,
                        );
                    }
                    DispatchOutcome::Shutdown => {
                        return;
                    }
                }
            }
            IncomingMessage::Shutdown => {
                drop(files);
                dispatcher.trigger_shutdown(Some(&ctrl_writer));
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

/// Runs the standard resident helper control loop over inherited fd 3:
/// 1. Waits synchronously for `Hello` (handling pre-hello `Ping`/`Shutdown`).
/// 2. Spawns the single dedicated worker thread (`1 Process = 1 Session`),
///    constructs the binary's `HelperHandler`, and emits `Ready`.
/// 3. Drives the non-blocking control reader on the main thread until EOF or `Shutdown`.
pub fn run_helper_main<H, F>(bin_name: &'static str, init_handler: F) -> ExitCode
where
    H: HelperHandler,
    F: FnOnce(HelloPayload) -> (H, ReadyInfo) + Send + 'static,
{
    let ctrl_stream = unsafe { UnixStream::from_raw_fd(CONTROL_FD) };
    let mut ctrl_read = match ctrl_stream.try_clone() {
        Ok(s) => s,
        Err(e) => {
            eprintln!(
                "{}: failed to clone inherited ctrl socket fd 3: {}",
                bin_name, e
            );
            return ExitCode::FAILURE;
        }
    };
    let ctrl_writer = Arc::new(SocketControlWriter::new(ctrl_stream));

    // Phase 1: Wait synchronously on control socket for Hello.
    let hello = loop {
        let (msg, _files) = match read_ctrl_message(&mut ctrl_read) {
            Ok(Some(m)) => m,
            Ok(None) | Err(_) => return ExitCode::SUCCESS,
        };
        match msg {
            IncomingMessage::Ping => {
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Shutdown => return ExitCode::SUCCESS,
            IncomingMessage::Hello(hello) => break hello,
            other => {
                eprintln!(
                    "{}: ignoring pre-hello ctrl message: {:?}",
                    bin_name, other
                );
            }
        }
    };

    // Phase 2: Spawn the single worker thread (`1 Process = 1 Session`), then
    // drive the non-blocking control reader on the main thread.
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
                while let Some(pending) = disp.take_job_with_idle_eviction(idle_ttl, || {
                    handler.on_idle();
                }) {
                    execute_pending(pending, &mut handler, idle_ttl, &disp, &cw);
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

    ctrl_reader_main(
        bin_name,
        ctrl_read,
        Arc::clone(&ctrl_writer),
        Arc::clone(&dispatcher),
    );
    dispatcher.trigger_shutdown(Some(&ctrl_writer));
    let _ = worker.join();
    ExitCode::SUCCESS
}

/// Pure function signature for stateless CPU jobs that can execute concurrently
/// on any worker thread inside `goby-cpu-worker`.
pub type StatelessJobFn = fn(
    &str,
    serde_json::Value,
    Option<File>,
    Option<File>,
    Option<File>,
    &Arc<CancelState>,
) -> (String, JobResult, Option<serde_json::Value>);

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

    pub fn dispatch(
        &self,
        id: u64,
        kind: String,
        fds: Vec<String>,
        spec: serde_json::Value,
        files: Vec<File>,
    ) -> DispatchOutcome {
        let stream_key = extract_stream_key(&spec);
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
            stream_key,
            fds,
            spec,
            files,
            cancel,
        });
        self.work_ready.notify_one();
        DispatchOutcome::Dispatched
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

fn execute_stateless_pending(
    pending: PendingJob,
    run_stateless: StatelessJobFn,
    dispatcher: &ConcurrentDispatcher,
    ctrl_writer: &Arc<SocketControlWriter>,
) {
    let cancel = &pending.cancel;
    let t0 = Instant::now();
    let req_id = pending.id;

    let (in_file, out_file, arena_file) = match split_job_fds(pending.fds, pending.files) {
        Ok(triple) => triple,
        Err(msg) => {
            dispatcher.finish_job(req_id);
            emit_job_error(ctrl_writer, req_id, "", "invalid_request", &msg, false);
            return;
        }
    };

    if cancel.is_canceled_or_shutdown() {
        drop(in_file);
        drop(out_file);
        drop(arena_file);
        dispatcher.finish_job(req_id);
        emit_job_done(
            ctrl_writer,
            req_id,
            "",
            true,
            t0.elapsed().as_millis() as i64,
            0,
            None,
        );
        return;
    }

    let (job_id, res, result_json) =
        run_stateless(&pending.kind, pending.spec, in_file, out_file, arena_file, cancel);

    dispatcher.finish_job(req_id);

    let elapsed_ms = t0.elapsed().as_millis() as i64;
    if res.canceled || cancel.is_canceled() {
        emit_job_done(ctrl_writer, req_id, &job_id, true, elapsed_ms, res.frames, None);
    } else if res.ok {
        emit_job_done(
            ctrl_writer,
            req_id,
            &job_id,
            false,
            elapsed_ms,
            res.frames,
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
        emit_job_error(ctrl_writer, req_id, &job_id, code, msg, res.fallback_ok);
    }
}

/// Runs the `goby-cpu-worker` control loop supporting BOTH:
/// - `max_concurrent_jobs == 1`: single-slot stateful execution (preserving warm
///   `AudioSessionCache` across consecutive `audio_cmaf` seeks).
/// - `max_concurrent_jobs > 1`: bounded concurrent thread pool for stateless CPU
///   jobs (`probe`, `analyze_video`, `build_bif`, `detect_markers`, `extract_subs`,
///   `resize_image`, `subset_font`), while routing stateful `transcode` jobs onto
///   the dedicated single-slot audio worker thread.
pub fn run_cpu_helper_main<H, F>(
    bin_name: &'static str,
    init_stateful: F,
    run_stateless: StatelessJobFn,
) -> ExitCode
where
    H: HelperHandler,
    F: FnOnce(HelloPayload) -> (H, ReadyInfo) + Send + 'static,
{
    let ctrl_stream = unsafe { UnixStream::from_raw_fd(CONTROL_FD) };
    let mut ctrl_read = match ctrl_stream.try_clone() {
        Ok(s) => s,
        Err(e) => {
            eprintln!(
                "{}: failed to clone inherited ctrl socket fd 3: {}",
                bin_name, e
            );
            return ExitCode::FAILURE;
        }
    };
    let ctrl_writer = Arc::new(SocketControlWriter::new(ctrl_stream));

    let hello = loop {
        let (msg, _files) = match read_ctrl_message(&mut ctrl_read) {
            Ok(Some(m)) => m,
            Ok(None) | Err(_) => return ExitCode::SUCCESS,
        };
        match msg {
            IncomingMessage::Ping => {
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Shutdown => return ExitCode::SUCCESS,
            IncomingMessage::Hello(hello) => break hello,
            other => {
                eprintln!(
                    "{}: ignoring pre-hello ctrl message: {:?}",
                    bin_name, other
                );
            }
        }
    };

    let requested_concurrency = hello.max_concurrent_jobs.clamp(1, 16) as usize;
    let stateful_disp = Arc::new(SingleSlotDispatcher::new());
    let (ready_tx, ready_rx) = mpsc::sync_channel(1);
    let stateful_worker = {
        let disp = Arc::clone(&stateful_disp);
        let cw = Arc::clone(&ctrl_writer);
        match thread::Builder::new()
            .name("cpu-audio".to_string())
            .spawn(move || {
                let (mut handler, mut ready_info) = init_stateful(hello);
                ready_info.max_concurrent_jobs = requested_concurrency as u32;
                let ready_res = emit_ready(&cw, ready_info);
                let ready_ok = ready_res.is_ok();
                let _ = ready_tx.send(ready_res);
                if !ready_ok {
                    return;
                }
                let idle_ttl = resolve_idle_vram_ttl();
                while let Some(pending) = disp.take_job_with_idle_eviction(idle_ttl, || {
                    handler.on_idle();
                }) {
                    execute_pending(pending, &mut handler, idle_ttl, &disp, &cw);
                }
                drop(handler);
            }) {
            Ok(h) => h,
            Err(e) => {
                eprintln!("{}: failed to start stateful worker thread: {}", bin_name, e);
                return ExitCode::FAILURE;
            }
        }
    };

    match ready_rx.recv() {
        Ok(Ok(())) => {}
        _ => {
            stateful_disp.trigger_shutdown(Some(&ctrl_writer));
            let _ = stateful_worker.join();
            return ExitCode::FAILURE;
        }
    }

    if requested_concurrency <= 1 {
        ctrl_reader_main(
            bin_name,
            ctrl_read,
            Arc::clone(&ctrl_writer),
            Arc::clone(&stateful_disp),
        );
        stateful_disp.trigger_shutdown(Some(&ctrl_writer));
        let _ = stateful_worker.join();
        return ExitCode::SUCCESS;
    }

    let stateless_disp = Arc::new(ConcurrentDispatcher::new(requested_concurrency));
    let mut stateless_workers = Vec::with_capacity(requested_concurrency);
    for idx in 0..requested_concurrency {
        let disp = Arc::clone(&stateless_disp);
        let cw = Arc::clone(&ctrl_writer);
        if let Ok(handle) = thread::Builder::new()
            .name(format!("cpu-stateless-{}", idx))
            .spawn(move || {
                while let Some(pending) = disp.take_job() {
                    execute_stateless_pending(pending, run_stateless, &disp, &cw);
                }
            })
        {
            stateless_workers.push(handle);
        }
    }

    loop {
        let (msg, files) = match read_ctrl_message(&mut ctrl_read) {
            Ok(Some(m)) => m,
            Ok(None) => break,
            Err(e) => {
                if !stateless_disp.is_shutdown() {
                    eprintln!("{}: ctrl socket read error: {}", bin_name, e);
                }
                break;
            }
        };
        match msg {
            IncomingMessage::Ping => {
                drop(files);
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Cancel { id } => {
                drop(files);
                stateful_disp.cancel_job(id);
                stateless_disp.cancel_job(id);
            }
            IncomingMessage::Run {
                id,
                kind,
                fds,
                spec,
            } => {
                let job_id = extract_job_id(&spec);
                let outcome = if kind == "transcode" {
                    stateful_disp.dispatch(id, kind, fds, spec, files)
                } else {
                    stateless_disp.dispatch(id, kind, fds, spec, files)
                };
                match outcome {
                    DispatchOutcome::Dispatched => {}
                    DispatchOutcome::Busy => {
                        emit_job_error(
                            &ctrl_writer,
                            id,
                            &job_id,
                            "busy",
                            "worker slot busy",
                            true,
                        );
                    }
                    DispatchOutcome::Shutdown => break,
                }
            }
            IncomingMessage::Shutdown => {
                drop(files);
                break;
            }
            IncomingMessage::Hello(_) => {
                drop(files);
            }
        }
    }

    stateful_disp.trigger_shutdown(Some(&ctrl_writer));
    stateless_disp.trigger_shutdown(Some(&ctrl_writer));
    let _ = stateful_worker.join();
    for w in stateless_workers {
        let _ = w.join();
    }
    ExitCode::SUCCESS
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn dispatcher_reuses_cancel_state_and_ignores_stale_cancel() {
        let disp = SingleSlotDispatcher::new();

        assert_eq!(
            disp.dispatch(
                1,
                "transcode".to_string(),
                vec![],
                serde_json::json!({"stream_key": "movie-a"}),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j1 = disp.take_job().expect("job 1");
        assert_eq!(j1.id, 1);

        disp.cancel_job(1);
        assert!(j1.cancel.is_canceled());
        disp.finish_job(j1.id, &j1.stream_key);

        // Next job reuses the exact same Arc<CancelState> with canceled reset to false.
        let cancel_ptr = Arc::as_ptr(&j1.cancel);
        assert_eq!(
            disp.dispatch(
                2,
                "transcode".to_string(),
                vec![],
                serde_json::json!({"stream_key": "movie-b"}),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j2 = disp.take_job().expect("job 2");
        assert_eq!(j2.id, 2);
        assert_eq!(Arc::as_ptr(&j2.cancel), cancel_ptr);
        assert!(!j2.cancel.is_canceled());

        // A stale cancel for already-finished job 1 must NOT cancel active job 2.
        disp.cancel_job(1);
        assert!(!j2.cancel.is_canceled());

        // Shutdown cancels active job 2 cleanly.
        disp.trigger_shutdown(None);
        assert!(j2.cancel.is_shutdown());
        assert!(j2.cancel.is_canceled());
        disp.finish_job(j2.id, &j2.stream_key);
        assert!(disp.take_job().is_none());
    }

    #[test]
    fn dispatch_returns_immediately_when_busy_and_ctrl_reader_stays_non_blocking() {
        use std::io::{Read, Write};

        let disp = Arc::new(SingleSlotDispatcher::new());
        assert_eq!(
            disp.dispatch(
                1,
                "transcode".to_string(),
                vec![],
                serde_json::json!({"job_id": "j1", "stream_key": "movie-a"}),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j1 = disp.take_job().expect("slot job");
        assert_eq!(j1.id, 1);

        // Direct dispatch when the single slot is busy must return Busy immediately without blocking.
        assert_eq!(
            disp.dispatch(
                2,
                "transcode".to_string(),
                vec![],
                serde_json::json!({"job_id": "j2"}),
                vec![],
            ),
            DispatchOutcome::Busy
        );
        assert!(!j1.cancel.is_canceled());

        // Verify ctrl_reader_main emits an immediate busy error and still processes
        // Ping, Cancel, and Shutdown without blocking while the worker remains occupied.
        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_read = child_sock.try_clone().expect("clone child_sock");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let reader_disp = Arc::clone(&disp);
        let reader_writer = Arc::clone(&child_writer);
        let reader_thread = thread::spawn(move || {
            ctrl_reader_main("test-helper", child_read, reader_writer, reader_disp);
        });

        let send_frame = |sock: &mut UnixStream, raw: &serde_json::Value| {
            let bytes = serde_json::to_vec(raw).expect("serialize frame");
            sock.write_all(&(bytes.len() as u32).to_be_bytes())
                .expect("write frame len");
            sock.write_all(&bytes).expect("write frame payload");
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
        reader_thread.join().expect("ctrl_reader_main thread join");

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
                vec![],
                serde_json::json!({"stream_key": "movie-warm"}),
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

        // Wait long enough for idle TTL to trigger once (must not busy-loop).
        thread::sleep(Duration::from_millis(90));
        assert_eq!(evictions.load(Ordering::SeqCst), 1);

        // Verify affinity key was cleared on idle eviction.
        {
            let g = disp.state.lock().unwrap();
            assert!(g.last_stream_key.is_empty());
        }

        // Dispatch a follow-up job to confirm the slot remains healthy and responsive.
        assert_eq!(
            disp.dispatch(
                2,
                "transcode".to_string(),
                vec![],
                serde_json::json!({"stream_key": "movie-next"}),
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
            disp.dispatch(10, "probe".to_string(), vec![], serde_json::json!({}), vec![]),
            DispatchOutcome::Dispatched
        );
        assert_eq!(
            disp.dispatch(11, "resize_image".to_string(), vec![], serde_json::json!({}), vec![]),
            DispatchOutcome::Dispatched
        );
        assert_eq!(
            disp.dispatch(12, "subset_font".to_string(), vec![], serde_json::json!({}), vec![]),
            DispatchOutcome::Busy
        );

        let j10 = disp.take_job().expect("j10");
        let j11 = disp.take_job().expect("j11");
        assert_eq!(j10.id, 10);
        assert_eq!(j11.id, 11);

        // Canceling job 10 must not cancel job 11.
        disp.cancel_job(10);
        assert!(j10.cancel.is_canceled());
        assert!(!j11.cancel.is_canceled());

        disp.finish_job(10);
        assert_eq!(
            disp.dispatch(12, "subset_font".to_string(), vec![], serde_json::json!({}), vec![]),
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
}
