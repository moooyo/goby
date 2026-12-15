use std::fs::File;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use goby_audio::{run_audio_cmaf, AudioSessionCache};
use goby_cpu_jobs::{bif, detect_markers, extract_subs, imaging, probe};
use goby_font_subset::{parse_subset_font_spec, run_subset_font};
use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, run_helper_main, CancelState, HelperHandler, JobResult,
    ReadyInfo,
};
use goby_libav::{libav_version_string, set_log_level_warning};
use goby_video::{probe_hardware_matrix, run_window_cmaf, warmup_gpu_caches, PersistentHwState};

enum WorkerProfile {
    Gpu,
    Cpu,
    Font,
}

struct GpuHandler {
    hw: PersistentHwState,
}

impl HelperHandler for GpuHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: serde_json::Value,
        in_file: Option<File>,
        out_file: Option<File>,
        arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        if kind != "transcode" {
            return (
                String::new(),
                JobResult::error("unsupported", true, format!("unsupported job kind '{}' for gpu profile", kind)),
                None,
            );
        }
        let job = match parse_transcode_spec(spec) {
            Ok(j) => j,
            Err(e) => {
                return (
                    String::new(),
                    JobResult::error("invalid_request", false, format!("malformed transcode spec JSON: {}", e)),
                    None,
                );
            }
        };
        let Some(out_file) = out_file else {
            return (
                job.job_id,
                JobResult::error("invalid_request", false, "transcode job requires an attached 'out' fd"),
                None,
            );
        };
        let jid = job.job_id.clone();
        let res = match job.mode.as_str() {
            "audio_cmaf" => run_audio_cmaf(&job, &self.hw.audio_cache, in_file, out_file, arena_file, cancel),
            "window_cmaf" => run_window_cmaf(&job, &self.hw, in_file, out_file, arena_file, cancel),
            other => JobResult::error("unsupported", true, format!("unsupported mode '{}'", other)),
        };
        (jid, res, None)
    }

    fn on_idle(&mut self) {
        self.hw.release_persistent_caches();
    }

    fn after_job(&mut self, idle_ttl: Duration) {
        self.hw.evict_expired_audio_session(idle_ttl);
        self.hw.on_idle();
    }
}

struct CpuHandler {
    audio_cache: AudioSessionCache,
}

impl HelperHandler for CpuHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: serde_json::Value,
        in_file: Option<File>,
        out_file: Option<File>,
        arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        match kind {
            "transcode" => {
                let job = match parse_transcode_spec(spec) {
                    Ok(j) => j,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, format!("malformed transcode spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let Some(out_file) = out_file else {
                    return (
                        job.job_id,
                        JobResult::error("invalid_request", false, "transcode job requires an attached 'out' fd"),
                        None,
                    );
                };
                let jid = job.job_id.clone();
                let res = match job.mode.as_str() {
                    "audio_cmaf" => run_audio_cmaf(&job, &self.audio_cache, in_file, out_file, arena_file, cancel),
                    other => JobResult::error("unsupported", true, format!("unsupported mode '{}' for cpu profile", other)),
                };
                (jid, res, None)
            }
            "probe" => {
                drop(out_file);
                let spec: probe::ProbeSpec = match serde_json::from_value(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, format!("malformed probe spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let jid = spec.job_id.clone();
                let (r, val) = probe::run_probe(&spec, in_file, cancel);
                (jid, r, val)
            }
            "extract_subs" => {
                let spec = match extract_subs::parse_extract_subs_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, format!("malformed extract_subs spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let Some(out_file) = out_file else {
                    return (
                        spec.job_id,
                        JobResult::error("invalid_request", false, "extract_subs job requires an attached 'out' fd"),
                        None,
                    );
                };
                let jid = spec.job_id.clone();
                (jid, extract_subs::run_extract_subs(&spec, in_file, out_file, cancel), None)
            }
            "build_bif" => {
                let spec = match bif::parse_build_bif_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, format!("malformed build_bif spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let Some(out_file) = out_file else {
                    return (
                        spec.job_id,
                        JobResult::error("invalid_request", false, "build_bif job requires an attached 'out' fd"),
                        None,
                    );
                };
                let jid = spec.job_id.clone();
                (jid, bif::run_build_bif(&spec, in_file, out_file, cancel), None)
            }
            "resize_image" => {
                let spec = match imaging::parse_resize_image_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, format!("malformed resize_image spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let Some(out_file) = out_file else {
                    return (
                        spec.job_id,
                        JobResult::error("invalid_request", false, "resize_image job requires an attached 'out' fd"),
                        None,
                    );
                };
                let jid = spec.job_id.clone();
                (jid, imaging::run_resize_image(&spec, in_file, out_file, cancel), None)
            }
            "detect_markers" => {
                drop(out_file);
                let spec = match detect_markers::parse_detect_markers_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, format!("malformed detect_markers spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let jid = spec.job_id.clone();
                let (r, val) = detect_markers::run_detect_markers(&spec, in_file, cancel);
                (jid, r, val)
            }
            "subset_font" => {
                let spec = match parse_subset_font_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", true, format!("malformed subset_font spec JSON: {}", e)),
                            None,
                        );
                    }
                };
                let Some(out_file) = out_file else {
                    return (
                        spec.job_id,
                        JobResult::error("invalid_request", true, "subset_font job requires an attached 'out' fd"),
                        None,
                    );
                };
                let jid = spec.job_id.clone();
                let (r, val) = run_subset_font(&spec, in_file, out_file, cancel);
                (jid, r, val)
            }
            other => (
                String::new(),
                JobResult::error("unsupported", true, format!("unsupported job kind '{}'", other)),
                None,
            ),
        }
    }

    fn on_idle(&mut self) {
        self.audio_cache.invalidate();
    }

    fn after_job(&mut self, idle_ttl: Duration) {
        self.audio_cache.evict_expired(idle_ttl);
    }
}

