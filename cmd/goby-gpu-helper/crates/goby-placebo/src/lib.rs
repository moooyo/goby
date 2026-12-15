pub mod config;
pub mod device;
pub mod ffi;
pub mod interop;
pub mod overlay;
pub mod pool;
pub mod probe;

pub use config::{
    is_hw_pixel_format, validate_output_pool_sw_format, OutputPoolKey, OutputPoolKind,
    PipelineMode, PlaceboPreset, RenderRequest,
};
pub use device::{
    PlCache, PlGpuContext, PlLog, PlVulkan, DEFAULT_CACHE_MAX_OBJECT_BYTES,
    DEFAULT_CACHE_MAX_TOTAL_BYTES,
};
pub use interop::{
    check_non_blank_luma, render_avframe, render_frame_auto, render_frame_with_overlays,
    strip_hdr_side_data, FrameMappingKind,
};
pub use overlay::{
    srt_or_vtt_to_ass, AssOverlayRenderer, BitmapOverlayCue, BitmapOverlayRectRef,
    GpuBitmapOverlayCache, OverlayRect,
};
pub use pool::OutputSurfacePool;
pub use probe::warmup_passes;

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;
    use std::ptr;

    #[test]
    fn libplacebo_version_and_capabilities() {
        let ver = ffi::api_version();
        assert!(ver >= 300, "unexpected PL_API_VER: {}", ver);
        let ver_str = ffi::version_string();
        assert!(
            !ver_str.is_empty() && ver_str != "unknown",
            "version='{}'",
            ver_str
        );
        assert!(
            ffi::has_vulkan(),
            "expected Debian Trixie libplacebo to include Vulkan support"
        );
    }

    #[test]
    fn pl_log_and_pl_cache_atomic_disk_roundtrip() {
        let _log = PlLog::new(ffi::PL_LOG_WARN).expect("PlLog::new");
        let mut cache = PlCache::new(
            DEFAULT_CACHE_MAX_OBJECT_BYTES,
            DEFAULT_CACHE_MAX_TOTAL_BYTES,
        )
        .expect("PlCache::new");

        let cache_path: PathBuf = std::env::temp_dir().join(format!(
            "goby-placebo-test-{}.bin",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&cache_path);

        assert!(
            !cache.load_from_file(&cache_path).expect("load missing"),
            "missing cache file should return Ok(false)"
        );
        cache.mark_dirty();
        assert!(cache.is_dirty());
        let written = cache
            .save_if_dirty()
            .expect("save_if_dirty")
            .expect("dirty cache should write");
        assert!(!cache.is_dirty());
        assert!(cache_path.exists());

        let mut reloaded = PlCache::new(
            DEFAULT_CACHE_MAX_OBJECT_BYTES,
            DEFAULT_CACHE_MAX_TOTAL_BYTES,
        )
        .expect("PlCache::new reload");
        let _ = reloaded.load_from_file(&cache_path).expect("reload");
        let _ = std::fs::remove_file(&cache_path);
        let _ = written;
    }

    #[test]
    fn pipeline_mode_and_preset_parsing() {
        assert_eq!(PipelineMode::parse(""), PipelineMode::Placebo);
        assert_eq!(PipelineMode::parse("placebo"), PipelineMode::Placebo);
        assert_eq!(PipelineMode::parse("LIBPLACEBO"), PipelineMode::Placebo);
        assert_eq!(PipelineMode::parse("cpu"), PipelineMode::Cpu);
        assert_eq!(PipelineMode::parse("software"), PipelineMode::Cpu);

        assert_eq!(PlaceboPreset::parse(""), PlaceboPreset::Balanced);
        assert_eq!(PlaceboPreset::parse("fast"), PlaceboPreset::Fast);
        assert_eq!(PlaceboPreset::parse("quality"), PlaceboPreset::Quality);
    }

    #[test]
    fn output_pool_kind_derives_distinct_encoder_pixel_formats() {
        assert_eq!(
            OutputPoolKind::from_encode_backend(""),
            Some(OutputPoolKind::Software)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("software"),
            Some(OutputPoolKind::Software)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("VAAPI"),
            Some(OutputPoolKind::Vaapi)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("cuda"),
            Some(OutputPoolKind::Cuda)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("NVENC"),
            Some(OutputPoolKind::Cuda)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("vulkan"),
            Some(OutputPoolKind::Vulkan)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("VULKAN"),
            Some(OutputPoolKind::Vulkan)
        );
        assert_eq!(OutputPoolKind::from_encode_backend("qsv"), None);
        assert_eq!(OutputPoolKind::from_encode_backend("videotoolbox"), None);
        assert_eq!(OutputPoolKind::from_encode_backend("unknown"), None);

        let cuda_key = OutputPoolKey::cuda(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let vaapi_key = OutputPoolKey::vaapi(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let vk_key = OutputPoolKey::vulkan(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let sw_key = OutputPoolKey::software(goby_libav::ffi::AV_PIX_FMT_YUV420P, 1920, 1080);
        let sw_10_key =
            OutputPoolKey::software(goby_libav::ffi::AV_PIX_FMT_YUV420P10LE, 1920, 1080);

        assert_ne!(cuda_key, vaapi_key);
        assert_ne!(cuda_key, vk_key);
        assert_ne!(vaapi_key, vk_key);
        assert_ne!(cuda_key, sw_key);
        assert_ne!(vaapi_key, sw_key);
        assert_ne!(vk_key, sw_key);

        // Regression guard for RFC v6 Wave 0: CUDA pool must derive AV_PIX_FMT_CUDA, never VAAPI.
        assert_eq!(cuda_key.encoder_pix_fmt(), goby_libav::ffi::AV_PIX_FMT_CUDA);
        assert_ne!(
            cuda_key.encoder_pix_fmt(),
            goby_libav::ffi::AV_PIX_FMT_VAAPI
        );
        assert_eq!(
            vaapi_key.encoder_pix_fmt(),
            goby_libav::ffi::AV_PIX_FMT_VAAPI
        );
        assert_eq!(
            vk_key.encoder_pix_fmt(),
            goby_libav::ffi::AV_PIX_FMT_VULKAN
        );
        assert_eq!(
            sw_key.encoder_pix_fmt(),
            goby_libav::ffi::AV_PIX_FMT_YUV420P
        );
        assert_eq!(
            sw_10_key.encoder_pix_fmt(),
            goby_libav::ffi::AV_PIX_FMT_YUV420P10LE
        );

        assert_eq!(
            cuda_key.hw_device_type(),
            goby_libav::ffi::AV_HWDEVICE_TYPE_CUDA
        );
        assert_eq!(
            vaapi_key.hw_device_type(),
            goby_libav::ffi::AV_HWDEVICE_TYPE_VAAPI
        );
        assert_eq!(
            vk_key.hw_device_type(),
            goby_libav::ffi::AV_HWDEVICE_TYPE_VULKAN
        );
        assert_eq!(
            sw_key.hw_device_type(),
            goby_libav::ffi::AV_HWDEVICE_TYPE_NONE
        );

        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Vulkan,
            goby_libav::ffi::AV_PIX_FMT_NV12
        )
        .is_ok());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Vulkan,
            goby_libav::ffi::AV_PIX_FMT_P010LE
        )
        .is_ok());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Vulkan,
            goby_libav::ffi::AV_PIX_FMT_VULKAN
        )
        .is_err());

        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Cuda,
            goby_libav::ffi::AV_PIX_FMT_NV12
        )
        .is_ok());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Cuda,
            goby_libav::ffi::AV_PIX_FMT_P010LE
        )
        .is_ok());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Cuda,
            goby_libav::ffi::AV_PIX_FMT_YUV420P
        )
        .is_err());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Vaapi,
            goby_libav::ffi::AV_PIX_FMT_VAAPI
        )
        .is_err());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Software,
            goby_libav::ffi::AV_PIX_FMT_CUDA
        )
        .is_err());
    }

    #[test]
    fn output_pool_key_slot_recycling_and_drop_safety() {
        assert!(OutputSurfacePool::new_software(
            goby_libav::ffi::AV_PIX_FMT_VAAPI,
            64,
            64,
            3
        )
        .is_err());
        assert!(OutputSurfacePool::new_software(
            goby_libav::ffi::AV_PIX_FMT_CUDA,
            64,
            64,
            3
        )
        .is_err());
        assert!(OutputSurfacePool::new_software(
            goby_libav::ffi::AV_PIX_FMT_NV12,
            0,
            64,
            3
        )
        .is_err());

        let key = OutputPoolKey::software(goby_libav::ffi::AV_PIX_FMT_NV12, 64, 64);
        let mut pool =
            OutputSurfacePool::new_software(goby_libav::ffi::AV_PIX_FMT_NV12, 64, 64, 3)
                .expect("alloc software output pool");
        assert!(pool.matches(&key));
        assert_eq!(pool.kind(), OutputPoolKind::Software);
        assert_eq!(pool.encoder_pix_fmt(), goby_libav::ffi::AV_PIX_FMT_NV12);
        assert!(pool.verify_frames_ctx().is_ok());
        assert!(pool.hw_frames_ctx().is_none());
        assert_eq!(pool.capacity(), 3);

        let mut other_res = key;
        other_res.height = 128;
        assert!(!pool.matches(&other_res));

        let mut other_fmt = key;
        other_fmt.sw_format = goby_libav::ffi::AV_PIX_FMT_P010LE;
        assert!(!pool.matches(&other_fmt));

        assert!(!pool.matches(&OutputPoolKey::cuda(
            goby_libav::ffi::AV_PIX_FMT_NV12,
            64,
            64
        )));
        assert!(!pool.matches(&OutputPoolKey::vaapi(
            goby_libav::ffi::AV_PIX_FMT_NV12,
            64,
            64
        )));

        assert_eq!(pool.acquire_slot_index(), 0);
        assert_eq!(pool.acquire_slot_index(), 1);
        assert_eq!(pool.acquire_slot_index(), 2);
        assert_eq!(pool.acquire_slot_index(), 0);

        let f1 = pool.alloc_frame().expect("alloc software pooled frame");
        let f2 = pool
            .alloc_frame()
            .expect("alloc second software pooled frame");
        unsafe {
            assert_eq!((*f1.as_ptr()).width, 64);
            assert_eq!((*f1.as_ptr()).height, 64);
            assert_eq!(
                (*f1.as_ptr()).format,
                goby_libav::ffi::AV_PIX_FMT_NV12 as i32
            );
            assert!((*f1.as_ptr()).hw_frames_ctx.is_null());
            assert!(!(*f1.as_ptr()).data[0].is_null());
            assert!(!(*f2.as_ptr()).data[0].is_null());
        }
        drop(f1);
        drop(f2);
        drop(pool);

        let mut overlay_cache = GpuBitmapOverlayCache::new();
        assert!(overlay_cache.needs_upload(42));
        overlay_cache.mark_uploaded(42);
        assert!(!overlay_cache.needs_upload(42));
        assert!(overlay_cache.needs_upload(43));
        overlay_cache.clear();
        assert!(overlay_cache.needs_upload(42));
    }

    #[test]
    fn strip_hdr_side_data_clears_avframe_hdr_metadata() {
        unsafe {
            let frame = goby_libav::ffi::av_frame_alloc();
            assert!(!frame.is_null());

            let sd_mdcv = goby_libav::ffi::av_frame_new_side_data(
                frame,
                goby_libav::ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
                16,
            );
            assert!(!sd_mdcv.is_null());
            let sd_dovi = goby_libav::ffi::av_frame_new_side_data(
                frame,
                goby_libav::ffi::AV_FRAME_DATA_DOVI_METADATA,
                16,
            );
            assert!(!sd_dovi.is_null());

            strip_hdr_side_data(frame);

            assert!(goby_libav::ffi::av_frame_get_side_data(
                frame,
                goby_libav::ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
            )
            .is_null());
            assert!(goby_libav::ffi::av_frame_get_side_data(
                frame,
                goby_libav::ffi::AV_FRAME_DATA_DOVI_METADATA,
            )
            .is_null());

            let mut f = frame;
            goby_libav::ffi::av_frame_free(&mut f);
        }
    }

    #[test]
    fn check_non_blank_luma_detects_blank_and_patterned_sw_frames() {
        unsafe {
            assert!(!check_non_blank_luma(ptr::null()));

            // 8-bit NV12 test frame.
            let mut nv12 = goby_libav::AvFrame::alloc().expect("alloc nv12");
            let fp = nv12.as_mut_ptr();
            (*fp).format = goby_libav::ffi::AV_PIX_FMT_NV12 as i32;
            (*fp).width = 64;
            (*fp).height = 64;
            assert!(goby_libav::ffi::av_frame_get_buffer(fp, 32) >= 0);

            let ls = (*fp).linesize[0] as usize;
            // All-zero black frame -> rejected.
            for r in 0..64usize {
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 64).fill(0);
            }
            assert!(!check_non_blank_luma(nv12.as_ptr()));

            // Flat TV-level black (16) -> rejected.
            for r in 0..64usize {
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 64).fill(16);
            }
            assert!(!check_non_blank_luma(nv12.as_ptr()));

            // Genuine gradient pattern -> accepted.
            for r in 0..64usize {
                let row = std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 64);
                for (c, px) in row.iter_mut().enumerate() {
                    *px = (32 + ((r * 3 + c * 2) % 180)) as u8;
                }
            }
            assert!(check_non_blank_luma(nv12.as_ptr()));

            // 10-bit P010LE test frame.
            let mut p010 = goby_libav::AvFrame::alloc().expect("alloc p010");
            let pfp = p010.as_mut_ptr();
            (*pfp).format = goby_libav::ffi::AV_PIX_FMT_P010LE as i32;
            (*pfp).width = 64;
            (*pfp).height = 64;
            assert!(goby_libav::ffi::av_frame_get_buffer(pfp, 32) >= 0);

            let pls = (*pfp).linesize[0] as usize;
            for r in 0..64usize {
                std::slice::from_raw_parts_mut((*pfp).data[0].add(r * pls), 128).fill(0);
            }
            assert!(!check_non_blank_luma(p010.as_ptr()));

            for r in 0..64usize {
                let row = std::slice::from_raw_parts_mut((*pfp).data[0].add(r * pls), 128);
                for c in 0..64usize {
                    let y10 = (128 + ((r * 8 + c * 4) % 700)) as u16;
                    let le = (y10 << 6).to_le_bytes();
                    row[c * 2] = le[0];
                    row[c * 2 + 1] = le[1];
                }
            }
            assert!(check_non_blank_luma(p010.as_ptr()));
        }
    }

    #[test]
    fn srt_and_vtt_conversion_produces_valid_ass_dialogues() {
        let srt = "\u{feff}1\r\n00:00:01,250 --> 00:00:03,500\r\n<i>Hello</i> <b>World</b>\r\nSecond line\r\n\r\n2\r\n00:01:02,000 --> 00:01:05,100\r\nNext cue\r\n";
        let ass = srt_or_vtt_to_ass(srt, 1280, 720);
        assert!(ass.contains("[Script Info]"));
        assert!(ass.contains("PlayResX: 1280"));
        assert!(ass.contains("PlayResY: 720"));
        assert!(ass.contains("Dialogue: 0,0:00:01.25,0:00:03.50,Default,,0,0,0,,{\\i1}Hello{\\i0} {\\b1}World{\\b0}\\NSecond line"));
        assert!(ass.contains("Dialogue: 0,0:01:02.00,0:01:05.10,Default,,0,0,0,,Next cue"));

        let vtt = "WEBVTT\n\nNOTE ignore me\n\n00:02.500 --> 00:04.750 align:middle\nWebVTT line\n";
        let ass_vtt = srt_or_vtt_to_ass(vtt, 1920, 1080);
        assert!(!ass_vtt.contains("ignore me"));
        assert!(ass_vtt.contains("Dialogue: 0,0:00:02.50,0:00:04.75,Default,,0,0,0,,WebVTT line"));
    }

    #[test]
    fn cpu_libass_renders_onto_yuv420p_frame_without_gpu() {
        if !ffi::has_libass() {
            return;
        }
        let ass_script = srt_or_vtt_to_ass(
            "1\n00:00:01,000 --> 00:00:03,000\nHELLO GOBY\n",
            320,
            180,
        );
        let mut renderer =
            AssOverlayRenderer::from_memory_cpu(ass_script.as_bytes(), "", 320, 180)
                .expect("AssOverlayRenderer::from_memory_cpu");

        unsafe {
            let mut frame = goby_libav::AvFrame::alloc().expect("alloc yuv420p");
            let fp = frame.as_mut_ptr();
            (*fp).format = goby_libav::ffi::AV_PIX_FMT_YUV420P as i32;
            (*fp).width = 320;
            (*fp).height = 180;
            assert!(goby_libav::ffi::av_frame_get_buffer(fp, 32) >= 0);

            let ls = (*fp).linesize[0] as usize;
            for r in 0..180usize {
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 320).fill(16);
            }
            // Inactive timestamp leaves frame untouched.
            renderer
                .render_onto_cpu_frame(100, fp)
                .expect("render inactive timestamp");
            // Active timestamp renders cleanly without requiring Vulkan pl_gpu.
            renderer
                .render_onto_cpu_frame(1500, fp)
                .expect("render active timestamp");
            assert!(
                check_non_blank_luma(fp),
                "expected libass CPU subtitle blend to paint non-blank luma pixels"
            );
        }
    }
}
