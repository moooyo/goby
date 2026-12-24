//! Safe Rust VA-API `VASurfaceID -> pl_tex[4]` LRU cache, bounded CUDA ->
//! Vulkan derived `AVHWFramesContext` LRU cache, persistent scratch `AVFrame`s,
//! and software staging texture pool.

use std::collections::HashMap;
use std::ffi::c_int;
use std::ptr;

use goby_libav::{ffi as av_ffi, AvBufferRef, AvFrame};

use crate::ffi;

/// Maximum resident imported VA-API surface texture entries (covers 32-surface
/// decode pool + 16-surface encode pool with headroom across window boundaries).
pub const VAAPI_TEX_CACHE_CAP: usize = 96;

/// Maximum resident derived Vulkan `AVHWFramesContext` entries cached for
/// CUDA -> Vulkan `av_hwframe_map` interop (evicted LRU and on pool reset).
pub const CUDA_VK_FRAMES_CACHE_CAP: usize = 16;

/// Composite pool identity key preventing ABA pointer reuse across freed and
/// reallocated `AVHWFramesContext` buffers.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct FramesPoolKey {
    pub hw_frames_data: usize,
    pub width: i32,
    pub height: i32,
    pub sw_format: i32,
    pub frames_epoch: u64,
}

/// Composite lookup key for a VA-API surface imported into Vulkan `pl_tex` planes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct VaapiTexKey {
    pub pool: FramesPoolKey,
    pub surface_id: u32,
    pub writable: bool,
}

struct VaapiTexEntry {
    planes: [ffi::pl_tex; 4],
    num_planes: i32,
    swap_mask: u32,
    last_used: u64,
    /// Pinned reference to the owning `AVHWFramesContext` so its surfaces and
    /// `data` pointer stay alive until every imported `pl_tex` is destroyed.
    _frames_ref: Option<AvBufferRef>,
}

struct CudaVkFramesEntry {
    frames_ref: AvBufferRef,
    _src_frames_ref: Option<AvBufferRef>,
    last_used: u64,
}

unsafe fn extract_frames_pool_key(
    frame: *const ffi::AVFrame,
    frames_epoch: u64,
) -> Option<(FramesPoolKey, *mut av_ffi::AVBufferRef)> {
    if frame.is_null() {
        return None;
    }
    let av_frame = frame.cast::<av_ffi::AVFrame>();
    let hw_frames_ref = (*av_frame).hw_frames_ctx;
    if hw_frames_ref.is_null() {
        return None;
    }
    let data = (*hw_frames_ref).data;
    if data.is_null() {
        return None;
    }
    let fc = data as *const av_ffi::AVHWFramesContext;
    Some((
        FramesPoolKey {
            hw_frames_data: data as usize,
            width: (*fc).width,
            height: (*fc).height,
            sw_format: (*fc).sw_format as i32,
            frames_epoch,
        },
        hw_frames_ref,
    ))
}

/// Persistent GPU texture pool owned by `PlGpuContext`:
/// - O(1) HashMap LRU cache for imported VA-API DMA-BUF `pl_tex[4]` planes
/// - Bounded LRU cache of derived Vulkan `AVHWFramesContext`s for CUDA pools
/// - Persistent pre-allocated scratch `AVFrame`s for CUDA/QSV mapping (zero
///   per-frame `av_frame_alloc`/`av_frame_free`)
/// - Persistent software upload/download `pl_tex[4]` slots reused across frames
/// - Latched CUDA -> Vulkan `av_hwframe_map` failure flags
pub struct PlTexPool {
    vaapi: HashMap<VaapiTexKey, VaapiTexEntry>,
    cuda_vk_frames: HashMap<FramesPoolKey, CudaVkFramesEntry>,
    clock: u64,
    frames_epoch: u64,
    sw_src_tex: [ffi::pl_tex; 4],
    sw_dst_tex: [ffi::pl_tex; 4],
    scratch_src_frame: Option<AvFrame>,
    scratch_dst_frame: Option<AvFrame>,
    qsv_va_src_frame: Option<AvFrame>,
    qsv_va_dst_frame: Option<AvFrame>,
    qsv_derived_src_va_frames: *mut ffi::AVBufferRef,
    qsv_derived_src_key: u64,
    qsv_derived_src_pool_key: Option<FramesPoolKey>,
    qsv_derived_src_ref: Option<AvBufferRef>,
    qsv_vaapi_parent_dev: Option<AvBufferRef>,
    shared_vk_dev: Option<AvBufferRef>,
    cuda_src_vk_failed: bool,
    cuda_dst_vk_failed: bool,
}

