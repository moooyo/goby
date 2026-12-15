use goby_helper_wire::JobStartPayload;

pub fn is_hdr_source(hdr: &str) -> bool {
    !hdr.is_empty() && !hdr.eq_ignore_ascii_case("none") && !hdr.eq_ignore_ascii_case("sdr")
}

pub fn is_dolby_vision_source(hdr: &str) -> bool {
    hdr.eq_ignore_ascii_case("dolbyvision")
        || hdr.eq_ignore_ascii_case("dolby_vision")
        || hdr.eq_ignore_ascii_case("dovi")
        || hdr.eq_ignore_ascii_case("dv")
}

pub fn is_hlg_source(hdr: &str) -> bool {
    hdr.eq_ignore_ascii_case("hlg") || hdr.eq_ignore_ascii_case("arib-std-b67")
}

/// Reports whether a Dolby Vision job carries an HDR10-compatible base layer
/// (Profile 7 or Profile 8.1) that can preserve 10-bit HDR10 or fall back to
/// software PQ tone-mapping when direct Vulkan `libplacebo` is unavailable.
/// Profile 5 (IPTPQc2) and unknown Profile 0 always return false.
pub fn is_hdr10_compat_dolby_vision(job: &JobStartPayload) -> bool {
    if !is_dolby_vision_source(&job.source_hdr) {
        return false;
    }
    if job.dv_profile == 5 {
        return false;
    }
    job.dv_bl_compat_id == 1
        || job.dv_profile == 7
        || (job.dv_profile == 8 && job.dv_bl_compat_id == 0)
}

pub fn should_preserve_hdr(job: &JobStartPayload) -> bool {
    if !job.preserve_hdr {
        return false;
    }
    if !is_hdr_source(&job.source_hdr) {
        return false;
    }
    if is_dolby_vision_source(&job.source_hdr) && !is_hdr10_compat_dolby_vision(job) {
        return false;
    }
    if job.video_codec.eq_ignore_ascii_case("h264") || job.video_codec.eq_ignore_ascii_case("avc") {
        return false;
    }
    true
}

pub(super) fn has_bitmap_subtitle_burn(job: &JobStartPayload) -> bool {
    !job.burn_subtitle_codec.trim().is_empty() && job.burn_subtitle_stream_index.unwrap_or(-1) >= 0
}
