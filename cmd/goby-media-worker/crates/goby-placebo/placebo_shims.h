#ifndef GOBY_PLACEBO_SHIMS_H
#define GOBY_PLACEBO_SHIMS_H

#include <stddef.h>
#include <stdint.h>

#include <libplacebo/cache.h>
#include <libplacebo/gpu.h>
#include <libplacebo/log.h>
#include <libplacebo/renderer.h>
#include <libplacebo/vulkan.h>

struct AVBufferRef;
struct AVFrame;

enum goby_pl_preset {
    GOBY_PL_PRESET_FAST = 0,
    GOBY_PL_PRESET_BALANCED = 1,
    GOBY_PL_PRESET_QUALITY = 2,
};

#define GOBY_PL_ERR_DOVI_DRM_PRIME_FALLBACK (-10)

int goby_pl_api_ver(void);
const char *goby_pl_version(void);
int goby_pl_has_vulkan(void);
int goby_pl_has_vaapi(void);

/*
 * Stateless POD overlay descriptors built by safe Rust atlas caches
 * (`crates/goby-placebo/src/{atlas,overlay}.rs`) and consumed per-frame by
 * `goby_pl_render_frame`.
 */
struct goby_pl_overlay_part_desc {
    float src_x0;
    float src_y0;
    float src_x1;
    float src_y1;
    float dst_x0;
    float dst_y0;
    float dst_x1;
    float dst_y1;
    float color[4];
};

struct goby_pl_overlay_desc {
    pl_tex tex;
    int is_monochrome;
    const struct goby_pl_overlay_part_desc *parts;
    int num_parts;
};

/*
 * Stateless GPU texture lifecycle and upload primitives used by Rust-managed
 * overlay atlases and texture pools.
 */
pl_tex goby_pl_overlay_tex_create(pl_gpu gpu, int w, int h, int comps);
int goby_pl_overlay_tex_upload(
    pl_gpu gpu,
    pl_tex tex,
    int w,
    int h,
    size_t row_pitch,
    const uint8_t *data
);
void goby_pl_tex_destroy_one(pl_gpu gpu, pl_tex *tex);
void goby_pl_tex_poll_planes(pl_gpu gpu, const pl_tex *planes, int num_planes);

/*
 * Extracts the VA-API cache key `(hw_frames_ctx->data, VASurfaceID)` from a
 * VA-API AVFrame. Returns 0 on success or a negative code if not VA-API.
 */
int goby_pl_vaapi_frame_key(
    const struct AVFrame *va_frame,
    uint64_t *out_frames_data,
    uint32_t *out_surface_id
);

/*
 * Synchronizes pending VA-API decoder writes on `va_frame`'s surface before
 * Vulkan samples its DMA-BUF planes.
 */
void goby_pl_vaapi_sync_surface(const struct AVFrame *va_frame);

pl_log goby_pl_log_create(int log_level);
pl_cache goby_pl_cache_create(size_t max_object_size, size_t max_total_size);
size_t goby_pl_cache_save_buf(pl_cache cache, uint8_t *buf, size_t len);
int goby_pl_cache_load_buf(pl_cache cache, const uint8_t *buf, size_t len);

#define GOBY_VK_CODEC_H264 (1u << 0)
#define GOBY_VK_CODEC_HEVC (1u << 1)
#define GOBY_VK_CODEC_AV1  (1u << 2)

#define GOBY_VK_DEVICE_TYPE_OTHER          0u
#define GOBY_VK_DEVICE_TYPE_INTEGRATED_GPU 1u
#define GOBY_VK_DEVICE_TYPE_DISCRETE_GPU   2u
#define GOBY_VK_DEVICE_TYPE_VIRTUAL_GPU    3u
#define GOBY_VK_DEVICE_TYPE_CPU            4u

struct goby_pl_vulkan_info {
    uint32_t vendor_id;
    uint32_t device_id;
    uint32_t driver_version;
    uint32_t device_type;
    uint32_t encode_codecs;
    uint32_t decode_codecs;
    char device_name[256];
};

