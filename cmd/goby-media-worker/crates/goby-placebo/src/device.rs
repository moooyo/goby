use std::cell::Cell;
use std::ffi::CStr;
use std::fs;
use std::path::{Path, PathBuf};
use std::ptr;

use crate::ffi;

/// Physical device identity and Vulkan Video queue capabilities inspected from
/// an FFmpeg `AV_HWDEVICE_TYPE_VULKAN` context.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VulkanDeviceInfo {
    pub vendor_id: u32,
    pub device_id: u32,
    pub driver_version: u32,
    pub device_type: u32,
    pub encode_codecs: u32,
    pub decode_codecs: u32,
    pub device_name: String,
}

impl VulkanDeviceInfo {
    /// Returns `true` when the underlying Vulkan ICD reports
    /// `VK_PHYSICAL_DEVICE_TYPE_CPU` (e.g. Mesa Lavapipe).
    pub fn is_software_cpu(&self) -> bool {
        self.device_type == ffi::GOBY_VK_DEVICE_TYPE_CPU
    }

    /// Maps PCI vendor ID to Goby's canonical vendor name.
    pub fn vendor_name(&self) -> &'static str {
        match self.vendor_id {
            0x1002 => "amd",
            0x8086 => "intel",
            0x10de => "nvidia",
            _ => "unknown",
        }
    }

    pub fn supports_encode(&self, codec: &str) -> bool {
        let bit = vulkan_codec_bit(codec);
        bit != 0 && (self.encode_codecs & bit) != 0
    }

    pub fn supports_decode(&self, codec: &str) -> bool {
        let bit = vulkan_codec_bit(codec);
        bit != 0 && (self.decode_codecs & bit) != 0
    }
}

fn vulkan_codec_bit(codec: &str) -> u32 {
    if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
        ffi::GOBY_VK_CODEC_H264
    } else if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
        ffi::GOBY_VK_CODEC_HEVC
    } else if codec.eq_ignore_ascii_case("av1") {
        ffi::GOBY_VK_CODEC_AV1
    } else {
        0
    }
}

/// Inspects an FFmpeg `AVBufferRef` wrapping `AV_HWDEVICE_TYPE_VULKAN` to query
/// `VkPhysicalDeviceProperties` and Vulkan Video queue codec bitmasks.
///
/// # Safety
/// `vk_dev_ref` must be null or a valid pointer to a live `AVBufferRef`.
pub unsafe fn query_av_vulkan_device_info(
    vk_dev_ref: *const goby_libav::ffi::AVBufferRef,
) -> Result<VulkanDeviceInfo, String> {
    if vk_dev_ref.is_null() {
        return Err("null AVBufferRef passed to query_av_vulkan_device_info".to_string());
    }
    let mut raw: ffi::goby_pl_vulkan_info = std::mem::zeroed();
    let rc = ffi::goby_pl_vulkan_device_info(vk_dev_ref.cast::<ffi::AVBufferRef>(), &mut raw);
    if rc != 0 {
        return Err(format!(
            "goby_pl_vulkan_device_info failed with status {}",
            rc
        ));
    }
    let device_name = CStr::from_ptr(raw.device_name.as_ptr())
        .to_string_lossy()
        .into_owned();
    Ok(VulkanDeviceInfo {
        vendor_id: raw.vendor_id,
        device_id: raw.device_id,
        driver_version: raw.driver_version,
        device_type: raw.device_type,
        encode_codecs: raw.encode_codecs,
        decode_codecs: raw.decode_codecs,
        device_name,
    })
}

pub const DEFAULT_CACHE_MAX_OBJECT_BYTES: usize = 4 * 1024 * 1024;
pub const DEFAULT_CACHE_MAX_TOTAL_BYTES: usize = 64 * 1024 * 1024;

/// RAII wrapper over `pl_log`.
pub struct PlLog {
    raw: ffi::pl_log,
}

impl PlLog {
    pub fn new(level: ffi::pl_log_level) -> Result<Self, String> {
        let raw = unsafe { ffi::goby_pl_log_create(level as i32) };
        if raw.is_null() {
            return Err("pl_log_create returned null".to_string());
        }
        Ok(Self { raw })
    }

    pub fn as_raw(&self) -> ffi::pl_log {
        self.raw
    }
}

impl Drop for PlLog {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe { ffi::pl_log_destroy(&mut self.raw) };
        }
    }
}

/// RAII wrapper over `pl_cache` supporting atomic on-disk persistence.
pub struct PlCache {
    raw: ffi::pl_cache,
    path: Option<PathBuf>,
    dirty: Cell<bool>,
}

impl PlCache {
    pub fn new(max_object_bytes: usize, max_total_bytes: usize) -> Result<Self, String> {
        let raw = unsafe { ffi::goby_pl_cache_create(max_object_bytes, max_total_bytes) };
        if raw.is_null() {
            return Err("pl_cache_create returned null".to_string());
        }
        Ok(Self {
            raw,
            path: None,
            dirty: Cell::new(false),
        })
    }

    pub fn as_raw(&self) -> ffi::pl_cache {
        self.raw
    }

