use std::fs::File;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use goby_audio::{run_audio_cmaf, AudioSessionCache};
use goby_cpu_jobs::{analyze_video, bif, detect_markers, extract_subs, imaging, probe};
use goby_font_subset::{parse_subset_font_spec, run_subset_font};
use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, run_cpu_helper_main, CancelState, HelperHandler,
    JobResult, ReadyInfo,
};
use goby_libav::{libav_version_string, set_log_level_warning};

fn execute_stateless_job(
    kind: &str,
    spec: serde_json::Value,
    in_file: Option<File>,
    out_file: Option<File>,
    _arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (String, JobResult, Option<serde_json::Value>) {
    match kind {
        "probe" => {
            drop(out_file);
            let spec: probe::ProbeSpec = match serde_json::from_value(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed probe spec JSON: {}", e),
                        ),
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
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed extract_subs spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let Some(out_file) = out_file else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "extract_subs job requires an attached 'out' fd",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            (
                jid,
                extract_subs::run_extract_subs(&spec, in_file, out_file, cancel),
                None,
            )
        }
        "build_bif" => {
            let spec = match bif::parse_build_bif_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed build_bif spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let Some(out_file) = out_file else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "build_bif job requires an attached 'out' fd",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            (jid, bif::run_build_bif(&spec, in_file, out_file, cancel), None)
        }
        "analyze_video" => {
            let spec = match analyze_video::parse_analyze_video_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed analyze_video spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let jid = spec.job_id.clone();
            let (r, val) = analyze_video::run_analyze_video(&spec, in_file, out_file, cancel);
            (jid, r, val)
        }
        "resize_image" => {
            let spec = match imaging::parse_resize_image_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed resize_image spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let Some(out_file) = out_file else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "resize_image job requires an attached 'out' fd",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            (
                jid,
                imaging::run_resize_image(&spec, in_file, out_file, cancel),
                None,
            )
        }
        "detect_markers" => {
            drop(out_file);
            let spec = match detect_markers::parse_detect_markers_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed detect_markers spec JSON: {}", e),
                        ),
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
                        JobResult::error(
                            "invalid_request",
                            true,
                            format!("malformed subset_font spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let Some(out_file) = out_file else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        true,
                        "subset_font job requires an attached 'out' fd",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            let (r, val) = run_subset_font(&spec, in_file, out_file, cancel);
            (jid, r, val)
        }
        other => (
            String::new(),
            JobResult::error(
                "unsupported",
                true,
                format!("unsupported job kind '{}' for goby-cpu-worker", other),
            ),
            None,
        ),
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
        if kind == "transcode" {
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
                    run_audio_cmaf(&job, &self.audio_cache, in_file, out_file, arena_file, cancel)
                }
                other => JobResult::error(
                    "unsupported",
                    true,
                    format!("unsupported mode '{}' for goby-cpu-worker", other),
                ),
            };
            return (jid, res, None);
        }
        execute_stateless_job(kind, spec, in_file, out_file, arena_file, cancel)
    }

    fn on_idle(&mut self) {
        self.audio_cache.invalidate();
    }

    fn after_job(&mut self, idle_ttl: Duration) {
        self.audio_cache.evict_expired(idle_ttl);
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();
    set_log_level_warning();

    run_cpu_helper_main(
        "goby-cpu-worker",
        |hello| {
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
                    "analyze_video".to_string(),
                    "detect_markers".to_string(),
                    "resize_image".to_string(),
                    "subset_font".to_string(),
                ],
                max_concurrent_jobs: hello.max_concurrent_jobs.clamp(1, 16),
            };
            (
                CpuHandler {
                    audio_cache: AudioSessionCache::new(),
                },
                ready,
            )
        },
        execute_stateless_job,
    )
}