pl_vulkan goby_pl_vulkan_create_headless(pl_log log, int allow_software);
pl_vulkan goby_pl_vulkan_import_av_ctx(pl_log log, const struct AVBufferRef *vk_dev_ref);
pl_gpu goby_pl_vulkan_gpu(pl_vulkan vk);

/*
 * Inspects an FFmpeg AV_HWDEVICE_TYPE_VULKAN device context, populating
 * VkPhysicalDeviceProperties fields and Vulkan Video encode/decode codec
 * bitmasks (GOBY_VK_CODEC_*). Returns 0 on success or a negative error code.
 */
int goby_pl_vulkan_device_info(
    const struct AVBufferRef *vk_dev_ref,
    struct goby_pl_vulkan_info *out
);

/*
 * Returns AVVkFrame.sem_value[0] for an AV_PIX_FMT_VULKAN frame, or 0 for
 * null/non-Vulkan frames.
 */
uint64_t goby_pl_vulkan_frame_sem_value(const struct AVFrame *frame);

void goby_pl_strip_hdr_side_data(struct AVFrame *frame);

/*
 * Allocates a VA-API AVHWFramesContext output surface pool (`AV_PIX_FMT_VAAPI`,
 * `sw_format` = `NV12` or `P010LE`, `initial_pool_size = pool_size`).
 * Returns a newly allocated AVBufferRef owned by the caller, or NULL on error.
 */
struct AVBufferRef *goby_pl_vaapi_create_output_frames(
    struct AVBufferRef *vaapi_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
);

/*
 * Allocates a QSV AVHWFramesContext output surface pool (`AV_PIX_FMT_QSV`,
 * `sw_format` = `NV12` or `P010LE`, `initial_pool_size = pool_size`) derived
 * from an underlying VA-API frames pool on `vaapi_dev_ref`, and probes
 * zero-copy `av_hwframe_map` to `AV_PIX_FMT_VAAPI`.
 * Returns a newly allocated AVBufferRef owned by the caller, or NULL on error.
 */
struct AVBufferRef *goby_pl_qsv_create_output_frames(
    struct AVBufferRef *vaapi_dev_ref,
    struct AVBufferRef *qsv_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
);

/*
 * Zero-copy maps an `AV_PIX_FMT_QSV` frame into `va_out` (`AV_PIX_FMT_VAAPI`)
 * via `av_hwframe_map`. Attempts direct reverse mapping first (for QSV pools
 * derived from VA-API), then falls back to deriving and caching a VA-API
 * `AVHWFramesContext` on `vaapi_dev_ref` for native QSV decoder pools.
 * Returns 0 on success or a negative error code on failure.
 */
int goby_pl_qsv_map_to_vaapi(
    struct AVFrame *va_out,
    const struct AVFrame *qsv_frame,
    int writable,
    struct AVBufferRef *vaapi_dev_ref,
    struct AVBufferRef **cached_va_frames,
    uint64_t *cached_qsv_frames_key
);

/*
 * Transfers an `AV_PIX_FMT_QSV` frame to a software `AVFrame` (with props) as
 * an automatic fallback when zero-copy VA-API mapping is unavailable.
 */
int goby_pl_qsv_transfer_to_sw(
    struct AVFrame *sw_out,
    const struct AVFrame *qsv_frame
);

/*
 * Copies color metadata (primaries, trc, colorspace, range) from `src` to `dst`
 * and optionally strips HDR side data on `dst`.
 */
void goby_pl_copy_color_props(
    struct AVFrame *dst,
    const struct AVFrame *src,
    int strip_hdr
);

/*
 * Allocates a CUDA AVHWFramesContext output surface pool (`AV_PIX_FMT_CUDA`,
 * `sw_format` = `NV12` or `P010LE`, `initial_pool_size = pool_size`) for NVENC.
 * Returns a newly allocated AVBufferRef owned by the caller, or NULL on error.
 */
struct AVBufferRef *goby_pl_cuda_create_output_frames(
    struct AVBufferRef *cuda_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
);

/*
 * Extracts `hw_frames_ctx->data` from an `AV_PIX_FMT_CUDA` AVFrame for bounded
 * LRU caching of derived Vulkan frames contexts. Returns 0 on success.
 */
