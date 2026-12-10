mod audio;
mod av;
mod hw;
mod queue;
mod video;
mod wire;

use std::io;
use std::process::ExitCode;
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use crate::av::{ffi, ignore_sigpipe, libav_version_string, poll_stdin};
use crate::hw::PersistentHwState;
use crate::queue::{CancelState, InputQueue, InputStash, PushOutcome, INPUT_QUEUE_CAP, INPUT_STASH_CAP};
use crate::wire::{
    parse_hello_payload, parse_job_start_payload, read_frame, FrameWriter, JobDonePayload,
    JobErrorPayload, JobResult, ReadyPayload, MSG_HELLO, MSG_INPUT_CHUNK, MSG_INPUT_EOF,
    MSG_JOB_CANCEL, MSG_JOB_DONE, MSG_JOB_ERROR, MSG_JOB_START, MSG_PING, MSG_PONG, MSG_READY,
    MSG_SHUTDOWN,
};

struct JobCoordState {
    job_running: bool,
    pending_job: Option<Vec<u8>>,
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

fn emit_ready(writer: &FrameWriter, hw: &PersistentHwState) -> Result<(), wire::WireError> {
    let ready = ReadyPayload {
        pid: std::process::id(),
        hw_backend: hw.hw_backend.clone(),
        hw_device: hw.hw_device.clone(),
        hw_context_warm: hw.hw_context_warm,
        libav_version: libav_version_string(),
    };
    writer.write_json(MSG_READY, &ready)
}

fn emit_job_done(writer: &FrameWriter, job_id: &str, canceled: bool, encode_ms: i64, frames: i64) {
    let payload = JobDonePayload {
        job_id: job_id.to_string(),
        canceled,
        encode_ms,
        frames,
    };
    let _ = writer.write_json(MSG_JOB_DONE, &payload);
}

fn emit_job_error(writer: &FrameWriter, job_id: &str, code: &str, message: &str, fallback_ok: bool) {
    let payload = JobErrorPayload {
        job_id: job_id.to_string(),
        code: code.to_string(),
        message: message.to_string(),
        fallback_ok,
    };
    let _ = writer.write_json(MSG_JOB_ERROR, &payload);
}

fn trigger_reader_shutdown(cancel: &CancelState, queue: &InputQueue, coord: &JobCoordinator) {
    cancel.set_shutdown(true);
    cancel.set_canceled(true);
    queue.discard();
    coord.notify_all();
}

fn execute_job(
    payload: &[u8],
    hw: &PersistentHwState,
    queue: &Arc<InputQueue>,
    writer: &Arc<FrameWriter>,
    cancel: &Arc<CancelState>,
) {
    let t0 = Instant::now();
    let job = match parse_job_start_payload(payload) {
        Ok(j) => j,
        Err(_) => {
            queue.discard();
            emit_job_error(
                writer,
                "",
                "invalid_request",
                "malformed JobStart JSON payload",
                false,
            );
            return;
        }
    };

    if cancel.is_canceled_or_shutdown() {
        queue.discard();
        emit_job_done(writer, &job.job_id, true, t0.elapsed().as_millis() as i64, 0);
        return;
    }

    let res = match job.mode.as_str() {
        "audio_cmaf" => audio::run_audio_cmaf(&job, queue, writer, cancel),
        "window_cmaf" => video::run_window_cmaf(&job, hw, queue, writer, cancel),
        other => JobResult::error("unsupported", true, format!("unsupported mode '{}'", other)),
    };

    // Drop any trailing input chunks before emitting terminal response.
    queue.discard();

    let elapsed_ms = t0.elapsed().as_millis() as i64;
    if res.canceled || cancel.is_canceled() {
        emit_job_done(writer, &job.job_id, true, elapsed_ms, res.frames);
    } else if res.ok {
        emit_job_done(writer, &job.job_id, false, elapsed_ms, res.frames);
    } else {
        let code = if res.code.is_empty() {
            "transcode_failed"
        } else {
            res.code.as_str()
        };
        let msg = if res.message.is_empty() {
            "job failed"
        } else {
            res.message.as_str()
        };
        emit_job_error(writer, &job.job_id, code, msg, res.fallback_ok);
    }
}

fn stdin_reader_main(
    queue: Arc<InputQueue>,
    writer: Arc<FrameWriter>,
    cancel: Arc<CancelState>,
    coord: Arc<JobCoordinator>,
) {
    let mut stdin = io::stdin();
    let mut stash = InputStash::new();

    loop {
        // Drain any stashed input into `queue` without blocking stdin control frames
        // (MsgJobCancel, MsgShutdown, MsgPing) or EOF.
        while !stash.flush_into(&queue) {
            let poll_rc = poll_stdin(stash.bytes() < INPUT_STASH_CAP);
            if poll_rc > 0 {
                break;
            }
            if poll_rc < 0 {
                stash.clear();
                trigger_reader_shutdown(&cancel, &queue, &coord);
                return;
            }
            let _ = queue.wait_space(Duration::from_millis(10));
        }

        let frame = match read_frame(&mut stdin) {
            Ok(Some(f)) => f,
            Ok(None) => {
                stash.clear();
                trigger_reader_shutdown(&cancel, &queue, &coord);
                break;
            }
            Err(e) => {
                eprintln!("goby-gpu-helper: stdin read error: {}", e);
                stash.clear();
                trigger_reader_shutdown(&cancel, &queue, &coord);
                break;
            }
        };

        match frame.msg_type {
            MSG_PING => {
                let _ = writer.write_frame(MSG_PONG, &frame.payload);
            }
            MSG_INPUT_CHUNK => {
                if !frame.payload.is_empty() {
                    if !stash.is_empty() {
                        stash.append(frame.payload, 0);
                    } else if let PushOutcome::Pushed(pushed) = queue.push_nonblock(&frame.payload)
                    {
                        if pushed < frame.payload.len() {
                            stash.append(frame.payload, pushed);
                        }
                    }
                }
            }
            MSG_INPUT_EOF => {
                if !stash.is_empty() {
                    stash.set_pending_eof();
                } else {
                    queue.set_eof();
                }
            }
            MSG_JOB_CANCEL => {
                stash.clear();
                let g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
                if g.job_running || g.pending_job.is_some() {
                    cancel.set_canceled(true);
                    queue.discard();
                }
            }
            MSG_JOB_START => {
                stash.clear();
                let mut g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
                while (g.job_running || g.pending_job.is_some()) && !cancel.is_shutdown() {
                    g = coord
                        .job_done
                        .wait(g)
                        .unwrap_or_else(|e| e.into_inner());
                }
                if cancel.is_shutdown() {
                    return;
                }
                cancel.set_canceled(false);
                queue.reset();
                g.pending_job = Some(frame.payload);
                coord.job_ready.notify_one();
            }
            MSG_SHUTDOWN => {
                stash.clear();
                trigger_reader_shutdown(&cancel, &queue, &coord);
                return;
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring unexpected msg type 0x{:02x}",
                    other
                );
            }
        }
    }
    stash.clear();
}