impl Default for PlTexPool {
    fn default() -> Self {
        Self::new()
    }
}

impl PlTexPool {
    pub fn new() -> Self {
        Self {
            vaapi: HashMap::with_capacity(VAAPI_TEX_CACHE_CAP),
            cuda_vk_frames: HashMap::with_capacity(CUDA_VK_FRAMES_CACHE_CAP),
            clock: 0,
            frames_epoch: 0,
            sw_src_tex: [ptr::null(); 4],
            sw_dst_tex: [ptr::null(); 4],
            scratch_src_frame: None,
            scratch_dst_frame: None,
            qsv_va_src_frame: None,
            qsv_va_dst_frame: None,
            qsv_derived_src_va_frames: ptr::null_mut(),
            qsv_derived_src_key: 0,
            qsv_derived_src_pool_key: None,
            qsv_derived_src_ref: None,
            qsv_vaapi_parent_dev: None,
            shared_vk_dev: None,
            cuda_src_vk_failed: false,
            cuda_dst_vk_failed: false,
        }
    }

    pub fn frames_epoch(&self) -> u64 {
        self.frames_epoch
    }

    pub fn vaapi_count(&self) -> usize {
        self.vaapi.len()
    }

    pub fn cuda_vk_frames_count(&self) -> usize {
        self.cuda_vk_frames.len()
    }

    pub(crate) fn set_qsv_vaapi_parent_dev(&mut self, vaapi_dev: Option<AvBufferRef>) {
        self.qsv_vaapi_parent_dev = vaapi_dev;
    }

    pub(crate) fn set_shared_vk_dev(&mut self, vk_dev: Option<AvBufferRef>) {
        self.shared_vk_dev = vk_dev;
    }

    pub(crate) fn sw_tex_mut_ptrs(&mut self) -> (*mut ffi::pl_tex, *mut ffi::pl_tex) {
        (self.sw_src_tex.as_mut_ptr(), self.sw_dst_tex.as_mut_ptr())
    }

    pub(crate) fn ensure_scratch_frames(&mut self) -> (*mut ffi::AVFrame, *mut ffi::AVFrame) {
        if self.scratch_src_frame.is_none() {
            self.scratch_src_frame = AvFrame::alloc();
        }
        if self.scratch_dst_frame.is_none() {
            self.scratch_dst_frame = AvFrame::alloc();
        }
        let src_ptr = self
            .scratch_src_frame
            .as_mut()
            .map_or(ptr::null_mut(), |f| f.as_mut_ptr().cast::<ffi::AVFrame>());
        let dst_ptr = self
            .scratch_dst_frame
            .as_mut()
            .map_or(ptr::null_mut(), |f| f.as_mut_ptr().cast::<ffi::AVFrame>());
        (src_ptr, dst_ptr)
    }