int goby_pl_cuda_frame_pool_key(
    const struct AVFrame *cuda_frame,
    uint64_t *out_frames_data
);

/*
 * Derives a Vulkan `AVHWFramesContext` from a CUDA `AVHWFramesContext` on
 * `vk_dev_ref` for zero-copy CUDA <-> Vulkan `av_hwframe_map` interop.
 * Returns a newly owned AVBufferRef or NULL if derivation is unsupported.
 */
struct AVBufferRef *goby_pl_cuda_derive_vulkan_frames(
    struct AVBufferRef *vk_dev_ref,
    struct AVBufferRef *cuda_frames_ref
);

/*
 * Allocates a native Vulkan Video AVHWFramesContext output surface pool
 * (`AV_PIX_FMT_VULKAN`, `sw_format` = `NV12` or `P010LE`, `initial_pool_size = pool_size`)
 * for zero-copy `libplacebo` -> `h264_vulkan`/`hevc_vulkan`/`av1_vulkan` encoding.
 * Returns a newly allocated AVBufferRef owned by the caller, or NULL on error.
 */
struct AVBufferRef *goby_pl_vulkan_create_output_frames(
    struct AVBufferRef *vk_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
);

/*
 * Exports a VA-API AVFrame via `vaExportSurfaceHandle` (DRM_PRIME_2, separate
 * layers) and imports each plane into a `pl_tex` (`PL_HANDLE_DMA_BUF`).
 * Closes all exported DMA-BUF FDs on both success and error paths.
 * Sets bit `(1u << plane_idx)` in `*out_swap_mask` when that plane's DRM fourcc
 * (`DRM_FORMAT_RG88`/`DRM_FORMAT_RG1616`) has R/G byte order reversed relative
 * to Vulkan `R8G8`/`R16G16`.
 * Returns 0 on success or a negative status code on failure.
 */
int goby_pl_vaapi_export_import_tex(
    pl_gpu gpu,
    const struct AVFrame *va_frame,
    int writable,
    pl_tex out_planes[4],
    int *out_num_planes,
    uint32_t *out_swap_mask
);

/*
 * Per-frame borrowed texture-pool I/O state passed between Rust `PlTexPool`
 * and stateless C `goby_pl_render_frame`.
 */
struct goby_pl_render_io {
    pl_tex src_vaapi_planes[4];
    int src_vaapi_num_planes;
    uint32_t src_vaapi_swap_mask;
    pl_tex dst_vaapi_planes[4];
    int dst_vaapi_num_planes;
    uint32_t dst_vaapi_swap_mask;
    pl_tex *sw_src_tex;
    pl_tex *sw_dst_tex;
    struct AVFrame *scratch_src_frame;
    struct AVFrame *scratch_dst_frame;
    struct AVBufferRef *cuda_src_vk_frames;
    struct AVBufferRef *cuda_dst_vk_frames;
    int cuda_src_vk_failed;
    int cuda_dst_vk_failed;
    int try_dovi_drm_prime;
};

/*
 * Renders `src` into `dst` through `pl_renderer` with optional stateless GPU
 * overlay descriptors (`overlays[0..num_overlays]`).
 * Returns 0 on success, GOBY_PL_ERR_DOVI_DRM_PRIME_FALLBACK when Dolby Vision
 * DRM_PRIME mapping failed and the caller should retry with cached VA-API
 * planes, or another negative error code on failure.
 */
int goby_pl_render_frame(
    pl_renderer rr,
    pl_gpu gpu,
    const struct AVFrame *src,
    struct AVFrame *dst,
    int preset,
    int preserve_hdr,
    int deinterlace,
    int allow_vaapi,
    struct goby_pl_render_io *io,
    const struct goby_pl_overlay_desc *overlays,
    int num_overlays,
    int sync_gpu
);

/*
 * Startup 1-frame sanity helper: downloads HW frames if needed and checks
 * whether the luma plane contains genuine non-blank pixel variation
 * (max_y - min_y >= 8 && variance >= 4.0). Returns 1 if non-blank, 0 otherwise.
 */
int goby_pl_check_non_blank_luma(const struct AVFrame *frame);

#endif
