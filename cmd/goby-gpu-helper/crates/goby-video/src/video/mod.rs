mod bitmap_sub;
mod encoder;
mod filters;
mod pipeline;

pub use encoder::can_use_direct_placebo_pipeline;
pub use pipeline::run_window_cmaf;

#[cfg(test)]
mod tests {
    use std::ptr;

    use super::encoder::{resolve_video_encoder_name, VideoEncPipe};
    use super::filters::{
        build_filter_descr, deinterlace_filter_for_backend, should_preserve_hdr,
    };
    use super::pipeline::{resolve_chunk_duration_ms, resolve_first_chunk_duration_ms};
    use goby_helper_wire::JobStartPayload;
    use goby_libav::{av_nopts, ffi, rational, to_cstring, AvCodecCtx, AvFilterGraph};
    use crate::hw::{PersistentHwState, VideoGraphKey};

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
        assert_eq!(resolve_video_encoder_name("vp9", "vaapi"), None);
    }

    #[test]
    fn deinterlace_filter_for_backend_covers_all_vendors() {
        assert_eq!(
            deinterlace_filter_for_backend("cuda", "cuda"),
            "yadif_cuda=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("software", "cuda"),
            "yadif_cuda=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("qsv", "qsv"),
            "vpp_qsv=deinterlace=2"
        );
        assert_eq!(
            deinterlace_filter_for_backend("", "qsv"),
            "vpp_qsv=deinterlace=2"
        );
        assert_eq!(
            deinterlace_filter_for_backend("vaapi", "vaapi"),
            "deinterlace_vaapi=mode=default"
        );
        assert_eq!(
            deinterlace_filter_for_backend("software", "vaapi"),
            "bwdif=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("videotoolbox", "videotoolbox"),
            "bwdif=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("software", "software"),
            "bwdif=mode=0:parity=-1:deint=1"
        );
    }

    #[test]
    fn interlaced_and_videotoolbox_filter_descr_match_pixel_formats() {
        let cuda_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "cuda".to_string(),
            filter_backend: "cuda".to_string(),
            encode_backend: "nvenc".to_string(),
            ..Default::default()
        };
        let cuda_fg = build_filter_descr(
            &cuda_job,
            true,
            ffi::AV_PIX_FMT_CUDA,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            cuda_fg,
            "yadif_cuda=mode=0:parity=-1:deint=1,scale_cuda=w=1280:h=720:format=nv12"
        );

        let qsv_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "qsv".to_string(),
            filter_backend: "qsv".to_string(),
            encode_backend: "qsv".to_string(),
            ..Default::default()
        };
        let qsv_fg = build_filter_descr(
            &qsv_job,
            true,
            ffi::AV_PIX_FMT_QSV,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(qsv_fg, "vpp_qsv=deinterlace=2");

        // Unverified VA-API (e.g. AMD gfx1150 -> filter_backend="software") falls back to safe CPU bwdif.
        let vaapi_sw_deint_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "vaapi".to_string(),
            filter_backend: "software".to_string(),
            encode_backend: "vaapi".to_string(),
            ..Default::default()
        };
        let vaapi_sw_fg = build_filter_descr(
            &vaapi_sw_deint_job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(vaapi_sw_fg.starts_with("hwdownload,format=nv12,bwdif=mode=0:parity=-1:deint=1,"));
        assert!(vaapi_sw_fg.contains("hwupload=extra_hw_frames=64,scale_vaapi=w=1280:h=720:format=nv12"));
        assert!(!vaapi_sw_fg.contains("deinterlace_vaapi"));

        // Verified VA-API (filter_backend="vaapi") stays 100% zero-copy via deinterlace_vaapi.
        let vaapi_hw_deint_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "vaapi".to_string(),
            filter_backend: "vaapi".to_string(),
            encode_backend: "vaapi".to_string(),
            ..Default::default()
        };
        let vaapi_hw_fg = build_filter_descr(
            &vaapi_hw_deint_job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            vaapi_hw_fg,
            "deinterlace_vaapi=mode=default,scale_vaapi=w=1280:h=720:format=nv12"
        );

        let vt_job = JobStartPayload {
            source_interlaced: false,
            decode_backend: "videotoolbox".to_string(),
            encode_backend: "videotoolbox".to_string(),
            ..Default::default()
        };
        let vt_passthru = build_filter_descr(
            &vt_job,
            true,
            ffi::AV_PIX_FMT_VIDEOTOOLBOX,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(vt_passthru, "null");

        let vt_interlaced = JobStartPayload {
            source_interlaced: true,
            decode_backend: "videotoolbox".to_string(),
            encode_backend: "videotoolbox".to_string(),
            ..Default::default()
        };
        let vt_fg = build_filter_descr(
            &vt_interlaced,
            true,
            ffi::AV_PIX_FMT_VIDEOTOOLBOX,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            vt_fg,
            "hwdownload,format=nv12,bwdif=mode=0:parity=-1:deint=1,scale=w=1280:h=720,format=nv12"
        );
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
        assert!(!should_preserve_hdr(&job)); // unknown DV profile 0 stays conservative

        job.dv_profile = 5;
        job.dv_bl_compat_id = 0;
        assert!(!should_preserve_hdr(&job)); // Profile 5 rejected

        job.dv_profile = 8;
        job.dv_bl_compat_id = 1;
        assert!(should_preserve_hdr(&job)); // Profile 8.1 allowed

        job.dv_profile = 7;
        job.dv_bl_compat_id = 6;
        assert!(should_preserve_hdr(&job)); // Profile 7 allowed
    }

    #[test]
    fn vulkan_hdr_filter_descr_honors_vaapi_reverse_hwmap_flag() {
        let job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            encode_backend: "vaapi".to_string(),
            filter_backend: "vulkan".to_string(),
            ..Default::default()
        };

        let zero_copy = build_filter_descr(
            &job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_P010LE,
            true,
            true,
            true,
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(zero_copy.contains("hwmap=derive_device=vaapi:reverse=1"));
        assert!(!zero_copy.contains("hwdownload"));
        assert!(!zero_copy.contains("hwupload"));

        let safe_fallback = build_filter_descr(
            &job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_P010LE,
            true,
            true,
            false,
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(!safe_fallback.contains("reverse=1"));
        assert!(safe_fallback.contains("hwdownload,format=nv12"));
        assert!(safe_fallback.contains("hwupload=extra_hw_frames=64"));
    }

    #[test]
    fn subtitle_burn_filter_descr_supports_fontsdir_and_bitmap_sw_dec_hw_enc() {
        let ass_job = JobStartPayload {
            burn_subtitle_path: "/tmp/sub:1/ep'01.ass".to_string(),
            burn_subtitle_fonts_dir: "/tmp/fonts:1/a'42".to_string(),
            encode_backend: "vaapi".to_string(),
            ..Default::default()
        };
        let ass_fg = build_filter_descr(
            &ass_job,
            false,
            ffi::AV_PIX_FMT_YUV420P,
            ffi::AV_PIX_FMT_YUV420P,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            ass_fg,
            "scale=w=1280:h=720,subtitles=filename='/tmp/sub\\:1/ep\\'01.ass':fontsdir='/tmp/fonts\\:1/a\\'42',format=nv12,hwupload=extra_hw_frames=64"
        );

        let srt_job = JobStartPayload {
            burn_subtitle_path: "/tmp/sub.srt".to_string(),
            ..Default::default()
        };
        let srt_fg = build_filter_descr(
            &srt_job,
            false,
            ffi::AV_PIX_FMT_YUV420P,
            ffi::AV_PIX_FMT_YUV420P,
            false,
            false,
            false,
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(srt_fg, "subtitles=filename='/tmp/sub.srt',format=yuv420p");

        // Bitmap subtitle burn-in forces SW decode (!decoded_hw) while keeping HW encode via hwupload.
        let pgs_vaapi_job = JobStartPayload {
            burn_subtitle_codec: "pgs".to_string(),
            burn_subtitle_stream_index: Some(2),
            encode_backend: "vaapi".to_string(),
            ..Default::default()
        };
        let pgs_vaapi_fg = build_filter_descr(
            &pgs_vaapi_job,
            false,
            ffi::AV_PIX_FMT_YUV420P,
            ffi::AV_PIX_FMT_YUV420P,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            pgs_vaapi_fg,
            "format=nv12,hwupload=extra_hw_frames=64,scale_vaapi=w=1280:h=720:format=nv12"
        );
        assert!(!pgs_vaapi_fg.contains("subtitles="));
    }

    #[test]
    fn cached_vgraph_matches_requires_matching_non_empty_stream_key() {
        use crate::hw::CachedVideoGraph;

        let graph = AvFilterGraph::alloc().expect("alloc filter graph");
        let base_key = VideoGraphKey {
            stream_key: "a10:r1:h264_1080p:video".to_string(),
            hw_frames_data: 0x1000,
            filter_descr: "scale_vaapi=w=1920:h=1080:format=nv12".to_string(),
            width: 3840,
            height: 2160,
            format: ffi::AV_PIX_FMT_VAAPI as i32,
            sw_format: ffi::AV_PIX_FMT_NV12,
            color_space: ffi::AVCOL_SPC_BT709,
            color_range: ffi::AVCOL_RANGE_MPEG,
            color_primaries: ffi::AVCOL_PRI_BT709,
            color_trc: ffi::AVCOL_TRC_BT709,
            tb_num: 1,
            tb_den: 90000,
            sar_num: 1,
            sar_den: 1,
            fr_num: 24,
            fr_den: 1,
            use_vulkan_hdr: false,
            preserve_hdr: false,
            vaapi_vulkan_reverse_hwmap: false,
            source_interlaced: false,
            threads: 2,
        };
        let cached = CachedVideoGraph {
            _graph: graph,
            src_ctx: ptr::null_mut(),
            sink_ctx: ptr::null_mut(),
            stream_key: base_key.stream_key.clone(),
            hw_frames_data: base_key.hw_frames_data,
            filter_descr: base_key.filter_descr.clone(),
            width: base_key.width,
            height: base_key.height,
            format: base_key.format,
            sw_format: base_key.sw_format,
            color_space: base_key.color_space,
            color_range: base_key.color_range,
            color_primaries: base_key.color_primaries,
            color_trc: base_key.color_trc,
            tb_num: base_key.tb_num,
            tb_den: base_key.tb_den,
            sar_num: base_key.sar_num,
            sar_den: base_key.sar_den,
            fr_num: base_key.fr_num,
            fr_den: base_key.fr_den,
            use_vulkan_hdr: base_key.use_vulkan_hdr,
            preserve_hdr: base_key.preserve_hdr,
            vaapi_vulkan_reverse_hwmap: base_key.vaapi_vulkan_reverse_hwmap,
            source_interlaced: base_key.source_interlaced,
            threads: base_key.threads,
            last_pushed_pts: av_nopts(),
        };

        assert!(cached.matches(&base_key));

        let mut other_movie = base_key.clone();
        other_movie.stream_key = "a99:r1:h264_1080p:video".to_string();
        assert!(!cached.matches(&other_movie));

        let mut empty_key = base_key.clone();
        empty_key.stream_key = String::new();
        assert!(!cached.matches(&empty_key));

        let mut interlaced_key = base_key.clone();
        interlaced_key.source_interlaced = true;
        assert!(!cached.matches(&interlaced_key));
    }

    #[test]
    fn video_enc_pipe_try_reset_drained_encoder_respects_encoder_flush_cap() {
        let hw = PersistentHwState::software_only();
        let mut vp = VideoEncPipe::new(&hw);
        vp.enc_drained = true;
        assert!(!vp.try_reset_drained_encoder());
        assert!(vp.enc_drained);

        // Open a lightweight software video encoder (mpeg4 / libx264) and verify
        // try_reset_drained_encoder clears enc_drained strictly when the codec
        // advertises AV_CODEC_CAP_ENCODER_FLUSH.
        let codec = ["mpeg4", "libx264"]
            .iter()
            .find_map(|name| {
                let c = to_cstring(name)?;
                let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
                if p.is_null() { None } else { Some(p) }
            });
        let Some(enc) = codec else {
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

        let supports_flush = unsafe { goby_libav::codec_supports_encoder_flush(enc_ctx.as_ptr()) };
        vp.enc_ctx = Some(enc_ctx);
        vp.enc_drained = true;
        let reset_ok = vp.try_reset_drained_encoder();
        assert_eq!(reset_ok, supports_flush);
        assert_eq!(vp.enc_drained, !supports_flush);
    }
}