    pub(crate) unsafe fn map_qsv_src_to_vaapi(
        &mut self,
        qsv_frame: *const ffi::AVFrame,
    ) -> Result<*const ffi::AVFrame, i32> {
        let pool_info = extract_frames_pool_key(qsv_frame, self.frames_epoch);
        if let Some((pool_key, _)) = pool_info {
            if self.qsv_derived_src_pool_key.is_some()
                && self.qsv_derived_src_pool_key != Some(pool_key)
            {
                self.clear_qsv_derived_frames();
            }
        }
        if self.qsv_va_src_frame.is_none() {
            self.qsv_va_src_frame = AvFrame::alloc();
        }
        let Some(ref mut va_frame) = self.qsv_va_src_frame else {
            return Err(-1);
        };
        let va_ptr = va_frame.as_mut_ptr().cast::<ffi::AVFrame>();
        let parent_ptr = self
            .qsv_vaapi_parent_dev
            .as_ref()
            .map_or(ptr::null_mut(), |d| d.as_ptr().cast::<ffi::AVBufferRef>());
        let rc = ffi::goby_pl_qsv_map_to_vaapi(
            va_ptr,
            qsv_frame,
            0,
            parent_ptr,
            &mut self.qsv_derived_src_va_frames,
            &mut self.qsv_derived_src_key,
        );
        if rc == 0 {
            if !self.qsv_derived_src_va_frames.is_null() {
                if let Some((pool_key, hw_frames_ref)) = pool_info {
                    if self.qsv_derived_src_pool_key != Some(pool_key) {
                        self.qsv_derived_src_pool_key = Some(pool_key);
                        self.qsv_derived_src_ref =
                            AvBufferRef::from_raw(av_ffi::av_buffer_ref(hw_frames_ref));
                    }
                }
            }
            return Ok(va_ptr as *const ffi::AVFrame);
        }
        // Fallback: download QSV source frame to software so playback continues
        // even if the driver rejects QSV->VA-API reverse mapping.
        let sw_rc = ffi::goby_pl_qsv_transfer_to_sw(va_ptr, qsv_frame);
        if sw_rc == 0 {
            Ok(va_ptr as *const ffi::AVFrame)
        } else {
            Err(rc)
        }
    }

    pub(crate) unsafe fn map_qsv_dst_to_vaapi(
        &mut self,
        qsv_frame: *mut ffi::AVFrame,
    ) -> Result<*mut ffi::AVFrame, i32> {
        if self.qsv_va_dst_frame.is_none() {
            self.qsv_va_dst_frame = AvFrame::alloc();
        }
        let Some(ref mut va_frame) = self.qsv_va_dst_frame else {
            return Err(-1);
        };
        let va_ptr = va_frame.as_mut_ptr().cast::<ffi::AVFrame>();
        let parent_ptr = self
            .qsv_vaapi_parent_dev
            .as_ref()
            .map_or(ptr::null_mut(), |d| d.as_ptr().cast::<ffi::AVBufferRef>());
        let rc = ffi::goby_pl_qsv_map_to_vaapi(
            va_ptr,
            qsv_frame,
            1,
            parent_ptr,
            ptr::null_mut(),
            ptr::null_mut(),
        );
        if rc == 0 {
            Ok(va_ptr)
        } else {
            Err(rc)
        }
    }

    pub(crate) fn unref_qsv_scratch(&mut self) {
        if let Some(ref mut f) = self.qsv_va_src_frame {
            f.unref();
        }
        if let Some(ref mut f) = self.qsv_va_dst_frame {
            f.unref();
        }
    }

    pub(crate) fn cuda_src_vk_failed(&self) -> bool {
        self.cuda_src_vk_failed
    }

    pub(crate) fn set_cuda_src_vk_failed(&mut self, failed: bool) {
        self.cuda_src_vk_failed = failed;
    }

    pub(crate) fn cuda_dst_vk_failed(&self) -> bool {
        self.cuda_dst_vk_failed
    }

    pub(crate) fn set_cuda_dst_vk_failed(&mut self, failed: bool) {
        self.cuda_dst_vk_failed = failed;
    }

