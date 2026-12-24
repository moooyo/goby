use std::cell::{Cell, RefCell};
use std::ffi::{c_int, c_void};
use std::path::Path;
use std::ptr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Mutex;

use goby_helper_wire::HelloPayload;
use goby_libav::{
    av_err_string, ffi, libav_version_string, to_cstring, AvBufferRef, AvFrame,
};

use crate::hw_probe::{
    hw_probe_fingerprint, micro_probe_hw_encoder_with_opt, read_driver_version_hint,
    read_drm_pci_ids,
};
use crate::session::{CachedStreamSession, StreamSessionKey};

pub struct CachedDecHwFrames {
    pub frames_ctx: AvBufferRef,
    pub hw_type: ffi::AVHWDeviceType,
    pub sw_format: ffi::AVPixelFormat,
    pub width: i32,
    pub height: i32,
}

/// Persistent GPU device contexts & caches kept warm in resident helper memory
/// across consecutive seek/transcode jobs.
///
/// Accessed exclusively from the single owning worker thread (`1 Process = 1
/// Fault Domain`, zero `Send`/`Sync` sharing); `RefCell` permits safe
/// synchronous borrowing inside libavcodec's `hw_get_format` callback.
///
/// Drop order matters: `cached_stream`, `pl_output_pool`, `cached_dec_hw_frames`,
/// and `pl_ctx` hold libav/Vulkan references into `vulkan_ctx`, `hw_device_ctx`,
/// and `vaapi_parent_ctx`, and therefore MUST be declared before the device
/// contexts (`vaapi_parent_ctx` drops last).
pub struct PersistentHwState {
    pub cached_stream: RefCell<Option<CachedStreamSession>>,
    pub pl_output_pool: RefCell<Option<goby_placebo::OutputSurfacePool>>,
    /// Protected by `Mutex` because libavcodec's `hw_get_format` callback may
    /// read it from the Stage 1 scoped decode thread while the owning thread
    /// runs Stage 2.
    pub cached_dec_hw_frames: Mutex<Option<CachedDecHwFrames>>,
    pub pl_ctx: Option<goby_placebo::PlGpuContext>,
    /// True only when `pl_ctx` was imported directly from `self.vulkan_ctx`
    /// (shared `VkDevice`), allowing zero-copy `AV_PIX_FMT_VULKAN` wrapping.
    pub pl_vulkan_shared: bool,
    pub vulkan_ctx: Option<AvBufferRef>,
    pub hw_device_ctx: Option<AvBufferRef>,
    pub vaapi_parent_ctx: Option<AvBufferRef>,
    pub hw_device_type: ffi::AVHWDeviceType,
    pub hw_context_warm: bool,
    pub hw_backend: String,
    pub hw_device: String,
    pub qsv_low_power: bool,
    pub dec_frames_epoch: AtomicU64,
    pub pl_output_pool_epoch: Cell<u64>,
    /// True while Stage 1 of the 3-stage async pipeline is running on a scoped
    /// worker thread, preventing `hw_get_format` from mutating `!Sync` GPU
    /// state (`pl_ctx`) on a mid-stream resolution change.
    pub async_stage1_active: AtomicBool,
    /// Latched by Stage 1 if a mid-stream resolution change occurred during
    /// `hw_get_format`; drained on the owning thread once the scope joins.
    pub async_dec_frames_dirty: AtomicBool,
}

/// RAII guard marking Stage 1 active for the duration of the 3-stage pipeline
/// scope and reconciling any deferred decoder-pool invalidation on drop.
pub struct AsyncStage1Guard<'a> {
    hw: &'a PersistentHwState,
}

impl Drop for AsyncStage1Guard<'_> {
    fn drop(&mut self) {
        self.hw.async_stage1_active.store(false, Ordering::Release);
        if self.hw.async_dec_frames_dirty.swap(false, Ordering::AcqRel) {
            self.hw.invalidate_dec_hw_frames();
            self.hw.dec_frames_epoch.fetch_add(1, Ordering::AcqRel);
        }
    }
}

impl Default for PersistentHwState {
    fn default() -> Self {
        Self::new()
    }
}

impl PersistentHwState {
    pub fn new() -> Self {
        Self {
            cached_stream: RefCell::new(None),
            pl_output_pool: RefCell::new(None),
            cached_dec_hw_frames: Mutex::new(None),
            pl_ctx: None,
            pl_vulkan_shared: false,
            vulkan_ctx: None,
            hw_device_ctx: None,
            vaapi_parent_ctx: None,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_NONE,
            hw_context_warm: false,
            hw_backend: "software".to_string(),
            hw_device: String::new(),
            qsv_low_power: false,
            dec_frames_epoch: AtomicU64::new(0),
            pl_output_pool_epoch: Cell::new(0),
            async_stage1_active: AtomicBool::new(false),
            async_dec_frames_dirty: AtomicBool::new(false),
        }
    }

