#ifndef GOBY_PLACEBO_SHIMS_H
#define GOBY_PLACEBO_SHIMS_H

#include <stddef.h>
#include <stdint.h>

#include <libplacebo/cache.h>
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

pl_log goby_pl_log_create(int log_level);
pl_cache goby_pl_cache_create(size_t max_object_size, size_t max_total_size);
size_t goby_pl_cache_save_buf(pl_cache cache, uint8_t *buf, size_t len);
int goby_pl_cache_load_buf(pl_cache cache, const uint8_t *buf, size_t len);

pl_vulkan goby_pl_vulkan_create_headless(pl_log log, int allow_software);
pl_vulkan goby_pl_vulkan_import_av_ctx(pl_log log, const struct AVBufferRef *vk_dev_ref);
pl_gpu goby_pl_vulkan_gpu(pl_vulkan vk);

void goby_pl_strip_hdr_side_data(struct AVFrame *frame);

/*
 * Renders src AVFrame into dst AVFrame through pl_renderer using
 * <libplacebo/utils/libav.h> (pl_map_avframe_ex / pl_render_image /
 * pl_unmap_avframe). Supports both AV_PIX_FMT_VULKAN frames and software
 * AVFrames. Returns 0 on success or a negative error code on failure.
 */
int goby_pl_render_avframe(
    pl_renderer rr,
    pl_gpu gpu,
    const struct AVFrame *src,
    struct AVFrame *dst,
    int preset,
    int preserve_hdr
);

#endif
