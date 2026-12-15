mod bitmap_sub;
mod color;
mod cpu_pipe;
mod encoder;
mod pipeline;

pub use encoder::can_use_direct_placebo_pipeline;
pub(crate) use encoder::verify_placebo_codec_ctx_agreement;
pub use pipeline::run_window_cmaf;

#[cfg(test)]
mod tests {
    use std::ptr;

    use super::color::should_preserve_hdr;
    use super::encoder::{resolve_video_encoder_name, VideoEncPipe};
    use super::pipeline::{resolve_chunk_duration_ms, resolve_first_chunk_duration_ms};
    use goby_helper_wire::JobStartPayload;
    use goby_libav::{ffi, rational, to_cstring, AvCodecCtx};
    use crate::hw::PersistentHwState;

    #[test]
    fn chunk_duration_resolution_matches_grid_rules() {
        assert_eq!(resolve_chunk_duration_ms(4000, 0), 500);
        assert_eq!(resolve_chunk_duration_ms(2000, 0), 500);
        assert_eq!(resolve_chunk_duration_ms(1000, 0), 0);
        assert_eq!(resolve_chunk_duration_ms(4000, -1), 0);
        assert_eq!(resolve_chunk_duration_ms(4000, 500), 500);
        assert_eq!(resolve_chunk_duration_ms(4000, 4000), 0);
        assert_eq!(resolve_chunk_duration_ms(0, 0), 500);
    }

    #[test]
    fn first_chunk_duration_resolution_halves_initial_chunk() {
        assert_eq!(resolve_first_chunk_duration_ms(500), 250);
        assert_eq!(resolve_first_chunk_duration_ms(400), 200);
        assert_eq!(resolve_first_chunk_duration_ms(1000), 250);
        assert_eq!(resolve_first_chunk_duration_ms(250), 250);
        assert_eq!(resolve_first_chunk_duration_ms(0), 0);
    }

    #[test]
    fn encoder_name_resolution_covers_all_backends() {
        assert_eq!(resolve_video_encoder_name("h264", ""), Some("libx264"));
        assert_eq!(
            resolve_video_encoder_name("hevc", "software"),
            Some("libx265")
        );
        assert_eq!(
            resolve_video_encoder_name("h264", "vaapi"),
            Some("h264_vaapi")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "nvenc"),
            Some("hevc_nvenc")
        );
        assert_eq!(resolve_video_encoder_name("av1", "qsv"), Some("av1_qsv"));
        assert_eq!(
            resolve_video_encoder_name("h264", "videotoolbox"),
            Some("h264_videotoolbox")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "videotoolbox"),
            Some("hevc_videotoolbox")
        );
        assert_eq!(resolve_video_encoder_name("av1", "videotoolbox"), None);
        assert_eq!(
            resolve_video_encoder_name("h264", "vulkan"),
            Some("h264_vulkan")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "vulkan"),
            Some("hevc_vulkan")
        );
        assert_eq!(
            resolve_video_encoder_name("av1", "vulkan"),
            Some("av1_vulkan")
        );
        assert_eq!(resolve_video_encoder_name("vp9", "vaapi"), None);
    }

    #[test]
    fn preserve_hdr_rules_reject_h264_and_dolby_vision() {
        let mut job = JobStartPayload {
            preserve_hdr: true,
            source_hdr: "hdr10".to_string(),
            video_codec: "hevc".to_string(),
            ..Default::default()
        };
        assert!(should_preserve_hdr(&job));

        job.video_codec = "h264".to_string();
        assert!(!should_preserve_hdr(&job));

        job.video_codec = "hevc".to_string();
        job.source_hdr = "dolbyvision".to_string();
        assert!(!should_preserve_hdr(&job));

        job.dv_profile = 5;
        job.dv_bl_compat_id = 0;
        assert!(!should_preserve_hdr(&job));

        job.dv_profile = 8;
        job.dv_bl_compat_id = 1;
        assert!(should_preserve_hdr(&job));

        job.dv_profile = 7;
        job.dv_bl_compat_id = 6;
        assert!(should_preserve_hdr(&job));
    }

    #[test]
    fn video_enc_pipe_try_reset_drained_encoder_respects_encoder_flush_cap() {
        let hw = PersistentHwState::software_only();
        let mut vp = VideoEncPipe::new(&hw);
        vp.enc_drained = true;
        assert!(!vp.try_reset_drained_encoder());
        assert!(vp.enc_drained);

        let codec = ["mpeg4", "libx264"].iter().find_map(|name| {
            let c = to_cstring(name)?;
            let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
            if p.is_null() { None } else { Some((*name, p)) }
        });
        let Some((name, enc)) = codec else {
            return;
        };
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc video enc ctx");
        let open_rc = unsafe {
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = 64;
            (*ep).height = 64;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, 25);
            (*ep).framerate = rational(25, 1);
            ffi::avcodec_open2(ep, enc, ptr::null_mut())
        };
        assert!(open_rc >= 0, "open test video encoder failed: {}", open_rc);

        let supports_flush =
            name != "libx264" && unsafe { goby_libav::codec_supports_encoder_flush(enc_ctx.as_ptr()) };
        vp.enc_ctx = Some(enc_ctx);
        vp.enc_name = name;
        vp.enc_drained = true;
        let reset_ok = vp.try_reset_drained_encoder();
        assert_eq!(reset_ok, supports_flush);
        assert_eq!(vp.enc_drained, !supports_flush);
    }
}
