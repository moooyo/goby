mod audio;
mod av;
mod bif;
mod detect_markers;
mod extract_subs;
mod hw;
mod imaging;
mod mediaframe;
mod probe;
mod session;
mod video;
mod wire;

use std::collections::HashMap;
use std::fs::File;
use std::os::unix::io::{FromRawFd, RawFd};
use std::os::unix::net::UnixStream;
use std::process::ExitCode;
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use crate::av::{ffi, ignore_sigpipe, libav_version_string, CancelState};
use crate::hw::{PersistentHwState, SharedHwDevice};
use crate::wire::{
    parse_transcode_spec, read_ctrl_message, IncomingMessage, JobResult, OutgoingMessage,
    SocketControlWriter,
};

/// Inherited anonymous AF_UNIX SOCK_STREAM control socket passed by the Go host on fd 3.
const CONTROL_FD: RawFd = 3;

/// Hard upper bound on concurrent shared-GPU sessions hosted inside a single
/// resident `goby-gpu-helper` process.
const MAX_CONCURRENT_SESSIONS: usize = 8;

/// Default idle TTL (seconds) before a worker thread evicts pinned VRAM caches
/// (`cached_stream`, `cached_vgraph`, `cached_dec_hw_frames`) while keeping the
/// lightweight `AVHWDeviceContext` warm. Overridable via
/// `GOBY_HELPER_IDLE_VRAM_TTL_SECS` (0 disables idle eviction).
const DEFAULT_IDLE_VRAM_TTL_SECS: u64 = 60;

fn resolve_idle_vram_ttl() -> Duration {
    match std::env::var("GOBY_HELPER_IDLE_VRAM_TTL_SECS") {
        Ok(raw) => match raw.trim().parse::<u64>() {
            Ok(secs) => Duration::from_secs(secs),
            Err(_) => Duration::from_secs(DEFAULT_IDLE_VRAM_TTL_SECS),
        },
        Err(_) => Duration::from_secs(DEFAULT_IDLE_VRAM_TTL_SECS),
    }
}