fn main() -> ExitCode {
    ignore_sigpipe();
    unsafe {
        ffi::av_log_set_level(ffi::AV_LOG_WARNING as std::ffi::c_int);
    }

    let cancel = Arc::new(CancelState::new());
    let queue = Arc::new(InputQueue::new(INPUT_QUEUE_CAP, Arc::clone(&cancel)));
    let writer = Arc::new(FrameWriter::stdout());
    let coord = Arc::new(JobCoordinator::new());
    let mut hw = PersistentHwState::new();

    // Phase 1: Wait synchronously for MsgHello (answering MsgPing if sent early).
    let mut stdin = io::stdin();
    loop {
        let frame = match read_frame(&mut stdin) {
            Ok(Some(f)) => f,
            Ok(None) | Err(_) => return ExitCode::SUCCESS,
        };
        match frame.msg_type {
            MSG_PING => {
                let _ = writer.write_frame(MSG_PONG, &frame.payload);
            }
            MSG_SHUTDOWN => return ExitCode::SUCCESS,
            MSG_HELLO => {
                let hello = match parse_hello_payload(&frame.payload) {
                    Ok(h) => h,
                    Err(e) => {
                        eprintln!("goby-gpu-helper: malformed MsgHello JSON: {}", e);
                        return ExitCode::FAILURE;
                    }
                };
                hw.init(&hello);
                if let Err(e) = emit_ready(&writer, &hw) {
                    eprintln!("goby-gpu-helper: failed to emit MsgReady: {}", e);
                    return ExitCode::FAILURE;
                }
                break;
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring pre-hello msg type 0x{:02x}",
                    other
                );
            }
        }
    }

    // Phase 2: Spawn persistent stdin reader thread and run resident job loop.
    let reader_handle = {
        let q = Arc::clone(&queue);
        let w = Arc::clone(&writer);
        let c = Arc::clone(&cancel);
        let co = Arc::clone(&coord);
        match thread::Builder::new()
            .name("stdin-reader".to_string())
            .spawn(move || stdin_reader_main(q, w, c, co))
        {
            Ok(h) => h,
            Err(e) => {
                eprintln!("goby-gpu-helper: failed to start stdin reader thread: {}", e);
                return ExitCode::FAILURE;
            }
        }
    };

    loop {
        let job_payload = {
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
            let payload = g.pending_job.take().unwrap();
            g.job_running = true;
            payload
        };

        execute_job(&job_payload, &hw, &queue, &writer, &cancel);

        {
            let mut g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
            g.job_running = false;
            coord.job_done.notify_all();
        }
    }

    let _ = reader_handle.join();
    drop(hw);
    ExitCode::SUCCESS
}
