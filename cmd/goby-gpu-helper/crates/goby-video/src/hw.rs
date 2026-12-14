use std::cell::{Cell, RefCell};
use std::ffi::{c_int, c_void, CStr};
use std::path::Path;
use std::ptr;
use std::time::Duration;

use goby_audio::{AudioSessionCache, AudioSessionKey, CachedAudioSession};
use goby_helper_wire::HelloPayload;
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, libav_version_string, rational,
    to_cstring, AvBufferRef, AvDict, AvFilterGraph, AvFrame,
};

use crate::session::{CachedStreamSession, StreamSessionKey};

pub struct CachedDecHwFrames {
    pub frames_ctx: AvBufferRef,
    pub hw_type: ffi::AVHWDeviceType,
    pub sw_format: ffi::AVPixelFormat,
    pub width: i32,
    pub height: i32,
}

pub struct CachedVideoGraph {
    pub _graph: AvFilterGraph,
    pub src_ctx: *mut ffi::AVFilterContext,
    pub sink_ctx: *mut ffi::AVFilterContext,
    pub stream_key: String,
    pub hw_frames_data: usize,
    pub filter_descr: String,
    pub width: i32,
    pub height: i32,
    pub format: i32,
    pub sw_format: ffi::AVPixelFormat,
    pub color_space: ffi::AVColorSpace,
    pub color_range: ffi::AVColorRange,
    pub color_primaries: ffi::AVColorPrimaries,
    pub color_trc: ffi::AVColorTransferCharacteristic,
    pub tb_num: i32,
    pub tb_den: i32,
    pub sar_num: i32,
    pub sar_den: i32,
    pub fr_num: i32,
    pub fr_den: i32,
    pub use_vulkan_hdr: bool,
    pub preserve_hdr: bool,
    pub vaapi_vulkan_reverse_hwmap: bool,
    pub source_interlaced: bool,
    pub threads: i32,
    pub last_pushed_pts: i64,
}

#[derive(Debug, Clone)]
pub struct VideoGraphKey {
    pub stream_key: String,
    pub hw_frames_data: usize,
    pub filter_descr: String,
    pub width: i32,
    pub height: i32,
    pub format: i32,
    pub sw_format: ffi::AVPixelFormat,
    pub color_space: ffi::AVColorSpace,
    pub color_range: ffi::AVColorRange,
    pub color_primaries: ffi::AVColorPrimaries,
    pub color_trc: ffi::AVColorTransferCharacteristic,
    pub tb_num: i32,
    pub tb_den: i32,
    pub sar_num: i32,
    pub sar_den: i32,
    pub fr_num: i32,
    pub fr_den: i32,
    pub use_vulkan_hdr: bool,
    pub preserve_hdr: bool,
    pub vaapi_vulkan_reverse_hwmap: bool,
    pub source_interlaced: bool,
    pub threads: i32,
}

impl CachedVideoGraph {
    /// Matches a cached `AVFilterGraph` strictly for the same non-empty
    /// `stream_key` and identical frame/filter parameters. Different movies,
    /// tracks, or empty `stream_key` values always force a clean rebuild.
    pub fn matches(&self, key: &VideoGraphKey) -> bool {
        !self.stream_key.is_empty()
            && !key.stream_key.is_empty()
            && !self.source_interlaced
            && !key.source_interlaced
            && self.stream_key == key.stream_key
            && self.hw_frames_data == key.hw_frames_data
            && self.width == key.width
            && self.height == key.height
            && self.format == key.format
            && self.sw_format == key.sw_format
            && self.color_space == key.color_space
            && self.color_range == key.color_range
            && self.color_primaries == key.color_primaries
            && self.color_trc == key.color_trc
            && self.tb_num == key.tb_num
            && self.tb_den == key.tb_den
            && self.sar_num == key.sar_num
            && self.sar_den == key.sar_den
            && self.fr_num == key.fr_num
            && self.fr_den == key.fr_den
            && self.use_vulkan_hdr == key.use_vulkan_hdr
            && self.preserve_hdr == key.preserve_hdr
            && self.vaapi_vulkan_reverse_hwmap == key.vaapi_vulkan_reverse_hwmap
            && self.source_interlaced == key.source_interlaced
            && self.threads == key.threads
            && self.filter_descr == key.filter_descr
    }
}