    pub fn set_path(&mut self, path: PathBuf) {
        self.path = Some(path);
    }

    pub fn mark_dirty(&self) {
        self.dirty.set(true);
    }

    pub fn is_dirty(&self) -> bool {
        self.dirty.get()
    }

    /// Loads serialized `pl_cache` entries from `path` if the file exists.
    pub fn load_from_file(&mut self, path: &Path) -> Result<bool, String> {
        self.path = Some(path.to_path_buf());
        let data = match fs::read(path) {
            Ok(bytes) => bytes,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(false),
            Err(err) => return Err(format!("read pl_cache '{}': {}", path.display(), err)),
        };
        if data.is_empty() {
            return Ok(false);
        }
        let ok = unsafe { ffi::goby_pl_cache_load_buf(self.raw, data.as_ptr(), data.len()) != 0 };
        Ok(ok)
    }

    fn write_snapshot(&self, path: &Path) -> Result<usize, String> {
        let needed = unsafe { ffi::goby_pl_cache_save_buf(self.raw, ptr::null_mut(), 0) };
        let mut buf = vec![0u8; needed];
        let written = if needed > 0 {
            unsafe { ffi::goby_pl_cache_save_buf(self.raw, buf.as_mut_ptr(), buf.len()) }
        } else {
            0
        };
        buf.truncate(written);

        if let Some(parent) = path.parent() {
            if !parent.as_os_str().is_empty() {
                fs::create_dir_all(parent).map_err(|e| {
                    format!("create pl_cache dir '{}': {}", parent.display(), e)
                })?;
            }
        }
        let tmp_name = format!(
            "{}.tmp.{}",
            path.file_name()
                .and_then(|s| s.to_str())
                .unwrap_or("pl_cache"),
            std::process::id()
        );
        let tmp_path = path.with_file_name(tmp_name);
        fs::write(&tmp_path, &buf)
            .map_err(|e| format!("write pl_cache tmp '{}': {}", tmp_path.display(), e))?;
        fs::rename(&tmp_path, path)
            .map_err(|e| format!("rename pl_cache '{}' -> '{}': {}", tmp_path.display(), path.display(), e))?;
        self.dirty.set(false);
        Ok(written)
    }

    /// Atomically serializes `pl_cache` to `path` via `.tmp.<pid>` + `rename`.
    pub fn save_to_file(&mut self, path: &Path) -> Result<usize, String> {
        let written = self.write_snapshot(path)?;
        self.path = Some(path.to_path_buf());
        Ok(written)
    }

    pub fn save_if_dirty(&self) -> Result<Option<usize>, String> {
        if !self.dirty.get() {
            return Ok(None);
        }
        let Some(ref path) = self.path else {
            return Ok(None);
        };
        self.write_snapshot(path).map(Some)
    }
}

impl Drop for PlCache {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe { ffi::pl_cache_destroy(&mut self.raw) };
        }
    }
}

/// RAII wrapper over `pl_vulkan` (owned standalone or imported from FFmpeg's `AVVulkanDeviceContext`).
pub struct PlVulkan {
    raw: ffi::pl_vulkan,
}

impl PlVulkan {
    pub fn create_headless(log: &PlLog, allow_software: bool) -> Result<Self, String> {
        let raw = unsafe {
            ffi::goby_pl_vulkan_create_headless(log.as_raw(), i32::from(allow_software))
        };
        if raw.is_null() {
            return Err("pl_vulkan_create returned null".to_string());
        }
        Ok(Self { raw })
    }

    /// Borrows an existing FFmpeg `AVBufferRef` wrapping `AVHWDeviceContext`
    /// (`AV_HWDEVICE_TYPE_VULKAN`). Caller must ensure `vk_dev_ref` outlives
    /// this `PlVulkan` instance.
    ///
    /// # Safety
    /// `vk_dev_ref` must be a valid non-null `AVBufferRef` pointing to a live
    /// `AVHWDeviceContext` of type `AV_HWDEVICE_TYPE_VULKAN` that remains valid
    /// until this `PlVulkan` is dropped.
    pub unsafe fn import_from_av_vulkan_ctx(
        log: &PlLog,
        vk_dev_ref: *const ffi::AVBufferRef,
    ) -> Result<Self, String> {
        if vk_dev_ref.is_null() {
            return Err("null AVBufferRef passed to pl_vulkan_import".to_string());
        }
        let raw = ffi::goby_pl_vulkan_import_av_ctx(log.as_raw(), vk_dev_ref);
        if raw.is_null() {
            return Err("pl_vulkan_import failed for AVVulkanDeviceContext".to_string());
        }
        Ok(Self { raw })
    }

    pub fn gpu(&self) -> ffi::pl_gpu {
        unsafe { ffi::goby_pl_vulkan_gpu(self.raw) }
    }
}

impl Drop for PlVulkan {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe { ffi::pl_vulkan_destroy(&mut self.raw) };
        }
    }
}