struct FontHandler;

impl HelperHandler for FontHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: serde_json::Value,
        in_file: Option<File>,
        out_file: Option<File>,
        _arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        if kind != "subset_font" {
            return (
                String::new(),
                JobResult::error("unsupported", true, format!("unsupported job kind '{}' for font profile", kind)),
                None,
            );
        }
        let spec = match parse_subset_font_spec(spec) {
            Ok(s) => s,
            Err(e) => {
                return (
                    String::new(),
                    JobResult::error("invalid_request", true, format!("malformed subset_font spec JSON: {}", e)),
                    None,
                );
            }
        };
        let Some(out_file) = out_file else {
            return (
                spec.job_id,
                JobResult::error("invalid_request", true, "subset_font job requires an attached 'out' fd"),
                None,
            );
        };
        let jid = spec.job_id.clone();
        let (r, val) = run_subset_font(&spec, in_file, out_file, cancel);
        (jid, r, val)
    }
}

fn parse_args() -> (WorkerProfile, Option<ExitCode>) {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let mut profile = WorkerProfile::Gpu;
    let mut mode = "";
    let mut backend = String::new();
    let mut device = String::new();
    let mut cache_dir = String::new();

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--profile" if i + 1 < args.len() => {
                i += 1;
                profile = match args[i].as_str() {
                    "cpu" => WorkerProfile::Cpu,
                    "font" => WorkerProfile::Font,
                    _ => WorkerProfile::Gpu,
                };
            }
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

    let cli_exit = match mode {
        "probe-hw" => {
            set_log_level_warning();
            let out = probe_hardware_matrix(&backend, &device);
            match serde_json::to_string(&out) {
                Ok(s) => {
                    println!("{}", s);
                    Some(ExitCode::SUCCESS)
                }
                Err(e) => {
                    eprintln!("goby-media-worker: serialize probe-hw output: {}", e);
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
    };
    (profile, cli_exit)
}

fn main() -> ExitCode {
    ignore_sigpipe();

    let (profile, cli_exit) = parse_args();
    if let Some(code) = cli_exit {
        return code;
    }

    match profile {
        WorkerProfile::Font => {
            // Font profile skips both GPU and libav initialization completely.
            run_helper_main("goby-media-worker:font", |_hello| {
                let ready = ReadyInfo {
                    hw_backend: "software".to_string(),
                    hw_device: String::new(),
                    hw_context_warm: false,
                    libav_version: "none (font-only)".to_string(),
                    supported_jobs: vec!["subset_font".to_string()],
                    max_concurrent_jobs: 1,
                };
                (FontHandler, ready)
            })
        }
        WorkerProfile::Cpu => {
            // CPU profile skips GPU initialization completely (zero VRAM footprint).
            set_log_level_warning();
            run_helper_main("goby-media-worker:cpu", |_hello| {
                let ready = ReadyInfo {
                    hw_backend: "software".to_string(),
                    hw_device: String::new(),
                    hw_context_warm: false,
                    libav_version: libav_version_string(),
                    supported_jobs: vec![
                        "transcode".to_string(),
                        "probe".to_string(),
                        "extract_subs".to_string(),
                        "build_bif".to_string(),
                        "detect_markers".to_string(),
                        "resize_image".to_string(),
                        "subset_font".to_string(),
                    ],
                    max_concurrent_jobs: 1,
                };
                (
                    CpuHandler {
                        audio_cache: AudioSessionCache::new(),
                    },
                    ready,
                )
            })
        }
        WorkerProfile::Gpu => {
            set_log_level_warning();
            run_helper_main("goby-media-worker:gpu", |hello| {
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
                (GpuHandler { hw }, ready)
            })
        }
    }
}
