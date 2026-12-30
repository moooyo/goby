use std::fs::File;
use std::process::ExitCode;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use serde_json::value::RawValue;

use goby_audio::{run_audio_cmaf, run_audio_cmaf_from_packets, AudioSessionPool, RawAudioSourceSpec};
use goby_cpu_jobs::{
    analyze_timeline, analyze_video, bif, capture_poster, demux_cache, detect_markers,
    extract_subs, imaging, mkv_demux, preview_clip, probe, remux,
};
use goby_font_subset::{
    parse_scan_font_names_spec, parse_subset_font_spec, run_scan_font_names, run_subset_font,
};
use goby_helper_wire::{
    ignore_sigpipe, parse_transcode_spec, run_worker_main, CancelState, DispatchPolicy, JobInput,
    JobOutput, JobResult, JobStartPayload, ReadyInfo,
};
use goby_libav::{ffi, libav_version_string, rational, set_log_level_warning};

static AUDIO_SESSION_POOL: OnceLock<Arc<AudioSessionPool>> = OnceLock::new();

fn shared_audio_session_pool() -> &'static Arc<AudioSessionPool> {
    AUDIO_SESSION_POOL.get_or_init(|| Arc::new(AudioSessionPool::new()))
}

fn map_mkv_audio_codec_id(codec_name: &str) -> Option<ffi::AVCodecID> {
    match codec_name {
        "aac" => Some(ffi::AV_CODEC_ID_AAC),
        "ac3" => Some(ffi::AV_CODEC_ID_AC3),
        "eac3" => Some(ffi::AV_CODEC_ID_EAC3),
        "dts" => Some(ffi::AV_CODEC_ID_DTS),
        "truehd" => Some(ffi::AV_CODEC_ID_TRUEHD),
        "mlp" => Some(ffi::AV_CODEC_ID_MLP),
        "opus" => Some(ffi::AV_CODEC_ID_OPUS),
        "flac" => Some(ffi::AV_CODEC_ID_FLAC),
        "mp3" => Some(ffi::AV_CODEC_ID_MP3),
        "vorbis" => Some(ffi::AV_CODEC_ID_VORBIS),
        _ => None,
    }
}

