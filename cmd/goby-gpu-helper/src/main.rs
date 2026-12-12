mod audio;
mod av;
mod bif;
mod extract_subs;
mod hw;
mod imaging;
mod mediaframe;
mod probe;
mod session;
mod video;
mod wire;

use std::fs::File;
use std::os::unix::io::{FromRawFd, RawFd};
use std::os::unix::net::UnixStream;
use std::process::ExitCode;
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::Instant;

use crate::av::{ffi, ignore_sigpipe, libav_version_string, CancelState};
use crate::hw::PersistentHwState;
use crate::wire::{
    parse_transcode_spec, read_ctrl_message, IncomingMessage, JobResult, OutgoingMessage,
    SocketControlWriter,
};

/// Inherited anonymous AF_UNIX SOCK_STREAM control socket passed by the Go host on fd 3.
const CONTROL_FD: RawFd = 3;

struct PendingJob {
    id: u64,
    kind: String,
    fds: Vec<String>,
    spec: serde_json::Value,
    files: Vec<File>,
}

struct JobCoordState {
    job_running: bool,
    running_job_id: u64,
    pending_job: Option<PendingJob>,
}

struct JobCoordinator {
    state: Mutex<JobCoordState>,
    job_ready: Condvar,
    job_done: Condvar,
}

impl JobCoordinator {
    fn new() -> Self {
        Self {
            state: Mutex::new(JobCoordState {
                job_running: false,
                running_job_id: 0,
                pending_job: None,
            }),
            job_ready: Condvar::new(),
            job_done: Condvar::new(),
        }
    }

    fn notify_all(&self) {
        let _g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        self.job_ready.notify_all();
        self.job_done.notify_all();
    }
}

fn emit_ready(
    ctrl_writer: &SocketControlWriter,
    hw: &PersistentHwState,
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
        ],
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

fn trigger_shutdown(
    cancel: &CancelState,
    coord: &JobCoordinator,
    ctrl_writer: &SocketControlWriter,
) {
    cancel.set_shutdown(true);
    cancel.set_canceled(true);
    coord.notify_all();
    ctrl_writer.shutdown_both();
}

fn execute_job(
    pending: PendingJob,
    hw: &PersistentHwState,
    ctrl_writer: &Arc<SocketControlWriter>,
    cancel: &Arc<CancelState>,
) {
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

fn ctrl_reader_main(
    mut ctrl_read: UnixStream,
    ctrl_writer: Arc<SocketControlWriter>,
    cancel: Arc<CancelState>,
    coord: Arc<JobCoordinator>,
) {
    loop {
        let (msg, files) = match read_ctrl_message(&mut ctrl_read) {
            Ok(Some(m)) => m,
            Ok(None) => {
                trigger_shutdown(&cancel, &coord, &ctrl_writer);
                break;
            }
            Err(e) => {
                if !cancel.is_shutdown() {
                    eprintln!("goby-gpu-helper: ctrl socket read error: {}", e);
                }
                trigger_shutdown(&cancel, &coord, &ctrl_writer);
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
                let g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
                let matches_running = g.job_running && (id == 0 || g.running_job_id == id);
                let matches_pending = g
                    .pending_job
                    .as_ref()
                    .map(|p| id == 0 || p.id == id)
                    .unwrap_or(false);
                if matches_running || matches_pending {
                    cancel.set_canceled(true);
                }
            }
            IncomingMessage::Run {
                id,
                kind,
                fds,
                spec,
            } => {
                let mut g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
                while (g.job_running || g.pending_job.is_some()) && !cancel.is_shutdown() {
                    g = coord
                        .job_done
                        .wait(g)
                        .unwrap_or_else(|e| e.into_inner());
                }
                if cancel.is_shutdown() {
                    drop(files);
                    return;
                }
                cancel.set_canceled(false);
                g.pending_job = Some(PendingJob {
                    id,
                    kind,
                    fds,
                    spec,
                    files,
                });
                coord.job_ready.notify_one();
            }
            IncomingMessage::Shutdown => {
                drop(files);
                trigger_shutdown(&cancel, &coord, &ctrl_writer);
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

    let cancel = Arc::new(CancelState::new());
    let coord = Arc::new(JobCoordinator::new());
    let mut hw = PersistentHwState::new();

    // Phase 1: Wait synchronously on control socket for Hello.
    loop {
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
                if hello.lane.eq_ignore_ascii_case("background") {
                    hw = PersistentHwState::software_only();
                } else {
                    hw.init(&hello);
                }
                if let Err(e) = emit_ready(&ctrl_writer, &hw) {
                    eprintln!("goby-gpu-helper: failed to emit Ready: {}", e);
                    return ExitCode::FAILURE;
                }
                break;
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring pre-hello ctrl message: {:?}",
                    other
                );
            }
        }
    }

    // Phase 2: Spawn dedicated ctrl-reader thread, then run resident job loop.
    let ctrl_handle = {
        let cw = Arc::clone(&ctrl_writer);
        let c = Arc::clone(&cancel);
        let co = Arc::clone(&coord);
        match thread::Builder::new()
            .name("ctrl-reader".to_string())
            .spawn(move || ctrl_reader_main(ctrl_read, cw, c, co))
        {
            Ok(h) => h,
            Err(e) => {
                eprintln!("goby-gpu-helper: failed to start ctrl reader thread: {}", e);
                return ExitCode::FAILURE;
            }
        }
    };

    loop {
        let pending = {
            let mut g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
            while g.pending_job.is_none() && !cancel.is_shutdown() {
                g = coord
                    .job_ready
                    .wait(g)
                    .unwrap_or_else(|e| e.into_inner());
            }
            if g.pending_job.is_none() && cancel.is_shutdown() {
                break;
            }
            let job = g.pending_job.take().unwrap();
            g.job_running = true;
            g.running_job_id = job.id;
            job
        };

        cancel.set_active_job_id(pending.id);
        execute_job(pending, &hw, &ctrl_writer, &cancel);
        cancel.set_active_job_id(0);

        {
            let mut g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
            g.job_running = false;
            g.running_job_id = 0;
            coord.job_done.notify_all();
        }
    }

    trigger_shutdown(&cancel, &coord, &ctrl_writer);
    let _ = ctrl_handle.join();
    drop(hw);
    ExitCode::SUCCESS
}
