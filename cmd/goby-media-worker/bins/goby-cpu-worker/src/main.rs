use std::fs::File;
use std::process::ExitCode;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use serde_json::value::RawValue;

use goby_audio::{run_audio_cmaf, AudioSessionPool};
use goby_cpu_jobs::{
    analyze_timeline, analyze_video, bif, detect_markers, extract_subs, imaging, probe, remux,
};
use goby_font_subset::{
    parse_scan_font_names_spec, parse_subset_font_spec, run_scan_font_names, run_subset_font,
};
use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, resolve_idle_vram_ttl, run_worker_main, CancelState,
    DispatchPolicy, HelperHandler, JobInput, JobOutput, JobResult, ReadyInfo,
};
use goby_libav::{libav_version_string, set_log_level_warning};

static AUDIO_SESSION_POOL: OnceLock<Arc<AudioSessionPool>> = OnceLock::new();

fn shared_audio_session_pool() -> &'static Arc<AudioSessionPool> {
    AUDIO_SESSION_POOL.get_or_init(|| Arc::new(AudioSessionPool::new()))
}

fn execute_transcode_job(
    audio_pool: &AudioSessionPool,
    spec: Option<&RawValue>,
    input: Option<JobInput>,
    output: Option<&mut JobOutput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (String, JobResult, Option<serde_json::Value>) {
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
        "audio_cmaf" => run_audio_cmaf(&job, audio_pool, in_file, out_file, arena_file, cancel),
        other => JobResult::error(
            "unsupported",
            true,
            format!("unsupported mode '{}' for goby-cpu-worker", other),
        ),
    };
    (jid, res, None)
}

fn execute_stateless_job(
    kind: &str,
    spec: Option<&RawValue>,
    input: Option<JobInput>,
    output: Option<&mut JobOutput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (String, JobResult, Option<serde_json::Value>) {
    match kind {
        "transcode" => {
            let pool = shared_audio_session_pool();
            let out = execute_transcode_job(pool, spec, input, output, arena_file, cancel);
            pool.evict_expired(resolve_idle_vram_ttl());
            out
        }
        "probe" => {
            let spec = match probe::parse_probe_spec(spec) {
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
            let (r, val) = probe::run_probe(&spec, input, cancel);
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
            let Some(out_file) = output else {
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
                extract_subs::run_extract_subs(&spec, input, out_file, cancel),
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
            let Some(out_file) = output else {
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
            (
                jid,
                bif::run_build_bif(&spec, input, out_file, cancel),
                None,
            )
        }
        goby_helper_wire::JOB_KIND_ANALYZE_TIMELINE => {
            let spec: goby_helper_wire::AnalyzeTimelineSpec =
                match goby_helper_wire::parse_raw_spec(spec, kind) {
                    Ok(spec) => spec,
                    Err(err) => {
                        return (
                            String::new(),
                            JobResult::error("invalid_request", false, err.to_string()),
                            None,
                        )
                    }
                };
            let Some(out_file) = output else {
                return (
                    spec.job_id,
                    JobResult::error("invalid_request", false, "analyze_timeline requires output"),
                    None,
                );
            };
            let result = analyze_timeline::run(&spec, input, out_file, cancel);
            (spec.job_id, result, None)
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
            let (r, val) = analyze_video::run_analyze_video(&spec, input, output, cancel);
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
            let Some(out_file) = output else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "resize_image job requires an attached 'out' fd or slab output",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            (
                jid,
                imaging::run_resize_image(&spec, input, out_file, cancel),
                None,
            )
        }
        "detect_markers" => {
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
            let (r, val) = detect_markers::run_detect_markers(&spec, input, cancel);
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
            let Some(out_file) = output else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        true,
                        "subset_font job requires an attached 'out' fd or slab output",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            let (r, val) = run_subset_font(&spec, input, out_file, cancel);
            (jid, r, val)
        }
        "scan_font_names" => {
            let spec = match parse_scan_font_names_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            true,
                            format!("malformed scan_font_names spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let jid = spec.job_id.clone();
            let (r, val) = run_scan_font_names(&spec, input, cancel);
            (jid, r, val)
        }
        "build_index" => {
            let spec = match remux::parse_build_index_spec(spec) {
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
            let jid = spec.job_id.clone();
            let (r, val) = remux::run_build_index(&spec, input, arena_file, cancel);
            (jid, r, val)
        }
        "remux_init" => {
            let spec = match remux::parse_remux_init_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed remux_init spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let Some(out_file) = output else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "remux_init job requires an attached 'out' fd or slab output",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            let (r, val) = remux::run_remux_init(&spec, input, out_file, cancel);
            (jid, r, val)
        }
        "remux_segment" => {
            let spec = match remux::parse_remux_segment_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed remux_segment spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let jid = spec.job_id.clone();
            let (r, val) = remux::run_remux_segment(&spec, input, output, arena_file, cancel);
            (jid, r, val)
        }
        "remux_raw_audio" => {
            let spec = match remux::parse_remux_raw_audio_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed remux_raw_audio spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let jid = spec.job_id.clone();
            let (r, val) = remux::run_remux_raw_audio(&spec, input, output, arena_file, cancel);
            (jid, r, val)
        }
        "extract_text_subs" => {
            let spec = match remux::parse_extract_text_subs_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed extract_text_subs spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let Some(out_file) = output else {
                return (
                    spec.job_id,
                    JobResult::error(
                        "invalid_request",
                        false,
                        "extract_text_subs job requires an attached 'out' fd or slab output",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            let (r, val) = remux::run_extract_text_subs(&spec, input, out_file, cancel);
            (jid, r, val)
        }
        "extract_pgs_window" => {
            let spec = match remux::parse_extract_pgs_window_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed extract_pgs_window spec JSON: {}", e),
                        ),
                        None,
                    );
                }
            };
            let jid = spec.job_id.clone();
            let (r, val) = remux::run_extract_pgs_window(&spec, input, output, arena_file, cancel);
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
    audio_cache: Arc<AudioSessionPool>,
}

impl HelperHandler for CpuHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: Option<&RawValue>,
        input: Option<JobInput>,
        output: Option<&mut JobOutput>,
        arena_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        if kind == "transcode" {
            return execute_transcode_job(
                &self.audio_cache,
                spec,
                input,
                output,
                arena_file,
                cancel,
            );
        }
        execute_stateless_job(kind, spec, input, output, arena_file, cancel)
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

    run_worker_main(
        "goby-cpu-worker",
        DispatchPolicy::MultiplexedCpu {
            build_ready: Box::new(|hello, slab_bytes| ReadyInfo {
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
                    goby_helper_wire::JOB_KIND_ANALYZE_TIMELINE.to_string(),
                    "detect_markers".to_string(),
                    "resize_image".to_string(),
                    "subset_font".to_string(),
                    "scan_font_names".to_string(),
                    "build_index".to_string(),
                    "remux_init".to_string(),
                    "remux_segment".to_string(),
                    "remux_raw_audio".to_string(),
                    "extract_text_subs".to_string(),
                    "extract_pgs_window".to_string(),
                ],
                max_concurrent_jobs: hello.max_concurrent_jobs.clamp(1, 16),
                slab_bytes,
            }),
            init_stateful: Box::new(|_hello| CpuHandler {
                audio_cache: Arc::clone(shared_audio_session_pool()),
            }),
            run_stateless: execute_stateless_job,
        },
    )
}