/// Process-wide GPU rendering context owning `pl_renderer` -> `pl_cache` ->
/// `pl_vulkan` -> `pl_log` in strict top-to-bottom Rust `Drop` order.
///
/// Accessed exclusively from the single owning helper worker thread (`!Send`,
/// `!Sync`).
pub struct PlGpuContext {
    tex_pool: *mut ffi::goby_pl_tex_pool,
    renderer: ffi::pl_renderer,
    cache: PlCache,
    vulkan: PlVulkan,
    _log: PlLog,
}

impl PlGpuContext {
    pub fn new_headless(
        allow_software: bool,
        cache_path: Option<&Path>,
    ) -> Result<Self, String> {
        let log = PlLog::new(ffi::PL_LOG_WARN)?;
        let vulkan = PlVulkan::create_headless(&log, allow_software)?;
        Self::from_parts(log, vulkan, cache_path)
    }

    /// # Safety
    /// `vk_dev_ref` must outlive the returned `PlGpuContext` (enforced by field
    /// declaration order in `PersistentHwState`).
    pub unsafe fn import_from_av_vulkan_ctx(
        vk_dev_ref: *const ffi::AVBufferRef,
        cache_path: Option<&Path>,
    ) -> Result<Self, String> {
        let log = PlLog::new(ffi::PL_LOG_WARN)?;
        let vulkan = PlVulkan::import_from_av_vulkan_ctx(&log, vk_dev_ref)?;
        Self::from_parts(log, vulkan, cache_path)
    }

    fn from_parts(
        log: PlLog,
        vulkan: PlVulkan,
        cache_path: Option<&Path>,
    ) -> Result<Self, String> {
        let mut cache = PlCache::new(
            DEFAULT_CACHE_MAX_OBJECT_BYTES,
            DEFAULT_CACHE_MAX_TOTAL_BYTES,
        )?;
        if let Some(path) = cache_path {
            let _ = cache.load_from_file(path);
        }
        let gpu = vulkan.gpu();
        if gpu.is_null() {
            return Err("pl_vulkan has null pl_gpu".to_string());
        }
        unsafe {
            ffi::pl_gpu_set_cache(gpu, cache.as_raw());
        }
        let renderer = unsafe { ffi::pl_renderer_create(log.as_raw(), gpu) };
        if renderer.is_null() {
            return Err("pl_renderer_create returned null".to_string());
        }
        let tex_pool = unsafe { ffi::goby_pl_tex_pool_create() };
        if tex_pool.is_null() {
            let mut rr = renderer;
            unsafe { ffi::pl_renderer_destroy(&mut rr) };
            return Err("goby_pl_tex_pool_create returned null".to_string());
        }
        Ok(Self {
            tex_pool,
            renderer,
            cache,
            vulkan,
            _log: log,
        })
    }

    pub fn renderer(&self) -> ffi::pl_renderer {
        self.renderer
    }

    pub fn gpu(&self) -> ffi::pl_gpu {
        self.vulkan.gpu()
    }

    pub fn tex_pool(&self) -> *mut ffi::goby_pl_tex_pool {
        self.tex_pool
    }

    /// Destroys all cached VA-API imported `pl_tex` handles and persistent
    /// software staging textures. Must be called before releasing or replacing
    /// any `AVHWFramesContext` whose surfaces were rendered through this context.
    pub fn clear_tex_pool(&self) {
        if !self.tex_pool.is_null() {
            unsafe { ffi::goby_pl_tex_pool_clear(self.tex_pool, self.vulkan.gpu()) };
        }
    }

    /// Waits for all pending GPU writes targeting the VA-API surface backing
    /// `dst` via per-plane `pl_tex_poll`, falling back to `pl_gpu_finish` if
    /// the surface is not cached in `tex_pool`.
    ///
    /// # Safety
    /// `dst` must be null or a valid pointer to an initialized `AVFrame`.
    pub unsafe fn wait_vaapi_frame(&self, dst: *const goby_libav::ffi::AVFrame) {
        ffi::goby_pl_wait_vaapi_frame(self.vulkan.gpu(), self.tex_pool, dst.cast::<ffi::AVFrame>());
    }

    /// Resets `pl_renderer` temporal state (peak-detection rolling average and
    /// deinterlace history) on seek in O(1) without destroying the context.
    pub fn flush_cache(&self) {
        if !self.renderer.is_null() {
            unsafe { ffi::pl_renderer_flush_cache(self.renderer) };
        }
    }

    pub fn mark_cache_dirty(&self) {
        self.cache.mark_dirty();
    }

    pub fn save_cache_if_dirty(&self) -> Result<Option<usize>, String> {
        self.cache.save_if_dirty()
    }
}

impl Drop for PlGpuContext {
    fn drop(&mut self) {
        let _ = self.cache.save_if_dirty();
        let gpu = self.vulkan.gpu();
        if !self.tex_pool.is_null() {
            unsafe { ffi::goby_pl_tex_pool_destroy(&mut self.tex_pool, gpu) };
        }
        if !self.renderer.is_null() {
            unsafe { ffi::pl_renderer_destroy(&mut self.renderer) };
        }
        // Detach cache from pl_gpu before cache drops.
        if !gpu.is_null() {
            unsafe { ffi::pl_gpu_set_cache(gpu, ptr::null_mut()) };
        }
    }
}