    pub(crate) fn insert_cuda_vk_frames_entry(
        &mut self,
        key: FramesPoolKey,
        frames_ref: AvBufferRef,
        src_frames_ref: Option<AvBufferRef>,
    ) {
        if !self.cuda_vk_frames.contains_key(&key)
            && self.cuda_vk_frames.len() >= CUDA_VK_FRAMES_CACHE_CAP
        {
            if let Some(&lru_key) = self
                .cuda_vk_frames
                .iter()
                .min_by_key(|(_, e)| e.last_used)
                .map(|(k, _)| k)
            {
                self.cuda_vk_frames.remove(&lru_key);
            }
        }
        self.clock = self.clock.wrapping_add(1);
        self.cuda_vk_frames.insert(
            key,
            CudaVkFramesEntry {
                frames_ref,
                _src_frames_ref: src_frames_ref,
                last_used: self.clock,
            },
        );
    }

    /// Returns a borrowed derived Vulkan `AVHWFramesContext` pointer for a CUDA
    /// frame's pool, deriving and caching it once in the bounded LRU map.
    /// Returns null if `shared_vk_dev` is unavailable or derivation fails.
    ///
    /// # Safety
    /// `cuda_frame` must be null or a valid `AVFrame` pointer.
    pub(crate) unsafe fn acquire_cuda_vk_frames(
        &mut self,
        cuda_frame: *const ffi::AVFrame,
    ) -> *mut ffi::AVBufferRef {
        if cuda_frame.is_null() {
            return ptr::null_mut();
        }
        let vk_dev_ptr = match self.shared_vk_dev.as_ref() {
            Some(vk_dev) => vk_dev.as_ptr().cast::<ffi::AVBufferRef>(),
            None => return ptr::null_mut(),
        };
        if ffi::goby_pl_cuda_frame_pool_key(cuda_frame, ptr::null_mut()) != 0 {
            return ptr::null_mut();
        }
        let Some((key, cuda_frames_ref)) = extract_frames_pool_key(cuda_frame, self.frames_epoch)
        else {
            return ptr::null_mut();
        };
        if let Some(entry) = self.cuda_vk_frames.get_mut(&key) {
            self.clock = self.clock.wrapping_add(1);
            entry.last_used = self.clock;
            return entry.frames_ref.as_ptr().cast::<ffi::AVBufferRef>();
        }
        let raw_vk_frames = ffi::goby_pl_cuda_derive_vulkan_frames(
            vk_dev_ptr,
            cuda_frames_ref.cast::<ffi::AVBufferRef>(),
        );
        let Some(owned) = AvBufferRef::from_raw(raw_vk_frames.cast::<av_ffi::AVBufferRef>()) else {
            return ptr::null_mut();
        };
        let src_ref = AvBufferRef::from_raw(av_ffi::av_buffer_ref(cuda_frames_ref));
        let ptr_out = owned.as_ptr().cast::<ffi::AVBufferRef>();
        self.insert_cuda_vk_frames_entry(key, owned, src_ref);
        ptr_out
    }

    fn clear_qsv_derived_frames(&mut self) {
        if !self.qsv_derived_src_va_frames.is_null() {
            unsafe {
                let mut raw = self.qsv_derived_src_va_frames.cast::<av_ffi::AVBufferRef>();
                av_ffi::av_buffer_unref(&mut raw);
            }
            self.qsv_derived_src_va_frames = ptr::null_mut();
        }
        self.qsv_derived_src_key = 0;
        self.qsv_derived_src_pool_key = None;
        self.qsv_derived_src_ref = None;
    }

