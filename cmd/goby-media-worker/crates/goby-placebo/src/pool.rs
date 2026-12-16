use std::ffi::c_int;
use std::fmt;

use goby_libav::{av_err_string, ffi as av_ffi, AvBufferRef, AvFrame};

use crate::config::{validate_output_pool_sw_format, OutputPoolKey, OutputPoolKind};
use crate::ffi;

/// Pooled GPU/software encoder output surface ring keyed by the compact
/// 4-field `OutputPoolKey`.
///
/// For VA-API and CUDA zero-copy output, holds the backend-owned
/// `AVHWFramesContext` pool so the hardware runtime owns surface allocation and
/// picks encoder-compatible layouts/modifiers.
///
/// Must be dropped BEFORE `PlGpuContext` and the parent `AVHWDeviceContext`.
pub struct OutputSurfacePool {
    key: OutputPoolKey,
    capacity: usize,
    hw_frames_ctx: Option<AvBufferRef>,
}

impl fmt::Debug for OutputSurfacePool {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("OutputSurfacePool")
            .field("key", &self.key)
            .field("capacity", &self.capacity)
            .field("has_hw_frames_ctx", &self.hw_frames_ctx.is_some())
            .finish()
    }
}

impl OutputSurfacePool {
    /// Creates a software-backed `OutputSurfacePool` after validating dimensions
    /// and ensuring `sw_format` is a non-hardware pixel format.
    pub fn new_software(
        sw_format: av_ffi::AVPixelFormat,
        width: i32,
        height: i32,
        capacity: usize,
    ) -> Result<Self, String> {
        if width <= 0 || height <= 0 {
            return Err(format!(
                "invalid software output pool dimensions {}x{}",
                width, height
            ));
        }
        validate_output_pool_sw_format(OutputPoolKind::Software, sw_format)?;
        Ok(Self {
            key: OutputPoolKey::software(sw_format, width, height),
            capacity: capacity.max(1),
            hw_frames_ctx: None,
        })
    }