    pub fn enter_async_stage1(&self) -> AsyncStage1Guard<'_> {
        self.async_dec_frames_dirty.store(false, Ordering::Release);
        self.async_stage1_active.store(true, Ordering::Release);
        AsyncStage1Guard { hw: self }
    }

    #[allow(dead_code)]
    pub fn software_only() -> Self {
        Self::new()
    }

    pub fn invalidate_stream_session(&self) {
        let old = self.cached_stream.borrow_mut().take();
        if old.is_some() {
            // Destroy cached imported GPU textures before releasing the old
            // decoder's AVHWFramesContext.
            self.clear_placebo_tex_pool();
            drop(old);
        }
    }

    pub fn take_cached_stream(&self, key: &StreamSessionKey) -> Option<CachedStreamSession> {
        let mut slot = self.cached_stream.borrow_mut();
        if let Some(sess) = slot.as_ref() {
            if sess.matches(key, self) {
                return slot.take();
            }
        }
        // Drop any mismatched stream immediately so its open file descriptor and
        // codec buffers are reclaimed before opening a different stream. Clear
        // libplacebo's texture pool first so imported VA-API/CUDA/QSV handles
        // are destroyed before the old decoder's AVHWFramesContext drops.
        let mismatched = slot.take();
        drop(slot);
        if mismatched.is_some() {
            self.clear_placebo_tex_pool();
            drop(mismatched);
        }
        None
    }

    pub fn return_cached_stream(&self, sess: CachedStreamSession) {
        *self.cached_stream.borrow_mut() = Some(sess);
    }

    pub fn invalidate_pl_output_pool(&self) {
        self.clear_placebo_tex_pool();
        if self.pl_output_pool.borrow_mut().take().is_some() {
            self.pl_output_pool_epoch
                .set(self.pl_output_pool_epoch.get().wrapping_add(1));
        }
    }

    pub fn pl_output_pool_epoch(&self) -> u64 {
        self.pl_output_pool_epoch.get()
    }

    pub fn flush_placebo_cache(&self) {
        if let Some(ref ctx) = self.pl_ctx {
            ctx.flush_cache();
        }
    }

    pub fn clear_placebo_tex_pool(&self) {
        if let Some(ref ctx) = self.pl_ctx {
            ctx.clear_tex_pool();
        }
    }

    /// Returns the warm hardware device context backing an output pool of `kind`,
    /// or `None` for software pools or when no matching device is active.
    pub fn output_pool_device_ref(
        &self,
        kind: goby_placebo::OutputPoolKind,
    ) -> Option<&AvBufferRef> {
        match kind {
            goby_placebo::OutputPoolKind::Software => None,
            goby_placebo::OutputPoolKind::Vaapi => {
                if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_VAAPI {
                    self.hw_device_ctx.as_ref()
                } else if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_QSV {
                    self.vaapi_parent_ctx.as_ref()
                } else {
                    None
                }
            }
            goby_placebo::OutputPoolKind::Qsv => {
                if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_QSV
                    && self.vaapi_parent_ctx.is_some()
                {
                    self.hw_device_ctx.as_ref()
                } else {
                    None
                }
            }
            goby_placebo::OutputPoolKind::Cuda => {
                if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_CUDA {
                    self.hw_device_ctx.as_ref()
                } else {
                    None
                }
            }
            goby_placebo::OutputPoolKind::Vulkan => self.vulkan_ctx.as_ref(),
        }
    }

    /// Reuses or allocates a typed `OutputSurfacePool` (Software, VA-API, QSV,
    /// CUDA, or native Vulkan Video) matching `key`. Returns `Ok(Some(frames_ref))`
    /// for hardware pools and `Ok(None)` for software pools.
    pub fn ensure_placebo_output_pool(
        &self,
        key: goby_placebo::OutputPoolKey,
        pool_size: usize,
    ) -> Result<Option<AvBufferRef>, String> {
        goby_placebo::validate_output_pool_sw_format(key.kind, key.sw_format)?;
        let expected_dev = match key.kind {
            goby_placebo::OutputPoolKind::Software => None,
            goby_placebo::OutputPoolKind::Vaapi => Some(
                self.output_pool_device_ref(goby_placebo::OutputPoolKind::Vaapi)
                    .ok_or_else(|| {
                        "no VA-API device context available for placebo output pool".to_string()
                    })?,
            ),
            goby_placebo::OutputPoolKind::Qsv => Some(
                self.output_pool_device_ref(goby_placebo::OutputPoolKind::Qsv)
                    .ok_or_else(|| {
                        "no QSV device context with vaapi_parent_ctx available for placebo output pool"
                            .to_string()
                    })?,
            ),
            goby_placebo::OutputPoolKind::Cuda => Some(
                self.output_pool_device_ref(goby_placebo::OutputPoolKind::Cuda)
                    .ok_or_else(|| {
                        "no CUDA device context available for placebo output pool".to_string()
                    })?,
            ),
            goby_placebo::OutputPoolKind::Vulkan => Some(
                self.output_pool_device_ref(goby_placebo::OutputPoolKind::Vulkan)
                    .ok_or_else(|| {
                        "no Vulkan device context available for placebo output pool".to_string()
                    })?,
            ),
        };

        let mut slot = self.pl_output_pool.borrow_mut();
        if let Some(ref existing) = *slot {
            if existing.matches(&key) && existing.verify_frames_ctx().is_ok() {
                match expected_dev {
                    None => {
                        if existing.hw_frames_ctx().is_none() {
                            return Ok(None);
                        }
                    }
                    Some(dev) => {
                        if existing.frames_ctx_device_addr() == Some(dev.data_addr()) {
                            if let Some(frames_ref) =
                                existing.hw_frames_ctx().and_then(|r| r.try_clone())
                            {
                                return Ok(Some(frames_ref));
                            }
                        }
                    }
                }
            }
        }
        // Destroy any imported VA-API pl_tex handles referencing the old pool
        // before dropping its AVHWFramesContext.
        if slot.is_some() {
            self.clear_placebo_tex_pool();
        }
        // Release any mismatched pool before allocating a new one.
        slot.take();

        let pool = match key.kind {
            goby_placebo::OutputPoolKind::Software => goby_placebo::OutputSurfacePool::new_software(
                key.sw_format,
                key.width,
                key.height,
                pool_size,
            )?,
            goby_placebo::OutputPoolKind::Vaapi => goby_placebo::OutputSurfacePool::new_vaapi(
                expected_dev.expect("vaapi device validated above"),
                key.sw_format,
                key.width,
                key.height,
                pool_size,
            )?,
            goby_placebo::OutputPoolKind::Qsv => {
                let vaapi_parent = self.vaapi_parent_ctx.as_ref().ok_or_else(|| {
                    "QSV placebo output pool requires vaapi_parent_ctx".to_string()
                })?;
                goby_placebo::OutputSurfacePool::new_qsv(
                    vaapi_parent,
                    expected_dev.expect("qsv device validated above"),
                    key.sw_format,
                    key.width,
                    key.height,
                    pool_size,
                )?
            }
            goby_placebo::OutputPoolKind::Cuda => goby_placebo::OutputSurfacePool::new_cuda(
                expected_dev.expect("cuda device validated above"),
                key.sw_format,
                key.width,
                key.height,
                pool_size,
            )?,
            goby_placebo::OutputPoolKind::Vulkan => goby_placebo::OutputSurfacePool::new_vulkan(
                expected_dev.expect("vulkan device validated above"),
                key.sw_format,
                key.width,
                key.height,
                pool_size,
            )?,
        };
        let frames_ref = if key.kind.is_hardware() {
            Some(
                pool.hw_frames_ctx()
                    .and_then(|r| r.try_clone())
                    .ok_or_else(|| {
                        format!(
                            "{} OutputSurfacePool missing AVHWFramesContext",
                            key.kind.as_str()
                        )
                    })?,
            )
        } else {
            None
        };
        *slot = Some(pool);
        self.pl_output_pool_epoch
            .set(self.pl_output_pool_epoch.get().wrapping_add(1));
        Ok(frames_ref)
    }

    pub fn ensure_vaapi_output_pool(
        &self,
        sw_format: ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<AvBufferRef, String> {
        self.ensure_placebo_output_pool(
            goby_placebo::OutputPoolKey::vaapi(sw_format, width, height),
            pool_size,
        )?
        .ok_or_else(|| "VA-API OutputSurfacePool missing AVHWFramesContext".to_string())
    }

    pub fn ensure_qsv_output_pool(
        &self,
        sw_format: ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<AvBufferRef, String> {
        self.ensure_placebo_output_pool(
            goby_placebo::OutputPoolKey::qsv(sw_format, width, height),
            pool_size,
        )?
        .ok_or_else(|| "QSV OutputSurfacePool missing AVHWFramesContext".to_string())
    }

    pub fn ensure_cuda_output_pool(
        &self,
        sw_format: ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<AvBufferRef, String> {
        self.ensure_placebo_output_pool(
            goby_placebo::OutputPoolKey::cuda(sw_format, width, height),
            pool_size,
        )?
        .ok_or_else(|| "CUDA OutputSurfacePool missing AVHWFramesContext".to_string())
    }

    pub fn ensure_vulkan_output_pool(
        &self,
        sw_format: ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<AvBufferRef, String> {
        self.ensure_placebo_output_pool(
            goby_placebo::OutputPoolKey::vulkan(sw_format, width, height),
            pool_size,
        )?
        .ok_or_else(|| "Vulkan OutputSurfacePool missing AVHWFramesContext".to_string())
    }

    /// Flushes dirty `pl_cache` entries to disk when the helper goes idle.
    pub fn on_idle(&self) {
        if let Some(ref ctx) = self.pl_ctx {
            let _ = ctx.save_cache_if_dirty();
        }
    }

    /// Verifies that the active `pl_output_pool` matches `expected_key` and
    /// `expected_frames_data_addr` (for hardware pools) or has no hardware
    /// frames context (for software pools).
    pub fn verify_active_pl_output_pool(
        &self,
        expected_key: &goby_placebo::OutputPoolKey,
        expected_frames_data_addr: Option<usize>,
    ) -> Result<(), String> {
        let slot = self.pl_output_pool.borrow();
        let pool = slot
            .as_ref()
            .ok_or_else(|| "pl_output_pool is not initialized".to_string())?;
        if !pool.matches(expected_key) {
            return Err(format!(
                "pl_output_pool key mismatch: active {:?}, expected {:?}",
                pool.key(),
                expected_key
            ));
        }
        pool.verify_frames_ctx()?;
        if expected_key.kind.is_hardware() {
            let active_addr = pool.hw_frames_ctx().map(|r| r.data_addr());
            if active_addr.is_none() || active_addr != expected_frames_data_addr {
                return Err(format!(
                    "pl_output_pool {} AVHWFramesContext mismatch: active {:?}, expected {:?}",
                    expected_key.kind.as_str(),
                    active_addr,
                    expected_frames_data_addr
                ));
            }
        } else if expected_frames_data_addr.is_some() || pool.hw_frames_ctx().is_some() {
            return Err(
                "software pl_output_pool must not carry or expect an AVHWFramesContext".to_string(),
            );
        }
        Ok(())
    }

    /// Allocates a fresh pooled `AvFrame` from the active `pl_output_pool` after
    /// verifying that the pool strictly matches `expected_key` and
    /// `expected_frames_data_addr`.
    pub fn alloc_placebo_output_frame(
        &self,
        expected_key: &goby_placebo::OutputPoolKey,
        expected_frames_data_addr: Option<usize>,
    ) -> Result<AvFrame, String> {
        self.verify_active_pl_output_pool(expected_key, expected_frames_data_addr)?;
        let mut slot = self.pl_output_pool.borrow_mut();
        let pool = slot
            .as_mut()
            .ok_or_else(|| "pl_output_pool is not initialized".to_string())?;
        pool.alloc_frame()
    }

    pub fn invalidate_dec_hw_frames(&self) {
        self.invalidate_stream_session();
        self.clear_placebo_tex_pool();
        self.cached_dec_hw_frames
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .take();
    }

    pub fn release_persistent_caches(&self) {
        self.invalidate_stream_session();
        self.invalidate_pl_output_pool();
        self.invalidate_dec_hw_frames();
        if let Some(ref ctx) = self.pl_ctx {
            let _ = ctx.save_cache_if_dirty();
        }
    }

    #[allow(dead_code)]
    pub fn has_persistent_caches(&self) -> bool {
        self.cached_stream.borrow().is_some()
            || self.pl_output_pool.borrow().is_some()
            || self
                .cached_dec_hw_frames
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .is_some()
    }

    fn init_placebo_context(&mut self, hello_cache_dir: &str) {
        self.pl_vulkan_shared = false;
        if goby_placebo::PipelineMode::from_env() != goby_placebo::PipelineMode::Placebo {
            return;
        }
        let cache_dir = if !hello_cache_dir.trim().is_empty() {
            Some(hello_cache_dir.trim().to_string())
        } else {
            std::env::var("GOBY_GPU_CACHE_DIR")
                .ok()
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
        };
        let cache_path = cache_dir.map(|dir| {
            let (mut vendor_id, mut device_id) = read_drm_pci_ids(&self.hw_device);
            let mut driver_ver = read_driver_version_hint(&vendor_id, &self.hw_backend);
            if let Some(ref vk_ctx) = self.vulkan_ctx {
                if let Ok(info) =
                    unsafe { goby_placebo::query_av_vulkan_device_info(vk_ctx.as_ptr()) }
                {
                    if vendor_id.is_empty() && info.vendor_id != 0 {
                        vendor_id = format!("0x{:04x}", info.vendor_id);
                    }
                    if device_id.is_empty() && info.device_id != 0 {
                        device_id = format!("0x{:04x}", info.device_id);
                    }
                    if driver_ver.is_empty() {
                        driver_ver = format!("vkdrv-0x{:x}", info.driver_version);
                    }
                }
            }
            let version_key = format!(
                "{}+pl{}",
                libav_version_string(),
                goby_placebo::ffi::api_version()
            );
            let fp = hw_probe_fingerprint(
                &self.hw_backend,
                &self.hw_device,
                &vendor_id,
                &device_id,
                &driver_ver,
                &version_key,
            );
            Path::new(&dir).join(format!("pl_cache.{}.bin", fp))
        });

        let allow_sw = goby_placebo::PipelineMode::allow_sw_vulkan_from_env();
        let pl_res = if let Some(ref vk_ctx) = self.vulkan_ctx {
            match unsafe {
                goby_placebo::PlGpuContext::import_from_av_vulkan_ctx(
                    vk_ctx.as_ptr().cast::<goby_placebo::ffi::AVBufferRef>(),
                    cache_path.as_deref(),
                )
            } {
                Ok(ctx) => {
                    self.pl_vulkan_shared = true;
                    Ok(ctx)
                }
                Err(import_err) => {
                    eprintln!(
                        "goby-video-worker: pl_vulkan_import failed ({}); retrying headless pl_vulkan",
                        import_err
                    );
                    goby_placebo::PlGpuContext::new_headless(allow_sw, cache_path.as_deref())
                }
            }
        } else {
            goby_placebo::PlGpuContext::new_headless(allow_sw, cache_path.as_deref())
        };

        match pl_res {
            Ok(ctx) => {
                if let Some(ref va_parent) = self.vaapi_parent_ctx {
                    goby_placebo::set_qsv_vaapi_parent_device(&ctx, va_parent.try_clone());
                }
                if self.pl_vulkan_shared {
                    if let Some(ref vk_ctx) = self.vulkan_ctx {
                        goby_placebo::set_shared_vulkan_device(&ctx, vk_ctx.try_clone());
                    }
                }
                self.pl_ctx = Some(ctx);
            }
            Err(err) => {
                eprintln!(
                    "goby-video-worker: direct libplacebo init skipped (falling back to CPU pipeline): {}",
                    err
                );
                self.pl_ctx = None;
                self.pl_vulkan_shared = false;
            }
        }
    }

    pub fn init(&mut self, hello: &HelloPayload) {
        self.release_persistent_caches();
        self.pl_ctx = None;
        self.pl_vulkan_shared = false;
        self.vulkan_ctx = None;
        self.hw_device_ctx = None;
        self.vaapi_parent_ctx = None;
        self.qsv_low_power = false;

        if !hello.cache_dir.is_empty() {
            let xdg_path = if hello.cache_dir.ends_with("/xdg_cache") {
                hello.cache_dir.clone()
            } else {
                format!("{}/xdg_cache", hello.cache_dir)
            };
            // Called synchronously on the main thread during Phase 1 before spawning reader thread.
            std::env::set_var("XDG_CACHE_HOME", xdg_path);
        }

        if hello.lane.eq_ignore_ascii_case("background") {
            self.hw_backend = "software".to_string();
            self.hw_device.clear();
            self.hw_device_type = ffi::AV_HWDEVICE_TYPE_NONE;
            self.hw_context_warm = false;
            return;
        }

        self.hw_backend = if !hello.hw_backend.is_empty() {
            hello.hw_backend.clone()
        } else {
            "software".to_string()
        };
        self.hw_device = hello.hw_device.clone();

        let req_type = parse_hw_backend_type(&self.hw_backend);
        if req_type == ffi::AV_HWDEVICE_TYPE_NONE {
            self.hw_device_type = ffi::AV_HWDEVICE_TYPE_NONE;
            self.hw_context_warm = false;
            self.init_placebo_context(&hello.cache_dir);
            return;
        }

        if self.hw_device.is_empty() {
            if req_type == ffi::AV_HWDEVICE_TYPE_VAAPI || req_type == ffi::AV_HWDEVICE_TYPE_QSV {
                self.hw_device = "/dev/dri/renderD128".to_string();
            } else if req_type == ffi::AV_HWDEVICE_TYPE_CUDA {
                self.hw_device = "0".to_string();
            }
        }

        let dev_cstr = if !self.hw_device.is_empty() {
            to_cstring(&self.hw_device)
        } else {
            None
        };
        let dev_ptr = dev_cstr
            .as_ref()
            .map(|c| c.as_ptr())
            .unwrap_or(ptr::null());

        let mut raw_ctx: *mut ffi::AVBufferRef = ptr::null_mut();
        let mut va_parent_raw: *mut ffi::AVBufferRef = ptr::null_mut();
        let mut err: c_int = -1;

        let mut vulkan_tried_drm_path = false;
        if req_type == ffi::AV_HWDEVICE_TYPE_QSV && !dev_ptr.is_null() {
            if unsafe {
                ffi::av_hwdevice_ctx_create(
                    &mut va_parent_raw,
                    ffi::AV_HWDEVICE_TYPE_VAAPI,
                    dev_ptr,
                    ptr::null_mut(),
                    0,
                )
            } >= 0
            {
                err = unsafe {
                    ffi::av_hwdevice_ctx_create_derived(
                        &mut raw_ctx,
                        ffi::AV_HWDEVICE_TYPE_QSV,
                        va_parent_raw,
                        0,
                    )
                };
                if err < 0 {
                    unsafe {
                        ffi::av_buffer_unref(&mut raw_ctx);
                        ffi::av_buffer_unref(&mut va_parent_raw);
                    }
                }
            }
        } else if req_type == ffi::AV_HWDEVICE_TYPE_VULKAN
            && self.hw_device.starts_with("/dev/dri/")
            && !dev_ptr.is_null()
        {
            vulkan_tried_drm_path = true;
            let mut drm_raw: *mut ffi::AVBufferRef = ptr::null_mut();
            if unsafe {
                ffi::av_hwdevice_ctx_create(
                    &mut drm_raw,
                    ffi::AV_HWDEVICE_TYPE_DRM,
                    dev_ptr,
                    ptr::null_mut(),
                    0,
                )
            } >= 0
            {
                err = unsafe {
                    ffi::av_hwdevice_ctx_create_derived(
                        &mut raw_ctx,
                        ffi::AV_HWDEVICE_TYPE_VULKAN,
                        drm_raw,
                        0,
                    )
                };
                unsafe {
                    ffi::av_buffer_unref(&mut drm_raw);
                }
                if err < 0 {
                    unsafe {
                        ffi::av_buffer_unref(&mut raw_ctx);
                    }
                }
            }
            if err < 0 {
                eprintln!(
                    "goby-video-worker: Vulkan derive from DRM '{}' failed; retrying auto-selected Vulkan GPU",
                    self.hw_device
                );
                err = unsafe {
                    ffi::av_hwdevice_ctx_create(
                        &mut raw_ctx,
                        ffi::AV_HWDEVICE_TYPE_VULKAN,
                        ptr::null(),
                        ptr::null_mut(),
                        0,
                    )
                };
            }
        }

        if err < 0 && !vulkan_tried_drm_path {
            err = unsafe {
                ffi::av_hwdevice_ctx_create(&mut raw_ctx, req_type, dev_ptr, ptr::null_mut(), 0)
            };
        }

        if err < 0 {
            eprintln!(
                "goby-video-worker: failed to init {} device '{}': {}",
                self.hw_backend,
                self.hw_device,
                av_err_string(err)
            );
            unsafe {
                ffi::av_buffer_unref(&mut raw_ctx);
                ffi::av_buffer_unref(&mut va_parent_raw);
            }
            self.hw_device_type = ffi::AV_HWDEVICE_TYPE_NONE;
            self.hw_context_warm = false;
            return;
        }

        self.vaapi_parent_ctx = AvBufferRef::from_raw(va_parent_raw);
        self.hw_device_ctx = AvBufferRef::from_raw(raw_ctx);
        self.hw_device_type = req_type;
        self.hw_context_warm = self.hw_device_ctx.is_some();

        if req_type == ffi::AV_HWDEVICE_TYPE_QSV && self.hw_context_warm {
            if std::env::var("GOBY_QSV_LOW_POWER").ok().as_deref() != Some("0") {
                self.qsv_low_power = micro_probe_hw_encoder_with_opt(
                    self,
                    "h264_qsv",
                    ffi::AV_PIX_FMT_NV12,
                    Some(("low_power", "1")),
                );
            }
        }

        if req_type == ffi::AV_HWDEVICE_TYPE_VAAPI
            || req_type == ffi::AV_HWDEVICE_TYPE_CUDA
            || req_type == ffi::AV_HWDEVICE_TYPE_QSV
        {
            let vk_source = if req_type == ffi::AV_HWDEVICE_TYPE_QSV {
                self.vaapi_parent_ctx.as_ref()
            } else {
                self.hw_device_ctx.as_ref()
            };
            if let Some(dev_ctx) = vk_source {
                let mut vk_raw: *mut ffi::AVBufferRef = ptr::null_mut();
                let vk_err = unsafe {
                    ffi::av_hwdevice_ctx_create_derived(
                        &mut vk_raw,
                        ffi::AV_HWDEVICE_TYPE_VULKAN,
                        dev_ctx.as_ptr(),
                        0,
                    )
                };
                if vk_err < 0 {
                    eprintln!(
                        "goby-video-worker: optional Vulkan derive skipped for {}: {}",
                        self.hw_backend,
                        av_err_string(vk_err)
                    );
                    self.vulkan_ctx = None;
                } else {
                    self.vulkan_ctx = AvBufferRef::from_raw(vk_raw);
                }
            }
        } else if req_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
            self.vulkan_ctx = self.hw_device_ctx.as_ref().and_then(|c| c.try_clone());
        }

        self.init_placebo_context(&hello.cache_dir);
    }

    /// Reports whether this warm helper holds a shared `AV_HWDEVICE_TYPE_VULKAN`
    /// device imported into `pl_ctx`, enabling zero-copy hybrid Vulkan Video
    /// decode paired with VA-API, NVENC/CUDA, QSV, or Vulkan Video encode.
    pub fn supports_hybrid_vulkan_decode(&self) -> bool {
        self.vulkan_ctx.is_some() && self.pl_vulkan_shared
    }

    /// Reports whether this warm helper holds a shared `AV_HWDEVICE_TYPE_VULKAN`
    /// device imported into `pl_ctx`, enabling zero-copy hybrid Vulkan Video
    /// encode paired with VA-API, CUDA, QSV, software, or Vulkan Video decode.
    pub fn supports_hybrid_vulkan_encode(&self) -> bool {
        self.vulkan_ctx.is_some() && self.pl_vulkan_shared
    }

    /// Returns a borrowed reference to the warm hardware device context for
    /// decoding `backend`, supporting hybrid pairings without forcing strict
    /// `dec_hw_type == enc_hw_type` equality:
    /// - `"vulkan"`: returns `self.vulkan_ctx` when `pl_vulkan_shared` is true
    ///   (or the primary helper device is Vulkan)
    /// - `"vaapi"`: returns `self.hw_device_ctx` on VA-API helpers or
    ///   `self.vaapi_parent_ctx` on QSV helpers
    /// - `"cuda"`/`"nvdec"`/`"nvenc"`, `"qsv"`, `"videotoolbox"`: returns
    ///   `self.hw_device_ctx` when the initialized device type matches.
    pub fn decode_device_ref_for_backend(&self, backend: &str) -> Option<&AvBufferRef> {
        let req_type = parse_hw_backend_type(backend);
        if req_type == ffi::AV_HWDEVICE_TYPE_NONE {
            return None;
        }
        if req_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
            if self.pl_vulkan_shared || self.hw_device_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
                return self.vulkan_ctx.as_ref();
            }
            return None;
        }
        if req_type == ffi::AV_HWDEVICE_TYPE_VAAPI
            && self.hw_device_type == ffi::AV_HWDEVICE_TYPE_QSV
        {
            return self.vaapi_parent_ctx.as_ref();
        }
        if self.hw_device_type == req_type {
            self.hw_device_ctx.as_ref()
        } else {
            None
        }
    }

    /// Backwards-compatible alias for [`Self::decode_device_ref_for_backend`].
    pub fn decoder_hw_device_ref(&self, backend: &str) -> Option<&AvBufferRef> {
        self.decode_device_ref_for_backend(backend)
    }

    /// Returns a borrowed reference to the warm hardware device context for
    /// encoding `backend`, supporting hybrid Vulkan Video encode on a shared
    /// Vulkan device alongside native primary-device encoding.
    pub fn encode_device_ref_for_backend(&self, backend: &str) -> Option<&AvBufferRef> {
        let req_type = parse_hw_backend_type(backend);
        if req_type == ffi::AV_HWDEVICE_TYPE_NONE {
            return None;
        }
        if req_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
            if self.supports_hybrid_vulkan_encode()
                || self.hw_device_type == ffi::AV_HWDEVICE_TYPE_VULKAN
            {
                return self.vulkan_ctx.as_ref();
            }
            return None;
        }
        if self.hw_device_type == req_type {
            self.hw_device_ctx.as_ref()
        } else {
            None
        }
    }

    /// Reports whether `backend` is available for hardware encoding on this
    /// warm helper (including hybrid Vulkan Video encode on shared Vulkan).
    pub fn supports_hw_encode_backend(&self, backend: &str) -> bool {
        self.encode_device_ref_for_backend(backend).is_some()
    }

    /// Reports whether `(decode_backend, encode_backend)` can be paired on this
    /// warm helper (including hybrid Vulkan Video paired with VA-API, NVENC, or
    /// QSV without requiring strict `dec_hw_type == enc_hw_type` equality).
    pub fn supports_backend_pair(&self, decode_backend: &str, encode_backend: &str) -> bool {
        let dec_ok = !is_hw_backend_name(decode_backend)
            || self.decode_device_ref_for_backend(decode_backend).is_some();
        let enc_ok = !is_hw_backend_name(encode_backend)
            || self.supports_hw_encode_backend(encode_backend);
        dec_ok && enc_ok
    }

    /// Reuses or allocates a persistent 32-surface VA-API decoder frames pool.
    pub unsafe fn attach_cached_vaapi_dec_frames(&self, ctx: *mut ffi::AVCodecContext) {
        let Some(ref hw_dev) = self.hw_device_ctx else {
            return;
        };
        let w = if (*ctx).coded_width > 0 {
            (*ctx).coded_width
        } else {
            (*ctx).width
        };
        let h = if (*ctx).coded_height > 0 {
            (*ctx).coded_height
        } else {
            (*ctx).height
        };
        if w <= 0 || h <= 0 {
            return;
        }

        let mut sw_fmt = ffi::AV_PIX_FMT_NV12;
        if (*ctx).sw_pix_fmt == ffi::AV_PIX_FMT_YUV420P10LE
            || (*ctx).sw_pix_fmt == ffi::AV_PIX_FMT_YUV420P10BE
            || (*ctx).sw_pix_fmt == ffi::AV_PIX_FMT_P010LE
            || (*ctx).sw_pix_fmt == ffi::AV_PIX_FMT_P010BE
        {
            sw_fmt = ffi::AV_PIX_FMT_P010LE;
        } else if (*ctx).sw_pix_fmt != ffi::AV_PIX_FMT_NONE {
            let desc = ffi::av_pix_fmt_desc_get((*ctx).sw_pix_fmt);
            if !desc.is_null() && (*desc).nb_components > 0 {
                if (*desc).log2_chroma_w != 1 || (*desc).log2_chroma_h != 1 {
                    return;
                }
                if (*desc).comp[0].depth == 10 {
                    sw_fmt = ffi::AV_PIX_FMT_P010LE;
                } else if (*desc).comp[0].depth > 10 {
                    return;
                }
            }
        }

        {
            let cached = self
                .cached_dec_hw_frames
                .lock()
                .unwrap_or_else(|e| e.into_inner());
            if let Some(ref c) = *cached {
                if c.hw_type == ffi::AV_HWDEVICE_TYPE_VAAPI
                    && c.sw_format == sw_fmt
                    && c.width == w
                    && c.height == h
                {
                    ffi::av_buffer_unref(&mut (*ctx).hw_frames_ctx);
                    (*ctx).hw_frames_ctx = ffi::av_buffer_ref(c.frames_ctx.as_ptr());
                    return;
                }
            }
        }

        if self.async_stage1_active.load(Ordering::Acquire) {
            // Mid-stream resolution/format change on Stage 1 thread: never
            // mutate `!Sync` `pl_ctx` off the owning thread. Let libavcodec
            // allocate a fresh internal pool and bump `dec_frames_epoch` once
            // the scope joins.
            self.async_dec_frames_dirty.store(true, Ordering::Release);
            return;
        }

        let frames_ref = ffi::av_hwframe_ctx_alloc(hw_dev.as_ptr());
        if frames_ref.is_null() {
            return;
        }
        let frames_ctx = (*frames_ref).data as *mut ffi::AVHWFramesContext;
        (*frames_ctx).format = ffi::AV_PIX_FMT_VAAPI;
        (*frames_ctx).sw_format = sw_fmt;
        (*frames_ctx).width = w;
        (*frames_ctx).height = h;
        (*frames_ctx).initial_pool_size = 32;

        if ffi::av_hwframe_ctx_init(frames_ref) < 0 {
            let mut r = frames_ref;
            ffi::av_buffer_unref(&mut r);
            ffi::av_buffer_unref(&mut (*ctx).hw_frames_ctx);
            return;
        }

        let Some(owned_ref) = AvBufferRef::from_raw(frames_ref) else {
            return;
        };

        self.clear_placebo_tex_pool();
        self.dec_frames_epoch.fetch_add(1, Ordering::AcqRel);
        ffi::av_buffer_unref(&mut (*ctx).hw_frames_ctx);
        (*ctx).hw_frames_ctx = ffi::av_buffer_ref(owned_ref.as_ptr());

        *self
            .cached_dec_hw_frames
            .lock()
            .unwrap_or_else(|e| e.into_inner()) = Some(CachedDecHwFrames {
            frames_ctx: owned_ref,
            hw_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
            sw_format: sw_fmt,
            width: w,
            height: h,
        });
    }

    pub fn dec_frames_epoch(&self) -> u64 {
        self.dec_frames_epoch.load(Ordering::Acquire)
    }
}

