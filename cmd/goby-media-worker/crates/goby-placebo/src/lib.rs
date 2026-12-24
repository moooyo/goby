pub mod atlas;
pub mod config;
pub mod device;
pub mod ffi;
pub mod interop;
pub mod overlay;
pub mod pool;
pub mod probe;
pub mod tex_pool;

pub use config::{
    is_hw_pixel_format, validate_output_pool_sw_format, OutputPoolKey, OutputPoolKind,
    PipelineMode, PlaceboPreset, RenderRequest,
};
pub use device::{
    query_av_vulkan_device_info, PlCache, PlGpuContext, PlLog, PlVulkan, VulkanDeviceInfo,
    DEFAULT_CACHE_MAX_OBJECT_BYTES, DEFAULT_CACHE_MAX_TOTAL_BYTES,
};
pub use interop::{
    check_non_blank_luma, render_frame_auto, render_frame_with_overlays,
    render_frame_with_overlays_ex, set_qsv_vaapi_parent_device, set_shared_vulkan_device,
    strip_hdr_side_data, vulkan_frame_sem_value, wait_vaapi_frame,
};
pub use overlay::{
    BitmapOverlayCue, BitmapOverlayRectRef, GpuBitmapOverlayCache, GpuMonoOverlayCache,
    MonoOverlayRectRef, OverlayRect,
};
pub use pool::OutputSurfacePool;
pub use probe::warmup_passes;
pub use tex_pool::{
    FramesPoolKey, PlTexPool, VaapiTexKey, CUDA_VK_FRAMES_CACHE_CAP, VAAPI_TEX_CACHE_CAP,
};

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
        assert_eq!(
            OutputPoolKind::from_encode_backend("qsv"),
            Some(OutputPoolKind::Qsv)
        );
        assert_eq!(
            OutputPoolKind::from_encode_backend("QSV"),
            Some(OutputPoolKind::Qsv)
        );
        assert_eq!(OutputPoolKind::from_encode_backend("videotoolbox"), None);
        assert_eq!(OutputPoolKind::from_encode_backend("unknown"), None);

        let cuda_key = OutputPoolKey::cuda(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let vaapi_key = OutputPoolKey::vaapi(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let qsv_key = OutputPoolKey::qsv(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let vk_key = OutputPoolKey::vulkan(goby_libav::ffi::AV_PIX_FMT_NV12, 1920, 1080);
        let sw_key = OutputPoolKey::software(goby_libav::ffi::AV_PIX_FMT_YUV420P, 1920, 1080);
        let sw_10_key =
            OutputPoolKey::software(goby_libav::ffi::AV_PIX_FMT_YUV420P10LE, 1920, 1080);

        assert_ne!(cuda_key, vaapi_key);
        assert_ne!(cuda_key, qsv_key);
        assert_ne!(vaapi_key, qsv_key);
        assert_ne!(qsv_key, vk_key);
        assert_ne!(qsv_key, sw_key);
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
        assert_eq!(qsv_key.encoder_pix_fmt(), goby_libav::ffi::AV_PIX_FMT_QSV);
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
            qsv_key.hw_device_type(),
            goby_libav::ffi::AV_HWDEVICE_TYPE_QSV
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
            OutputPoolKind::Qsv,
            goby_libav::ffi::AV_PIX_FMT_NV12
        )
        .is_ok());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Qsv,
            goby_libav::ffi::AV_PIX_FMT_P010LE
        )
        .is_ok());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Qsv,
            goby_libav::ffi::AV_PIX_FMT_QSV
        )
        .is_err());
        assert!(validate_output_pool_sw_format(
            OutputPoolKind::Qsv,
            goby_libav::ffi::AV_PIX_FMT_YUV420P
        )
        .is_err());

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
    fn tex_pool_lifecycle_create_clear_and_destroy_is_safe() {
        unsafe {
            let mut pool = PlTexPool::new();
            assert_eq!(pool.vaapi_count(), 0);
            pool.wait_vaapi_frame(ptr::null(), ptr::null());
            let rc = ffi::goby_pl_render_frame(
                ptr::null_mut(),
                ptr::null(),
                ptr::null(),
                ptr::null_mut(),
                0,
                0,
                0,
                0,
                ptr::null_mut(),
                ptr::null(),
                0,
                0,
            );
            assert_eq!(rc, -1);
            pool.clear(ptr::null());
            assert_eq!(pool.vaapi_count(), 0);
        }
    }

    #[test]
    fn vulkan_device_info_helpers_and_null_guards() {
        unsafe {
            assert!(query_av_vulkan_device_info(ptr::null()).is_err());
            assert_eq!(vulkan_frame_sem_value(ptr::null()), 0);
        }
        let info = VulkanDeviceInfo {
            vendor_id: 0x1002,
            device_id: 0x744c,
            driver_version: 0x0600_0001,
            device_type: ffi::GOBY_VK_DEVICE_TYPE_DISCRETE_GPU,
            encode_codecs: ffi::GOBY_VK_CODEC_H264 | ffi::GOBY_VK_CODEC_HEVC,
            decode_codecs: ffi::GOBY_VK_CODEC_H264
                | ffi::GOBY_VK_CODEC_HEVC
                | ffi::GOBY_VK_CODEC_AV1,
            device_name: "AMD Radeon RX 7900".to_string(),
        };
        assert!(!info.is_software_cpu());
        assert_eq!(info.vendor_name(), "amd");
        assert!(info.supports_encode("h264"));
        assert!(info.supports_encode("HEVC"));
        assert!(!info.supports_encode("av1"));
        assert!(info.supports_decode("av1"));
        assert!(!info.supports_decode("vp9"));

        let cpu_info = VulkanDeviceInfo {
            vendor_id: 0x10005,
            device_id: 0,
            driver_version: 1,
            device_type: ffi::GOBY_VK_DEVICE_TYPE_CPU,
            encode_codecs: 0,
            decode_codecs: 0,
            device_name: "llvmpipe".to_string(),
        };
        assert!(cpu_info.is_software_cpu());
        assert_eq!(cpu_info.vendor_name(), "unknown");
    }

    #[test]
    fn vulkan_shared_device_zero_copy_nv12_p010_overlay_and_timeline_sem() {
        let require_vk = PipelineMode::allow_sw_vulkan_from_env();
        let mut vk_raw: *mut goby_libav::ffi::AVBufferRef = ptr::null_mut();
        let create_rc = unsafe {
            goby_libav::ffi::av_hwdevice_ctx_create(
                &mut vk_raw,
                goby_libav::ffi::AV_HWDEVICE_TYPE_VULKAN,
                ptr::null(),
                ptr::null_mut(),
                0,
            )
        };
        if create_rc < 0 || vk_raw.is_null() {
            if require_vk {
                panic!(
                    "GOBY_PLACEBO_ALLOW_SW_VULKAN=1 set, but av_hwdevice_ctx_create(VULKAN) failed: {}",
                    goby_libav::av_err_string(create_rc)
                );
            }
            eprintln!("skipping real Vulkan render test: no Vulkan ICD available");
            return;
        }
        let vk_dev = goby_libav::AvBufferRef::from_raw(vk_raw).expect("valid vk AvBufferRef");

        let info = unsafe { query_av_vulkan_device_info(vk_dev.as_ptr()) }
            .expect("query_av_vulkan_device_info");
        assert!(
            !info.device_name.is_empty(),
            "expected non-empty VkPhysicalDeviceProperties.deviceName"
        );
        assert!(
            info.vendor_id != 0,
            "expected non-zero VkPhysicalDeviceProperties.vendorID"
        );
        if info.is_software_cpu() && !require_vk {
            eprintln!(
                "skipping real Vulkan render test on software ICD '{}' without GOBY_PLACEBO_ALLOW_SW_VULKAN=1",
                info.device_name
            );
            return;
        }

        let pl_ctx = unsafe {
            PlGpuContext::import_from_av_vulkan_ctx(
                vk_dev.as_ptr().cast::<ffi::AVBufferRef>(),
                None,
            )
        }
        .expect("import shared AVVulkanDeviceContext into PlGpuContext");

        // Build a patterned 10-bit HDR10 (BT.2020 + PQ) P010LE source frame.
        let (w, h) = (128i32, 128i32);
        let mut hdr_src = goby_libav::AvFrame::alloc().expect("alloc hdr_src");
        unsafe {
            let fp = hdr_src.as_mut_ptr();
            (*fp).format = goby_libav::ffi::AV_PIX_FMT_P010LE as i32;
            (*fp).width = w;
            (*fp).height = h;
            (*fp).color_primaries = goby_libav::ffi::AVCOL_PRI_BT2020;
            (*fp).color_trc = goby_libav::ffi::AVCOL_TRC_SMPTE2084;
            (*fp).colorspace = goby_libav::ffi::AVCOL_SPC_BT2020_NCL;
            (*fp).color_range = goby_libav::ffi::AVCOL_RANGE_MPEG;
            assert!(goby_libav::ffi::av_frame_get_buffer(fp, 32) >= 0);

            let y_ls = (*fp).linesize[0] as usize;
            let uv_ls = (*fp).linesize[1] as usize;
            for r in 0..(h as usize) {
                let row = (*fp).data[0].add(r * y_ls).cast::<u16>();
                for c in 0..(w as usize) {
                    let y10 = (128 + ((r * 5 + c * 4) % 720)) as u16;
                    *row.add(c) = y10 << 6;
                }
            }
            for r in 0..((h / 2) as usize) {
                let row = (*fp).data[1].add(r * uv_ls).cast::<u16>();
                for c in 0..(w as usize) {
                    *row.add(c) = 512u16 << 6;
                }
            }
        }

        // Case A: HDR10 -> SDR BT.2390 tone-map into 8-bit NV12 AV_PIX_FMT_VULKAN
        // with a GPU RGBA8 bitmap subtitle overlay and async timeline-semaphore flush.
        {
            let mut pool_nv12 = OutputSurfacePool::new_vulkan(
                &vk_dev,
                goby_libav::ffi::AV_PIX_FMT_NV12,
                w,
                h,
                4,
            )
            .expect("OutputSurfacePool::new_vulkan NV12");
            let mut dst_nv12 = pool_nv12.alloc_frame().expect("alloc NV12 AV_PIX_FMT_VULKAN");

            let sub_rgba = vec![255u8; 32 * 16 * 4];
            let mut bmp_cache = GpuBitmapOverlayCache::new();
            bmp_cache
                .sync_cue(
                    &pl_ctx,
                    1,
                    w,
                    h,
                    &[BitmapOverlayRectRef {
                        x: 48,
                        y: 96,
                        w: 32,
                        h: 16,
                        rgba: &sub_rgba,
                    }],
                )
                .expect("sync GPU bitmap subtitle overlay");

            let req_tm = RenderRequest {
                preset: PlaceboPreset::Balanced,
                preserve_hdr: false,
                deinterlace: false,
            };
            unsafe {
                render_frame_with_overlays_ex(
                    &pl_ctx,
                    hdr_src.as_ptr(),
                    dst_nv12.as_mut_ptr(),
                    &req_tm,
                    Some(&mut bmp_cache),
                    None,
                    false,
                )
                .expect("HDR10 -> NV12 AV_PIX_FMT_VULKAN render with overlay");

                let sem_val = vulkan_frame_sem_value(dst_nv12.as_ptr());
                eprintln!(
                    "real Vulkan NV12 render ok: device='{}' vendor=0x{:04x} sem_value={}",
                    info.device_name, info.vendor_id, sem_val
                );
                assert!(
                    sem_val > 0,
                    "expected NV12 AVVkFrame timeline semaphore to advance, got {}",
                    sem_val
                );
                assert!(
                    check_non_blank_luma(dst_nv12.as_ptr()),
                    "expected non-blank luma downloaded from NV12 AV_PIX_FMT_VULKAN"
                );
                assert_eq!(
                    (*dst_nv12.as_ptr()).color_primaries,
                    goby_libav::ffi::AVCOL_PRI_BT709
                );
                assert_eq!(
                    (*dst_nv12.as_ptr()).color_trc,
                    goby_libav::ffi::AVCOL_TRC_BT709
                );
            }
        }

        // Case B: HDR10 PreserveHDR into 10-bit P010LE AV_PIX_FMT_VULKAN with a
        // GPU R8 monochrome glyph overlay and async timeline-semaphore flush.
        {
            let mut pool_p010 = OutputSurfacePool::new_vulkan(
                &vk_dev,
                goby_libav::ffi::AV_PIX_FMT_P010LE,
                w,
                h,
                4,
            )
            .expect("OutputSurfacePool::new_vulkan P010LE");
            let mut dst_p010 = pool_p010
                .alloc_frame()
                .expect("alloc P010LE AV_PIX_FMT_VULKAN");

            let glyph_r8 = vec![240u8; 24 * 12];
            let mut mono_cache = GpuMonoOverlayCache::new();
            mono_cache
                .sync_rects(
                    &pl_ctx,
                    w,
                    h,
                    &[MonoOverlayRectRef {
                        dst_x: 16,
                        dst_y: 80,
                        w: 24,
                        h: 12,
                        stride: 24,
                        color_rgba: 0xFFFF_FF00, // opaque white (A = 255 - 0x00)
                        bitmap: &glyph_r8,
                    }],
                )
                .expect("sync GPU mono glyph overlay");

            let req_hdr = RenderRequest {
                preset: PlaceboPreset::Balanced,
                preserve_hdr: true,
                deinterlace: false,
            };
            unsafe {
                render_frame_with_overlays_ex(
                    &pl_ctx,
                    hdr_src.as_ptr(),
                    dst_p010.as_mut_ptr(),
                    &req_hdr,
                    None,
                    Some(&mut mono_cache),
                    false,
                )
                .expect("HDR10 PreserveHDR -> P010LE AV_PIX_FMT_VULKAN render with overlay");

                let sem_val = vulkan_frame_sem_value(dst_p010.as_ptr());
                eprintln!(
                    "real Vulkan P010LE render ok: device='{}' vendor=0x{:04x} sem_value={}",
                    info.device_name, info.vendor_id, sem_val
                );
                assert!(
                    sem_val > 0,
                    "expected P010LE AVVkFrame timeline semaphore to advance, got {}",
                    sem_val
                );
                assert!(
                    check_non_blank_luma(dst_p010.as_ptr()),
                    "expected non-blank luma downloaded from P010LE AV_PIX_FMT_VULKAN"
                );
                assert_eq!(
                    (*dst_p010.as_ptr()).color_primaries,
                    goby_libav::ffi::AVCOL_PRI_BT2020
                );
                assert_eq!(
                    (*dst_p010.as_ptr()).color_trc,
                    goby_libav::ffi::AVCOL_TRC_SMPTE2084
                );
            }
        }

        drop(pl_ctx);
        drop(vk_dev);
    }
}