    /// Allocates a VA-API `AVHWFramesContext` output pool (`NV12` or `P010LE`)
    /// owned by VA-API for zero-copy DMA-BUF render targets.
    pub fn new_vaapi(
        vaapi_dev_ref: &AvBufferRef,
        sw_format: av_ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<Self, String> {
        if width <= 0 || height <= 0 {
            return Err(format!(
                "invalid VA-API output pool dimensions {}x{}",
                width, height
            ));
        }
        validate_output_pool_sw_format(OutputPoolKind::Vaapi, sw_format)?;
        let capacity = pool_size.max(4);
        let raw = unsafe {
            ffi::goby_pl_vaapi_create_output_frames(
                vaapi_dev_ref.as_ptr().cast::<ffi::AVBufferRef>(),
                sw_format as c_int,
                width,
                height,
                capacity as c_int,
            )
        };
        let frames_ctx = AvBufferRef::from_raw(raw.cast::<av_ffi::AVBufferRef>()).ok_or_else(
            || {
                format!(
                    "goby_pl_vaapi_create_output_frames failed for {}x{} sw_fmt={}",
                    width, height, sw_format as i32
                )
            },
        )?;
        let pool = Self {
            key: OutputPoolKey::vaapi(sw_format, width, height),
            capacity,
            hw_frames_ctx: Some(frames_ctx),
        };
        pool.verify_frames_ctx()?;
        Ok(pool)
    }

    /// Allocates an Intel QSV `AVHWFramesContext` output pool (`NV12` or
    /// `P010LE`) derived from a VA-API frames pool on `vaapi_dev_ref` so
    /// `libplacebo` can render zero-copy into the underlying `VASurfaceID`s
    /// and hand `AV_PIX_FMT_QSV` frames directly to `h264_qsv`/`hevc_qsv`/`av1_qsv`.
    pub fn new_qsv(
        vaapi_dev_ref: &AvBufferRef,
        qsv_dev_ref: &AvBufferRef,
        sw_format: av_ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<Self, String> {
        if width <= 0 || height <= 0 {
            return Err(format!(
                "invalid QSV output pool dimensions {}x{}",
                width, height
            ));
        }
        validate_output_pool_sw_format(OutputPoolKind::Qsv, sw_format)?;
        let capacity = pool_size.max(4);
        let raw = unsafe {
            ffi::goby_pl_qsv_create_output_frames(
                vaapi_dev_ref.as_ptr().cast::<ffi::AVBufferRef>(),
                qsv_dev_ref.as_ptr().cast::<ffi::AVBufferRef>(),
                sw_format as c_int,
                width,
                height,
                capacity as c_int,
            )
        };
        let frames_ctx = AvBufferRef::from_raw(raw.cast::<av_ffi::AVBufferRef>()).ok_or_else(
            || {
                format!(
                    "goby_pl_qsv_create_output_frames failed for {}x{} sw_fmt={}",
                    width, height, sw_format as i32
                )
            },
        )?;
        let pool = Self {
            key: OutputPoolKey::qsv(sw_format, width, height),
            capacity,
            hw_frames_ctx: Some(frames_ctx),
        };
        pool.verify_frames_ctx()?;
        Ok(pool)
    }

    /// Allocates a CUDA `AVHWFramesContext` output pool (`NV12` or `P010LE`)
    /// owned by CUDA for NVENC encoding via zero-copy Vulkan interop.
    pub fn new_cuda(
        cuda_dev_ref: &AvBufferRef,
        sw_format: av_ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<Self, String> {
        if width <= 0 || height <= 0 {
            return Err(format!(
                "invalid CUDA output pool dimensions {}x{}",
                width, height
            ));
        }
        validate_output_pool_sw_format(OutputPoolKind::Cuda, sw_format)?;
        let capacity = pool_size.max(4);
        let raw = unsafe {
            ffi::goby_pl_cuda_create_output_frames(
                cuda_dev_ref.as_ptr().cast::<ffi::AVBufferRef>(),
                sw_format as c_int,
                width,
                height,
                capacity as c_int,
            )
        };
        let frames_ctx = AvBufferRef::from_raw(raw.cast::<av_ffi::AVBufferRef>()).ok_or_else(
            || {
                format!(
                    "goby_pl_cuda_create_output_frames failed for {}x{} sw_fmt={}",
                    width, height, sw_format as i32
                )
            },
        )?;
        let pool = Self {
            key: OutputPoolKey::cuda(sw_format, width, height),
            capacity,
            hw_frames_ctx: Some(frames_ctx),
        };
        pool.verify_frames_ctx()?;
        Ok(pool)
    }

    /// Allocates a native Vulkan Video `AVHWFramesContext` output pool (`NV12`
    /// or `P010LE`) owned by the shared `AV_HWDEVICE_TYPE_VULKAN` device for
    /// zero-copy `libplacebo` -> `h264_vulkan`/`hevc_vulkan`/`av1_vulkan` encoding.
    pub fn new_vulkan(
        vk_dev_ref: &AvBufferRef,
        sw_format: av_ffi::AVPixelFormat,
        width: i32,
        height: i32,
        pool_size: usize,
    ) -> Result<Self, String> {
        if width <= 0 || height <= 0 {
            return Err(format!(
                "invalid Vulkan output pool dimensions {}x{}",
                width, height
            ));
        }
        validate_output_pool_sw_format(OutputPoolKind::Vulkan, sw_format)?;
        let capacity = pool_size.max(4);
        let raw = unsafe {
            ffi::goby_pl_vulkan_create_output_frames(
                vk_dev_ref.as_ptr().cast::<ffi::AVBufferRef>(),
                sw_format as c_int,
                width,
                height,
                capacity as c_int,
            )
        };
        let frames_ctx = AvBufferRef::from_raw(raw.cast::<av_ffi::AVBufferRef>()).ok_or_else(
            || {
                format!(
                    "goby_pl_vulkan_create_output_frames failed for {}x{} sw_fmt={}",
                    width, height, sw_format as i32
                )
            },
        )?;
        let pool = Self {
            key: OutputPoolKey::vulkan(sw_format, width, height),
            capacity,
            hw_frames_ctx: Some(frames_ctx),
        };
        pool.verify_frames_ctx()?;
        Ok(pool)
    }

    pub fn key(&self) -> OutputPoolKey {
        self.key
    }

    pub fn kind(&self) -> OutputPoolKind {
        self.key.kind
    }

    pub fn encoder_pix_fmt(&self) -> av_ffi::AVPixelFormat {
        self.key.encoder_pix_fmt()
    }

    pub fn matches(&self, key: &OutputPoolKey) -> bool {
        self.key == *key
    }

    pub fn capacity(&self) -> usize {
        self.capacity
    }

    pub fn hw_frames_ctx(&self) -> Option<&AvBufferRef> {
        self.hw_frames_ctx.as_ref()
    }

    /// Returns the underlying `AVHWDeviceContext` data address owning this pool's
    /// `AVHWFramesContext`, or `None` for software pools.
    pub fn frames_ctx_device_addr(&self) -> Option<usize> {
        let frames_ref = self.hw_frames_ctx.as_ref()?;
        unsafe {
            let fc = (*frames_ref.as_ptr()).data as *const av_ffi::AVHWFramesContext;
            if fc.is_null() {
                return None;
            }
            if !(*fc).device_ref.is_null() && !(*(*fc).device_ref).data.is_null() {
                return Some((*(*fc).device_ref).data as usize);
            }
            if !(*fc).device_ctx.is_null() {
                return Some((*fc).device_ctx as usize);
            }
            None
        }
    }

    /// Verifies that the pool's `AVHWFramesContext` (or absence thereof for
    /// software pools) strictly agrees with `self.key`.
    pub fn verify_frames_ctx(&self) -> Result<(), String> {
        validate_output_pool_sw_format(self.key.kind, self.key.sw_format)?;
        if self.key.width <= 0 || self.key.height <= 0 {
            return Err(format!(
                "{} output pool has invalid dimensions {}x{}",
                self.key.kind.as_str(),
                self.key.width,
                self.key.height
            ));
        }
        if !self.key.kind.is_hardware() {
            if self.hw_frames_ctx.is_some() {
                return Err(
                    "software OutputSurfacePool unexpectedly holds an AVHWFramesContext"
                        .to_string(),
                );
            }
            return Ok(());
        }
        let Some(ref frames_ref) = self.hw_frames_ctx else {
            return Err(format!(
                "{} OutputSurfacePool is missing its AVHWFramesContext",
                self.key.kind.as_str()
            ));
        };
        unsafe {
            let fc = (*frames_ref.as_ptr()).data as *const av_ffi::AVHWFramesContext;
            if fc.is_null() {
                return Err(format!(
                    "{} OutputSurfacePool has null AVHWFramesContext data",
                    self.key.kind.as_str()
                ));
            }
            let expected_fmt = self.key.encoder_pix_fmt();
            if (*fc).format != expected_fmt {
                return Err(format!(
                    "{} OutputSurfacePool frames format mismatch: expected {}, got {}",
                    self.key.kind.as_str(),
                    expected_fmt as i32,
                    (*fc).format as i32
                ));
            }
            if (*fc).sw_format != self.key.sw_format {
                return Err(format!(
                    "{} OutputSurfacePool sw_format mismatch: expected {}, got {}",
                    self.key.kind.as_str(),
                    self.key.sw_format as i32,
                    (*fc).sw_format as i32
                ));
            }
            if (*fc).width != self.key.width || (*fc).height != self.key.height {
                return Err(format!(
                    "{} OutputSurfacePool dimensions mismatch: expected {}x{}, got {}x{}",
                    self.key.kind.as_str(),
                    self.key.width,
                    self.key.height,
                    (*fc).width,
                    (*fc).height
                ));
            }
            if (*fc).device_ctx.is_null() {
                return Err(format!(
                    "{} OutputSurfacePool AVHWFramesContext has null device_ctx",
                    self.key.kind.as_str()
                ));
            }
            let expected_dev = self.key.hw_device_type();
            if (*(*fc).device_ctx).type_ != expected_dev {
                return Err(format!(
                    "{} OutputSurfacePool device type mismatch: expected {}, got {}",
                    self.key.kind.as_str(),
                    expected_dev as i32,
                    (*(*fc).device_ctx).type_ as i32
                ));
            }
        }
        Ok(())
    }

    /// Allocates a fresh output `AvFrame` from the typed `AVHWFramesContext`
    /// pool (for VA-API/CUDA/Vulkan) or a standard aligned software buffer (for
    /// software), verifying the resulting frame matches `self.key`.
    pub fn alloc_frame(&mut self) -> Result<AvFrame, String> {
        self.verify_frames_ctx()?;
        let mut frame = AvFrame::alloc().ok_or_else(|| "av_frame_alloc failed".to_string())?;
        if let Some(ref frames_ctx) = self.hw_frames_ctx {
            let rc = unsafe {
                av_ffi::av_hwframe_get_buffer(frames_ctx.as_ptr(), frame.as_mut_ptr(), 0)
            };
            if rc < 0 {
                return Err(format!(
                    "av_hwframe_get_buffer ({}) failed: {}",
                    self.key.kind.as_str(),
                    av_err_string(rc)
                ));
            }
        } else {
            let rc = unsafe {
                let fp = frame.as_mut_ptr();
                (*fp).format = self.key.sw_format as c_int;
                (*fp).width = self.key.width as c_int;
                (*fp).height = self.key.height as c_int;
                av_ffi::av_frame_get_buffer(fp, 32)
            };
            if rc < 0 {
                return Err(format!("av_frame_get_buffer failed: {}", av_err_string(rc)));
            }
        }

        let expected_fmt = self.key.encoder_pix_fmt() as c_int;
        unsafe {
            let fp = frame.as_ptr();
            if (*fp).format != expected_fmt {
                return Err(format!(
                    "allocated {} output frame format mismatch: expected {}, got {}",
                    self.key.kind.as_str(),
                    expected_fmt,
                    (*fp).format
                ));
            }
            if (*fp).width != self.key.width || (*fp).height != self.key.height {
                return Err(format!(
                    "allocated {} output frame dimensions mismatch: expected {}x{}, got {}x{}",
                    self.key.kind.as_str(),
                    self.key.width,
                    self.key.height,
                    (*fp).width,
                    (*fp).height
                ));
            }
            if let Some(ref frames_ctx) = self.hw_frames_ctx {
                if (*fp).hw_frames_ctx.is_null()
                    || (*(*fp).hw_frames_ctx).data != (*frames_ctx.as_ptr()).data
                {
                    return Err(format!(
                        "allocated {} output frame hw_frames_ctx does not match active pool",
                        self.key.kind.as_str()
                    ));
                }
            } else if !(*fp).hw_frames_ctx.is_null() {
                return Err(
                    "allocated software output frame unexpectedly carries hw_frames_ctx"
                        .to_string(),
                );
            }
        }
        Ok(frame)
    }
}

impl Drop for OutputSurfacePool {
    fn drop(&mut self) {
        // Explicitly release the AVHWFramesContext reference before any parent
        // PlGpuContext or AVHWDeviceContext drops.
        self.hw_frames_ctx = None;
    }
}