    /// Destroys every cached VA-API imported `pl_tex`, derived CUDA/QSV frames
    /// contexts, and persistent software staging texture on `gpu`, unrefs all
    /// scratch frames, bumps `frames_epoch`, and resets latched fallback flags.
    pub fn clear(&mut self, gpu: ffi::pl_gpu) {
        for (_, mut entry) in self.vaapi.drain() {
            // Destroy imported Vulkan/DMA-BUF pl_tex handles strictly BEFORE
            // `entry` (and its pinned `_frames_ref`) drops.
            for plane in &mut entry.planes {
                unsafe {
                    ffi::goby_pl_tex_destroy_one(gpu, plane);
                }
            }
        }
        for plane in &mut self.sw_src_tex {
            unsafe {
                ffi::goby_pl_tex_destroy_one(gpu, plane);
            }
        }
        for plane in &mut self.sw_dst_tex {
            unsafe {
                ffi::goby_pl_tex_destroy_one(gpu, plane);
            }
        }
        self.cuda_vk_frames.clear();
        self.clear_qsv_derived_frames();
        if let Some(ref mut f) = self.scratch_src_frame {
            f.unref();
        }
        if let Some(ref mut f) = self.scratch_dst_frame {
            f.unref();
        }
        self.unref_qsv_scratch();
        self.clock = 0;
        self.frames_epoch = self.frames_epoch.wrapping_add(1);
        self.cuda_src_vk_failed = false;
        self.cuda_dst_vk_failed = false;
    }

    /// Inserts an entry into the VA-API cache, evicting and destroying the
    /// least-recently-used entry if at capacity (`VAAPI_TEX_CACHE_CAP`).
    pub(crate) fn insert_vaapi_entry(
        &mut self,
        gpu: ffi::pl_gpu,
        key: VaapiTexKey,
        planes: [ffi::pl_tex; 4],
        num_planes: i32,
        swap_mask: u32,
        frames_ref: Option<AvBufferRef>,
    ) {
        if let Some(mut old) = self.vaapi.remove(&key) {
            for plane in &mut old.planes {
                unsafe {
                    ffi::goby_pl_tex_destroy_one(gpu, plane);
                }
            }
        } else if self.vaapi.len() >= VAAPI_TEX_CACHE_CAP {
            if let Some(&lru_key) = self
                .vaapi
                .iter()
                .min_by_key(|(_, e)| e.last_used)
                .map(|(k, _)| k)
            {
                if let Some(mut evicted) = self.vaapi.remove(&lru_key) {
                    for plane in &mut evicted.planes {
                        unsafe {
                            ffi::goby_pl_tex_destroy_one(gpu, plane);
                        }
                    }
                }
            }
        }
        self.clock = self.clock.wrapping_add(1);
        self.vaapi.insert(
            key,
            VaapiTexEntry {
                planes,
                num_planes,
                swap_mask,
                last_used: self.clock,
                _frames_ref: frames_ref,
            },
        );
    }

    /// Returns cached `(planes, num_planes, swap_mask)` for `va_frame`,
    /// exporting via DMA-BUF and importing into `gpu` once on cache miss.
    ///
    /// # Safety
    /// `gpu` must be a valid `pl_gpu` and `va_frame` must point to a live
    /// `AV_PIX_FMT_VAAPI` `AVFrame`.
    pub unsafe fn acquire_vaapi_tex(
        &mut self,
        gpu: ffi::pl_gpu,
        va_frame: *const ffi::AVFrame,
        writable: bool,
    ) -> Result<([ffi::pl_tex; 4], i32, u32), i32> {
        if gpu.is_null() || va_frame.is_null() {
            return Err(-2);
        }
        let mut surface_id: u32 = 0;
        let krc = ffi::goby_pl_vaapi_frame_key(va_frame, ptr::null_mut(), &mut surface_id);
        if krc != 0 {
            return Err(krc);
        }
        let Some((pool, hw_frames_ref)) = extract_frames_pool_key(va_frame, self.frames_epoch)
        else {
            return Err(-2);
        };
        let key = VaapiTexKey {
            pool,
            surface_id,
            writable,
        };

        if let Some(entry) = self.vaapi.get_mut(&key) {
            if !writable {
                ffi::goby_pl_vaapi_sync_surface(va_frame);
            }
            self.clock = self.clock.wrapping_add(1);
            entry.last_used = self.clock;
            return Ok((entry.planes, entry.num_planes, entry.swap_mask));
        }

        let mut imported: [ffi::pl_tex; 4] = [ptr::null(); 4];
        let mut num_planes: c_int = 0;
        let mut swap_mask: u32 = 0;
        let rc = ffi::goby_pl_vaapi_export_import_tex(
            gpu,
            va_frame,
            c_int::from(writable),
            imported.as_mut_ptr(),
            &mut num_planes,
            &mut swap_mask,
        );
        if rc != 0 {
            return Err(rc);
        }

        let frames_ref = AvBufferRef::from_raw(av_ffi::av_buffer_ref(hw_frames_ref));
        self.insert_vaapi_entry(gpu, key, imported, num_planes, swap_mask, frames_ref);
        Ok((imported, num_planes, swap_mask))
    }