fn resolve_max_sessions(requested: u32) -> usize {
    let req = requested as usize;
    if req == 0 {
        1
    } else {
        req.clamp(1, MAX_CONCURRENT_SESSIONS)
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
enum DispatchOutcome {
    Dispatched,
    Busy,
    Shutdown,
}

struct PendingJob {
    id: u64,
    kind: String,
    stream_key: String,
    fds: Vec<String>,
    spec: serde_json::Value,
    files: Vec<File>,
    cancel: Arc<CancelState>,
}

struct WorkerSlotState {
    busy: bool,
    last_stream_key: String,
    last_used_seq: u64,
    pending: Option<PendingJob>,
    /// Persistent per-worker `CancelState` so cached `AvFormatInput` instances
    /// inside `CachedStreamSession` (whose libav `interrupt_callback` holds a
    /// raw pointer to this `CancelState`) remain valid and cleanly reset across
    /// consecutive jobs and seeks on this worker slot.
    cancel: Arc<CancelState>,
}

struct DispatcherState {
    shutdown: bool,
    use_seq: u64,
    slots: Vec<WorkerSlotState>,
    active_cancels: HashMap<u64, Arc<CancelState>>,
}

struct JobDispatcher {
    state: Mutex<DispatcherState>,
    work_ready: Condvar,
}

impl JobDispatcher {
    fn new(num_slots: usize) -> Self {
        let n = num_slots.max(1);
        let mut slots = Vec::with_capacity(n);
        for _ in 0..n {
            slots.push(WorkerSlotState {
                busy: false,
                last_stream_key: String::new(),
                last_used_seq: 0,
                pending: None,
                cancel: Arc::new(CancelState::new()),
            });
        }
        Self {
            state: Mutex::new(DispatcherState {
                shutdown: false,
                use_seq: 0,
                slots,
                active_cancels: HashMap::with_capacity(n),
            }),
            work_ready: Condvar::new(),
        }
    }

    fn pick_idle_slot(slots: &[WorkerSlotState], stream_key: &str) -> Option<usize> {
        // 1. Exact stream_key affinity hit (reuses warm CachedStreamSession).
        if !stream_key.is_empty() {
            if let Some((idx, _)) = slots
                .iter()
                .enumerate()
                .find(|(_, s)| !s.busy && s.pending.is_none() && s.last_stream_key == stream_key)
            {
                return Some(idx);
            }
        }
        // 2. Cold slot with no pinned stream session.
        if let Some((idx, _)) = slots
            .iter()
            .enumerate()
            .find(|(_, s)| !s.busy && s.pending.is_none() && s.last_stream_key.is_empty())
        {
            return Some(idx);
        }
        // 3. Least-recently-used idle slot.
        slots
            .iter()
            .enumerate()
            .filter(|(_, s)| !s.busy && s.pending.is_none())
            .min_by_key(|(_, s)| s.last_used_seq)
            .map(|(idx, _)| idx)
    }

    fn dispatch(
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
        let Some(slot_idx) = Self::pick_idle_slot(&g.slots, &stream_key) else {
            drop(files);
            return DispatchOutcome::Busy;
        };

        let slot_cancel = Arc::clone(&g.slots[slot_idx].cancel);
        slot_cancel.set_canceled(false);
        slot_cancel.set_active_job_id(id);
        g.active_cancels.insert(id, Arc::clone(&slot_cancel));
        let slot = &mut g.slots[slot_idx];
        slot.busy = true;
        slot.pending = Some(PendingJob {
            id,
            kind,
            stream_key,
            fds,
            spec,
            files,
            cancel: slot_cancel,
        });
        self.work_ready.notify_all();
        DispatchOutcome::Dispatched
    }

    fn cancel_job(&self, id: u64) {
        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if id == 0 {
            for s in &g.slots {
                s.cancel.set_canceled(true);
            }
        } else if let Some(c) = g.active_cancels.get(&id) {
            if c.active_job_id() == id {
                c.set_canceled(true);
            }
        }
    }

    fn is_shutdown(&self) -> bool {
        let g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.shutdown
    }

    fn trigger_shutdown(&self, ctrl_writer: Option<&SocketControlWriter>) {
        {
            let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
            g.shutdown = true;
            for s in &g.slots {
                s.cancel.set_shutdown(true);
                s.cancel.set_canceled(true);
            }
            self.work_ready.notify_all();
        }
        if let Some(w) = ctrl_writer {
            w.shutdown_both();
        }
    }

    #[cfg(test)]
    fn take_job(&self, slot_idx: usize) -> Option<PendingJob> {
        self.take_job_with_idle_eviction(slot_idx, Duration::ZERO, || {})
    }

    /// Waits for the next job assigned to `slot_idx`. When `idle_ttl` is non-zero
    /// and the slot remains idle past `idle_ttl`, drops the dispatcher lock and
    /// invokes `on_idle` once to evict pinned GPU surfaces while keeping the
    /// underlying `AVHWDeviceContext` warm.
    fn take_job_with_idle_eviction<F: FnMut()>(
        &self,
        slot_idx: usize,
        idle_ttl: Duration,
        mut on_idle: F,
    ) -> Option<PendingJob> {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        let idle_since = Instant::now();
        let mut evicted_for_current_idle = false;
        loop {
            if let Some(job) = g.slots[slot_idx].pending.take() {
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
                if !g.slots[slot_idx].busy && g.slots[slot_idx].pending.is_none() {
                    g.slots[slot_idx].last_stream_key.clear();
                }
                continue;
            }
            let rem = idle_ttl - elapsed;
            let (next_g, wait_res) = self
                .work_ready
                .wait_timeout(g, rem)
                .unwrap_or_else(|e| e.into_inner());
            g = next_g;
            if wait_res.timed_out() && g.slots[slot_idx].pending.is_none() && !g.shutdown {
                drop(g);
                on_idle();
                evicted_for_current_idle = true;
                g = self.state.lock().unwrap_or_else(|e| e.into_inner());
                if !g.slots[slot_idx].busy && g.slots[slot_idx].pending.is_none() {
                    g.slots[slot_idx].last_stream_key.clear();
                }
            }
        }
    }

    fn finish_job(&self, slot_idx: usize, job_id: u64, stream_key: &str) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.active_cancels.remove(&job_id);
        g.use_seq = g.use_seq.saturating_add(1);
        let seq = g.use_seq;
        let slot = &mut g.slots[slot_idx];
        slot.cancel.set_active_job_id(0);
        slot.busy = false;
        if !stream_key.is_empty() {
            slot.last_stream_key = stream_key.to_string();
        }
        slot.last_used_seq = seq;
    }
}

fn emit_ready(
    ctrl_writer: &SocketControlWriter,
    hw: &SharedHwDevice,
    max_concurrent_jobs: usize,
) -> Result<(), wire::WireError> {
    let ready = OutgoingMessage::Ready {
        pid: std::process::id(),
        hw_backend: hw.hw_backend.clone(),
        hw_device: hw.hw_device.clone(),
        hw_context_warm: hw.hw_context_warm,
        libav_version: libav_version_string(),
        supported_jobs: vec![
            "transcode".to_string(),
            "probe".to_string(),
            "extract_subs".to_string(),
            "build_bif".to_string(),
            "resize_image".to_string(),
            "detect_markers".to_string(),
        ],
        max_concurrent_jobs: max_concurrent_jobs as u32,
    };
    ctrl_writer.write_message(&ready)
}

fn emit_job_done(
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

fn emit_job_error(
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

fn execute_job(
    pending: PendingJob,
    hw: &PersistentHwState,
    ctrl_writer: &Arc<SocketControlWriter>,
) {
    let cancel = &pending.cancel;
    let t0 = Instant::now();
    let req_id = pending.id;

    if pending.fds.len() != pending.files.len() {
        let msg = format!(
            "fd role count ({}) does not match received SCM_RIGHTS fd count ({})",
            pending.fds.len(),
            pending.files.len()
        );
        drop(pending.files);
        emit_job_error(ctrl_writer, req_id, "", "invalid_request", &msg, false);
        return;
    }

    let mut in_file: Option<File> = None;
    let mut out_file: Option<File> = None;
    for (role, file) in pending.fds.into_iter().zip(pending.files.into_iter()) {
        match role.as_str() {
            "in" => {
                if in_file.is_some() {
                    drop(file);
                    drop(in_file);
                    drop(out_file);
                    emit_job_error(
                        ctrl_writer,
                        req_id,
                        "",
                        "invalid_request",
                        "duplicate 'in' fd role",
                        false,
                    );
                    return;
                }
                in_file = Some(file);
            }
            "out" => {
                if out_file.is_some() {
                    drop(file);
                    drop(in_file);
                    drop(out_file);
                    emit_job_error(
                        ctrl_writer,
                        req_id,
                        "",
                        "invalid_request",
                        "duplicate 'out' fd role",
                        false,
                    );
                    return;
                }
                out_file = Some(file);
            }
            other => {
                drop(file);
                drop(in_file);
                drop(out_file);
                emit_job_error(
                    ctrl_writer,
                    req_id,
                    "",
                    "invalid_request",
                    &format!("unknown fd role '{}'", other),
                    false,
                );
                return;
            }
        }
    }

    if cancel.is_canceled_or_shutdown() {
        drop(in_file);
        drop(out_file);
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

    let (job_id, res, result_json): (String, JobResult, Option<serde_json::Value>) =
        match pending.kind.as_str() {
            "transcode" => {
                let job = match parse_transcode_spec(pending.spec) {
                    Ok(j) => j,
                    Err(e) => {
                        drop(in_file);
                        drop(out_file);
                        emit_job_error(
                            ctrl_writer,
                            req_id,
                            "",
                            "invalid_request",
                            &format!("malformed transcode spec JSON: {}", e),
                            false,
                        );
                        return;
                    }
                };
                let Some(out_file) = out_file else {
                    drop(in_file);
                    emit_job_error(
                        ctrl_writer,
                        req_id,
                        &job.job_id,
                        "invalid_request",
                        "transcode job requires an attached 'out' fd",
                        false,
                    );
                    return;
                };
                let jid = job.job_id.clone();
                let r = match job.mode.as_str() {
                    "audio_cmaf" => audio::run_audio_cmaf(&job, in_file, out_file, cancel),
                    "window_cmaf" | "progressive" => {
                        video::run_window_cmaf(&job, hw, in_file, out_file, cancel)
                    }
                    other => {
                        drop(in_file);
                        drop(out_file);
                        JobResult::error("unsupported", true, format!("unsupported mode '{}'", other))
                    }
                };
                (jid, r, None)
            }
            "probe" => {
                drop(out_file);
                let spec: probe::ProbeSpec = match serde_json::from_value(pending.spec) {
                    Ok(s) => s,
                    Err(e) => {
                        drop(in_file);
                        emit_job_error(
                            ctrl_writer,
                            req_id,
                            "",
                            "invalid_request",
                            &format!("malformed probe spec JSON: {}", e),
                            false,
                        );
                        return;
                    }
                };
                let jid = spec.job_id.clone();
                let (r, val) = probe::run_probe(&spec, in_file, cancel);
                (jid, r, val)
            }
            "extract_subs" => {
                let spec = match extract_subs::parse_extract_subs_spec(pending.spec) {
                    Ok(s) => s,
                    Err(e) => {
                        drop(in_file);
                        drop(out_file);
                        emit_job_error(
                            ctrl_writer,
                            req_id,
                            "",
                            "invalid_request",
                            &format!("malformed extract_subs spec JSON: {}", e),
                            false,
                        );
                        return;
                    }
                };
                let Some(out_file) = out_file else {
                    drop(in_file);
                    emit_job_error(
                        ctrl_writer,
                        req_id,
                        &spec.job_id,
                        "invalid_request",
                        "extract_subs job requires an attached 'out' fd",
                        false,
                    );
                    return;
                };
                let jid = spec.job_id.clone();
                let r = extract_subs::run_extract_subs(&spec, in_file, out_file, cancel);
                (jid, r, None)
            }
            "build_bif" => {
                let spec = match bif::parse_build_bif_spec(pending.spec) {
                    Ok(s) => s,
                    Err(e) => {
                        drop(in_file);
                        drop(out_file);
                        emit_job_error(
                            ctrl_writer,
                            req_id,
                            "",
                            "invalid_request",
                            &format!("malformed build_bif spec JSON: {}", e),
                            false,
                        );
                        return;
                    }
                };
                let Some(out_file) = out_file else {
                    drop(in_file);
                    emit_job_error(
                        ctrl_writer,
                        req_id,
                        &spec.job_id,
                        "invalid_request",
                        "build_bif job requires an attached 'out' fd",
                        false,
                    );
                    return;
                };
                let jid = spec.job_id.clone();
                let r = bif::run_build_bif(&spec, in_file, out_file, cancel);
                (jid, r, None)
            }
            "resize_image" => {
                let spec = match imaging::parse_resize_image_spec(pending.spec) {
                    Ok(s) => s,
                    Err(e) => {
                        drop(in_file);
                        drop(out_file);
                        emit_job_error(
                            ctrl_writer,
                            req_id,
                            "",
                            "invalid_request",
                            &format!("malformed resize_image spec JSON: {}", e),
                            false,
                        );
                        return;
                    }
                };
                let Some(out_file) = out_file else {
                    drop(in_file);
                    emit_job_error(
                        ctrl_writer,
                        req_id,
                        &spec.job_id,
                        "invalid_request",
                        "resize_image job requires an attached 'out' fd",
                        false,
                    );
                    return;
                };
                let jid = spec.job_id.clone();
                let r = imaging::run_resize_image(&spec, in_file, out_file, cancel);
                (jid, r, None)
            }
            "detect_markers" => {
                drop(out_file);
                let spec = match detect_markers::parse_detect_markers_spec(pending.spec) {
                    Ok(s) => s,
                    Err(e) => {
                        drop(in_file);
                        emit_job_error(
                            ctrl_writer,
                            req_id,
                            "",
                            "invalid_request",
                            &format!("malformed detect_markers spec JSON: {}", e),
                            false,
                        );
                        return;
                    }
                };
                let jid = spec.job_id.clone();
                let (r, val) = detect_markers::run_detect_markers(&spec, in_file, cancel);
                (jid, r, val)
            }
            other => {
                drop(in_file);
                drop(out_file);
                emit_job_error(
                    ctrl_writer,
                    req_id,
                    "",
                    "unsupported",
                    &format!("unsupported job kind '{}'", other),
                    true,
                );
                return;
            }
        };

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

fn worker_main(
    slot_idx: usize,
    shared_hw: Arc<SharedHwDevice>,
    dispatcher: Arc<JobDispatcher>,
    ctrl_writer: Arc<SocketControlWriter>,
) {
    let hw = shared_hw.fork_worker_state();
    let idle_vram_ttl = resolve_idle_vram_ttl();
    while let Some(pending) =
        dispatcher.take_job_with_idle_eviction(slot_idx, idle_vram_ttl, || {
            hw.release_persistent_caches();
        })
    {
        let job_id = pending.id;
        let stream_key = pending.stream_key.clone();
        execute_job(pending, &hw, &ctrl_writer);
        dispatcher.finish_job(slot_idx, job_id, &stream_key);
    }
    drop(hw);
}

fn ctrl_reader_main(
    mut ctrl_read: UnixStream,
    ctrl_writer: Arc<SocketControlWriter>,
    dispatcher: Arc<JobDispatcher>,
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
                    eprintln!("goby-gpu-helper: ctrl socket read error: {}", e);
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
                            "all worker slots busy",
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
                eprintln!("goby-gpu-helper: ignoring unexpected post-hello Hello message");
            }
        }
    }
}

fn run_cli_subcommand_if_requested() -> Option<ExitCode> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    if args.is_empty() {
        return None;
    }
    let mut mode = "";
    let mut backend = String::new();
    let mut device = String::new();
    let mut cache_dir = String::new();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--probe-hw" => mode = "probe-hw",
            "--warmup" => mode = "warmup",
            "--backend" if i + 1 < args.len() => {
                i += 1;
                backend = args[i].clone();
            }
            "--device" if i + 1 < args.len() => {
                i += 1;
                device = args[i].clone();
            }
            "--cache-dir" if i + 1 < args.len() => {
                i += 1;
                cache_dir = args[i].clone();
            }
            _ => {}
        }
        i += 1;
    }
    match mode {
        "probe-hw" => {
            let out = hw::probe_hardware_matrix(&backend, &device);
            match serde_json::to_string(&out) {
                Ok(s) => {
                    println!("{}", s);
                    Some(ExitCode::SUCCESS)
                }
                Err(e) => {
                    eprintln!("goby-gpu-helper: serialize probe-hw output: {}", e);
                    Some(ExitCode::FAILURE)
                }
            }
        }
        "warmup" => {
            let warmed = hw::warmup_gpu_caches(&backend, &device, &cache_dir);
            println!("{{\"shaders_warmed\":{}}}", warmed);
            Some(ExitCode::SUCCESS)
        }
        _ => None,
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();
    unsafe {
        ffi::av_log_set_level(ffi::AV_LOG_WARNING as std::ffi::c_int);
    }

    if let Some(code) = run_cli_subcommand_if_requested() {
        return code;
    }

    // Inherit anonymous AF_UNIX SOCK_STREAM control socket from Go host on fd 3.
    let ctrl_stream = unsafe { UnixStream::from_raw_fd(CONTROL_FD) };
    let mut ctrl_read = match ctrl_stream.try_clone() {
        Ok(s) => s,
        Err(e) => {
            eprintln!("goby-gpu-helper: failed to clone inherited ctrl socket fd 3: {}", e);
            return ExitCode::FAILURE;
        }
    };
    let ctrl_writer = Arc::new(SocketControlWriter::new(ctrl_stream));

    // Phase 1: Wait synchronously on control socket for Hello.
    let (shared_hw, max_sessions) = loop {
        let (msg, _files) = match read_ctrl_message(&mut ctrl_read) {
            Ok(Some(m)) => m,
            Ok(None) | Err(_) => return ExitCode::SUCCESS,
        };
        match msg {
            IncomingMessage::Ping => {
                let _ = ctrl_writer.write_message(&OutgoingMessage::Pong);
            }
            IncomingMessage::Shutdown => return ExitCode::SUCCESS,
            IncomingMessage::Hello(hello) => {
                let sessions = resolve_max_sessions(hello.max_concurrent_jobs);
                let hw = Arc::new(SharedHwDevice::from_hello(&hello));
                if let Err(e) = emit_ready(&ctrl_writer, &hw, sessions) {
                    eprintln!("goby-gpu-helper: failed to emit Ready: {}", e);
                    return ExitCode::FAILURE;
                }
                break (hw, sessions);
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring pre-hello ctrl message: {:?}",
                    other
                );
            }
        }
    };

    // Phase 2: Spawn `max_sessions` worker threads sharing the warm GPU device
    // context, then drive the control socket reader on the main thread.
    let dispatcher = Arc::new(JobDispatcher::new(max_sessions));
    let mut workers = Vec::with_capacity(max_sessions);
    for slot_idx in 0..max_sessions {
        let hw = Arc::clone(&shared_hw);
        let disp = Arc::clone(&dispatcher);
        let cw = Arc::clone(&ctrl_writer);
        match thread::Builder::new()
            .name(format!("worker-{}", slot_idx))
            .spawn(move || worker_main(slot_idx, hw, disp, cw))
        {
            Ok(h) => workers.push(h),
            Err(e) => {
                eprintln!(
                    "goby-gpu-helper: failed to start worker thread {}: {}",
                    slot_idx, e
                );
                dispatcher.trigger_shutdown(Some(&ctrl_writer));
                for wh in workers {
                    let _ = wh.join();
                }
                drop(shared_hw);
                return ExitCode::FAILURE;
            }
        }
    }

    ctrl_reader_main(ctrl_read, Arc::clone(&ctrl_writer), Arc::clone(&dispatcher));
    dispatcher.trigger_shutdown(Some(&ctrl_writer));
    for wh in workers {
        let _ = wh.join();
    }
    drop(shared_hw);
    ExitCode::SUCCESS
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolve_max_sessions_clamps_bounds() {
        assert_eq!(resolve_max_sessions(0), 1);
        assert_eq!(resolve_max_sessions(1), 1);
        assert_eq!(resolve_max_sessions(4), 4);
        assert_eq!(resolve_max_sessions(8), 8);
        assert_eq!(resolve_max_sessions(99), MAX_CONCURRENT_SESSIONS);
    }

    #[test]
    fn dispatcher_routes_stream_affinity_and_isolates_per_job_cancel() {
        let disp = JobDispatcher::new(2);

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

        let j1 = disp.take_job(0).expect("slot 0 job");
        let j2 = disp.take_job(1).expect("slot 1 job");
        assert_eq!(j1.id, 1);
        assert_eq!(j2.id, 2);

        // Canceling job 1 must NOT cancel sibling job 2 running in the same process.
        disp.cancel_job(1);
        assert!(j1.cancel.is_canceled());
        assert!(!j2.cancel.is_canceled());

        disp.finish_job(0, j1.id, &j1.stream_key);
        disp.finish_job(1, j2.id, &j2.stream_key);

        // Next seek for "movie-b" must route straight back to slot 1 (warm session hit)
        // reusing the exact same per-slot Arc<CancelState> with canceled reset to false.
        let slot1_cancel_ptr = Arc::as_ptr(&j2.cancel);
        assert_eq!(
            disp.dispatch(
                3,
                "transcode".to_string(),
                vec![],
                serde_json::json!({"stream_key": "movie-b"}),
                vec![],
            ),
            DispatchOutcome::Dispatched
        );
        let j3 = disp.take_job(1).expect("slot 1 affinity hit for movie-b");
        assert_eq!(j3.id, 3);
        assert_eq!(Arc::as_ptr(&j3.cancel), slot1_cancel_ptr);
        assert!(!j3.cancel.is_canceled());
        // A stale cancel for already-finished job 1 must NOT cancel active job 3.
        disp.cancel_job(1);
        assert!(!j3.cancel.is_canceled());

        // Shutdown cancels active job 3 cleanly.
        disp.trigger_shutdown(None);
        assert!(j3.cancel.is_shutdown());
        assert!(j3.cancel.is_canceled());
        disp.finish_job(1, j3.id, &j3.stream_key);
        assert!(disp.take_job(0).is_none());
        assert!(disp.take_job(1).is_none());
    }

    #[test]
    fn dispatch_returns_immediately_when_busy_and_ctrl_reader_stays_non_blocking() {
        use std::io::{Read, Write};

        let disp = Arc::new(JobDispatcher::new(1));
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
        let j1 = disp.take_job(0).expect("slot 0 job");
        assert_eq!(j1.id, 1);

        // Direct dispatch when all slots are busy must return Busy immediately without blocking.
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
        // Ping, Cancel, and Shutdown without blocking while slot 0 remains occupied.
        let (mut host_sock, child_sock) = UnixStream::pair().expect("UnixStream::pair");
        let child_read = child_sock.try_clone().expect("clone child_sock");
        let child_writer = Arc::new(SocketControlWriter::new(child_sock));
        let reader_disp = Arc::clone(&disp);
        let reader_writer = Arc::clone(&child_writer);
        let reader_thread = thread::spawn(move || {
            ctrl_reader_main(child_read, reader_writer, reader_disp);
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
                message: "all worker slots busy".to_string(),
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
        disp.finish_job(0, j1.id, &j1.stream_key);
    }

    #[test]
    fn worker_idle_vram_ttl_evicts_caches_once_and_keeps_slot_usable() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        let disp = Arc::new(JobDispatcher::new(1));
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
        let j1 = disp.take_job(0).expect("slot 0 job");
        disp.finish_job(0, j1.id, &j1.stream_key);

        let evictions = Arc::new(AtomicUsize::new(0));
        let ev_clone = Arc::clone(&evictions);
        let disp_clone = Arc::clone(&disp);
        let worker = thread::spawn(move || {
            let job = disp_clone.take_job_with_idle_eviction(0, Duration::from_millis(25), || {
                ev_clone.fetch_add(1, Ordering::SeqCst);
            });
            job.map(|j| j.id)
        });

        // Wait long enough for idle TTL to trigger once (must not busy-loop).
        thread::sleep(Duration::from_millis(90));
        assert_eq!(evictions.load(Ordering::SeqCst), 1);

        // Verify slot affinity key was cleared on idle eviction.
        {
            let g = disp.state.lock().unwrap();
            assert!(g.slots[0].last_stream_key.is_empty());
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
        disp.finish_job(0, 2, "movie-next");
    }
}