/// Persistent GPU device contexts & caches kept warm in resident helper memory
/// across consecutive seek/transcode jobs.
///
/// Accessed exclusively from the single owning worker thread (`1 Process = 1
/// Fault Domain`, zero `Send`/`Sync` sharing); `RefCell` permits safe
/// synchronous borrowing inside libavcodec's `hw_get_format` callback.
///
/// Drop order matters: `cached_stream`, `audio_cache`, `cached_vgraph`,
/// `pl_output_pool`, `cached_dec_hw_frames`, and `pl_ctx` hold libav/Vulkan
/// references into `vulkan_ctx`, `hw_device_ctx`, and `vaapi_parent_ctx`, and
/// therefore MUST be declared before the device contexts (`vaapi_parent_ctx`
/// drops last).
pub struct PersistentHwState {
    pub cached_stream: RefCell<Option<CachedStreamSession>>,
    pub audio_cache: AudioSessionCache,
    pub cached_vgraph: RefCell<Option<CachedVideoGraph>>,
    pub pl_output_pool: RefCell<Option<goby_placebo::OutputSurfacePool>>,
    pub cached_dec_hw_frames: RefCell<Option<CachedDecHwFrames>>,
    pub pl_ctx: Option<goby_placebo::PlGpuContext>,
    pub vulkan_ctx: Option<AvBufferRef>,
    pub hw_device_ctx: Option<AvBufferRef>,
    pub vaapi_parent_ctx: Option<AvBufferRef>,
    pub hw_device_type: ffi::AVHWDeviceType,
    pub hw_context_warm: bool,
    pub hw_backend: String,
    pub hw_device: String,
    pub vaapi_vulkan_reverse_hwmap: bool,
    pub qsv_low_power: bool,
    pub dec_frames_epoch: Cell<u64>,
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
            audio_cache: AudioSessionCache::new(),
            cached_vgraph: RefCell::new(None),
            pl_output_pool: RefCell::new(None),
            cached_dec_hw_frames: RefCell::new(None),
            pl_ctx: None,
            vulkan_ctx: None,
            hw_device_ctx: None,
            vaapi_parent_ctx: None,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_NONE,
            hw_context_warm: false,
            hw_backend: "software".to_string(),
            hw_device: String::new(),
            vaapi_vulkan_reverse_hwmap: false,
            qsv_low_power: false,
            dec_frames_epoch: Cell::new(0),
        }
    }

    #[allow(dead_code)]
    pub fn software_only() -> Self {
        Self::new()
    }

    pub fn invalidate_stream_session(&self) {
        self.cached_stream.borrow_mut().take();
    }

    pub fn take_cached_stream(&self, key: &StreamSessionKey) -> Option<CachedStreamSession> {
        let mut slot = self.cached_stream.borrow_mut();
        let current_epoch = self.dec_frames_epoch.get();
        if let Some(sess) = slot.as_ref() {
            if sess.matches(key, current_epoch) {
                return slot.take();
            }
        }
        // Drop any mismatched stream immediately so its open file descriptor and
        // codec buffers are reclaimed before opening a different stream.
        slot.take();
        None
    }

    pub fn return_cached_stream(&self, sess: CachedStreamSession) {
        *self.cached_stream.borrow_mut() = Some(sess);
    }

    pub fn invalidate_audio_session(&self) {
        self.audio_cache.invalidate();
    }

    pub fn take_cached_audio(&self, key: &AudioSessionKey) -> Option<CachedAudioSession> {
        self.audio_cache.take_matching(key)
    }

    pub fn return_cached_audio(&self, sess: CachedAudioSession) {
        self.audio_cache.put(sess);
    }

    pub fn evict_expired_audio_session(&self, ttl: Duration) {
        self.audio_cache.evict_expired(ttl);
    }

    pub fn invalidate_vgraph(&self) {
        self.cached_vgraph.borrow_mut().take();
    }

    pub fn invalidate_pl_output_pool(&self) {
        self.pl_output_pool.borrow_mut().take();
    }

    pub fn flush_placebo_cache(&self) {
        if let Some(ref ctx) = self.pl_ctx {
            ctx.flush_cache();
        }
    }

    /// Reuses or allocates a VA-API `OutputSurfacePool` matching `(sw_format,
    /// width, height)` and returns a cloned `AVBufferRef` to its
    /// `AVHWFramesContext` for attaching directly to `AVCodecContext`.
    pub fn ensure_vaapi_output_pool(
        &self,
        sw_format: ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<AvBufferRef, String> {
        let vaapi_dev = if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_VAAPI {
            self.hw_device_ctx.as_ref()
        } else if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_QSV {
            self.vaapi_parent_ctx.as_ref()
        } else {
            None
        }
        .ok_or_else(|| "no VA-API device context available for placebo output pool".to_string())?;

        let key = goby_placebo::OutputPoolKey {
            hw_type: ffi::AV_HWDEVICE_TYPE_VAAPI as i32,
            sw_format: sw_format as i32,
            width,
            height,
        };
        let mut slot = self.pl_output_pool.borrow_mut();
        if let Some(ref existing) = *slot {
            if existing.matches(&key) {
                if let Some(frames_ref) = existing.hw_frames_ctx().and_then(|r| r.try_clone()) {
                    return Ok(frames_ref);
                }
            }
        }
        // Release any mismatched pool before allocating a new one.
        slot.take();

        let pool = goby_placebo::OutputSurfacePool::new_vaapi(
            vaapi_dev, sw_format, width, height, pool_size,
        )?;
        let frames_ref = pool
            .hw_frames_ctx()
            .and_then(|r| r.try_clone())
            .ok_or_else(|| "VA-API OutputSurfacePool missing AVHWFramesContext".to_string())?;
        *slot = Some(pool);
        Ok(frames_ref)
    }

    /// Ensures `pl_output_pool` holds a CUDA `AVHWFramesContext` pool matching
    /// `(sw_format, width, height)` for NVENC encoding via zero-copy Vulkan interop.
    pub fn ensure_cuda_output_pool(
        &self,
        sw_format: ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<AvBufferRef, String> {
        let cuda_dev = if self.hw_device_type == ffi::AV_HWDEVICE_TYPE_CUDA {
            self.hw_device_ctx.as_ref()
        } else {
            None
        }
        .ok_or_else(|| "no CUDA device context available for placebo output pool".to_string())?;

        let key = goby_placebo::OutputPoolKey {
            hw_type: ffi::AV_HWDEVICE_TYPE_CUDA as i32,
            sw_format: sw_format as i32,
            width,
            height,
        };
        let mut slot = self.pl_output_pool.borrow_mut();
        if let Some(ref existing) = *slot {
            if existing.matches(&key) {
                if let Some(frames_ref) = existing.hw_frames_ctx().and_then(|r| r.try_clone()) {
                    return Ok(frames_ref);
                }
            }
        }
        slot.take();

        let pool = goby_placebo::OutputSurfacePool::new_cuda(
            cuda_dev, sw_format, width, height, pool_size,
        )?;
        let frames_ref = pool
            .hw_frames_ctx()
            .and_then(|r| r.try_clone())
            .ok_or_else(|| "CUDA OutputSurfacePool missing AVHWFramesContext".to_string())?;
        *slot = Some(pool);
        Ok(frames_ref)
    }

    /// Flushes dirty `pl_cache` entries to disk when the helper goes idle.
    pub fn on_idle(&self) {
        if let Some(ref ctx) = self.pl_ctx {
            let _ = ctx.save_cache_if_dirty();
        }
    }

    /// Allocates a fresh pooled VA-API `AvFrame` from the active `pl_output_pool`.
    pub fn alloc_placebo_vaapi_output_frame(&self) -> Result<AvFrame, String> {
        let mut slot = self.pl_output_pool.borrow_mut();
        let pool = slot
            .as_mut()
            .ok_or_else(|| "pl_output_pool is not initialized".to_string())?;
        pool.alloc_frame()
    }

    pub fn invalidate_dec_hw_frames(&self) {
        self.invalidate_stream_session();
        self.cached_dec_hw_frames.borrow_mut().take();
    }

    pub fn release_persistent_caches(&self) {
        self.invalidate_stream_session();
        self.invalidate_audio_session();
        self.invalidate_vgraph();
        self.invalidate_pl_output_pool();
        self.invalidate_dec_hw_frames();
        if let Some(ref ctx) = self.pl_ctx {
            let _ = ctx.save_cache_if_dirty();
        }
    }

    #[allow(dead_code)]
    pub fn has_persistent_caches(&self) -> bool {
        self.cached_stream.borrow().is_some()
            || self.audio_cache.is_populated()
            || self.cached_vgraph.borrow().is_some()
            || self.pl_output_pool.borrow().is_some()
            || self.cached_dec_hw_frames.borrow().is_some()
    }

    fn init_placebo_context(&mut self, hello_cache_dir: &str) {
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
            let (vendor_id, device_id) = read_drm_pci_ids(&self.hw_device);
            let driver_ver = read_driver_version_hint(&vendor_id, &self.hw_backend);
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
            unsafe {
                goby_placebo::PlGpuContext::import_from_av_vulkan_ctx(
                    vk_ctx.as_ptr().cast::<goby_placebo::ffi::AVBufferRef>(),
                    cache_path.as_deref(),
                )
            }
            .or_else(|import_err| {
                eprintln!(
                    "goby-gpu-helper: pl_vulkan_import failed ({}); retrying headless pl_vulkan",
                    import_err
                );
                goby_placebo::PlGpuContext::new_headless(allow_sw, cache_path.as_deref())
            })
        } else {
            goby_placebo::PlGpuContext::new_headless(allow_sw, cache_path.as_deref())
        };

        match pl_res {
            Ok(ctx) => {
                self.pl_ctx = Some(ctx);
            }
            Err(err) => {
                eprintln!(
                    "goby-gpu-helper: direct libplacebo init skipped (falling back to avfilter): {}",
                    err
                );
                self.pl_ctx = None;
            }
        }
    }

    pub fn init(&mut self, hello: &HelloPayload) {
        self.release_persistent_caches();
        self.pl_ctx = None;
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
            self.vaapi_vulkan_reverse_hwmap = false;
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
        self.vaapi_vulkan_reverse_hwmap = hello.vaapi_vulkan_reverse_hwmap;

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

        // On Linux DRM render nodes, initialize QSV derived from a retained
        // VA-API parent context so we can both map QSV <-> VA-API zero-copy
        // AND derive Vulkan from the VA-API parent (FFmpeg rejects direct
        // QSV -> Vulkan derivation).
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
        }

        if err < 0 {
            err = unsafe {
                ffi::av_hwdevice_ctx_create(&mut raw_ctx, req_type, dev_ptr, ptr::null_mut(), 0)
            };
        }

        if err < 0 {
            eprintln!(
                "goby-gpu-helper: failed to init {} device '{}': {}",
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
            // For Intel QSV, derive Vulkan from the retained VA-API parent context
            // rather than directly from qsv_ctx (which FFmpeg rejects).
            let vk_source = if req_type == ffi::AV_HWDEVICE_TYPE_QSV {
                self.vaapi_parent_ctx.as_ref()
            } else {
                self.hw_device_ctx.as_ref()
            };
            if let Some(dev_ctx) = vk_source {
                // Best-effort pre-derive Vulkan context so RADV/ANV/CUDA libplacebo stays warm in RAM.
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
                        "goby-gpu-helper: optional Vulkan derive skipped for {}: {}",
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

    /// Returns a borrowed reference to the warm hardware device context when
    /// `backend` matches the initialized device type (`vaapi`, `cuda`/`nvenc`,
    /// `qsv`, `videotoolbox`, or `vulkan`).
    pub fn decoder_hw_device_ref(&self, backend: &str) -> Option<&AvBufferRef> {
        let req_type = parse_hw_backend_type(backend);
        if req_type == ffi::AV_HWDEVICE_TYPE_NONE {
            return None;
        }
        if req_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
            return self.vulkan_ctx.as_ref();
        }
        if self.hw_device_type == req_type {
            self.hw_device_ctx.as_ref()
        } else {
            None
        }
    }

    /// Reuses or allocates a persistent 32-surface VA-API decoder frames pool so
    /// consecutive seek jobs avoid repeated VA-API surface pool allocation and
    /// keep cached video filter graphs valid.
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
                    // Non-4:2:0 chroma subsampling: let libavcodec allocate default frames.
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
            let cached = self.cached_dec_hw_frames.borrow();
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

        // New decoder surface pool: bump epoch and drop any idle cached filter graph.
        // Active jobs hold exclusive RAII ownership of their checked-out graph, so
        // this can never free a graph currently in use by VideoEncPipe.
        self.dec_frames_epoch
            .set(self.dec_frames_epoch.get().wrapping_add(1));
        self.invalidate_vgraph();
        ffi::av_buffer_unref(&mut (*ctx).hw_frames_ctx);
        (*ctx).hw_frames_ctx = ffi::av_buffer_ref(owned_ref.as_ptr());

        *self.cached_dec_hw_frames.borrow_mut() = Some(CachedDecHwFrames {
            frames_ctx: owned_ref,
            hw_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
            sw_format: sw_fmt,
            width: w,
            height: h,
        });
    }

    pub fn dec_frames_epoch(&self) -> u64 {
        self.dec_frames_epoch.get()
    }

    pub fn cached_dec_frames_data_addr(&self) -> Option<usize> {
        self.cached_dec_hw_frames
            .borrow()
            .as_ref()
            .map(|c| c.frames_ctx.data_addr())
    }

    /// Checks out a matching cached filter graph by moving ownership out of
    /// `PersistentHwState`. Any non-matching idle graph is discarded.
    pub fn checkout_matching_vgraph(&self, key: &VideoGraphKey) -> Option<CachedVideoGraph> {
        let mut slot = self.cached_vgraph.borrow_mut();
        let matches = slot
            .as_ref()
            .map(|g| g.matches(key) && !g.src_ctx.is_null() && !g.sink_ctx.is_null())
            .unwrap_or(false);
        if matches {
            slot.take()
        } else {
            slot.take();
            None
        }
    }

    /// Returns a checked-out filter graph to `PersistentHwState` once the job
    /// completes cleanly and the decoder frame pool epoch has not changed.
    pub fn return_cached_vgraph(&self, graph: CachedVideoGraph) {
        *self.cached_vgraph.borrow_mut() = Some(graph);
    }

    pub fn new_cached_vgraph(
        graph: AvFilterGraph,
        src_ctx: *mut ffi::AVFilterContext,
        sink_ctx: *mut ffi::AVFilterContext,
        key: VideoGraphKey,
    ) -> CachedVideoGraph {
        CachedVideoGraph {
            _graph: graph,
            src_ctx,
            sink_ctx,
            stream_key: key.stream_key,
            hw_frames_data: key.hw_frames_data,
            filter_descr: key.filter_descr,
            width: key.width,
            height: key.height,
            format: key.format,
            sw_format: key.sw_format,
            color_space: key.color_space,
            color_range: key.color_range,
            color_primaries: key.color_primaries,
            color_trc: key.color_trc,
            tb_num: key.tb_num,
            tb_den: key.tb_den,
            sar_num: key.sar_num,
            sar_den: key.sar_den,
            fr_num: key.fr_num,
            fr_den: key.fr_den,
            use_vulkan_hdr: key.use_vulkan_hdr,
            preserve_hdr: key.preserve_hdr,
            vaapi_vulkan_reverse_hwmap: key.vaapi_vulkan_reverse_hwmap,
            source_interlaced: key.source_interlaced,
            threads: key.threads,
            last_pushed_pts: av_nopts(),
        }
    }
}

impl Drop for PersistentHwState {
    fn drop(&mut self) {
        // Explicit teardown order: cached stream / audio / filter graph /
        // pl_output_pool / decoder frames -> pl_ctx -> vulkan -> hw device ->
        // vaapi parent.
        self.release_persistent_caches();
        self.pl_ctx = None;
        self.vulkan_ctx = None;
        self.hw_device_ctx = None;
        self.vaapi_parent_ctx = None;
    }
}

pub fn parse_hw_backend_type(name: &str) -> ffi::AVHWDeviceType {
    if name.eq_ignore_ascii_case("vaapi") {
        ffi::AV_HWDEVICE_TYPE_VAAPI
    } else if name.eq_ignore_ascii_case("cuda") || name.eq_ignore_ascii_case("nvenc") {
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
    // Graceful fallback to first offered software format.
    if pix_fmts.is_null() {
        ffi::AV_PIX_FMT_NONE
    } else {
        *pix_fmts
    }
}

#[allow(dead_code)]
fn _assert_c_void_compatible(_p: *const c_void) {}

fn is_false_bool(v: &bool) -> bool {
    !*v
}

#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct ProbeCodecCap {
    pub codec: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub profiles: Vec<String>,
    pub max_bit_depth: i32,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub chroma: Vec<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct ProbeFilterCap {
    #[serde(default)]
    pub scale_vaapi: bool,
    #[serde(default)]
    pub deinterlace_vaapi: bool,
    #[serde(default)]
    pub vulkan_libplacebo: bool,
    #[serde(default)]
    pub vulkan_yadif: bool,
    #[serde(default)]
    pub vaapi_vulkan_reverse_hwmap: bool,
    #[serde(default)]
    pub scale_cuda: bool,
    #[serde(default, skip_serializing_if = "is_false_bool")]
    pub tonemap_cuda: bool,
    #[serde(default)]
    pub scale_qsv: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct HardwareProbeOutput {
    pub backend: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub device_path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub vendor: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub decode: Vec<ProbeCodecCap>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub encode: Vec<ProbeCodecCap>,
    #[serde(default)]
    pub filters: ProbeFilterCap,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub software_encoders: Vec<String>,
}

const HW_PROBE_CACHE_SCHEMA_VERSION: u32 = 1;

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
struct CachedHardwareProbe {
    schema_version: u32,
    fingerprint: String,
    output: HardwareProbeOutput,
}

fn has_av_encoder(name: &str) -> bool {
    let Some(c) = to_cstring(name) else {
        return false;
    };
    unsafe { !ffi::avcodec_find_encoder_by_name(c.as_ptr()).is_null() }
}

fn has_av_filter(name: &str) -> bool {
    let Some(c) = to_cstring(name) else {
        return false;
    };
    unsafe { !ffi::avfilter_get_by_name(c.as_ptr()).is_null() }
}

pub fn probe_software_video_encoders() -> Vec<String> {
    let mut out = Vec::new();
    if has_av_encoder("libx264") {
        out.push("h264".to_string());
    }
    if has_av_encoder("libx265") {
        out.push("hevc".to_string());
    }
    if has_av_encoder("libsvtav1") || has_av_encoder("libaom-av1") {
        out.push("av1".to_string());
    }
    out
}

/// Reads PCI vendor and device IDs from `/sys/class/drm/<render>/device/{vendor,device}`.
pub fn read_drm_pci_ids(device_path: &str) -> (String, String) {
    if device_path.is_empty() {
        return (String::new(), String::new());
    }
    let Some(base) = Path::new(device_path).file_name().and_then(|s| s.to_str()) else {
        return (String::new(), String::new());
    };
    let vendor = std::fs::read_to_string(format!("/sys/class/drm/{}/device/vendor", base))
        .map(|s| s.trim().to_ascii_lowercase())
        .unwrap_or_default();
    let device = std::fs::read_to_string(format!("/sys/class/drm/{}/device/device", base))
        .map(|s| s.trim().to_ascii_lowercase())
        .unwrap_or_default();
    (vendor, device)
}

fn read_driver_version_hint(vendor_id: &str, backend: &str) -> String {
    let candidates: &[&str] = if backend.eq_ignore_ascii_case("nvenc")
        || backend.eq_ignore_ascii_case("cuda")
        || vendor_id == "0x10de"
    {
        &["/proc/driver/nvidia/version"]
    } else if vendor_id == "0x1002" {
        &["/sys/module/amdgpu/version"]
    } else if vendor_id == "0x8086" || backend.eq_ignore_ascii_case("qsv") {
        &["/sys/module/xe/version", "/sys/module/i915/version"]
    } else {
        &[]
    };
    for path in candidates {
        if let Ok(raw) = std::fs::read_to_string(path) {
            if let Some(first_line) = raw.lines().next() {
                let trimmed = first_line.trim();
                if !trimmed.is_empty() {
                    return trimmed.to_string();
                }
            }
        }
    }
    String::new()
}

/// Returns true for AMD PCI device IDs with known Mesa radeonsi / RADV quirks
/// where VA-API VPP deinterlacing or Vulkan->VA-API reverse hwmap produces
/// hangs or blank/corrupted frames (e.g., gfx1150 Strix Point / Strix Halo).
pub fn is_known_bad_amd_vaapi_quirk(vendor_id: &str, device_id: &str) -> bool {
    if !vendor_id.eq_ignore_ascii_case("0x1002") {
        return false;
    }
    matches!(
        device_id.trim().to_ascii_lowercase().as_str(),
        "0x150e" | "0x1586"
    )
}

/// Computes a deterministic, filesystem-safe quirk-cache fingerprint from the
/// backend, DRM device path, PCI vendor/device IDs, driver version hint, and
/// libav version string using 64-bit FNV-1a (zero external dependencies).
pub fn hw_probe_fingerprint(
    backend: &str,
    device_path: &str,
    vendor_id: &str,
    device_id: &str,
    driver_ver: &str,
    libav_ver: &str,
) -> String {
    let mut hash: u64 = 0xcbf29ce484222325;
    let feed = |h: &mut u64, s: &str| {
        for &b in s.as_bytes() {
            *h ^= u64::from(b);
            *h = h.wrapping_mul(0x100000001b3);
        }
        *h ^= u64::from(b'|');
        *h = h.wrapping_mul(0x100000001b3);
    };
    let clean_backend: String = backend
        .chars()
        .filter(|c| c.is_ascii_alphanumeric() || *c == '_' || *c == '-')
        .collect();
    feed(&mut hash, &clean_backend);
    feed(&mut hash, device_path);
    feed(&mut hash, vendor_id);
    feed(&mut hash, device_id);
    feed(&mut hash, driver_ver);
    feed(&mut hash, libav_ver);
    format!(
        "{}-{:016x}",
        if clean_backend.is_empty() {
            "hw"
        } else {
            clean_backend.as_str()
        },
        hash
    )
}

fn hw_probe_cache_file(cache_dir: &Path, fingerprint: &str) -> std::path::PathBuf {
    cache_dir.join(format!("hwprobe.{}.json", fingerprint))
}

fn load_cached_hw_probe(cache_dir: &Path, fingerprint: &str) -> Option<HardwareProbeOutput> {
    let path = hw_probe_cache_file(cache_dir, fingerprint);
    let raw = std::fs::read(&path).ok()?;
    let cached: CachedHardwareProbe = goby_helper_wire::wire::from_json_slice(&raw).ok()?;
    if cached.schema_version != HW_PROBE_CACHE_SCHEMA_VERSION || cached.fingerprint != fingerprint {
        return None;
    }
    Some(cached.output)
}

fn save_cached_hw_probe(cache_dir: &Path, fingerprint: &str, output: &HardwareProbeOutput) {
    if std::fs::create_dir_all(cache_dir).is_err() {
        return;
    }
    let payload = CachedHardwareProbe {
        schema_version: HW_PROBE_CACHE_SCHEMA_VERSION,
        fingerprint: fingerprint.to_string(),
        output: output.clone(),
    };
    let Ok(bytes) = goby_helper_wire::wire::to_json_vec(&payload) else {
        return;
    };
    let target = hw_probe_cache_file(cache_dir, fingerprint);
    let tmp = cache_dir.join(format!(
        "hwprobe.{}.tmp.{}",
        fingerprint,
        std::process::id()
    ));
    if std::fs::write(&tmp, &bytes).is_err() {
        let _ = std::fs::remove_file(&tmp);
        return;
    }
    if std::fs::rename(&tmp, &target).is_err() {
        let _ = std::fs::remove_file(&tmp);
    }
}

/// Computes `(min_y, max_y, variance)` over an 8-bit luma plane.
pub fn compute_luma_stats(plane: &[u8], linesize: usize, width: usize, height: usize) -> (u8, u8, f64) {
    if width == 0 || height == 0 || linesize < width {
        return (0, 0, 0.0);
    }
    let needed = (height - 1).saturating_mul(linesize).saturating_add(width);
    if plane.len() < needed {
        return (0, 0, 0.0);
    }
    let mut min_y = u8::MAX;
    let mut max_y = u8::MIN;
    let mut sum = 0f64;
    let mut sum_sq = 0f64;
    let count = (width * height) as f64;
    for r in 0..height {
        let row = &plane[r * linesize..r * linesize + width];
        for &px in row {
            if px < min_y {
                min_y = px;
            }
            if px > max_y {
                max_y = px;
            }
            let v = f64::from(px);
            sum += v;
            sum_sq += v * v;
        }
    }
    let mean = sum / count;
    let var = (sum_sq / count - mean * mean).max(0.0);
    (min_y, max_y, var)
}

/// Returns true when an 8-bit luma plane has genuine non-blank pixel variation,
/// rejecting all-zero/all-16 black or flat corrupted GPU output frames.
pub fn is_non_blank_luma(plane: &[u8], linesize: usize, width: usize, height: usize) -> bool {
    let (min_y, max_y, var) = compute_luma_stats(plane, linesize, width, height);
    max_y.saturating_sub(min_y) >= 8 && var >= 4.0
}

unsafe fn fill_test_pattern_nv12(frame: *mut ffi::AVFrame, width: i32, height: i32) {
    let w = width as usize;
    let h = height as usize;
    let y_ls = (*frame).linesize[0] as usize;
    let uv_ls = (*frame).linesize[1] as usize;
    if !(*frame).data[0].is_null() && y_ls >= w {
        for r in 0..h {
            let row = std::slice::from_raw_parts_mut((*frame).data[0].add(r * y_ls), w);
            for (c, px) in row.iter_mut().enumerate() {
                *px = (32 + ((r * 3 + c * 2) % 180)) as u8;
            }
        }
    }
    if !(*frame).data[1].is_null() && uv_ls >= w {
        for r in 0..(h / 2) {
            let row = std::slice::from_raw_parts_mut((*frame).data[1].add(r * uv_ls), w);
            row.fill(128);
        }
    }
}

unsafe fn fill_test_pattern_p010(frame: *mut ffi::AVFrame, width: i32, height: i32) {
    let w = width as usize;
    let h = height as usize;
    let y_ls = (*frame).linesize[0] as usize;
    let uv_ls = (*frame).linesize[1] as usize;
    if !(*frame).data[0].is_null() && y_ls >= w * 2 {
        for r in 0..h {
            let row = std::slice::from_raw_parts_mut((*frame).data[0].add(r * y_ls), w * 2);
            for c in 0..w {
                let y10 = (128 + ((r * 8 + c * 4) % 700)) as u16;
                let le = (y10 << 6).to_le_bytes();
                row[c * 2] = le[0];
                row[c * 2 + 1] = le[1];
            }
        }
    }
    if !(*frame).data[1].is_null() && uv_ls >= w * 2 {
        let neutral = (512u16 << 6).to_le_bytes();
        for r in 0..(h / 2) {
            let row = std::slice::from_raw_parts_mut((*frame).data[1].add(r * uv_ls), w * 2);
            for c in 0..w {
                row[c * 2] = neutral[0];
                row[c * 2 + 1] = neutral[1];
            }
        }
    }
}

/// Runs a 1-frame 64x64 filtergraph micro-probe in-process and verifies that at
/// least one output frame is produced with non-blank luma variance.
fn run_one_frame_filter_micro_probe(
    hw: &PersistentHwState,
    filter_descr: &str,
    in_pix_fmt: ffi::AVPixelFormat,
    hdr_pq: bool,
    interlaced: bool,
    use_vulkan: bool,
) -> bool {
    const W: i32 = 64;
    const H: i32 = 64;

    let Some(mut graph) = AvFilterGraph::alloc() else {
        return false;
    };
    let (Some(mut in_frame), Some(mut out_frame)) = (AvFrame::alloc(), AvFrame::alloc()) else {
        return false;
    };
    let (Some(buf_name), Some(sink_name), Some(in_label), Some(out_label), Some(descr_cstr)) = (
        to_cstring("buffer"),
        to_cstring("buffersink"),
        to_cstring("in"),
        to_cstring("out"),
        to_cstring(filter_descr),
    ) else {
        return false;
    };

    unsafe {
        (*graph.as_mut_ptr()).nb_threads = 1;
        let buffersrc = ffi::avfilter_get_by_name(buf_name.as_ptr());
        let buffersink = ffi::avfilter_get_by_name(sink_name.as_ptr());
        if buffersrc.is_null() || buffersink.is_null() {
            return false;
        }
        let src_ctx =
            ffi::avfilter_graph_alloc_filter(graph.as_mut_ptr(), buffersrc, in_label.as_ptr());
        if src_ctx.is_null() {
            return false;
        }
        let par = ffi::av_buffersrc_parameters_alloc();
        if par.is_null() {
            return false;
        }
        (*par).format = in_pix_fmt as c_int;
        (*par).time_base = rational(1, 30);
        (*par).width = W;
        (*par).height = H;
        (*par).sample_aspect_ratio = rational(1, 1);
        (*par).frame_rate = rational(30, 1);
        let cs = if hdr_pq {
            ffi::AVCOL_SPC_BT2020_NCL
        } else {
            ffi::AVCOL_SPC_BT709
        };
        ffi::goby_buffersrc_set_color(par, cs, ffi::AVCOL_RANGE_MPEG);
        let set_rc = ffi::av_buffersrc_parameters_set(src_ctx, par);
        ffi::av_free(par as *mut c_void);
        if set_rc < 0 || ffi::avfilter_init_str(src_ctx, ptr::null()) < 0 {
            return false;
        }

        let mut sink_ctx: *mut ffi::AVFilterContext = ptr::null_mut();
        if ffi::avfilter_graph_create_filter(
            &mut sink_ctx,
            buffersink,
            out_label.as_ptr(),
            ptr::null(),
            ptr::null_mut(),
            graph.as_mut_ptr(),
        ) < 0
        {
            return false;
        }

        let mut outputs = ffi::avfilter_inout_alloc();
        let mut inputs = ffi::avfilter_inout_alloc();
        if outputs.is_null() || inputs.is_null() {
            ffi::avfilter_inout_free(&mut inputs);
            ffi::avfilter_inout_free(&mut outputs);
            return false;
        }
        (*outputs).name = ffi::av_strdup(in_label.as_ptr());
        (*outputs).filter_ctx = src_ctx;
        (*outputs).pad_idx = 0;
        (*outputs).next = ptr::null_mut();
        (*inputs).name = ffi::av_strdup(out_label.as_ptr());
        (*inputs).filter_ctx = sink_ctx;
        (*inputs).pad_idx = 0;
        (*inputs).next = ptr::null_mut();

        let parse_rc = ffi::avfilter_graph_parse_ptr(
            graph.as_mut_ptr(),
            descr_cstr.as_ptr(),
            &mut inputs,
            &mut outputs,
            ptr::null_mut(),
        );
        ffi::avfilter_inout_free(&mut inputs);
        ffi::avfilter_inout_free(&mut outputs);
        if parse_rc < 0 {
            return false;
        }

        let nb_filters = (*graph.as_mut_ptr()).nb_filters;
        let filters = (*graph.as_mut_ptr()).filters;
        let mut seen_libplacebo = false;
        for i in 0..nb_filters {
            let fc = *filters.add(i as usize);
            let fname = if !(*fc).filter.is_null() && !(*(*fc).filter).name.is_null() {
                CStr::from_ptr((*(*fc).filter).name).to_str().unwrap_or("")
            } else {
                ""
            };
            if fname == "libplacebo" {
                seen_libplacebo = true;
            }
            let dev = if use_vulkan
                && hw.vulkan_ctx.is_some()
                && (fname == "libplacebo" || (fname == "hwmap" && !seen_libplacebo))
            {
                hw.vulkan_ctx.as_ref()
            } else {
                hw.hw_device_ctx.as_ref()
            };
            if let Some(dev_ref) = dev {
                ffi::av_buffer_unref(&mut (*fc).hw_device_ctx);
                (*fc).hw_device_ctx = ffi::av_buffer_ref(dev_ref.as_ptr());
            }
        }

        if ffi::avfilter_graph_config(graph.as_mut_ptr(), ptr::null_mut()) < 0 {
            return false;
        }

        let fp = in_frame.as_mut_ptr();
        (*fp).format = in_pix_fmt as c_int;
        (*fp).width = W;
        (*fp).height = H;
        (*fp).pts = 0;
        (*fp).color_range = ffi::AVCOL_RANGE_MPEG;
        if hdr_pq {
            (*fp).color_primaries = ffi::AVCOL_PRI_BT2020;
            (*fp).color_trc = ffi::AVCOL_TRC_SMPTE2084;
            (*fp).colorspace = ffi::AVCOL_SPC_BT2020_NCL;
        } else {
            (*fp).color_primaries = ffi::AVCOL_PRI_BT709;
            (*fp).color_trc = ffi::AVCOL_TRC_BT709;
            (*fp).colorspace = ffi::AVCOL_SPC_BT709;
        }
        if interlaced {
            (*fp).flags |= ffi::AV_FRAME_FLAG_INTERLACED as c_int;
        }
        if ffi::av_frame_get_buffer(fp, 32) < 0 {
            return false;
        }
        if in_pix_fmt == ffi::AV_PIX_FMT_P010LE {
            fill_test_pattern_p010(fp, W, H);
        } else {
            fill_test_pattern_nv12(fp, W, H);
        }

        if ffi::av_buffersrc_add_frame_flags(src_ctx, fp, ffi::AV_BUFFERSRC_FLAG_PUSH as c_int) < 0 {
            return false;
        }
        let _ = ffi::av_buffersrc_add_frame_flags(src_ctx, ptr::null_mut(), 0);

        let eagain = av_err_eagain();
        let eof = av_err_eof();
        for _ in 0..4 {
            let rc = ffi::av_buffersink_get_frame(sink_ctx, out_frame.as_mut_ptr());
            if rc == eagain || rc == eof || rc < 0 {
                break;
            }
            let ofp = out_frame.as_ptr();
            let ow = (*ofp).width as usize;
            let oh = (*ofp).height as usize;
            let ls = (*ofp).linesize[0];
            let valid = ow >= (W as usize)
                && oh >= (H as usize)
                && ls >= W
                && !(*ofp).data[0].is_null()
                && {
                    let ls_usize = ls as usize;
                    let slice = std::slice::from_raw_parts((*ofp).data[0], ls_usize * oh);
                    is_non_blank_luma(slice, ls_usize, ow, oh)
                };
            out_frame.unref();
            if valid {
                return true;
            }
        }
    }
    false
}

fn micro_probe_deinterlace_vaapi(hw: &PersistentHwState, vendor_id: &str, device_id: &str) -> bool {
    if hw.hw_device_type != ffi::AV_HWDEVICE_TYPE_VAAPI
        || hw.hw_device_ctx.is_none()
        || !has_av_filter("deinterlace_vaapi")
        || is_known_bad_amd_vaapi_quirk(vendor_id, device_id)
    {
        return false;
    }
    run_one_frame_filter_micro_probe(
        hw,
        "format=nv12,hwupload,deinterlace_vaapi=mode=default,hwdownload,format=nv12",
        ffi::AV_PIX_FMT_NV12,
        false,
        true,
        false,
    )
}

fn micro_probe_vaapi_vulkan_reverse_hwmap(
    hw: &PersistentHwState,
    vendor_id: &str,
    device_id: &str,
) -> bool {
    if hw.hw_device_type != ffi::AV_HWDEVICE_TYPE_VAAPI
        || hw.hw_device_ctx.is_none()
        || hw.vulkan_ctx.is_none()
        || !has_av_filter("libplacebo")
        || is_known_bad_amd_vaapi_quirk(vendor_id, device_id)
    {
        return false;
    }
    run_one_frame_filter_micro_probe(
        hw,
        "format=p010le,hwupload,hwmap,libplacebo=w=64:h=64:format=nv12:colorspace=bt709:\
        color_primaries=bt709:color_trc=bt709:range=tv:tonemapping=bt.2390:peak_detect=0,\
        hwmap=derive_device=vaapi:reverse=1,hwdownload,format=nv12",
        ffi::AV_PIX_FMT_P010LE,
        true,
        false,
        true,
    )
}

fn micro_probe_warmup_libplacebo(hw: &PersistentHwState) -> bool {
    if hw.vulkan_ctx.is_none() || !has_av_filter("libplacebo") {
        return false;
    }
    run_one_frame_filter_micro_probe(
        hw,
        "libplacebo=w=64:h=64:format=nv12:colorspace=bt709:color_primaries=bt709:\
        color_trc=bt709:range=tv:tonemapping=bt.2390:peak_detect=1:\
        scene_threshold_low=1.0:scene_threshold_high=3.0,format=nv12",
        ffi::AV_PIX_FMT_P010LE,
        true,
        false,
        true,
    )
}

fn detect_gpu_vendor_sysfs(backend: &str, device_path: &str) -> String {
    if backend.eq_ignore_ascii_case("nvenc") || backend.eq_ignore_ascii_case("cuda") {
        return "nvidia".to_string();
    }
    let (vendor_id, _) = read_drm_pci_ids(device_path);
    match vendor_id.as_str() {
        "0x1002" => return "amd".to_string(),
        "0x8086" => return "intel".to_string(),
        "0x10de" => return "nvidia".to_string(),
        _ => {}
    }
    if backend.eq_ignore_ascii_case("qsv") {
        return "intel".to_string();
    }
    "unknown".to_string()
}

fn hw_encoder_name(backend: &str, codec: &str) -> Option<&'static str> {
    match (backend, codec) {
        ("vaapi", "h264") => Some("h264_vaapi"),
        ("vaapi", "hevc") => Some("hevc_vaapi"),
        ("vaapi", "av1") => Some("av1_vaapi"),
        ("nvenc" | "cuda", "h264") => Some("h264_nvenc"),
        ("nvenc" | "cuda", "hevc") => Some("hevc_nvenc"),
        ("nvenc" | "cuda", "av1") => Some("av1_nvenc"),
        ("qsv", "h264") => Some("h264_qsv"),
        ("qsv", "hevc") => Some("hevc_qsv"),
        ("qsv", "av1") => Some("av1_qsv"),
        ("videotoolbox", "h264") => Some("h264_videotoolbox"),
        ("videotoolbox", "hevc") => Some("hevc_videotoolbox"),
        _ => None,
    }
}

fn micro_probe_hw_encoder(
    hw: &PersistentHwState,
    enc_name: &str,
    sw_fmt: ffi::AVPixelFormat,
) -> bool {
    micro_probe_hw_encoder_with_opt(hw, enc_name, sw_fmt, None)
}

fn micro_probe_hw_encoder_with_opt(
    hw: &PersistentHwState,
    enc_name: &str,
    sw_fmt: ffi::AVPixelFormat,
    extra_opt: Option<(&str, &str)>,
) -> bool {
    let Some(c_name) = to_cstring(enc_name) else {
        return false;
    };
    let enc = unsafe { ffi::avcodec_find_encoder_by_name(c_name.as_ptr()) };
    if enc.is_null() {
        return false;
    }
    let ctx = unsafe { ffi::avcodec_alloc_context3(enc) };
    if ctx.is_null() {
        return false;
    }
    let mut opts = AvDict::new();
    if let Some((k, v)) = extra_opt {
        opts.set(k, v);
    }
    let ok = unsafe {
        (*ctx).width = 256;
        (*ctx).height = 256;
        (*ctx).time_base = ffi::AVRational { num: 1, den: 30 };
        (*ctx).framerate = ffi::AVRational { num: 30, den: 1 };
        (*ctx).gop_size = 30;
        (*ctx).max_b_frames = 0;

        let hw_pix_fmt = match hw.hw_device_type {
            ffi::AV_HWDEVICE_TYPE_VAAPI => ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_HWDEVICE_TYPE_QSV => ffi::AV_PIX_FMT_QSV,
            _ => sw_fmt,
        };
        (*ctx).pix_fmt = hw_pix_fmt;

        let mut frames_ok = true;
        if hw_pix_fmt == ffi::AV_PIX_FMT_VAAPI || hw_pix_fmt == ffi::AV_PIX_FMT_QSV {
            if let Some(ref dev) = hw.hw_device_ctx {
                let mut fref = ffi::av_hwframe_ctx_alloc(dev.as_ptr());
                if fref.is_null() {
                    frames_ok = false;
                } else {
                    let fc = (*fref).data as *mut ffi::AVHWFramesContext;
                    (*fc).format = hw_pix_fmt;
                    (*fc).sw_format = sw_fmt;
                    (*fc).width = 256;
                    (*fc).height = 256;
                    (*fc).initial_pool_size = 4;
                    if ffi::av_hwframe_ctx_init(fref) < 0 {
                        ffi::av_buffer_unref(&mut fref);
                        frames_ok = false;
                    } else {
                        (*ctx).hw_frames_ctx = fref;
                    }
                }
            } else {
                frames_ok = false;
            }
        } else if let Some(ref dev) = hw.hw_device_ctx {
            (*ctx).hw_device_ctx = ffi::av_buffer_ref(dev.as_ptr());
        }

        frames_ok && ffi::avcodec_open2(ctx, enc, opts.as_mut_ptr_ptr()) >= 0
    };
    drop(opts);
    unsafe {
        let mut p = ctx;
        ffi::avcodec_free_context(&mut p);
    }
    ok
}

fn codec_supports_hw_decode(codec_id: ffi::AVCodecID, hw_type: ffi::AVHWDeviceType) -> bool {
    let dec = unsafe { ffi::avcodec_find_decoder(codec_id) };
    if dec.is_null() {
        return false;
    }
    let mut i = 0;
    loop {
        let cfg = unsafe { ffi::avcodec_get_hw_config(dec, i) };
        if cfg.is_null() {
            return false;
        }
        let methods = unsafe { (*cfg).methods };
        let dev_type = unsafe { (*cfg).device_type };
        if (methods & (ffi::AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX as i32)) != 0
            && dev_type == hw_type
        {
            return true;
        }
        i += 1;
    }
}

/// Probes local software and hardware video encode/decode/filter capabilities
/// directly via libavcodec/libavfilter/libavutil (zero CLI ffmpeg forks),
/// caching verified capability/quirk probe results under `GOBY_GPU_CACHE_DIR`
/// keyed by PCI vendor/device ID, driver version, and libav version.
pub fn probe_hardware_matrix(requested_backend: &str, requested_device: &str) -> HardwareProbeOutput {
    let sw_encoders = probe_software_video_encoders();
    let backend_norm = requested_backend.trim().to_ascii_lowercase();
    if backend_norm.is_empty() || backend_norm == "software" || backend_norm == "cpu" {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let resolved_device = {
        let trimmed = requested_device.trim();
        if !trimmed.is_empty() {
            trimmed.to_string()
        } else if backend_norm == "vaapi" || backend_norm == "qsv" {
            "/dev/dri/renderD128".to_string()
        } else if backend_norm == "cuda" || backend_norm == "nvenc" {
            "0".to_string()
        } else {
            String::new()
        }
    };

    let (vendor_id, device_id) = read_drm_pci_ids(&resolved_device);
    let driver_ver = read_driver_version_hint(&vendor_id, &backend_norm);
    let libav_ver = libav_version_string();
    let fingerprint = hw_probe_fingerprint(
        &backend_norm,
        &resolved_device,
        &vendor_id,
        &device_id,
        &driver_ver,
        &libav_ver,
    );
    let cache_dir = std::env::var("GOBY_GPU_CACHE_DIR")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty());

    if let Some(ref dir) = cache_dir {
        if let Some(cached) = load_cached_hw_probe(Path::new(dir), &fingerprint) {
            return cached;
        }
    }

    let mut hw = PersistentHwState::new();
    let hello = HelloPayload {
        hw_backend: backend_norm.clone(),
        hw_device: resolved_device.clone(),
        cache_dir: String::new(),
        vaapi_vulkan_reverse_hwmap: false,
        lane: "interactive".to_string(),
        max_concurrent_jobs: 1,
    };
    hw.init(&hello);
    if !hw.hw_context_warm || hw.hw_device_ctx.is_none() {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let mut encode_caps = Vec::new();
    for codec in ["h264", "hevc", "av1"] {
        if let Some(enc_name) = hw_encoder_name(&backend_norm, codec) {
            let ok8 = micro_probe_hw_encoder(&hw, enc_name, ffi::AV_PIX_FMT_NV12);
            let ok10 = codec != "h264"
                && micro_probe_hw_encoder(&hw, enc_name, ffi::AV_PIX_FMT_P010LE);
            if ok8 || ok10 {
                encode_caps.push(ProbeCodecCap {
                    codec: codec.to_string(),
                    profiles: Vec::new(),
                    max_bit_depth: if ok10 { 10 } else { 8 },
                    chroma: vec!["420".to_string()],
                });
            }
        }
    }

    let mut decode_caps = Vec::new();
    let dec_candidates: &[(&str, ffi::AVCodecID, i32)] = &[
        ("h264", ffi::AV_CODEC_ID_H264, 8),
        ("hevc", ffi::AV_CODEC_ID_HEVC, 10),
        ("av1", ffi::AV_CODEC_ID_AV1, 10),
        ("vp9", ffi::AV_CODEC_ID_VP9, 10),
        ("mpeg2video", ffi::AV_CODEC_ID_MPEG2VIDEO, 8),
    ];
    for &(name, cid, max_depth) in dec_candidates {
        if codec_supports_hw_decode(cid, hw.hw_device_type) {
            decode_caps.push(ProbeCodecCap {
                codec: name.to_string(),
                profiles: Vec::new(),
                max_bit_depth: max_depth,
                chroma: vec!["420".to_string()],
            });
        }
    }

    let has_libplacebo = hw.vulkan_ctx.is_some() && has_av_filter("libplacebo");
    let has_yadif_vk = hw.vulkan_ctx.is_some() && has_av_filter("yadif_vulkan");
    let is_cuda_backend = backend_norm == "nvenc" || backend_norm == "cuda";
    let deint_vaapi = if backend_norm == "vaapi" {
        micro_probe_deinterlace_vaapi(&hw, &vendor_id, &device_id)
    } else {
        false
    };
    let rev_hwmap = if backend_norm == "vaapi" && has_libplacebo {
        micro_probe_vaapi_vulkan_reverse_hwmap(&hw, &vendor_id, &device_id)
    } else {
        false
    };
    let filters = ProbeFilterCap {
        scale_vaapi: backend_norm == "vaapi" && has_av_filter("scale_vaapi"),
        deinterlace_vaapi: deint_vaapi,
        vulkan_libplacebo: has_libplacebo,
        vulkan_yadif: has_yadif_vk,
        vaapi_vulkan_reverse_hwmap: rev_hwmap,
        scale_cuda: is_cuda_backend && has_av_filter("scale_cuda"),
        tonemap_cuda: is_cuda_backend && has_av_filter("tonemap_cuda"),
        scale_qsv: backend_norm == "qsv" && has_av_filter("scale_qsv"),
    };

    if encode_caps.is_empty() && decode_caps.is_empty() && !filters.vulkan_libplacebo {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let vendor = detect_gpu_vendor_sysfs(&backend_norm, &hw.hw_device);
    let output = HardwareProbeOutput {
        backend: backend_norm,
        device_path: hw.hw_device.clone(),
        vendor,
        decode: decode_caps,
        encode: encode_caps,
        filters,
        software_encoders: sw_encoders,
    };

    if let Some(ref dir) = cache_dir {
        save_cached_hw_probe(Path::new(dir), &fingerprint, &output);
    }
    output
}

/// Pre-warms hardware encoder context and compiles Vulkan `libplacebo` SPIR-V
/// shaders via a real 1-frame 64x64 micro-probe at startup so the first viewer's
/// HDR seek never stalls on shader compilation.
pub fn warmup_gpu_caches(requested_backend: &str, requested_device: &str, cache_dir: &str) -> i32 {
    let backend_norm = requested_backend.trim().to_ascii_lowercase();
    let allow_sw_placebo = goby_placebo::PipelineMode::from_env() == goby_placebo::PipelineMode::Placebo
        && goby_placebo::PipelineMode::allow_sw_vulkan_from_env();
    if (backend_norm.is_empty() || backend_norm == "software" || backend_norm == "cpu")
        && !allow_sw_placebo
    {
        return 0;
    }
    let mut hw = PersistentHwState::new();
    let hello = HelloPayload {
        hw_backend: if backend_norm.is_empty() {
            "software".to_string()
        } else {
            backend_norm.clone()
        },
        hw_device: requested_device.trim().to_string(),
        cache_dir: cache_dir.trim().to_string(),
        vaapi_vulkan_reverse_hwmap: false,
        lane: "interactive".to_string(),
        max_concurrent_jobs: 1,
    };
    hw.init(&hello);
    let mut warmed = 0;
    if let Some(ref pl_ctx) = hw.pl_ctx {
        match goby_placebo::warmup_passes(pl_ctx) {
            Ok(n) => warmed += n,
            Err(err) => {
                eprintln!(
                    "goby-gpu-helper: direct libplacebo warmup passes failed: {}",
                    err
                );
            }
        }
    }
    if !hw.hw_context_warm {
        return warmed;
    }
    if let Some(enc_name) = hw_encoder_name(&backend_norm, "h264") {
        if micro_probe_hw_encoder(&hw, enc_name, ffi::AV_PIX_FMT_NV12) {
            warmed += 1;
        }
    }
    if hw.pl_ctx.is_none() && micro_probe_warmup_libplacebo(&hw) {
        warmed += 1;
    }
    warmed
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn amd_vaapi_quirk_guard_flags_known_gfx1150_and_allows_intel_and_other_amd() {
        assert!(is_known_bad_amd_vaapi_quirk("0x1002", "0x150e"));
        assert!(is_known_bad_amd_vaapi_quirk("0x1002", "0x1586"));
        assert!(is_known_bad_amd_vaapi_quirk("0X1002", "0X150E"));
        assert!(!is_known_bad_amd_vaapi_quirk("0x1002", "0x744c")); // healthy RDNA3
        assert!(!is_known_bad_amd_vaapi_quirk("0x8086", "0x56a0")); // Intel Arc
        assert!(!is_known_bad_amd_vaapi_quirk("0x8086", "0x150e")); // non-AMD vendor
        assert!(!is_known_bad_amd_vaapi_quirk("", ""));
    }

    #[test]
    fn luma_variance_check_rejects_blank_and_accepts_patterned_frames() {
        let blank_zero = vec![0u8; 64 * 64];
        assert!(!is_non_blank_luma(&blank_zero, 64, 64, 64));

        let blank_tv_black = vec![16u8; 64 * 64];
        assert!(!is_non_blank_luma(&blank_tv_black, 64, 64, 64));

        let mut patterned = vec![0u8; 64 * 64];
        for r in 0..64 {
            for c in 0..64 {
                patterned[r * 64 + c] = (32 + ((r * 3 + c * 2) % 180)) as u8;
            }
        }
        assert!(is_non_blank_luma(&patterned, 64, 64, 64));

        // Short buffer safely returns false instead of panicking.
        assert!(!is_non_blank_luma(&patterned[..100], 64, 64, 64));
    }

    #[test]
    fn hw_probe_fingerprint_and_disk_cache_round_trip() {
        let fp1 = hw_probe_fingerprint(
            "vaapi",
            "/dev/dri/renderD128",
            "0x8086",
            "0x56a0",
            "6.12.0",
            "ffmpeg-7.1",
        );
        let fp2 = hw_probe_fingerprint(
            "vaapi",
            "/dev/dri/renderD128",
            "0x8086",
            "0x56a0",
            "6.12.0",
            "ffmpeg-7.1",
        );
        let fp_new_drv = hw_probe_fingerprint(
            "vaapi",
            "/dev/dri/renderD128",
            "0x8086",
            "0x56a0",
            "6.13.0",
            "ffmpeg-7.1",
        );
        assert_eq!(fp1, fp2);
        assert_ne!(fp1, fp_new_drv);
        assert!(fp1.starts_with("vaapi-"));

        let tmp_dir = std::env::temp_dir().join(format!(
            "goby-hwprobe-cache-test-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&tmp_dir);

        let sample = HardwareProbeOutput {
            backend: "vaapi".to_string(),
            device_path: "/dev/dri/renderD128".to_string(),
            vendor: "intel".to_string(),
            decode: vec![ProbeCodecCap {
                codec: "hevc".to_string(),
                profiles: Vec::new(),
                max_bit_depth: 10,
                chroma: vec!["420".to_string()],
            }],
            encode: vec![ProbeCodecCap {
                codec: "h264".to_string(),
                profiles: Vec::new(),
                max_bit_depth: 8,
                chroma: vec!["420".to_string()],
            }],
            filters: ProbeFilterCap {
                scale_vaapi: true,
                deinterlace_vaapi: true,
                vulkan_libplacebo: true,
                vulkan_yadif: false,
                vaapi_vulkan_reverse_hwmap: true,
                scale_cuda: false,
                tonemap_cuda: false,
                scale_qsv: false,
            },
            software_encoders: vec!["h264".to_string()],
        };

        assert!(load_cached_hw_probe(&tmp_dir, &fp1).is_none());
        save_cached_hw_probe(&tmp_dir, &fp1, &sample);
        let loaded = load_cached_hw_probe(&tmp_dir, &fp1).expect("cached probe hit");
        assert_eq!(loaded, sample);
        // Mismatched fingerprint misses cleanly.
        assert!(load_cached_hw_probe(&tmp_dir, &fp_new_drv).is_none());

        let _ = std::fs::remove_dir_all(&tmp_dir);
    }

    #[test]
    fn probe_filter_cap_serializes_tonemap_cuda_only_when_true() {
        let without = ProbeFilterCap {
            scale_cuda: true,
            tonemap_cuda: false,
            ..Default::default()
        };
        let raw_without =
            String::from_utf8(goby_helper_wire::wire::to_json_vec(&without).unwrap()).unwrap();
        assert!(raw_without.contains("\"scale_cuda\":true"));
        assert!(!raw_without.contains("tonemap_cuda"));

        let with = ProbeFilterCap {
            scale_cuda: true,
            tonemap_cuda: true,
            ..Default::default()
        };
        let raw_with =
            String::from_utf8(goby_helper_wire::wire::to_json_vec(&with).unwrap()).unwrap();
        assert!(raw_with.contains("\"tonemap_cuda\":true"));
        let roundtrip: ProbeFilterCap =
            goby_helper_wire::wire::from_json_slice(raw_with.as_bytes()).unwrap();
        assert_eq!(roundtrip, with);
    }
}
