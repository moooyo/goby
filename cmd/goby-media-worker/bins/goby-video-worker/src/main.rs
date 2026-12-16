use std::fs::File;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use serde_json::value::RawValue;

use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, run_worker_main, CancelState, DispatchPolicy,
    HelperHandler, JobInput, JobOutput, JobResult, ReadyInfo,
};
use goby_libav::{libav_version_string, set_log_level_warning};
use goby_video::{probe_hardware_matrix, run_window_cmaf, warmup_gpu_caches, PersistentHwState};

struct VideoHandler {
    hw: PersistentHwState,
}

impl HelperHandler for VideoHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: Option<&RawValue>,
        input: Option<JobInput>,
        output: Option<&mut JobOutput>,
        arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        if kind != "transcode" {
            return (
                String::new(),
                JobResult::error(
                    "unsupported",
                    true,
                    format!("unsupported job kind '{}' for goby-video-worker", kind),
                ),
                None,
            );
        }
        let job = match parse_transcode_spec(spec) {
            Ok(j) => j,
            Err(e) => {
                return (
                    String::new(),
                    JobResult::error(
                        "invalid_request",
                        false,
                        format!("malformed transcode spec JSON: {}", e),
                    ),
                    None,
                );
            }
        };
        let out_file = match output {
            Some(JobOutput::File(f)) => match f.try_clone() {
                Ok(cloned) => cloned,
                Err(e) => {
                    return (
                        job.job_id,
                        JobResult::error(
                            "io_error",
                            false,
                            format!("clone transcode out fd failed: {}", e),
                        ),
                        None,
                    );
                }
            },
            _ => {
                return (
                    job.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "transcode job requires an attached 'out' fd",
                    ),
                    None,
                );
            }
        };
        let in_file = input.and_then(JobInput::into_file);
        let jid = job.job_id.clone();
        let res = match job.mode.as_str() {
            "window_cmaf" => run_window_cmaf(&job, &self.hw, in_file, out_file, arena_file, cancel),
            other => JobResult::error(
                "unsupported",
                true,
                format!("unsupported mode '{}' for goby-video-worker", other),
            ),
        };
        (jid, res, None)
    }

    fn on_idle(&mut self) {
        self.hw.release_persistent_caches();
    }

    fn after_job(&mut self, _idle_ttl: Duration) {
        self.hw.on_idle();
    }
}

fn parse_cli_args() -> Option<ExitCode> {
    let args: Vec<String> = std::env::args().skip(1).collect();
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
            set_log_level_warning();
            let out = probe_hardware_matrix(&backend, &device);
            match serde_json::to_string(&out) {
                Ok(s) => {
                    println!("{}", s);
                    Some(ExitCode::SUCCESS)
                }
                Err(e) => {
                    eprintln!("goby-video-worker: serialize probe-hw output: {}", e);
                    Some(ExitCode::FAILURE)
                }
            }
        }
        "warmup" => {
            set_log_level_warning();
            let warmed = warmup_gpu_caches(&backend, &device, &cache_dir);
            println!("{{\"shaders_warmed\":{}}}", warmed);
            Some(ExitCode::SUCCESS)
        }
        _ => None,
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();

    if let Some(code) = parse_cli_args() {
        return code;
    }

    set_log_level_warning();
    run_worker_main(
        "goby-video-worker",
        DispatchPolicy::SingleSlot {
            init_handler: Box::new(|hello| {
                let mut hw = PersistentHwState::new();
                if !hello.lane.eq_ignore_ascii_case("background") {
                    hw.init(&hello);
                }
                let ready = ReadyInfo {
                    hw_backend: hw.hw_backend.clone(),
                    hw_device: hw.hw_device.clone(),
                    hw_context_warm: hw.hw_context_warm,
                    libav_version: libav_version_string(),
                    supported_jobs: vec!["transcode".to_string()],
                    max_concurrent_jobs: 1,
                    slab_bytes: 0,
                };
                (VideoHandler { hw }, ready)
            }),
        },
    )
}
