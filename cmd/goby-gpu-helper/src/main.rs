mod audio;
mod av;
mod hw;
mod queue;
mod video;
mod wire;

use std::io::BufReader;
use std::os::unix::net::UnixStream;
use std::process::ExitCode;
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::Instant;

use crate::av::{ffi, ignore_sigpipe, libav_version_string};
use crate::hw::PersistentHwState;
use crate::queue::{CancelState, InputQueue, INPUT_QUEUE_CAP};
use crate::wire::{
    parse_hello_payload, parse_job_start_payload, read_frame, JobDonePayload, JobErrorPayload,
    JobResult, ReadyPayload, SocketFrameWriter, MSG_HELLO, MSG_INPUT_CHUNK, MSG_INPUT_EOF,
    MSG_JOB_CANCEL, MSG_JOB_DONE, MSG_JOB_ERROR, MSG_JOB_START, MSG_OUTPUT_CHUNK, MSG_PING,
    MSG_PONG, MSG_READY, MSG_SHUTDOWN,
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

fn parse_socket_args<I, S>(args: I) -> Result<(String, String), String>
where
    I: IntoIterator<Item = S>,
    S: AsRef<str>,
{
    let mut ctrl_sock = String::new();
    let mut data_sock = String::new();
    let mut iter = args.into_iter();
    while let Some(arg) = iter.next() {
        let s = arg.as_ref();
        if s == "--ctrl-sock" {
            if let Some(v) = iter.next() {
                ctrl_sock = v.as_ref().trim().to_string();
            }
        } else if let Some(v) = s.strip_prefix("--ctrl-sock=") {
            ctrl_sock = v.trim().to_string();
        } else if s == "--data-sock" {
            if let Some(v) = iter.next() {
                data_sock = v.as_ref().trim().to_string();
            }
        } else if let Some(v) = s.strip_prefix("--data-sock=") {
            data_sock = v.trim().to_string();
        }
    }
    if ctrl_sock.is_empty() || data_sock.is_empty() {
        return Err(
            "usage: goby-gpu-helper --ctrl-sock <path> --data-sock <path>".to_string(),
        );
    }
    Ok((ctrl_sock, data_sock))
}

fn emit_ready(ctrl_writer: &SocketFrameWriter, hw: &PersistentHwState) -> Result<(), wire::WireError> {
    let ready = ReadyPayload {
        pid: std::process::id(),
        hw_backend: hw.hw_backend.clone(),
        hw_device: hw.hw_device.clone(),
        hw_context_warm: hw.hw_context_warm,
        libav_version: libav_version_string(),
    };
    ctrl_writer.write_json(MSG_READY, &ready)
}

fn emit_job_done(
    ctrl_writer: &SocketFrameWriter,
    job_id: &str,
    canceled: bool,
    encode_ms: i64,
    frames: i64,
) {
    let payload = JobDonePayload {
        job_id: job_id.to_string(),
        canceled,
        encode_ms,
        frames,
    };
    let _ = ctrl_writer.write_json(MSG_JOB_DONE, &payload);
}

fn emit_job_error(
    ctrl_writer: &SocketFrameWriter,
    job_id: &str,
    code: &str,
    message: &str,
    fallback_ok: bool,
) {
    let payload = JobErrorPayload {
        job_id: job_id.to_string(),
        code: code.to_string(),
        message: message.to_string(),
        fallback_ok,
    };
    let _ = ctrl_writer.write_json(MSG_JOB_ERROR, &payload);
}

fn trigger_shutdown(
    cancel: &CancelState,
    queue: &InputQueue,
    coord: &JobCoordinator,
    ctrl_writer: &SocketFrameWriter,
    data_writer: &SocketFrameWriter,
) {
    cancel.set_shutdown(true);
    cancel.set_canceled(true);
    queue.shutdown();
    coord.notify_all();
    ctrl_writer.shutdown_both();
    data_writer.shutdown_both();
}

fn execute_job(
    payload: &[u8],
    hw: &PersistentHwState,
    queue: &Arc<InputQueue>,
    ctrl_writer: &Arc<SocketFrameWriter>,
    data_writer: &Arc<SocketFrameWriter>,
    cancel: &Arc<CancelState>,
) {
    let t0 = Instant::now();
    let job = match parse_job_start_payload(payload) {
        Ok(j) => j,
        Err(_) => {
            let _ = data_writer.write_frame(MSG_OUTPUT_CHUNK, &[]);
            emit_job_error(
                ctrl_writer,
                "",
                "invalid_request",
                "malformed JobStart JSON payload",
                false,
            );
            return;
        }
    };

    let expects_demux = job.input_mode == "demux_stream";
    let job_seq = queue.begin_job(expects_demux);

    if cancel.is_canceled_or_shutdown() {
        queue.finish_job(job_seq);
        let _ = data_writer.write_frame(MSG_OUTPUT_CHUNK, &[]);
        emit_job_done(
            ctrl_writer,
            &job.job_id,
            true,
            t0.elapsed().as_millis() as i64,
            0,
        );
        return;
    }

    let res = match job.mode.as_str() {
        "audio_cmaf" => audio::run_audio_cmaf(&job, queue, job_seq, data_writer, cancel),
        "window_cmaf" => video::run_window_cmaf(&job, hw, queue, job_seq, data_writer, cancel),
        other => JobResult::error("unsupported", true, format!("unsupported mode '{}'", other)),
    };

    // Mark demux input finished so any trailing chunks up to MsgInputEOF are discarded cleanly.
    queue.finish_job(job_seq);

    // Emit the zero-length MSG_OUTPUT_CHUNK end-of-output sentinel on the data
    // socket BEFORE sending MSG_JOB_DONE / MSG_JOB_ERROR on the control socket
    // so the host drains every output byte with zero cross-socket race.
    let _ = data_writer.write_frame(MSG_OUTPUT_CHUNK, &[]);

    let elapsed_ms = t0.elapsed().as_millis() as i64;
    if res.canceled || cancel.is_canceled() {
        emit_job_done(ctrl_writer, &job.job_id, true, elapsed_ms, res.frames);
    } else if res.ok {
        emit_job_done(ctrl_writer, &job.job_id, false, elapsed_ms, res.frames);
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
        emit_job_error(ctrl_writer, &job.job_id, code, msg, res.fallback_ok);
    }
}

fn ctrl_reader_main(
    mut ctrl_read: BufReader<UnixStream>,
    queue: Arc<InputQueue>,
    ctrl_writer: Arc<SocketFrameWriter>,
    data_writer: Arc<SocketFrameWriter>,
    cancel: Arc<CancelState>,
    coord: Arc<JobCoordinator>,
) {
    loop {
        let frame = match read_frame(&mut ctrl_read) {
            Ok(Some(f)) => f,
            Ok(None) => {
                trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
                break;
            }
            Err(e) => {
                if !cancel.is_shutdown() {
                    eprintln!("goby-gpu-helper: ctrl socket read error: {}", e);
                }
                trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
                break;
            }
        };

        match frame.msg_type {
            MSG_PING => {
                let _ = ctrl_writer.write_frame(MSG_PONG, &frame.payload);
            }
            MSG_JOB_CANCEL => {
                let g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
                if g.job_running || g.pending_job.is_some() {
                    cancel.set_canceled(true);
                    queue.cancel_active_job();
                }
            }
            MSG_JOB_START => {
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
                g.pending_job = Some(frame.payload);
                coord.job_ready.notify_one();
            }
            MSG_SHUTDOWN => {
                trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
                return;
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring unexpected ctrl msg type 0x{:02x}",
                    other
                );
            }
        }
    }
}