impl Drop for PersistentHwState {
    fn drop(&mut self) {
        self.release_persistent_caches();
        self.pl_ctx = None;
        self.pl_vulkan_shared = false;
        self.vulkan_ctx = None;
        self.hw_device_ctx = None;
        self.vaapi_parent_ctx = None;
    }
}

pub fn parse_hw_backend_type(name: &str) -> ffi::AVHWDeviceType {
    if name.eq_ignore_ascii_case("vaapi") {
        ffi::AV_HWDEVICE_TYPE_VAAPI
    } else if name.eq_ignore_ascii_case("cuda")
        || name.eq_ignore_ascii_case("nvenc")
        || name.eq_ignore_ascii_case("nvdec")
    {
        ffi::AV_HWDEVICE_TYPE_CUDA
    } else if name.eq_ignore_ascii_case("qsv") {
        ffi::AV_HWDEVICE_TYPE_QSV
    } else if name.eq_ignore_ascii_case("videotoolbox") {
        ffi::AV_HWDEVICE_TYPE_VIDEOTOOLBOX
    } else if name.eq_ignore_ascii_case("vulkan") {
        ffi::AV_HWDEVICE_TYPE_VULKAN
    } else {
        ffi::AV_HWDEVICE_TYPE_NONE
    }
}

pub fn is_hw_backend_name(name: &str) -> bool {
    parse_hw_backend_type(name) != ffi::AV_HWDEVICE_TYPE_NONE
}

