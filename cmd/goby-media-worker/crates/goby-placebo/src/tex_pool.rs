//! Safe Rust VA-API `VASurfaceID -> pl_tex[4]` LRU cache and persistent
//! software staging texture pool (replacing C `struct goby_pl_tex_pool`).

use std::collections::HashMap;
use std::ffi::c_int;
use std::ptr;

use crate::ffi;

/// Maximum resident imported VA-API surface texture entries (covers 32-surface
/// decode pool + 16-surface encode pool with headroom across window boundaries).
pub const VAAPI_TEX_CACHE_CAP: usize = 96;

/// Composite lookup key for a VA-API surface imported into Vulkan `pl_tex` planes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct VaapiTexKey {
    pub hw_frames_data: usize,
    pub surface_id: u32,
    pub writable: bool,
}

struct VaapiTexEntry {
    planes: [ffi::pl_tex; 4],
    num_planes: i32,
    last_used: u64,
}

/// Persistent GPU texture pool owned by `PlGpuContext`:
/// - O(1) HashMap LRU cache for imported VA-API DMA-BUF `pl_tex[4]` planes
/// - Persistent software upload/download `pl_tex[4]` slots reused across frames
/// - Latched CUDA -> Vulkan `av_hwframe_map` failure flags
pub struct PlTexPool {
    vaapi: HashMap<VaapiTexKey, VaapiTexEntry>,
    clock: u64,
    sw_src_tex: [ffi::pl_tex; 4],
    sw_dst_tex: [ffi::pl_tex; 4],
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
            clock: 0,
            sw_src_tex: [ptr::null(); 4],
            sw_dst_tex: [ptr::null(); 4],
            cuda_src_vk_failed: false,
            cuda_dst_vk_failed: false,
        }
    }

    pub fn vaapi_count(&self) -> usize {
        self.vaapi.len()
    }

    pub(crate) fn sw_tex_mut_ptrs(&mut self) -> (*mut ffi::pl_tex, *mut ffi::pl_tex) {
        (self.sw_src_tex.as_mut_ptr(), self.sw_dst_tex.as_mut_ptr())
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

    /// Destroys every cached VA-API imported `pl_tex` and persistent software
    /// staging texture on `gpu` and resets all latched fallback flags.
    pub fn clear(&mut self, gpu: ffi::pl_gpu) {
        for (_, mut entry) in self.vaapi.drain() {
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
        self.clock = 0;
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
                last_used: self.clock,
            },
        );
    }

    /// Returns cached `(planes, num_planes)` for `va_frame`, exporting via
    /// DMA-BUF and importing into `gpu` once on cache miss.
    ///
    /// # Safety
    /// `gpu` must be a valid `pl_gpu` and `va_frame` must point to a live
    /// `AV_PIX_FMT_VAAPI` `AVFrame`.
    pub unsafe fn acquire_vaapi_tex(
        &mut self,
        gpu: ffi::pl_gpu,
        va_frame: *const ffi::AVFrame,
        writable: bool,
    ) -> Result<([ffi::pl_tex; 4], i32), i32> {
        if gpu.is_null() || va_frame.is_null() {
            return Err(-2);
        }
        let mut frames_data: u64 = 0;
        let mut surface_id: u32 = 0;
        let krc = ffi::goby_pl_vaapi_frame_key(va_frame, &mut frames_data, &mut surface_id);
        if krc != 0 {
            return Err(krc);
        }
        let key = VaapiTexKey {
            hw_frames_data: frames_data as usize,
            surface_id,
            writable,
        };

        if let Some(entry) = self.vaapi.get_mut(&key) {
            if !writable {
                ffi::goby_pl_vaapi_sync_surface(va_frame);
            }
            self.clock = self.clock.wrapping_add(1);
            entry.last_used = self.clock;
            return Ok((entry.planes, entry.num_planes));
        }

        let mut imported: [ffi::pl_tex; 4] = [ptr::null(); 4];
        let mut num_planes: c_int = 0;
        let rc = ffi::goby_pl_vaapi_export_import_tex(
            gpu,
            va_frame,
            c_int::from(writable),
            imported.as_mut_ptr(),
            &mut num_planes,
        );
        if rc != 0 {
            return Err(rc);
        }

        self.insert_vaapi_entry(gpu, key, imported, num_planes);
        Ok((imported, num_planes))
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
            let mut frames_data: u64 = 0;
            let mut surface_id: u32 = 0;
            if ffi::goby_pl_vaapi_frame_key(dst, &mut frames_data, &mut surface_id) == 0 {
                let key = VaapiTexKey {
                    hw_frames_data: frames_data as usize,
                    surface_id,
                    writable: true,
                };
                if let Some(entry) = self.vaapi.get(&key) {
                    ffi::goby_pl_tex_poll_planes(gpu, entry.planes.as_ptr(), entry.num_planes);
                    return;
                }
            }
        }
        ffi::goby_pl_tex_poll_planes(gpu, ptr::null(), 0);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn vaapi_tex_pool_enforces_capacity_with_lru_eviction_and_clear() {
        let mut pool = PlTexPool::new();
        assert_eq!(pool.vaapi_count(), 0);

        for sid in 0..(VAAPI_TEX_CACHE_CAP as u32) {
            pool.insert_vaapi_entry(
                ptr::null(),
                VaapiTexKey {
                    hw_frames_data: 0x1000,
                    surface_id: sid,
                    writable: false,
                },
                [ptr::null(); 4],
                2,
            );
        }
        assert_eq!(pool.vaapi_count(), VAAPI_TEX_CACHE_CAP);

        // Touch surface_id=0 so surface_id=1 becomes the LRU victim.
        let k0 = VaapiTexKey {
            hw_frames_data: 0x1000,
            surface_id: 0,
            writable: false,
        };
        let k1 = VaapiTexKey {
            hw_frames_data: 0x1000,
            surface_id: 1,
            writable: false,
        };
        pool.clock += 1;
        pool.vaapi.get_mut(&k0).unwrap().last_used = pool.clock;

        let k_new = VaapiTexKey {
            hw_frames_data: 0x1000,
            surface_id: 999,
            writable: true,
        };
        pool.insert_vaapi_entry(ptr::null(), k_new, [ptr::null(); 4], 2);

        assert_eq!(pool.vaapi_count(), VAAPI_TEX_CACHE_CAP);
        assert!(pool.vaapi.contains_key(&k0), "recently touched k0 must survive");
        assert!(!pool.vaapi.contains_key(&k1), "LRU entry k1 must be evicted");
        assert!(pool.vaapi.contains_key(&k_new), "newly inserted entry must exist");

        pool.set_cuda_src_vk_failed(true);
        pool.set_cuda_dst_vk_failed(true);
        pool.clear(ptr::null());
        assert_eq!(pool.vaapi_count(), 0);
        assert!(!pool.cuda_src_vk_failed());
        assert!(!pool.cuda_dst_vk_failed());
    }
}