fn data_reader_main(
    mut data_read: BufReader<UnixStream>,
    queue: Arc<InputQueue>,
    ctrl_writer: Arc<SocketFrameWriter>,
    data_writer: Arc<SocketFrameWriter>,
    cancel: Arc<CancelState>,
    coord: Arc<JobCoordinator>,
) {
    loop {
        let frame = match read_frame(&mut data_read) {
            Ok(Some(f)) => f,
            Ok(None) => {
                trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
                break;
            }
            Err(e) => {
                if !cancel.is_shutdown() {
                    eprintln!("goby-gpu-helper: data socket read error: {}", e);
                }
                trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
                break;
            }
        };

        match frame.msg_type {
            MSG_INPUT_CHUNK => {
                if !frame.payload.is_empty() {
                    let _ = queue.push_blocking(&frame.payload);
                }
            }
            MSG_INPUT_EOF => {
                queue.on_input_eof();
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring unexpected data msg type 0x{:02x}",
                    other
                );
            }
        }
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();
    unsafe {
        ffi::av_log_set_level(ffi::AV_LOG_WARNING as std::ffi::c_int);
    }

    let (ctrl_path, data_path) = match parse_socket_args(std::env::args().skip(1)) {
        Ok(paths) => paths,
        Err(msg) => {
            eprintln!("goby-gpu-helper: {}", msg);
            return ExitCode::FAILURE;
        }
    };

    let ctrl_stream = match UnixStream::connect(&ctrl_path) {
        Ok(s) => s,
        Err(e) => {
            eprintln!(
                "goby-gpu-helper: failed to connect ctrl socket '{}': {}",
                ctrl_path, e
            );
            return ExitCode::FAILURE;
        }
    };
    let data_stream = match UnixStream::connect(&data_path) {
        Ok(s) => s,
        Err(e) => {
            eprintln!(
                "goby-gpu-helper: failed to connect data socket '{}': {}",
                data_path, e
            );
            return ExitCode::FAILURE;
        }
    };

    let ctrl_read_stream = match ctrl_stream.try_clone() {
        Ok(s) => s,
        Err(e) => {
            eprintln!("goby-gpu-helper: clone ctrl socket: {}", e);
            return ExitCode::FAILURE;
        }
    };
    let data_read_stream = match data_stream.try_clone() {
        Ok(s) => s,
        Err(e) => {
            eprintln!("goby-gpu-helper: clone data socket: {}", e);
            return ExitCode::FAILURE;
        }
    };

    let mut ctrl_read = BufReader::with_capacity(64 * 1024, ctrl_read_stream);
    let data_read = BufReader::with_capacity(64 * 1024, data_read_stream);
    let ctrl_writer = Arc::new(SocketFrameWriter::new(ctrl_stream));
    let data_writer = Arc::new(SocketFrameWriter::new(data_stream));

    let cancel = Arc::new(CancelState::new());
    let queue = Arc::new(InputQueue::new(INPUT_QUEUE_CAP, Arc::clone(&cancel)));
    let coord = Arc::new(JobCoordinator::new());
    let mut hw = PersistentHwState::new();

    // Phase 1: Wait synchronously on control socket for MsgHello.
    loop {
        let frame = match read_frame(&mut ctrl_read) {
            Ok(Some(f)) => f,
            Ok(None) | Err(_) => return ExitCode::SUCCESS,
        };
        match frame.msg_type {
            MSG_PING => {
                let _ = ctrl_writer.write_frame(MSG_PONG, &frame.payload);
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
                if let Err(e) = emit_ready(&ctrl_writer, &hw) {
                    eprintln!("goby-gpu-helper: failed to emit MsgReady: {}", e);
                    return ExitCode::FAILURE;
                }
                break;
            }
            other => {
                eprintln!(
                    "goby-gpu-helper: ignoring pre-hello ctrl msg type 0x{:02x}",
                    other
                );
            }
        }
    }

    // Phase 2: Spawn dedicated ctrl-reader and data-reader threads, then run resident job loop.
    let ctrl_handle = {
        let q = Arc::clone(&queue);
        let cw = Arc::clone(&ctrl_writer);
        let dw = Arc::clone(&data_writer);
        let c = Arc::clone(&cancel);
        let co = Arc::clone(&coord);
        match thread::Builder::new()
            .name("ctrl-reader".to_string())
            .spawn(move || ctrl_reader_main(ctrl_read, q, cw, dw, c, co))
        {
            Ok(h) => h,
            Err(e) => {
                eprintln!("goby-gpu-helper: failed to start ctrl reader thread: {}", e);
                return ExitCode::FAILURE;
            }
        }
    };

    let data_handle = {
        let q = Arc::clone(&queue);
        let cw = Arc::clone(&ctrl_writer);
        let dw = Arc::clone(&data_writer);
        let c = Arc::clone(&cancel);
        let co = Arc::clone(&coord);
        match thread::Builder::new()
            .name("data-reader".to_string())
            .spawn(move || data_reader_main(data_read, q, cw, dw, c, co))
        {
            Ok(h) => h,
            Err(e) => {
                eprintln!("goby-gpu-helper: failed to start data reader thread: {}", e);
                trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
                let _ = ctrl_handle.join();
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

        execute_job(
            &job_payload,
            &hw,
            &queue,
            &ctrl_writer,
            &data_writer,
            &cancel,
        );

        {
            let mut g = coord.state.lock().unwrap_or_else(|e| e.into_inner());
            g.job_running = false;
            coord.job_done.notify_all();
        }
    }

    trigger_shutdown(&cancel, &queue, &coord, &ctrl_writer, &data_writer);
    let _ = ctrl_handle.join();
    let _ = data_handle.join();
    drop(hw);
    ExitCode::SUCCESS
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_socket_args_supports_space_and_equals_forms() {
        let (c, d) =
            parse_socket_args(["--ctrl-sock", "/tmp/c.sock", "--data-sock=/tmp/d.sock"]).unwrap();
        assert_eq!(c, "/tmp/c.sock");
        assert_eq!(d, "/tmp/d.sock");

        assert!(parse_socket_args(["--ctrl-sock", "/tmp/c.sock"]).is_err());
        assert!(parse_socket_args(["--data-sock", "/tmp/d.sock"]).is_err());
    }
}
