pub mod config;
pub mod device;
pub mod ffi;
pub mod interop;
pub mod overlay;
pub mod pool;

pub use config::{OutputPoolKey, PipelineMode, PlaceboPreset, RenderRequest};
pub use device::{
    PlCache, PlGpuContext, PlLog, PlVulkan, DEFAULT_CACHE_MAX_OBJECT_BYTES,
    DEFAULT_CACHE_MAX_TOTAL_BYTES,
};
pub use interop::{render_avframe, strip_hdr_side_data, FrameMappingKind};
pub use overlay::{BitmapOverlayCue, GpuBitmapOverlayCache, OverlayRect};
pub use pool::OutputSurfacePool;

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    #[test]
    fn libplacebo_version_and_capabilities() {
        let ver = ffi::api_version();
        assert!(ver >= 300, "unexpected PL_API_VER: {}", ver);
        let ver_str = ffi::version_string();
        assert!(!ver_str.is_empty() && ver_str != "unknown", "version='{}'", ver_str);
        assert!(ffi::has_vulkan(), "expected Debian Trixie libplacebo to include Vulkan support");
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
        assert_eq!(PipelineMode::parse(""), PipelineMode::AvFilter);
        assert_eq!(PipelineMode::parse("avfilter"), PipelineMode::AvFilter);
        assert_eq!(PipelineMode::parse("placebo"), PipelineMode::Placebo);
        assert_eq!(PipelineMode::parse("LIBPLACEBO"), PipelineMode::Placebo);

        assert_eq!(PlaceboPreset::parse(""), PlaceboPreset::Balanced);
        assert_eq!(PlaceboPreset::parse("fast"), PlaceboPreset::Fast);
        assert_eq!(PlaceboPreset::parse("quality"), PlaceboPreset::Quality);
    }

    #[test]
    fn output_pool_key_and_overlay_cache() {
        let key = OutputPoolKey {
            hw_type: 1,
            sw_format: 2,
            width: 1920,
            height: 1080,
        };
        let mut pool = OutputSurfacePool::new(key, 3);
        assert!(pool.matches(&key));
        assert_eq!(pool.acquire_slot_index(), 0);
        assert_eq!(pool.acquire_slot_index(), 1);
        assert_eq!(pool.acquire_slot_index(), 2);
        assert_eq!(pool.acquire_slot_index(), 0);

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
}