pub fn hw_pix_fmt_for_device_type(hw_type: ffi::AVHWDeviceType) -> ffi::AVPixelFormat {
    if hw_type == ffi::AV_HWDEVICE_TYPE_VAAPI {
        ffi::AV_PIX_FMT_VAAPI
    } else if hw_type == ffi::AV_HWDEVICE_TYPE_CUDA {
        ffi::AV_PIX_FMT_CUDA
    } else if hw_type == ffi::AV_HWDEVICE_TYPE_QSV {
        ffi::AV_PIX_FMT_QSV
    } else if hw_type == ffi::AV_HWDEVICE_TYPE_VIDEOTOOLBOX {
        ffi::AV_PIX_FMT_VIDEOTOOLBOX
    } else if hw_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
        ffi::AV_PIX_FMT_VULKAN
    } else {
        ffi::AV_PIX_FMT_NONE
    }
}

pub struct HwDecodeOpaque {
    pub hw_pix_fmt: ffi::AVPixelFormat,
    pub hw: *const PersistentHwState,
}

pub unsafe extern "C" fn hw_get_format(
    ctx: *mut ffi::AVCodecContext,
    pix_fmts: *const ffi::AVPixelFormat,
) -> ffi::AVPixelFormat {
    if !ctx.is_null() && !(*ctx).opaque.is_null() {
        let op = &*((*ctx).opaque as *const HwDecodeOpaque);
        if op.hw_pix_fmt != ffi::AV_PIX_FMT_NONE {
            let mut p = pix_fmts;
            while !p.is_null() && *p != ffi::AV_PIX_FMT_NONE {
                if *p == op.hw_pix_fmt {
                    if *p == ffi::AV_PIX_FMT_VAAPI && !op.hw.is_null() {
                        let hw = &*op.hw;
                        if hw.hw_device_ctx.is_some()
                            && hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_VAAPI
                        {
                            hw.attach_cached_vaapi_dec_frames(ctx);
                        }
                    }
                    return *p;
                }
                p = p.add(1);
            }
        }
    }
    if pix_fmts.is_null() {
        ffi::AV_PIX_FMT_NONE
    } else {
        *pix_fmts
    }
}

