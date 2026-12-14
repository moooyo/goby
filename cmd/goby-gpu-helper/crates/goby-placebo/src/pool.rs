use std::ffi::c_int;
use std::fmt;

use goby_libav::{av_err_string, ffi as av_ffi, AvBufferRef, AvFrame};

use crate::config::OutputPoolKey;
use crate::ffi;

/// Pooled GPU/software encoder output surface ring keyed by the compact
/// 4-field `OutputPoolKey`.
///
/// For VA-API zero-copy output, holds the VA-API `AVHWFramesContext` pool so
/// VA-API owns surface allocation and chooses an encoder-compatible DRM format
/// modifier (resolving AMD `gfx1150` reverse-`hwmap` failures).
///
/// Must be dropped BEFORE `PlGpuContext` and the parent `AVHWDeviceContext`.
pub struct OutputSurfacePool {
    key: OutputPoolKey,
    capacity: usize,
    next_slot: usize,
    hw_frames_ctx: Option<AvBufferRef>,
}

impl fmt::Debug for OutputSurfacePool {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("OutputSurfacePool")
            .field("key", &self.key)
            .field("capacity", &self.capacity)
            .field("next_slot", &self.next_slot)
            .field("has_hw_frames_ctx", &self.hw_frames_ctx.is_some())
            .finish()
    }
}

impl OutputSurfacePool {
    /// Creates a software-backed or metadata-only `OutputSurfacePool`.
    pub fn new(key: OutputPoolKey, capacity: usize) -> Self {
        Self {
            key,
            capacity: capacity.max(1),
            next_slot: 0,
            hw_frames_ctx: None,
        }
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
        Ok(Self {
            key: OutputPoolKey {
                hw_type: av_ffi::AV_HWDEVICE_TYPE_VAAPI as i32,
                sw_format: sw_format as i32,
                width,
                height,
            },
            capacity,
            next_slot: 0,
            hw_frames_ctx: Some(frames_ctx),
        })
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
        Ok(Self {
            key: OutputPoolKey {
                hw_type: av_ffi::AV_HWDEVICE_TYPE_CUDA as i32,
                sw_format: sw_format as i32,
                width,
                height,
            },
            capacity,
            next_slot: 0,
            hw_frames_ctx: Some(frames_ctx),
        })
    }

    pub fn key(&self) -> OutputPoolKey {
        self.key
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

    pub fn acquire_slot_index(&mut self) -> usize {
        let idx = self.next_slot % self.capacity;
        self.next_slot = (idx + 1) % self.capacity;
        idx
    }

    /// Allocates a fresh output `AvFrame` from the VA-API `AVHWFramesContext`
    /// pool (when HW-backed) or a standard aligned software buffer otherwise.
    pub fn alloc_frame(&mut self) -> Result<AvFrame, String> {
        let _ = self.acquire_slot_index();
        let mut frame = AvFrame::alloc().ok_or_else(|| "av_frame_alloc failed".to_string())?;
        if let Some(ref frames_ctx) = self.hw_frames_ctx {
            let rc = unsafe {
                av_ffi::av_hwframe_get_buffer(frames_ctx.as_ptr(), frame.as_mut_ptr(), 0)
            };
            if rc < 0 {
                return Err(format!(
                    "av_hwframe_get_buffer failed: {}",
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