/// Pure-Rust zero-video-read MKV `audio_cmaf` fast path: reuses the worker-wide
/// `DemuxCache` `ParsedMkv` to skip 100% of interleaved 4K video blocks and
/// embedded font attachments, decoding only the target audio track via libavcodec.
fn try_run_audio_cmaf_fast_mkv(
    job: &JobStartPayload,
    in_file: Option<&File>,
    out_file: File,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> Result<JobResult, (File, Option<File>)> {
    if !job.input_format.is_empty() || job.input_url.contains("://") {
        return Err((out_file, arena_file));
    }
    let opened_file: Option<File> = match in_file {
        Some(_) => None,
        None if !job.input_url.is_empty() => match File::open(&job.input_url) {
            Ok(f) => Some(f),
            Err(_) => return Err((out_file, arena_file)),
        },
        None => return Err((out_file, arena_file)),
    };
    let file = match (in_file, opened_file.as_ref()) {
        (Some(f), _) => f,
        (None, Some(f)) => f,
        (None, None) => return Err((out_file, arena_file)),
    };
    let Some(demux_cache::CachedContainer::Mkv(mkv)) = demux_cache::get_or_parse_container(file)
    else {
        return Err((out_file, arena_file));
    };

    let track = match job.audio_stream_index {
        Some(idx) if idx >= 0 => mkv.tracks.iter().find(|t| {
            t.stream_index == idx && t.kind == mkv_demux::MkvTrackKind::Audio
        }),
        _ => mkv
            .tracks
            .iter()
            .filter(|t| t.kind == mkv_demux::MkvTrackKind::Audio)
            .find(|t| t.is_default)
            .or_else(|| mkv.tracks.iter().find(|t| t.kind == mkv_demux::MkvTrackKind::Audio)),
    };
    let Some(track) = track else {
        return Err((out_file, arena_file));
    };
    if matches!(
        track.content_encoding,
        mkv_demux::MkvContentEncoding::Unsupported
    ) || track.channels == 0
        || track.sample_rate == 0
    {
        return Err((out_file, arena_file));
    }
    let Some(codec_id) = map_mkv_audio_codec_id(&track.codec_name) else {
        return Err((out_file, arena_file));
    };
    let extradata: &[u8] = match track.codec_name.as_str() {
        "ac3" | "eac3" | "dts" | "truehd" | "mlp" | "mp3" => &[],
        "flac" => {
            if !track.raw_audio_config.is_empty() {
                &track.raw_audio_config
            } else {
                &track.codec_config
            }
        }
        _ => &track.codec_config,
    };
    if matches!(track.codec_name.as_str(), "aac" | "opus" | "vorbis") && extradata.is_empty() {
        return Err((out_file, arena_file));
    }
    if unsafe { ffi::avcodec_find_decoder(codec_id) }.is_null() {
        return Err((out_file, arena_file));
    }

    let raw = RawAudioSourceSpec {
        stream_index: track.stream_index,
        codec_id,
        extradata,
        sample_rate: track.sample_rate as i32,
        channels: i32::from(track.channels),
        time_base: rational(1, 1_000_000),
    };

    let res = run_audio_cmaf_from_packets(
        job,
        &raw,
        out_file,
        arena_file,
        cancel,
        |seek_ms, emit| {
            let mut inner_err: Option<JobResult> = None;
            let scan_res = mkv.scan_audio_packets_for_transcode(
                file,
                track,
                seek_ms,
                cancel,
                |pts_us, dur_us, bytes| match emit(pts_us, dur_us, bytes) {
                    Ok(keep) => Ok(keep),
                    Err(e) => {
                        inner_err = Some(e);
                        Ok(false)
                    }
                },
            );
            if let Some(e) = inner_err {
                return Err(e);
            }
            match scan_res {
                Ok(()) => Ok(()),
                Err(demux_cache::FastRemuxError::Canceled) => Err(JobResult::canceled(0)),
                Err(demux_cache::FastRemuxError::Job(j)) => Err(j),
                Err(_) => Err(JobResult::error(
                    "read_failed",
                    true,
                    "MKV audio cluster scan failed",
                )),
            }
        },
    );
    Ok(res)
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
        "audio_cmaf" => match try_run_audio_cmaf_fast_mkv(
            &job,
            in_file.as_ref(),
            out_file,
            arena_file,
            cancel,
        ) {
            Ok(fast_res) => fast_res,
            Err((out_file, arena_file)) => {
                run_audio_cmaf(&job, audio_pool, in_file, out_file, arena_file, cancel)
            }
        },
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
            execute_transcode_job(pool, spec, input, output, arena_file, cancel)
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
            let (r, val) = probe::run_probe(&spec, input, output, cancel);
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
        goby_helper_wire::JOB_KIND_CAPTURE_POSTER => {
            let spec = match capture_poster::parse_capture_poster_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed capture_poster spec JSON: {}", e),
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
                        "capture_poster job requires an attached 'out' fd",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            let (r, val) = capture_poster::run_capture_poster(&spec, input, out_file, cancel);
            (jid, r, val)
        }
        goby_helper_wire::JOB_KIND_BUILD_PREVIEW_CLIP => {
            let spec = match preview_clip::parse_build_preview_clip_spec(spec) {
                Ok(s) => s,
                Err(e) => {
                    return (
                        String::new(),
                        JobResult::error(
                            "invalid_request",
                            false,
                            format!("malformed build_preview_clip spec JSON: {}", e),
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
                        "build_preview_clip job requires an attached 'out' fd",
                    ),
                    None,
                );
            };
            let jid = spec.job_id.clone();
            let (r, val) = preview_clip::run_build_preview_clip(&spec, input, out_file, cancel);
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

fn main() -> ExitCode {
    ignore_sigpipe();
    set_log_level_warning();

    run_worker_main(
        "goby-cpu-worker",
        DispatchPolicy::<()>::MultiplexedCpu {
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
                    goby_helper_wire::JOB_KIND_CAPTURE_POSTER.to_string(),
                    goby_helper_wire::JOB_KIND_BUILD_PREVIEW_CLIP.to_string(),
                ],
                max_concurrent_jobs: hello.max_concurrent_jobs.clamp(1, 16),
                slab_bytes,
            }),
            on_idle: Box::new(|idle_ttl: Duration| {
                shared_audio_session_pool().evict_expired(idle_ttl);
                goby_cpu_jobs::demux_cache::evict_expired_containers(idle_ttl);
            }),
            run_stateless: execute_stateless_job,
        },
    )
}
