use std::cell::{Cell, RefCell};
use std::ffi::c_void;
use std::ptr;

use crate::av::{av_err_string, av_nopts, ffi, to_cstring, AvBufferRef, AvFilterGraph};
use crate::wire::HelloPayload;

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
/// Accessed exclusively from the single job-execution thread; `RefCell` permits
/// safe synchronous borrowing inside libavcodec's `hw_get_format` callback.
pub struct PersistentHwState {
    pub hw_device_ctx: Option<AvBufferRef>,
    pub vulkan_ctx: Option<AvBufferRef>,
    pub hw_device_type: ffi::AVHWDeviceType,
    pub hw_context_warm: bool,
    pub hw_backend: String,
    pub hw_device: String,
    pub vaapi_vulkan_reverse_hwmap: bool,
    pub cached_dec_hw_frames: RefCell<Option<CachedDecHwFrames>>,
    pub cached_vgraph: RefCell<Option<CachedVideoGraph>>,
    pub dec_frames_epoch: Cell<u64>,
}

impl PersistentHwState {
    pub fn new() -> Self {
        Self {
            hw_device_ctx: None,
            vulkan_ctx: None,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_NONE,
            hw_context_warm: false,
            hw_backend: "software".to_string(),
            hw_device: String::new(),
            vaapi_vulkan_reverse_hwmap: false,
            cached_dec_hw_frames: RefCell::new(None),
            cached_vgraph: RefCell::new(None),
            dec_frames_epoch: Cell::new(0),
        }
    }

    pub fn software_only() -> Self {
        Self::new()
    }

    pub fn invalidate_vgraph(&self) {
        self.cached_vgraph.borrow_mut().take();
    }

    pub fn invalidate_dec_hw_frames(&self) {
        self.cached_dec_hw_frames.borrow_mut().take();
    }

    pub fn release_persistent_caches(&self) {
        self.invalidate_vgraph();
        self.invalidate_dec_hw_frames();
    }

    pub fn init(&mut self, hello: &HelloPayload) {
        self.release_persistent_caches();
        self.vulkan_ctx = None;
        self.hw_device_ctx = None;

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
        let mut err = unsafe {
            ffi::av_hwdevice_ctx_create(&mut raw_ctx, req_type, dev_ptr, ptr::null_mut(), 0)
        };
        if err < 0 && req_type == ffi::AV_HWDEVICE_TYPE_QSV && !dev_ptr.is_null() {
            // On Linux, QSV frequently derives from a VA-API DRM render node.
            let mut va_raw: *mut ffi::AVBufferRef = ptr::null_mut();
            if unsafe {
                ffi::av_hwdevice_ctx_create(
                    &mut va_raw,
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
                        va_raw,
                        0,
                    )
                };
                unsafe { ffi::av_buffer_unref(&mut va_raw) };
            }
        }

        if err < 0 {
            eprintln!(
                "goby-gpu-helper: failed to init {} device '{}': {}",
                self.hw_backend,
                self.hw_device,
                av_err_string(err)
            );
            unsafe { ffi::av_buffer_unref(&mut raw_ctx) };
            self.hw_device_type = ffi::AV_HWDEVICE_TYPE_NONE;
            self.hw_context_warm = false;
            return;
        }

        self.hw_device_ctx = AvBufferRef::from_raw(raw_ctx);
        self.hw_device_type = req_type;
        self.hw_context_warm = self.hw_device_ctx.is_some();

        if req_type == ffi::AV_HWDEVICE_TYPE_VAAPI
            || req_type == ffi::AV_HWDEVICE_TYPE_CUDA
            || req_type == ffi::AV_HWDEVICE_TYPE_QSV
        {
            if let Some(ref dev_ctx) = self.hw_device_ctx {
                // Best-effort pre-derive Vulkan context so RADV/CUDA/QSV libplacebo stays warm in RAM.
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
        // Explicit teardown order: filter graph -> decoder frames -> vulkan -> hw device.
        self.release_persistent_caches();
        self.vulkan_ctx = None;
        self.hw_device_ctx = None;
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
