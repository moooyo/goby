use std::fs::File;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use goby_audio::{run_audio_cmaf, AudioSessionCache};
use goby_cpu_jobs::{bif, detect_markers, extract_subs, imaging, probe, run_build_index};
use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, run_helper_main, CancelState, HelperHandler, JobResult,
    ReadyInfo,
};
use goby_index::parse_build_index_spec;
use goby_libav::{libav_version_string, set_log_level_warning};

struct CpuHelperHandler {
    audio_cache: AudioSessionCache,
}

impl HelperHandler for CpuHelperHandler {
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
                        run_audio_cmaf(&job, &self.audio_cache, in_file, out_file, cancel)
                    }
                    other => JobResult::error(
                        "unsupported",
                        true,
                        format!("unsupported mode '{}' for goby-cpu-helper", other),
                    ),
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
            "build_index" => {
                let spec = match parse_build_index_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error(
                                "invalid_request",
                                false,
                                format!("malformed build_index spec JSON: {}", e),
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
                            "build_index job requires an attached 'out' fd",
                        ),
                        None,
                    );
                };
                let jid = spec.job_id.clone();
                let (r, val) = run_build_index(&spec, in_file, out_file, cancel);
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
                let r = extract_subs::run_extract_subs(&spec, in_file, out_file, cancel);
                (jid, r, None)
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
                let r = bif::run_build_bif(&spec, in_file, out_file, cancel);
                (jid, r, None)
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
                let r = imaging::run_resize_image(&spec, in_file, out_file, cancel);
                (jid, r, None)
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
        self.audio_cache.invalidate();
    }

    fn after_job(&mut self, idle_ttl: Duration) {
        self.audio_cache.evict_expired(idle_ttl);
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();
    set_log_level_warning();

    run_helper_main("goby-cpu-helper", |_hello| {
        let ready = ReadyInfo {
            hw_backend: "software".to_string(),
            hw_device: String::new(),
            hw_context_warm: false,
            libav_version: libav_version_string(),
            supported_jobs: vec![
                "transcode".to_string(),
                "probe".to_string(),
                "build_index".to_string(),
                "extract_subs".to_string(),
                "build_bif".to_string(),
                "detect_markers".to_string(),
                "resize_image".to_string(),
            ],
            max_concurrent_jobs: 1,
        };
        (
            CpuHelperHandler {
                audio_cache: AudioSessionCache::new(),
            },
            ready,
        )
    })
}