#[allow(dead_code)]
fn _assert_c_void_compatible(_p: *const c_void) {}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn placebo_output_pool_enforces_typed_key_epoch_and_device_requirements() {
        let hw = PersistentHwState::software_only();
        assert_eq!(hw.pl_output_pool_epoch(), 0);
        assert!(!hw.pl_vulkan_shared);

        assert!(hw
            .ensure_cuda_output_pool(ffi::AV_PIX_FMT_NV12, 128, 128, 4)
            .is_err());
        assert!(hw
            .ensure_vaapi_output_pool(ffi::AV_PIX_FMT_NV12, 128, 128, 4)
            .is_err());
        assert!(hw
            .ensure_qsv_output_pool(ffi::AV_PIX_FMT_NV12, 128, 128, 4)
            .is_err());
        assert!(hw
            .ensure_vulkan_output_pool(ffi::AV_PIX_FMT_NV12, 128, 128, 4)
            .is_err());
        assert_eq!(hw.pl_output_pool_epoch(), 0);

        let sw_8bit = goby_placebo::OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 64, 64);
        assert!(hw
            .ensure_placebo_output_pool(sw_8bit, 4)
            .expect("software pool")
            .is_none());
        let epoch1 = hw.pl_output_pool_epoch();
        assert_eq!(epoch1, 1);

        assert!(hw
            .ensure_placebo_output_pool(sw_8bit, 4)
            .expect("reuse software pool")
            .is_none());
        assert_eq!(hw.pl_output_pool_epoch(), epoch1);

        let frame = hw
            .alloc_placebo_output_frame(&sw_8bit, None)
            .expect("alloc matching software frame");
        unsafe {
            assert_eq!((*frame.as_ptr()).format, ffi::AV_PIX_FMT_YUV420P as i32);
            assert_eq!((*frame.as_ptr()).width, 64);
            assert_eq!((*frame.as_ptr()).height, 64);
            assert!((*frame.as_ptr()).hw_frames_ctx.is_null());
        }

        let cuda_same_res = goby_placebo::OutputPoolKey::cuda(ffi::AV_PIX_FMT_NV12, 64, 64);
        let vaapi_same_res = goby_placebo::OutputPoolKey::vaapi(ffi::AV_PIX_FMT_NV12, 64, 64);
        let sw_10bit = goby_placebo::OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P10LE, 64, 64);
        let sw_other_res = goby_placebo::OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 128, 64);
        assert!(hw.alloc_placebo_output_frame(&cuda_same_res, Some(1)).is_err());
        assert!(hw.alloc_placebo_output_frame(&vaapi_same_res, Some(1)).is_err());
        assert!(hw.alloc_placebo_output_frame(&sw_10bit, None).is_err());
        assert!(hw.alloc_placebo_output_frame(&sw_other_res, None).is_err());
        assert!(hw.alloc_placebo_output_frame(&sw_8bit, Some(0x1000)).is_err());

        assert!(hw
            .ensure_placebo_output_pool(sw_10bit, 4)
            .expect("replace with 10-bit software pool")
            .is_none());
        let epoch2 = hw.pl_output_pool_epoch();
        assert_eq!(epoch2, 2);
        assert!(hw.alloc_placebo_output_frame(&sw_8bit, None).is_err());
        let frame10 = hw
            .alloc_placebo_output_frame(&sw_10bit, None)
            .expect("alloc 10-bit software frame");
        unsafe {
            assert_eq!(
                (*frame10.as_ptr()).format,
                ffi::AV_PIX_FMT_YUV420P10LE as i32
            );
        }

        hw.invalidate_pl_output_pool();
        assert_eq!(hw.pl_output_pool_epoch(), 3);
        assert!(hw.alloc_placebo_output_frame(&sw_10bit, None).is_err());
    }

    fn alloc_dummy_buf() -> AvBufferRef {
        AvBufferRef::from_raw(unsafe { ffi::av_buffer_alloc(16) }).expect("av_buffer_alloc")
    }

    #[test]
    fn hybrid_vulkan_decode_encode_and_qsv_vaapi_parent_capabilities() {
        let mut hw = PersistentHwState::software_only();
        assert!(!hw.supports_hybrid_vulkan_decode());
        assert!(!hw.supports_hybrid_vulkan_encode());
        assert!(hw.decode_device_ref_for_backend("vulkan").is_none());
        assert!(hw.decode_device_ref_for_backend("vaapi").is_none());
        assert!(hw.supports_backend_pair("software", "software"));
        assert!(!hw.supports_backend_pair("vulkan", "vaapi"));

        // VA-API primary device with an unshared Vulkan context: hybrid Vulkan must stay off.
        hw.hw_device_type = ffi::AV_HWDEVICE_TYPE_VAAPI;
        hw.hw_device_ctx = Some(alloc_dummy_buf());
        hw.vulkan_ctx = Some(alloc_dummy_buf());
        hw.pl_vulkan_shared = false;
        assert!(!hw.supports_hybrid_vulkan_decode());
        assert!(!hw.supports_hybrid_vulkan_encode());
        assert!(hw.decode_device_ref_for_backend("vaapi").is_some());
        assert!(hw.decode_device_ref_for_backend("vulkan").is_none());
        assert!(hw.supports_backend_pair("vaapi", "vaapi"));
        assert!(!hw.supports_backend_pair("vulkan", "vaapi"));
        assert!(!hw.supports_backend_pair("vaapi", "vulkan"));

        // Once pl_vulkan_shared is true, hybrid Vulkan Video decode/encode pairs cleanly with VA-API.
        hw.pl_vulkan_shared = true;
        assert!(hw.supports_hybrid_vulkan_decode());
        assert!(hw.supports_hybrid_vulkan_encode());
        assert_eq!(
            hw.decode_device_ref_for_backend("vulkan")
                .map(|r| r.data_addr()),
            hw.vulkan_ctx.as_ref().map(|r| r.data_addr())
        );
        assert!(hw.supports_backend_pair("vulkan", "vaapi"));
        assert!(hw.supports_backend_pair("vaapi", "vulkan"));
        assert!(hw.supports_backend_pair("vulkan", "vulkan"));
        assert!(!hw.supports_backend_pair("cuda", "vaapi"));

        // CUDA/NVENC primary device with shared Vulkan: Vulkan Video decode -> NVENC encode works.
        hw.hw_device_type = ffi::AV_HWDEVICE_TYPE_CUDA;
        assert!(hw.decode_device_ref_for_backend("cuda").is_some());
        assert!(hw.decode_device_ref_for_backend("nvdec").is_some());
        assert!(hw.supports_backend_pair("vulkan", "nvenc"));
        assert!(hw.supports_backend_pair("nvdec", "vulkan"));
        assert!(!hw.supports_backend_pair("vaapi", "nvenc"));

        // QSV primary device without vaapi_parent_ctx cannot build a placebo QSV output pool.
        hw.hw_device_type = ffi::AV_HWDEVICE_TYPE_QSV;
        hw.vaapi_parent_ctx = None;
        assert!(hw
            .output_pool_device_ref(goby_placebo::OutputPoolKind::Qsv)
            .is_none());
        assert!(hw.decode_device_ref_for_backend("qsv").is_some());
        assert!(hw.decode_device_ref_for_backend("vaapi").is_none());
        assert!(hw.supports_backend_pair("vulkan", "qsv"));

        // QSV primary device with vaapi_parent_ctx unlocks QSV placebo output pool + VA-API decode.
        hw.vaapi_parent_ctx = Some(alloc_dummy_buf());
        assert_eq!(
            hw.output_pool_device_ref(goby_placebo::OutputPoolKind::Qsv)
                .map(|r| r.data_addr()),
            hw.hw_device_ctx.as_ref().map(|r| r.data_addr())
        );
        assert_eq!(
            hw.decode_device_ref_for_backend("vaapi")
                .map(|r| r.data_addr()),
            hw.vaapi_parent_ctx.as_ref().map(|r| r.data_addr())
        );
        assert!(hw.supports_backend_pair("vaapi", "qsv"));
        assert!(hw.supports_backend_pair("qsv", "qsv"));
        assert!(hw.supports_backend_pair("vulkan", "qsv"));
    }
}