    /// Waits for pending GPU writes to the cached writable VA-API `pl_tex`
    /// planes backing `dst`, falling back to `pl_gpu_finish(gpu)` if `dst` is
    /// null, non-VA-API, or not present in the cache.
    ///
    /// # Safety
    /// `gpu` must be null or a valid `pl_gpu`; `dst` must be null or a valid `AVFrame`.
    pub unsafe fn wait_vaapi_frame(&self, gpu: ffi::pl_gpu, dst: *const ffi::AVFrame) {
        if gpu.is_null() {
            return;
        }
        if !dst.is_null() {
            let mut surface_id: u32 = 0;
            if ffi::goby_pl_vaapi_frame_key(dst, ptr::null_mut(), &mut surface_id) == 0 {
                if let Some((pool, _)) = extract_frames_pool_key(dst, self.frames_epoch) {
                    let key = VaapiTexKey {
                        pool,
                        surface_id,
                        writable: true,
                    };
                    if let Some(entry) = self.vaapi.get(&key) {
                        ffi::goby_pl_tex_poll_planes(gpu, entry.planes.as_ptr(), entry.num_planes);
                        return;
                    }
                }
            }
        }
        ffi::goby_pl_tex_poll_planes(gpu, ptr::null(), 0);
    }
}

impl Drop for PlTexPool {
    fn drop(&mut self) {
        self.clear_qsv_derived_frames();
        self.cuda_vk_frames.clear();
        self.scratch_src_frame = None;
        self.scratch_dst_frame = None;
        self.qsv_va_src_frame = None;
        self.qsv_va_dst_frame = None;
        self.qsv_vaapi_parent_dev = None;
        self.shared_vk_dev = None;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn test_pool_key(addr: usize, w: i32, h: i32, sw_fmt: i32, epoch: u64) -> FramesPoolKey {
        FramesPoolKey {
            hw_frames_data: addr,
            width: w,
            height: h,
            sw_format: sw_fmt,
            frames_epoch: epoch,
        }
    }

    #[test]
    fn cuda_vk_frames_cache_enforces_lru_capacity_and_clear() {
        let mut pool = PlTexPool::new();
        assert_eq!(pool.cuda_vk_frames_count(), 0);

        for k in 0..CUDA_VK_FRAMES_CACHE_CAP {
            let raw = unsafe { av_ffi::av_buffer_alloc(16) };
            let buf = AvBufferRef::from_raw(raw).expect("av_buffer_alloc");
            pool.insert_cuda_vk_frames_entry(
                test_pool_key(0x2000 + k, 1920, 1080, 23, 0),
                buf,
                None,
            );
        }
        assert_eq!(pool.cuda_vk_frames_count(), CUDA_VK_FRAMES_CACHE_CAP);

        // Touch key 0x2000 so 0x2001 becomes the LRU victim.
        let k0 = test_pool_key(0x2000, 1920, 1080, 23, 0);
        let k1 = test_pool_key(0x2001, 1920, 1080, 23, 0);
        let k_extra = test_pool_key(0x9999, 1920, 1080, 23, 0);
        pool.clock += 1;
        pool.cuda_vk_frames.get_mut(&k0).unwrap().last_used = pool.clock;

        let extra_raw = unsafe { av_ffi::av_buffer_alloc(16) };
        let extra = AvBufferRef::from_raw(extra_raw).expect("av_buffer_alloc extra");
        pool.insert_cuda_vk_frames_entry(k_extra, extra, None);

        assert_eq!(pool.cuda_vk_frames_count(), CUDA_VK_FRAMES_CACHE_CAP);
        assert!(pool.cuda_vk_frames.contains_key(&k0));
        assert!(!pool.cuda_vk_frames.contains_key(&k1));
        assert!(pool.cuda_vk_frames.contains_key(&k_extra));

        // Same pointer with different dimensions/format/epoch must NOT alias (ABA defense).
        assert!(!pool
            .cuda_vk_frames
            .contains_key(&test_pool_key(0x2000, 3840, 2160, 23, 0)));
        assert!(!pool
            .cuda_vk_frames
            .contains_key(&test_pool_key(0x2000, 1920, 1080, 23, 1)));

        // Ensure scratch frames are allocated lazily and reused by pointer identity.
        let (s1, d1) = pool.ensure_scratch_frames();
        assert!(!s1.is_null() && !d1.is_null());
        let (s2, d2) = pool.ensure_scratch_frames();
        assert_eq!(s1, s2);
        assert_eq!(d1, d2);

        let prev_epoch = pool.frames_epoch();
        pool.clear(ptr::null());
        assert_eq!(pool.cuda_vk_frames_count(), 0);
        assert_eq!(pool.frames_epoch(), prev_epoch + 1);
    }

    #[test]
    fn vaapi_tex_pool_enforces_capacity_with_lru_eviction_and_clear() {
        let mut pool = PlTexPool::new();
        assert_eq!(pool.vaapi_count(), 0);
        let p_key = test_pool_key(0x1000, 1920, 1080, 23, pool.frames_epoch());

        for sid in 0..(VAAPI_TEX_CACHE_CAP as u32) {
            pool.insert_vaapi_entry(
                ptr::null(),
                VaapiTexKey {
                    pool: p_key,
                    surface_id: sid,
                    writable: false,
                },
                [ptr::null(); 4],
                2,
                0,
                None,
            );
        }
        assert_eq!(pool.vaapi_count(), VAAPI_TEX_CACHE_CAP);

        // Touch surface_id=0 so surface_id=1 becomes the LRU victim.
        let k0 = VaapiTexKey {
            pool: p_key,
            surface_id: 0,
            writable: false,
        };
        let k1 = VaapiTexKey {
            pool: p_key,
            surface_id: 1,
            writable: false,
        };
        pool.clock += 1;
        pool.vaapi.get_mut(&k0).unwrap().last_used = pool.clock;

        let k_new = VaapiTexKey {
            pool: p_key,
            surface_id: 999,
            writable: true,
        };
        pool.insert_vaapi_entry(ptr::null(), k_new, [ptr::null(); 4], 2, 0b10, None);

        assert_eq!(pool.vaapi_count(), VAAPI_TEX_CACHE_CAP);
        assert!(pool.vaapi.contains_key(&k0), "recently touched k0 must survive");
        assert!(!pool.vaapi.contains_key(&k1), "LRU entry k1 must be evicted");
        assert!(pool.vaapi.contains_key(&k_new), "newly inserted entry must exist");
        assert_eq!(pool.vaapi.get(&k_new).unwrap().swap_mask, 0b10);

        // Same pointer & surface_id with different pool dimensions or sw_format must not collide.
        let k_aba = VaapiTexKey {
            pool: test_pool_key(0x1000, 3840, 2160, 23, pool.frames_epoch()),
            surface_id: 0,
            writable: false,
        };
        assert!(!pool.vaapi.contains_key(&k_aba));

        pool.set_cuda_src_vk_failed(true);
        pool.set_cuda_dst_vk_failed(true);
        let prev_epoch = pool.frames_epoch();
        pool.clear(ptr::null());
        assert_eq!(pool.vaapi_count(), 0);
        assert_eq!(pool.frames_epoch(), prev_epoch + 1);
        assert!(!pool.cuda_src_vk_failed());
        assert!(!pool.cuda_dst_vk_failed());
    }
}
