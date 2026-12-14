use std::fs::File;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, run_helper_main, CancelState, HelperHandler, JobResult,
    ReadyInfo,
};
use goby_libav::{libav_version_string, set_log_level_warning};
use goby_video::{probe_hardware_matrix, run_window_cmaf, warmup_gpu_caches, PersistentHwState};

struct GpuHelperHandler {
    hw: PersistentHwState,
}

impl HelperHandler for GpuHelperHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: serde_json::Value,
        in_file: Option<File>,
        out_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        match kind {
            "transcode" => {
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
                let Some(out_file) = out_file else {
                    return (
                        job.job_id,
                        JobResult::error(
                            "invalid_request",
                            false,
                            "transcode job requires an attached 'out' fd",
                        ),
                        None,
                    );
                };
                let jid = job.job_id.clone();
                let res = match job.mode.as_str() {
                    "audio_cmaf" => {
                        goby_audio::run_audio_cmaf(&job, &self.hw.audio_cache, in_file, out_file, cancel)
                    }
                    "window_cmaf" => {
                        run_window_cmaf(&job, &self.hw, in_file, out_file, cancel)
                    }
                    other => JobResult::error(
                        "unsupported",
                        true,
                        format!("unsupported mode '{}'", other),
                    ),
                };
                (jid, res, None)
            }
            other => (
                String::new(),
                JobResult::error(
                    "unsupported",
                    true,
                    format!("unsupported job kind '{}'", other),
                ),
                None,
            ),
        }
    }

    fn on_idle(&mut self) {
        self.hw.release_persistent_caches();
    }

    fn after_job(&mut self, idle_ttl: Duration) {
        self.hw.evict_expired_audio_session(idle_ttl);
        self.hw.on_idle();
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
            let out = probe_hardware_matrix(&backend, &device);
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
            let warmed = warmup_gpu_caches(&backend, &device, &cache_dir);
            println!("{{\"shaders_warmed\":{}}}", warmed);
            Some(ExitCode::SUCCESS)
        }
        _ => None,
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();
    set_log_level_warning();

    if let Some(code) = run_cli_subcommand_if_requested() {
        return code;
    }

    run_helper_main("goby-gpu-helper", |hello| {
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
        };
        (GpuHelperHandler { hw }, ready)
    })
}
