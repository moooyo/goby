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

int goby_pl_api_ver(void);
const char *goby_pl_version(void);
int goby_pl_has_vulkan(void);
int goby_pl_has_vaapi(void);

struct goby_pl_bitmap_rect {
    int x;
    int y;
    int w;
    int h;
    const uint8_t *rgba;
};

struct goby_pl_mono_rect {
    int dst_x;
    int dst_y;
    int w;
    int h;
    int stride;
    uint32_t color_rgba;
    const uint8_t *bitmap;
};

struct goby_pl_bitmap_cache;
struct goby_pl_mono_cache;
struct goby_pl_tex_pool;

struct goby_pl_tex_pool *goby_pl_tex_pool_create(void);
void goby_pl_tex_pool_clear(struct goby_pl_tex_pool *pool, pl_gpu gpu);
void goby_pl_tex_pool_destroy(struct goby_pl_tex_pool **pool, pl_gpu gpu);
int goby_pl_tex_pool_vaapi_count(const struct goby_pl_tex_pool *pool);

struct goby_pl_bitmap_cache *goby_pl_bitmap_cache_create(void);
void goby_pl_bitmap_cache_destroy(struct goby_pl_bitmap_cache **cache, pl_gpu gpu);
void goby_pl_bitmap_cache_clear(struct goby_pl_bitmap_cache *cache);
int goby_pl_bitmap_cache_update(
    struct goby_pl_bitmap_cache *cache,
    pl_gpu gpu,
    uint64_t cue_id,
    int canvas_w,
    int canvas_h,
    const struct goby_pl_bitmap_rect *rects,
    int num_rects
);

struct goby_pl_mono_cache *goby_pl_mono_cache_create(void);
void goby_pl_mono_cache_destroy(struct goby_pl_mono_cache **cache, pl_gpu gpu);
void goby_pl_mono_cache_clear(struct goby_pl_mono_cache *cache);
int goby_pl_mono_cache_update(
    struct goby_pl_mono_cache *cache,
    pl_gpu gpu,
    int canvas_w,
    int canvas_h,
    const struct goby_pl_mono_rect *rects,
    int num_rects
);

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
 * Returns 0 on success or a negative status code on failure.
 */
int goby_pl_vaapi_export_import_tex(
    pl_gpu gpu,
    const struct AVFrame *va_frame,
    int writable,
    pl_tex out_planes[4],
    int *out_num_planes
);

/*
 * Renders src into dst through pl_renderer with optional generic GPU overlays:
 *   - bmp_cache:  RGBA8 atlas (PL_OVERLAY_NORMAL)
 *   - mono_cache: R8 tinted glyph atlas (PL_OVERLAY_MONOCHROME)
 * When `sync_gpu` is non-zero, VA-API output frames call `pl_gpu_finish(gpu)`
 * before returning. When `sync_gpu` is zero, VA-API output frames submit work
 * non-blockingly via `pl_gpu_flush(gpu)` so the caller can overlap GPU
 * execution and later synchronize that exact surface via
 * `goby_pl_wait_vaapi_frame`.
 * Returns 0 on success or a negative error code on failure.
 */
int goby_pl_render_with_overlays_ex(
    pl_renderer rr,
    pl_gpu gpu,
    struct goby_pl_tex_pool *tex_pool,
    const struct AVFrame *src,
    struct AVFrame *dst,
    int preset,
    int preserve_hdr,
    int deinterlace,
    int allow_vaapi,
    struct goby_pl_bitmap_cache *bmp_cache,
    struct goby_pl_mono_cache *mono_cache,
    int sync_gpu
);

/*
 * Synchronous wrapper around `goby_pl_render_with_overlays_ex(..., sync_gpu=1)`.
 */
int goby_pl_render_with_overlays(
    pl_renderer rr,
    pl_gpu gpu,
    struct goby_pl_tex_pool *tex_pool,
    const struct AVFrame *src,
    struct AVFrame *dst,
    int preset,
    int preserve_hdr,
    int deinterlace,
    int allow_vaapi,
    struct goby_pl_bitmap_cache *bmp_cache,
    struct goby_pl_mono_cache *mono_cache
);

/*
 * Waits for all pending GPU writes to the VA-API surface backing `dst` by
 * polling its cached `pl_tex` planes via `pl_tex_poll(gpu, plane, UINT64_MAX)`.
 * Falls back to `pl_gpu_finish(gpu)` if `pool` is NULL or the surface is not
 * present in `pool`.
 */
void goby_pl_wait_vaapi_frame(
    pl_gpu gpu,
    struct goby_pl_tex_pool *pool,
    const struct AVFrame *dst
);

/*
 * Startup 1-frame sanity helper: downloads HW frames if needed and checks
 * whether the luma plane contains genuine non-blank pixel variation
 * (max_y - min_y >= 8 && variance >= 4.0). Returns 1 if non-blank, 0 otherwise.
 */
int goby_pl_check_non_blank_luma(const struct AVFrame *frame);

#endif
