#define PL_LIBAV_IMPLEMENTATION 1

#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <libavutil/buffer.h>
#include <libavutil/frame.h>
#include <libavutil/hwcontext.h>
#include <libavutil/hwcontext_vulkan.h>
#include <libavutil/pixdesc.h>

#include <libplacebo/cache.h>
#include <libplacebo/colorspace.h>
#include <libplacebo/config.h>
#include <libplacebo/filters.h>
#include <libplacebo/gamut_mapping.h>
#include <libplacebo/gpu.h>
#include <libplacebo/log.h>
#include <libplacebo/renderer.h>
#include <libplacebo/tone_mapping.h>
#include <libplacebo/utils/libav.h>
#include <libplacebo/vulkan.h>

#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
#include <unistd.h>
#include <drm_fourcc.h>
#include <va/va.h>
#include <va/va_drmcommon.h>
#include <libavutil/hwcontext_vaapi.h>
#endif

#include "placebo_shims.h"

int goby_pl_api_ver(void) {
    return PL_API_VER;
}

const char *goby_pl_version(void) {
    return pl_version();
}

int goby_pl_has_vulkan(void) {
#ifdef PL_HAVE_VULKAN
    return PL_HAVE_VULKAN ? 1 : 0;
#else
    return 0;
#endif
}

int goby_pl_has_vaapi(void) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    return 1;
#else
    return 0;
#endif
}

/* ============================================================================
 * GPU Overlays (Generic RGBA8 Atlas + Generic R8 Monochrome Atlas)
 * ============================================================================ */

struct goby_pl_bitmap_cache {
    uint64_t cue_id;
    int has_cue;
    int canvas_w;
    int canvas_h;
    pl_tex tex;
    int tex_w;
    int tex_h;
    struct pl_overlay_part *parts;
    int num_parts;
    int cap_parts;
    /* Original unscaled canvas rects stored parallel to parts so rescaling to
     * any dst_w x dst_h happens in O(num_parts) without re-uploading tex. */
    struct pl_rect2df *canvas_dsts;
    /* Reusable CPU staging atlas for coalescing multi-rect cues into 1 upload. */
    uint8_t *staging;
    size_t cap_staging;
};

struct goby_pl_bitmap_cache *goby_pl_bitmap_cache_create(void) {
    return (struct goby_pl_bitmap_cache *)calloc(1, sizeof(struct goby_pl_bitmap_cache));
}

void goby_pl_bitmap_cache_destroy(struct goby_pl_bitmap_cache **cache, pl_gpu gpu) {
    if (!cache || !*cache) {
        return;
    }
    struct goby_pl_bitmap_cache *c = *cache;
    if (gpu && c->tex) {
        pl_tex_destroy(gpu, &c->tex);
    }
    free(c->parts);
    free(c->canvas_dsts);
    free(c->staging);
    free(c);
    *cache = NULL;
}

void goby_pl_bitmap_cache_clear(struct goby_pl_bitmap_cache *cache) {
    if (!cache) {
        return;
    }
    cache->has_cue = 0;
    cache->num_parts = 0;
}

static int goby_pl_ensure_overlay_tex(
    pl_gpu gpu,
    pl_tex *tex,
    int *cur_w,
    int *cur_h,
    int need_w,
    int need_h,
    int comps
) {
    if (need_w <= 0 || need_h <= 0) {
        return -1;
    }
    if (*tex && *cur_w >= need_w && *cur_h >= need_h) {
        return 0;
    }
    int alloc_w = (*cur_w > 0) ? *cur_w : 256;
    int alloc_h = (*cur_h > 0) ? *cur_h : 128;
    while (alloc_w < need_w) {
        alloc_w *= 2;
    }
    while (alloc_h < need_h) {
        alloc_h *= 2;
    }
    pl_fmt fmt = pl_find_fmt(gpu, PL_FMT_UNORM, comps, 8, 8, PL_FMT_CAP_SAMPLEABLE);
    if (!fmt) {
        return -2;
    }
    if (*tex) {
        pl_tex_destroy(gpu, tex);
    }
    struct pl_tex_params tp = {
        .w = alloc_w,
        .h = alloc_h,
        .format = fmt,
        .sampleable = true,
        .host_writable = true,
    };
    *tex = pl_tex_create(gpu, &tp);
    if (!*tex) {
        *cur_w = 0;
        *cur_h = 0;
        return -3;
    }
    *cur_w = alloc_w;
    *cur_h = alloc_h;
    return 0;
}

int goby_pl_bitmap_cache_update(
    struct goby_pl_bitmap_cache *cache,
    pl_gpu gpu,
    uint64_t cue_id,
    int canvas_w,
    int canvas_h,
    const struct goby_pl_bitmap_rect *rects,
    int num_rects
) {
    if (!cache || !gpu) {
        return -1;
    }
    if (num_rects <= 0 || !rects) {
        goby_pl_bitmap_cache_clear(cache);
        return 0;
    }
    if (cache->has_cue && cache->cue_id == cue_id && cache->num_parts > 0) {
        return 0;
    }

    int atlas_w = 0;
    int atlas_h = 0;
    int valid_count = 0;
    for (int i = 0; i < num_rects; i++) {
        if (rects[i].w <= 0 || rects[i].h <= 0 || !rects[i].rgba) {
            continue;
        }
        if (rects[i].w > atlas_w) {
            atlas_w = rects[i].w;
        }
        atlas_h += rects[i].h;
        valid_count++;
    }
    if (valid_count == 0) {
        goby_pl_bitmap_cache_clear(cache);
        return 0;
    }

    if (goby_pl_ensure_overlay_tex(gpu, &cache->tex, &cache->tex_w, &cache->tex_h, atlas_w, atlas_h, 4) != 0) {
        return -2;
    }

    if (valid_count > cache->cap_parts) {
        struct pl_overlay_part *np = (struct pl_overlay_part *)realloc(
            cache->parts, (size_t)valid_count * sizeof(struct pl_overlay_part)
        );
        struct pl_rect2df *nd = (struct pl_rect2df *)realloc(
            cache->canvas_dsts, (size_t)valid_count * sizeof(struct pl_rect2df)
        );
        if (!np || !nd) {
            if (np) cache->parts = np;
            if (nd) cache->canvas_dsts = nd;
            return -3;
        }
        cache->parts = np;
        cache->canvas_dsts = nd;
        cache->cap_parts = valid_count;
    }

    int cur_y = 0;
    int out_idx = 0;
    if (valid_count == 1) {
        for (int i = 0; i < num_rects; i++) {
            const struct goby_pl_bitmap_rect *r = &rects[i];
            if (r->w <= 0 || r->h <= 0 || !r->rgba) {
                continue;
            }
            struct pl_tex_transfer_params up = {
                .tex = cache->tex,
                .rc = { .x0 = 0, .y0 = 0, .x1 = r->w, .y1 = r->h },
                .row_pitch = (size_t)r->w * 4u,
                .ptr = (void *)r->rgba,
            };
            if (!pl_tex_upload(gpu, &up)) {
                goby_pl_bitmap_cache_clear(cache);
                return -4;
            }
            memset(&cache->parts[0], 0, sizeof(cache->parts[0]));
            cache->parts[0].src = (struct pl_rect2df){
                .x0 = 0.0f,
                .y0 = 0.0f,
                .x1 = (float)r->w,
                .y1 = (float)r->h,
            };
            cache->canvas_dsts[0] = (struct pl_rect2df){
                .x0 = (float)r->x,
                .y0 = (float)r->y,
                .x1 = (float)(r->x + r->w),
                .y1 = (float)(r->y + r->h),
            };
            out_idx = 1;
            break;
        }
    } else {
        size_t staging_pitch = (size_t)atlas_w * 4u;
        size_t need_bytes = staging_pitch * (size_t)atlas_h;
        if (need_bytes > cache->cap_staging) {
            uint8_t *ns = (uint8_t *)realloc(cache->staging, need_bytes);
            if (!ns) {
                goby_pl_bitmap_cache_clear(cache);
                return -3;
            }
            cache->staging = ns;
            cache->cap_staging = need_bytes;
        }
        memset(cache->staging, 0, need_bytes);
        for (int i = 0; i < num_rects; i++) {
            const struct goby_pl_bitmap_rect *r = &rects[i];
            if (r->w <= 0 || r->h <= 0 || !r->rgba) {
                continue;
            }
            size_t row_bytes = (size_t)r->w * 4u;
            for (int row = 0; row < r->h; row++) {
                memcpy(
                    cache->staging + (size_t)(cur_y + row) * staging_pitch,
                    r->rgba + (size_t)row * row_bytes,
                    row_bytes
                );
            }
            memset(&cache->parts[out_idx], 0, sizeof(cache->parts[out_idx]));
            cache->parts[out_idx].src = (struct pl_rect2df){
                .x0 = 0.0f,
                .y0 = (float)cur_y,
                .x1 = (float)r->w,
                .y1 = (float)(cur_y + r->h),
            };
            cache->canvas_dsts[out_idx] = (struct pl_rect2df){
                .x0 = (float)r->x,
                .y0 = (float)r->y,
                .x1 = (float)(r->x + r->w),
                .y1 = (float)(r->y + r->h),
            };
            cur_y += r->h;
            out_idx++;
        }
        struct pl_tex_transfer_params up = {
            .tex = cache->tex,
            .rc = { .x0 = 0, .y0 = 0, .x1 = atlas_w, .y1 = atlas_h },
            .row_pitch = staging_pitch,
            .ptr = (void *)cache->staging,
        };
        if (!pl_tex_upload(gpu, &up)) {
            goby_pl_bitmap_cache_clear(cache);
            return -4;
        }
    }

    cache->cue_id = cue_id;
    cache->has_cue = 1;
    cache->canvas_w = canvas_w;
    cache->canvas_h = canvas_h;
    cache->num_parts = out_idx;
    return 0;
}

static int goby_pl_bitmap_prepare_overlay(
    struct goby_pl_bitmap_cache *cache,
    int dst_w,
    int dst_h,
    struct pl_overlay *out_ov
) {
    if (!cache || !cache->has_cue || !cache->tex || cache->num_parts <= 0 || dst_w <= 0 || dst_h <= 0) {
        return 0;
    }
    float sx = (cache->canvas_w > 0) ? ((float)dst_w / (float)cache->canvas_w) : 1.0f;
    float sy = (cache->canvas_h > 0) ? ((float)dst_h / (float)cache->canvas_h) : 1.0f;
    for (int i = 0; i < cache->num_parts; i++) {
        cache->parts[i].dst = (struct pl_rect2df){
            .x0 = cache->canvas_dsts[i].x0 * sx,
            .y0 = cache->canvas_dsts[i].y0 * sy,
            .x1 = cache->canvas_dsts[i].x1 * sx,
            .y1 = cache->canvas_dsts[i].y1 * sy,
        };
    }
    memset(out_ov, 0, sizeof(*out_ov));
    out_ov->tex = cache->tex;
    out_ov->mode = PL_OVERLAY_NORMAL;
    out_ov->repr.sys = PL_COLOR_SYSTEM_RGB;
    out_ov->repr.levels = PL_COLOR_LEVELS_FULL;
    out_ov->repr.alpha = PL_ALPHA_INDEPENDENT;
    out_ov->repr.bits.sample_depth = 8;
    out_ov->repr.bits.color_depth = 8;
    out_ov->color = pl_color_space_srgb;
    out_ov->parts = cache->parts;
    out_ov->num_parts = cache->num_parts;
    return 1;
}

struct goby_pl_mono_cache {
    pl_tex tex;
    int tex_w;
    int tex_h;
    struct pl_overlay_part *parts;
    int num_parts;
    int cap_parts;
    int active;
    /* Reusable CPU R8 staging atlas so 50-300 ASS glyph rects upload in 1 transfer. */
    uint8_t *staging;
    size_t cap_staging;
};

struct goby_pl_mono_cache *goby_pl_mono_cache_create(void) {
    return (struct goby_pl_mono_cache *)calloc(1, sizeof(struct goby_pl_mono_cache));
}

void goby_pl_mono_cache_destroy(struct goby_pl_mono_cache **cache, pl_gpu gpu) {
    if (!cache || !*cache) {
        return;
    }
    struct goby_pl_mono_cache *c = *cache;
    if (gpu && c->tex) {
        pl_tex_destroy(gpu, &c->tex);
    }
    free(c->parts);
    free(c->staging);
    free(c);
    *cache = NULL;
}

void goby_pl_mono_cache_clear(struct goby_pl_mono_cache *cache) {
    if (!cache) {
        return;
    }
    cache->active = 0;
    cache->num_parts = 0;
}

int goby_pl_mono_cache_update(
    struct goby_pl_mono_cache *cache,
    pl_gpu gpu,
    int canvas_w,
    int canvas_h,
    const struct goby_pl_mono_rect *rects,
    int num_rects
) {
    (void)canvas_h;
    if (!cache || !gpu) {
        return -1;
    }
    if (!rects || num_rects <= 0) {
        cache->active = 0;
        cache->num_parts = 0;
        return 0;
    }

    int count = 0;
    int max_img_w = 0;
    for (int i = 0; i < num_rects; i++) {
        if (rects[i].w > 0 && rects[i].h > 0 && rects[i].bitmap) {
            count++;
            if (rects[i].w > max_img_w) {
                max_img_w = rects[i].w;
            }
        }
    }
    if (count == 0) {
        cache->active = 0;
        cache->num_parts = 0;
        return 0;
    }

    int target_atlas_w = (max_img_w > 1024) ? max_img_w : 1024;
    if (canvas_w > target_atlas_w) {
        target_atlas_w = canvas_w;
    }
    int cur_x = 0;
    int cur_y = 0;
    int row_h = 0;
    for (int i = 0; i < num_rects; i++) {
        if (rects[i].w <= 0 || rects[i].h <= 0 || !rects[i].bitmap) {
            continue;
        }
        if (cur_x + rects[i].w > target_atlas_w) {
            cur_x = 0;
            cur_y += row_h;
            row_h = 0;
        }
        cur_x += rects[i].w;
        if (rects[i].h > row_h) {
            row_h = rects[i].h;
        }
    }
    int need_h = cur_y + row_h;
    if (goby_pl_ensure_overlay_tex(
            gpu, &cache->tex, &cache->tex_w, &cache->tex_h, target_atlas_w, need_h, 1) != 0) {
        return -2;
    }

    if (count > cache->cap_parts) {
        struct pl_overlay_part *np = (struct pl_overlay_part *)realloc(
            cache->parts, (size_t)count * sizeof(struct pl_overlay_part)
        );
        if (!np) {
            return -3;
        }
        cache->parts = np;
        cache->cap_parts = count;
    }

    cur_x = 0;
    cur_y = 0;
    row_h = 0;
    int out_idx = 0;
    if (count == 1) {
        for (int i = 0; i < num_rects; i++) {
            const struct goby_pl_mono_rect *r = &rects[i];
            if (r->w <= 0 || r->h <= 0 || !r->bitmap) {
                continue;
            }
            struct pl_tex_transfer_params up = {
                .tex = cache->tex,
                .rc = { .x0 = 0, .y0 = 0, .x1 = r->w, .y1 = r->h },
                .row_pitch = (size_t)r->stride,
                .ptr = (void *)r->bitmap,
            };
            if (!pl_tex_upload(gpu, &up)) {
                return -4;
            }
            uint32_t col = r->color_rgba;
            float cr = (float)((col >> 24) & 0xFFu) / 255.0f;
            float cg = (float)((col >> 16) & 0xFFu) / 255.0f;
            float cb = (float)((col >> 8) & 0xFFu) / 255.0f;
            float ca = (float)(255u - (col & 0xFFu)) / 255.0f;
            memset(&cache->parts[0], 0, sizeof(cache->parts[0]));
            cache->parts[0].src = (struct pl_rect2df){
                .x0 = 0.0f,
                .y0 = 0.0f,
                .x1 = (float)r->w,
                .y1 = (float)r->h,
            };
            cache->parts[0].dst = (struct pl_rect2df){
                .x0 = (float)r->dst_x,
                .y0 = (float)r->dst_y,
                .x1 = (float)(r->dst_x + r->w),
                .y1 = (float)(r->dst_y + r->h),
            };
            cache->parts[0].color[0] = cr;
            cache->parts[0].color[1] = cg;
            cache->parts[0].color[2] = cb;
            cache->parts[0].color[3] = ca;
            out_idx = 1;
            break;
        }
    } else {
        /* Compute exact packed bounding box within cache->tex_w and coalesce all
         * glyphs into a single CPU staging buffer for one pl_tex_upload call. */
        int used_w = 0;
        for (int i = 0; i < num_rects; i++) {
            const struct goby_pl_mono_rect *r = &rects[i];
            if (r->w <= 0 || r->h <= 0 || !r->bitmap) {
                continue;
            }
            if (cur_x + r->w > cache->tex_w) {
                cur_x = 0;
                cur_y += row_h;
                row_h = 0;
            }
            cur_x += r->w;
            if (cur_x > used_w) {
                used_w = cur_x;
            }
            if (r->h > row_h) {
                row_h = r->h;
            }
        }
        int used_h = cur_y + row_h;
        size_t need_bytes = (size_t)used_w * (size_t)used_h;
        if (need_bytes > cache->cap_staging) {
            uint8_t *ns = (uint8_t *)realloc(cache->staging, need_bytes);
            if (!ns) {
                return -3;
            }
            cache->staging = ns;
            cache->cap_staging = need_bytes;
        }
        memset(cache->staging, 0, need_bytes);

        cur_x = 0;
        cur_y = 0;
        row_h = 0;
        for (int i = 0; i < num_rects; i++) {
            const struct goby_pl_mono_rect *r = &rects[i];
            if (r->w <= 0 || r->h <= 0 || !r->bitmap) {
                continue;
            }
            if (cur_x + r->w > cache->tex_w) {
                cur_x = 0;
                cur_y += row_h;
                row_h = 0;
            }
            for (int row = 0; row < r->h; row++) {
                memcpy(
                    cache->staging + (size_t)(cur_y + row) * (size_t)used_w + (size_t)cur_x,
                    r->bitmap + (size_t)row * (size_t)r->stride,
                    (size_t)r->w
                );
            }
            uint32_t col = r->color_rgba;
            float cr = (float)((col >> 24) & 0xFFu) / 255.0f;
            float cg = (float)((col >> 16) & 0xFFu) / 255.0f;
            float cb = (float)((col >> 8) & 0xFFu) / 255.0f;
            float ca = (float)(255u - (col & 0xFFu)) / 255.0f;

            memset(&cache->parts[out_idx], 0, sizeof(cache->parts[out_idx]));
            cache->parts[out_idx].src = (struct pl_rect2df){
                .x0 = (float)cur_x,
                .y0 = (float)cur_y,
                .x1 = (float)(cur_x + r->w),
                .y1 = (float)(cur_y + r->h),
            };
            cache->parts[out_idx].dst = (struct pl_rect2df){
                .x0 = (float)r->dst_x,
                .y0 = (float)r->dst_y,
                .x1 = (float)(r->dst_x + r->w),
                .y1 = (float)(r->dst_y + r->h),
            };
            cache->parts[out_idx].color[0] = cr;
            cache->parts[out_idx].color[1] = cg;
            cache->parts[out_idx].color[2] = cb;
            cache->parts[out_idx].color[3] = ca;

            cur_x += r->w;
            if (r->h > row_h) {
                row_h = r->h;
            }
            out_idx++;
        }

        struct pl_tex_transfer_params up = {
            .tex = cache->tex,
            .rc = { .x0 = 0, .y0 = 0, .x1 = used_w, .y1 = used_h },
            .row_pitch = (size_t)used_w,
            .ptr = (void *)cache->staging,
        };
        if (!pl_tex_upload(gpu, &up)) {
            return -4;
        }
    }

    cache->num_parts = out_idx;
    cache->active = out_idx > 0 ? 1 : 0;
    return 0;
}

static int goby_pl_mono_prepare_overlay(
    struct goby_pl_mono_cache *cache,
    struct pl_overlay *out_ov
) {
    if (!cache || !cache->active || !cache->tex || cache->num_parts <= 0) {
        return 0;
    }
    memset(out_ov, 0, sizeof(*out_ov));
    out_ov->tex = cache->tex;
    out_ov->mode = PL_OVERLAY_MONOCHROME;
    out_ov->repr.sys = PL_COLOR_SYSTEM_RGB;
    out_ov->repr.levels = PL_COLOR_LEVELS_FULL;
    out_ov->repr.alpha = PL_ALPHA_INDEPENDENT;
    out_ov->repr.bits.sample_depth = 8;
    out_ov->repr.bits.color_depth = 8;
    out_ov->color = pl_color_space_srgb;
    out_ov->parts = cache->parts;
    out_ov->num_parts = cache->num_parts;
    return 1;
}

pl_log goby_pl_log_create(int log_level) {
    struct pl_log_params params = pl_log_default_params;
    params.log_cb = pl_log_simple;
    params.log_level = (enum pl_log_level)log_level;
    return pl_log_create(PL_API_VER, &params);
}

pl_cache goby_pl_cache_create(size_t max_object_size, size_t max_total_size) {
    struct pl_cache_params params = pl_cache_default_params;
    if (max_object_size > 0) {
        params.max_object_size = max_object_size;
    }
    if (max_total_size > 0) {
        params.max_total_size = max_total_size;
    }
    return pl_cache_create(&params);
}

size_t goby_pl_cache_save_buf(pl_cache cache, uint8_t *buf, size_t len) {
    if (!cache) {
        return 0;
    }
    return pl_cache_save(cache, buf, len);
}

int goby_pl_cache_load_buf(pl_cache cache, const uint8_t *buf, size_t len) {
    if (!cache || !buf || len == 0) {
        return 0;
    }
    return pl_cache_load(cache, buf, len) ? 1 : 0;
}

pl_vulkan goby_pl_vulkan_create_headless(pl_log log, int allow_software) {
#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    struct pl_vulkan_params params = pl_vulkan_default_params;
    params.allow_software = allow_software != 0;
    params.async_transfer = true;
    params.async_compute = true;
    return pl_vulkan_create(log, &params);
#else
    (void)log;
    (void)allow_software;
    return NULL;
#endif
}

#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
static void goby_pl_av_lock_queue(void *ctx, uint32_t qf, uint32_t qidx) {
    AVHWDeviceContext *hw_ctx = (AVHWDeviceContext *)ctx;
    AVVulkanDeviceContext *vk_ctx = (AVVulkanDeviceContext *)hw_ctx->hwctx;
    if (vk_ctx && vk_ctx->lock_queue) {
        vk_ctx->lock_queue(hw_ctx, qf, qidx);
    }
}

static void goby_pl_av_unlock_queue(void *ctx, uint32_t qf, uint32_t qidx) {
    AVHWDeviceContext *hw_ctx = (AVHWDeviceContext *)ctx;
    AVVulkanDeviceContext *vk_ctx = (AVVulkanDeviceContext *)hw_ctx->hwctx;
    if (vk_ctx && vk_ctx->unlock_queue) {
        vk_ctx->unlock_queue(hw_ctx, qf, qidx);
    }
}
#endif

pl_vulkan goby_pl_vulkan_import_av_ctx(pl_log log, const struct AVBufferRef *vk_dev_ref) {
#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!log || !vk_dev_ref || !vk_dev_ref->data) {
        return NULL;
    }
    AVHWDeviceContext *hw_ctx = (AVHWDeviceContext *)vk_dev_ref->data;
    if (hw_ctx->type != AV_HWDEVICE_TYPE_VULKAN || !hw_ctx->hwctx) {
        return NULL;
    }
    const AVVulkanDeviceContext *vk_ctx = (const AVVulkanDeviceContext *)hw_ctx->hwctx;

    struct pl_vulkan_import_params params = {0};
    params.instance = vk_ctx->inst;
    params.get_proc_addr = vk_ctx->get_proc_addr;
    params.phys_device = vk_ctx->phys_dev;
    params.device = vk_ctx->act_dev;
    params.extensions = vk_ctx->enabled_dev_extensions;
    params.num_extensions = vk_ctx->nb_enabled_dev_extensions;
    params.features = &vk_ctx->device_features;
    if (vk_ctx->lock_queue && vk_ctx->unlock_queue) {
        params.lock_queue = goby_pl_av_lock_queue;
        params.unlock_queue = goby_pl_av_unlock_queue;
        params.queue_ctx = hw_ctx;
    }

    params.queue_graphics.index = VK_QUEUE_FAMILY_IGNORED;
    params.queue_compute.index = VK_QUEUE_FAMILY_IGNORED;
    params.queue_transfer.index = VK_QUEUE_FAMILY_IGNORED;
    for (int i = 0; i < vk_ctx->nb_qf; i++) {
        const AVVulkanDeviceQueueFamily *qf = &vk_ctx->qf[i];
        if ((qf->flags & VK_QUEUE_GRAPHICS_BIT) &&
            params.queue_graphics.index == VK_QUEUE_FAMILY_IGNORED) {
            params.queue_graphics.index = (uint32_t)qf->idx;
            params.queue_graphics.count = (uint32_t)qf->num;
        }
        if ((qf->flags & VK_QUEUE_COMPUTE_BIT) &&
            params.queue_compute.index == VK_QUEUE_FAMILY_IGNORED) {
            params.queue_compute.index = (uint32_t)qf->idx;
            params.queue_compute.count = (uint32_t)qf->num;
        }
        if ((qf->flags & VK_QUEUE_TRANSFER_BIT) &&
            params.queue_transfer.index == VK_QUEUE_FAMILY_IGNORED) {
            params.queue_transfer.index = (uint32_t)qf->idx;
            params.queue_transfer.count = (uint32_t)qf->num;
        }
    }

    return pl_vulkan_import(log, &params);
#else
    (void)log;
    (void)vk_dev_ref;
    return NULL;
#endif
}

pl_gpu goby_pl_vulkan_gpu(pl_vulkan vk) {
    if (!vk) {
        return NULL;
    }
    return vk->gpu;
}

int goby_pl_vulkan_device_info(
    const struct AVBufferRef *vk_dev_ref,
    struct goby_pl_vulkan_info *out
) {
    if (!out) {
        return -1;
    }
    memset(out, 0, sizeof(*out));
#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!vk_dev_ref || !vk_dev_ref->data) {
        return -1;
    }
    const AVHWDeviceContext *hw_ctx = (const AVHWDeviceContext *)vk_dev_ref->data;
    if (hw_ctx->type != AV_HWDEVICE_TYPE_VULKAN || !hw_ctx->hwctx) {
        return -2;
    }
    const AVVulkanDeviceContext *vk_ctx = (const AVVulkanDeviceContext *)hw_ctx->hwctx;
    if (!vk_ctx->inst || !vk_ctx->phys_dev || !vk_ctx->get_proc_addr) {
        return -3;
    }
    PFN_vkGetPhysicalDeviceProperties get_props =
        (PFN_vkGetPhysicalDeviceProperties)vk_ctx->get_proc_addr(
            vk_ctx->inst,
            "vkGetPhysicalDeviceProperties"
        );
    if (!get_props) {
        return -4;
    }
    VkPhysicalDeviceProperties props;
    memset(&props, 0, sizeof(props));
    get_props(vk_ctx->phys_dev, &props);

    out->vendor_id = props.vendorID;
    out->device_id = props.deviceID;
    out->driver_version = props.driverVersion;
    out->device_type = (uint32_t)props.deviceType;
    size_t max_copy = sizeof(out->device_name) - 1;
    size_t i_name = 0;
    while (i_name < max_copy && props.deviceName[i_name] != '\0') {
        out->device_name[i_name] = props.deviceName[i_name];
        i_name++;
    }
    out->device_name[i_name] = '\0';

    for (int i = 0; i < vk_ctx->nb_qf; i++) {
        const AVVulkanDeviceQueueFamily *qf = &vk_ctx->qf[i];
        uint32_t ops = (uint32_t)qf->video_caps;
        (void)ops;
#ifdef VK_VIDEO_CODEC_OPERATION_ENCODE_H264_BIT_KHR
        if ((ops & (uint32_t)VK_VIDEO_CODEC_OPERATION_ENCODE_H264_BIT_KHR) != 0u) {
            out->encode_codecs |= GOBY_VK_CODEC_H264;
        }
#endif
#ifdef VK_VIDEO_CODEC_OPERATION_ENCODE_H265_BIT_KHR
        if ((ops & (uint32_t)VK_VIDEO_CODEC_OPERATION_ENCODE_H265_BIT_KHR) != 0u) {
            out->encode_codecs |= GOBY_VK_CODEC_HEVC;
        }
#endif
#ifdef VK_VIDEO_CODEC_OPERATION_ENCODE_AV1_BIT_KHR
        if ((ops & (uint32_t)VK_VIDEO_CODEC_OPERATION_ENCODE_AV1_BIT_KHR) != 0u) {
            out->encode_codecs |= GOBY_VK_CODEC_AV1;
        }
#endif
#ifdef VK_VIDEO_CODEC_OPERATION_DECODE_H264_BIT_KHR
        if ((ops & (uint32_t)VK_VIDEO_CODEC_OPERATION_DECODE_H264_BIT_KHR) != 0u) {
            out->decode_codecs |= GOBY_VK_CODEC_H264;
        }
#endif
#ifdef VK_VIDEO_CODEC_OPERATION_DECODE_H265_BIT_KHR
        if ((ops & (uint32_t)VK_VIDEO_CODEC_OPERATION_DECODE_H265_BIT_KHR) != 0u) {
            out->decode_codecs |= GOBY_VK_CODEC_HEVC;
        }
#endif
#ifdef VK_VIDEO_CODEC_OPERATION_DECODE_AV1_BIT_KHR
        if ((ops & (uint32_t)VK_VIDEO_CODEC_OPERATION_DECODE_AV1_BIT_KHR) != 0u) {
            out->decode_codecs |= GOBY_VK_CODEC_AV1;
        }
#endif
    }
    return 0;
#else
    (void)vk_dev_ref;
    return -1;
#endif
}

uint64_t goby_pl_vulkan_frame_sem_value(const struct AVFrame *frame) {
#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!frame || frame->format != AV_PIX_FMT_VULKAN || !frame->data[0]) {
        return 0;
    }
    const AVVkFrame *vkf = (const AVVkFrame *)frame->data[0];
    return vkf->sem_value[0];
#else
    (void)frame;
    return 0;
#endif
}

void goby_pl_strip_hdr_side_data(struct AVFrame *frame) {
    if (!frame) {
        return;
    }
    av_frame_remove_side_data(frame, AV_FRAME_DATA_MASTERING_DISPLAY_METADATA);
    av_frame_remove_side_data(frame, AV_FRAME_DATA_CONTENT_LIGHT_LEVEL);
    av_frame_remove_side_data(frame, AV_FRAME_DATA_DYNAMIC_HDR_PLUS);
    av_frame_remove_side_data(frame, AV_FRAME_DATA_DOVI_RPU_BUFFER);
    av_frame_remove_side_data(frame, AV_FRAME_DATA_DOVI_METADATA);
}

struct AVBufferRef *goby_pl_vaapi_create_output_frames(
    struct AVBufferRef *vaapi_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!vaapi_dev_ref || width <= 0 || height <= 0) {
        return NULL;
    }
    if (pool_size <= 0) {
        pool_size = 8;
    }
    AVBufferRef *frames_ref = av_hwframe_ctx_alloc(vaapi_dev_ref);
    if (!frames_ref) {
        return NULL;
    }
    AVHWFramesContext *fc = (AVHWFramesContext *)frames_ref->data;
    fc->format = AV_PIX_FMT_VAAPI;
    fc->sw_format = (enum AVPixelFormat)sw_pix_fmt;
    fc->width = width;
    fc->height = height;
    fc->initial_pool_size = pool_size;

    if (av_hwframe_ctx_init(frames_ref) < 0) {
        av_buffer_unref(&frames_ref);
        return NULL;
    }
    return frames_ref;
#else
    (void)vaapi_dev_ref;
    (void)sw_pix_fmt;
    (void)width;
    (void)height;
    (void)pool_size;
    return NULL;
#endif
}

#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
static int goby_pl_drm_format_info(
    uint32_t drm_format,
    uint32_t layer_idx,
    int *out_comps,
    int *out_depth,
    uint32_t *out_pixel_bytes,
    uint32_t *out_sub_w,
    uint32_t *out_sub_h
) {
    switch (drm_format) {
    case DRM_FORMAT_R8:
        *out_comps = 1;
        *out_depth = 8;
        *out_pixel_bytes = 1;
        *out_sub_w = (layer_idx > 0) ? 2u : 1u;
        *out_sub_h = (layer_idx > 0) ? 2u : 1u;
        return 0;
    case DRM_FORMAT_GR88:
    case DRM_FORMAT_RG88:
        *out_comps = 2;
        *out_depth = 8;
        *out_pixel_bytes = 2;
        *out_sub_w = 2u;
        *out_sub_h = 2u;
        return 0;
#ifdef DRM_FORMAT_R16
    case DRM_FORMAT_R16:
        *out_comps = 1;
        *out_depth = 16;
        *out_pixel_bytes = 2;
        *out_sub_w = (layer_idx > 0) ? 2u : 1u;
        *out_sub_h = (layer_idx > 0) ? 2u : 1u;
        return 0;
#endif
#ifdef DRM_FORMAT_GR1616
    case DRM_FORMAT_GR1616:
#ifdef DRM_FORMAT_RG1616
    case DRM_FORMAT_RG1616:
#endif
        *out_comps = 2;
        *out_depth = 16;
        *out_pixel_bytes = 4;
        *out_sub_w = 2u;
        *out_sub_h = 2u;
        return 0;
#endif
    default:
        return -1;
    }
}

static int goby_pl_frame_from_vaapi(
    struct pl_frame *out,
    const struct AVFrame *va_frame,
    pl_tex planes[4],
    int num_planes
) {
    if (!out || !va_frame || !va_frame->hw_frames_ctx || !va_frame->hw_frames_ctx->data) {
        return -1;
    }
    const AVHWFramesContext *fc = (const AVHWFramesContext *)va_frame->hw_frames_ctx->data;
    AVFrame sw_proxy = *va_frame;
    sw_proxy.format = (int)fc->sw_format;
    sw_proxy.hw_frames_ctx = NULL;

    memset(out, 0, sizeof(*out));
    pl_frame_from_avframe(out, &sw_proxy);
    if (out->num_planes <= 0 || num_planes != out->num_planes) {
        return -3;
    }
    for (int i = 0; i < num_planes; i++) {
        out->planes[i].texture = planes[i];
    }
    return 0;
}
#endif

int goby_pl_vaapi_export_import_tex(
    pl_gpu gpu,
    const struct AVFrame *va_frame,
    int writable,
    pl_tex out_planes[4],
    int *out_num_planes
) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!gpu || !va_frame || !out_planes || !out_num_planes) {
        return -1;
    }
    for (int i = 0; i < 4; i++) {
        out_planes[i] = NULL;
    }
    *out_num_planes = 0;

    if (va_frame->format != AV_PIX_FMT_VAAPI ||
        !va_frame->hw_frames_ctx ||
        !va_frame->hw_frames_ctx->data) {
        return -2;
    }
    const AVHWFramesContext *fc = (const AVHWFramesContext *)va_frame->hw_frames_ctx->data;
    if (!fc->device_ctx ||
        fc->device_ctx->type != AV_HWDEVICE_TYPE_VAAPI ||
        !fc->device_ctx->hwctx) {
        return -2;
    }
    const AVVAAPIDeviceContext *va_dev = (const AVVAAPIDeviceContext *)fc->device_ctx->hwctx;
    VADisplay va_dpy = va_dev->display;
    VASurfaceID surface_id = (VASurfaceID)(uintptr_t)va_frame->data[3];
    if (!va_dpy || surface_id == VA_INVALID_SURFACE) {
        return -2;
    }

    if (!writable) {
        (void)vaSyncSurface(va_dpy, surface_id);
    }

    VADRMPRIMESurfaceDescriptor desc;
    memset(&desc, 0, sizeof(desc));
    for (int i = 0; i < 4; i++) {
        desc.objects[i].fd = -1;
    }

    uint32_t export_flags = VA_EXPORT_SURFACE_SEPARATE_LAYERS |
        (writable ? VA_EXPORT_SURFACE_WRITE_ONLY : VA_EXPORT_SURFACE_READ_ONLY);
    VAStatus vst = vaExportSurfaceHandle(
        va_dpy,
        surface_id,
        VA_SURFACE_ATTRIB_MEM_TYPE_DRM_PRIME_2,
        export_flags,
        &desc
    );
    if (vst != VA_STATUS_SUCCESS) {
        return -3;
    }

    int rc = 0;
    if (desc.num_layers == 0 || desc.num_layers > 4 ||
        desc.num_objects == 0 || desc.num_objects > 4) {
        rc = -4;
        goto cleanup;
    }

    uint32_t base_w = desc.width > 0
        ? desc.width
        : (va_frame->width > 0 ? (uint32_t)va_frame->width : 0u);
    uint32_t base_h = desc.height > 0
        ? desc.height
        : (va_frame->height > 0 ? (uint32_t)va_frame->height : 0u);
    if (base_w == 0 || base_h == 0) {
        rc = -4;
        goto cleanup;
    }

    enum pl_fmt_caps req_caps = writable ? PL_FMT_CAP_RENDERABLE : PL_FMT_CAP_SAMPLEABLE;

    for (uint32_t l = 0; l < desc.num_layers; l++) {
        int num_comps = 0;
        int depth = 0;
        uint32_t pixel_bytes = 0;
        uint32_t sub_w = 1;
        uint32_t sub_h = 1;
        if (goby_pl_drm_format_info(
                desc.layers[l].drm_format,
                l,
                &num_comps,
                &depth,
                &pixel_bytes,
                &sub_w,
                &sub_h) != 0) {
            rc = -5;
            goto cleanup;
        }
        if (desc.layers[l].num_planes < 1) {
            rc = -6;
            goto cleanup;
        }
        uint32_t obj_idx = desc.layers[l].object_index[0];
        if (obj_idx >= desc.num_objects || desc.objects[obj_idx].fd < 0) {
            rc = -7;
            goto cleanup;
        }

        pl_fmt fmt = pl_find_fmt(gpu, PL_FMT_UNORM, num_comps, depth, depth, req_caps);
        if (!fmt) {
            rc = -8;
            goto cleanup;
        }

        uint32_t plane_w = (base_w + sub_w - 1u) / sub_w;
        uint32_t plane_h = (base_h + sub_h - 1u) / sub_h;
        uint32_t tex_w = plane_w;
        uint64_t mod = desc.objects[obj_idx].drm_format_modifier;
        uint32_t pitch = desc.layers[l].pitch[0];
        if (mod == DRM_FORMAT_MOD_LINEAR &&
            pitch >= plane_w * pixel_bytes &&
            (pitch % pixel_bytes) == 0u) {
            tex_w = pitch / pixel_bytes;
        }

        struct pl_tex_params tp = {
            .w = (int)tex_w,
            .h = (int)plane_h,
            .format = fmt,
            .sampleable = !writable,
            .renderable = writable != 0,
            .blit_dst = writable && ((fmt->caps & PL_FMT_CAP_BLITTABLE) != 0),
            .import_handle = PL_HANDLE_DMA_BUF,
            .shared_mem = {
                .handle = { .fd = desc.objects[obj_idx].fd },
                .size = (size_t)desc.objects[obj_idx].size,
                .offset = (size_t)desc.layers[l].offset[0],
                .drm_format_mod = mod,
            },
        };
        pl_tex tex = pl_tex_create(gpu, &tp);
        if (!tex && tp.blit_dst) {
            tp.blit_dst = false;
            tex = pl_tex_create(gpu, &tp);
        }
        if (!tex) {
            rc = -9;
            goto cleanup;
        }
        out_planes[l] = tex;
    }

    *out_num_planes = (int)desc.num_layers;

cleanup:
    if (rc != 0) {
        for (int i = 0; i < 4; i++) {
            if (out_planes[i]) {
                pl_tex_destroy(gpu, &out_planes[i]);
            }
        }
        *out_num_planes = 0;
    }
    for (uint32_t i = 0; i < desc.num_objects && i < 4u; i++) {
        if (desc.objects[i].fd >= 0) {
            close(desc.objects[i].fd);
            desc.objects[i].fd = -1;
        }
    }
    return rc;
#else
    (void)gpu;
    (void)va_frame;
    (void)writable;
    if (out_planes) {
        for (int i = 0; i < 4; i++) {
            out_planes[i] = NULL;
        }
    }
    if (out_num_planes) {
        *out_num_planes = 0;
    }
    return -1;
#endif
}

struct AVBufferRef *goby_pl_cuda_create_output_frames(
    struct AVBufferRef *cuda_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
) {
    if (!cuda_dev_ref || width <= 0 || height <= 0) {
        return NULL;
    }
    AVBufferRef *frames_ref = av_hwframe_ctx_alloc(cuda_dev_ref);
    if (!frames_ref) {
        return NULL;
    }
    AVHWFramesContext *fc = (AVHWFramesContext *)frames_ref->data;
    fc->format = AV_PIX_FMT_CUDA;
    fc->sw_format = (enum AVPixelFormat)sw_pix_fmt;
    fc->width = width;
    fc->height = height;
    fc->initial_pool_size = (pool_size > 0) ? pool_size : 16;
    if (av_hwframe_ctx_init(frames_ref) < 0) {
        av_buffer_unref(&frames_ref);
        return NULL;
    }
    return frames_ref;
}

#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
static struct AVBufferRef *goby_pl_vulkan_try_init_frames(
    struct AVBufferRef *vk_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size,
    VkImageUsageFlags usage,
    VkImageCreateFlags img_flags
) {
    AVBufferRef *frames_ref = av_hwframe_ctx_alloc(vk_dev_ref);
    if (!frames_ref) {
        return NULL;
    }
    AVHWFramesContext *fc = (AVHWFramesContext *)frames_ref->data;
    fc->format = AV_PIX_FMT_VULKAN;
    fc->sw_format = (enum AVPixelFormat)sw_pix_fmt;
    fc->width = width;
    fc->height = height;
    fc->initial_pool_size = (pool_size > 0) ? pool_size : 16;

    AVVulkanFramesContext *vkfc = (AVVulkanFramesContext *)fc->hwctx;
    vkfc->tiling = VK_IMAGE_TILING_OPTIMAL;
    vkfc->usage = (VkImageUsageFlagBits)usage;
    vkfc->img_flags = img_flags;

    if (av_hwframe_ctx_init(frames_ref) < 0) {
        av_buffer_unref(&frames_ref);
        return NULL;
    }
    return frames_ref;
}
#endif

struct AVBufferRef *goby_pl_vulkan_create_output_frames(
    struct AVBufferRef *vk_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
) {
#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!vk_dev_ref || width <= 0 || height <= 0) {
        return NULL;
    }

    /* libplacebo's pl_render_image requires VK_IMAGE_USAGE_COLOR_ATTACHMENT_BIT
     * on the wrapped AVVkFrame planes (FFmpeg's default usage=0 omits it).
     * Multi-planar YUV images (NV12 / P010LE) also require MUTABLE_FORMAT |
     * EXTENDED_USAGE so per-plane R8/RG8/R16/RG16 views can be rendered as color
     * attachments while keeping the composite image usable for Vulkan Video encode. */
    const VkImageUsageFlags base_usage =
        VK_IMAGE_USAGE_COLOR_ATTACHMENT_BIT |
        VK_IMAGE_USAGE_SAMPLED_BIT |
        VK_IMAGE_USAGE_TRANSFER_SRC_BIT |
        VK_IMAGE_USAGE_TRANSFER_DST_BIT;
    const VkImageCreateFlags ext_flags =
        VK_IMAGE_CREATE_MUTABLE_FORMAT_BIT | VK_IMAGE_CREATE_EXTENDED_USAGE_BIT;

    struct goby_pl_vulkan_info vk_info;
    int has_vk_encode =
        (goby_pl_vulkan_device_info(vk_dev_ref, &vk_info) == 0) &&
        (vk_info.encode_codecs != 0u);

#ifdef VK_IMAGE_USAGE_VIDEO_ENCODE_SRC_BIT_KHR
    if (has_vk_encode) {
        AVBufferRef *f = goby_pl_vulkan_try_init_frames(
            vk_dev_ref,
            sw_pix_fmt,
            width,
            height,
            pool_size,
            base_usage | VK_IMAGE_USAGE_STORAGE_BIT | VK_IMAGE_USAGE_VIDEO_ENCODE_SRC_BIT_KHR,
            ext_flags
        );
        if (f) {
            return f;
        }
        f = goby_pl_vulkan_try_init_frames(
            vk_dev_ref,
            sw_pix_fmt,
            width,
            height,
            pool_size,
            base_usage | VK_IMAGE_USAGE_VIDEO_ENCODE_SRC_BIT_KHR,
            ext_flags
        );
        if (f) {
            return f;
        }
    }
#else
    (void)has_vk_encode;
#endif

    AVBufferRef *f = goby_pl_vulkan_try_init_frames(
        vk_dev_ref,
        sw_pix_fmt,
        width,
        height,
        pool_size,
        base_usage | VK_IMAGE_USAGE_STORAGE_BIT,
        ext_flags
    );
    if (f) {
        return f;
    }
    f = goby_pl_vulkan_try_init_frames(
        vk_dev_ref,
        sw_pix_fmt,
        width,
        height,
        pool_size,
        base_usage,
        ext_flags
    );
    if (f) {
        return f;
    }
    return goby_pl_vulkan_try_init_frames(
        vk_dev_ref,
        sw_pix_fmt,
        width,
        height,
        pool_size,
        base_usage,
        0
    );
#else
    (void)vk_dev_ref;
    (void)sw_pix_fmt;
    (void)width;
    (void)height;
    (void)pool_size;
    return NULL;
#endif
}

static void goby_pl_init_render_params(
    struct pl_render_params *render_params,
    struct pl_color_map_params *color_map,
    struct pl_peak_detect_params *peak_detect,
    struct pl_deinterlace_params *deint_params,
    int preset,
    int preserve_hdr,
    int deinterlace
) {
    *render_params =
        (preset == GOBY_PL_PRESET_FAST) ? pl_render_fast_params : pl_render_default_params;
    *color_map = pl_color_map_default_params;
    *peak_detect = pl_peak_detect_default_params;
    *deint_params = pl_deinterlace_default_params;

    color_map->tone_mapping_function = &pl_tone_map_bt2390;
    color_map->gamut_mapping = &pl_gamut_map_perceptual;
    peak_detect->smoothing_period = 20.0f;
    peak_detect->scene_threshold_low = 1.0f;
    peak_detect->scene_threshold_high = 3.0f;

    render_params->color_map_params = color_map;
    render_params->peak_detect_params = preserve_hdr ? NULL : peak_detect;
    if (deinterlace != 0) {
        deint_params->algo = PL_DEINTERLACE_YADIF;
        render_params->deinterlace_params = deint_params;
    }

    if (preset == GOBY_PL_PRESET_BALANCED) {
        render_params->upscaler = &pl_filter_spline36;
        render_params->downscaler = &pl_filter_hermite;
    } else if (preset == GOBY_PL_PRESET_QUALITY) {
        render_params->upscaler = &pl_filter_ewa_lanczos;
        render_params->downscaler = &pl_filter_mitchell;
    }
}

/* ============================================================================
 * Persistent Texture Pool (VA-API VASurfaceID -> pl_tex[4] Cache & Persistent SW Textures)
 * ============================================================================ */

#define GOBY_PL_VAAPI_TEX_CACHE_CAP 96

struct goby_pl_vaapi_tex_entry {
    int used;
    uintptr_t hw_frames_data;
    uint32_t surface_id;
    int writable;
    int num_planes;
    pl_tex planes[4];
    uint64_t last_used;
};

struct goby_pl_tex_pool {
    struct goby_pl_vaapi_tex_entry vaapi[GOBY_PL_VAAPI_TEX_CACHE_CAP];
    uint64_t clock;
    pl_tex sw_src_tex[4];
    pl_tex sw_dst_tex[4];
    int cuda_src_vk_failed;
    int cuda_dst_vk_failed;
};

struct goby_pl_tex_pool *goby_pl_tex_pool_create(void) {
    return (struct goby_pl_tex_pool *)calloc(1, sizeof(struct goby_pl_tex_pool));
}

void goby_pl_tex_pool_clear(struct goby_pl_tex_pool *pool, pl_gpu gpu) {
    if (!pool) {
        return;
    }
    for (int i = 0; i < GOBY_PL_VAAPI_TEX_CACHE_CAP; i++) {
        if (pool->vaapi[i].used) {
            if (gpu) {
                for (int p = 0; p < 4; p++) {
                    if (pool->vaapi[i].planes[p]) {
                        pl_tex_destroy(gpu, &pool->vaapi[i].planes[p]);
                    }
                }
            }
            memset(&pool->vaapi[i], 0, sizeof(pool->vaapi[i]));
        }
    }
    if (gpu) {
        for (int p = 0; p < 4; p++) {
            if (pool->sw_src_tex[p]) {
                pl_tex_destroy(gpu, &pool->sw_src_tex[p]);
            }
            if (pool->sw_dst_tex[p]) {
                pl_tex_destroy(gpu, &pool->sw_dst_tex[p]);
            }
        }
    } else {
        memset(pool->sw_src_tex, 0, sizeof(pool->sw_src_tex));
        memset(pool->sw_dst_tex, 0, sizeof(pool->sw_dst_tex));
    }
    pool->clock = 0;
    pool->cuda_src_vk_failed = 0;
    pool->cuda_dst_vk_failed = 0;
}

void goby_pl_tex_pool_destroy(struct goby_pl_tex_pool **pool, pl_gpu gpu) {
    if (!pool || !*pool) {
        return;
    }
    goby_pl_tex_pool_clear(*pool, gpu);
    free(*pool);
    *pool = NULL;
}

int goby_pl_tex_pool_vaapi_count(const struct goby_pl_tex_pool *pool) {
    if (!pool) {
        return 0;
    }
    int n = 0;
    for (int i = 0; i < GOBY_PL_VAAPI_TEX_CACHE_CAP; i++) {
        if (pool->vaapi[i].used) {
            n++;
        }
    }
    return n;
}

#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
static int goby_pl_vaapi_acquire_cached_tex(
    struct goby_pl_tex_pool *pool,
    pl_gpu gpu,
    const struct AVFrame *va_frame,
    int writable,
    pl_tex out_planes[4],
    int *out_num_planes,
    bool *out_borrowed
) {
    *out_borrowed = false;
    if (!pool) {
        return goby_pl_vaapi_export_import_tex(gpu, va_frame, writable, out_planes, out_num_planes);
    }
    if (!gpu || !va_frame || !out_planes || !out_num_planes ||
        va_frame->format != AV_PIX_FMT_VAAPI ||
        !va_frame->hw_frames_ctx || !va_frame->hw_frames_ctx->data) {
        return -2;
    }
    const AVHWFramesContext *fc = (const AVHWFramesContext *)va_frame->hw_frames_ctx->data;
    if (!fc->device_ctx || !fc->device_ctx->hwctx) {
        return -2;
    }
    const AVVAAPIDeviceContext *va_dev = (const AVVAAPIDeviceContext *)fc->device_ctx->hwctx;
    VADisplay va_dpy = va_dev->display;
    VASurfaceID surface_id = (VASurfaceID)(uintptr_t)va_frame->data[3];
    if (!va_dpy || surface_id == VA_INVALID_SURFACE) {
        return -2;
    }
    uintptr_t frames_key = (uintptr_t)va_frame->hw_frames_ctx->data;
    int wflag = writable != 0 ? 1 : 0;

    /* Fast path: reuse imported pl_tex[4] for this (AVHWFramesContext, VASurfaceID, writable). */
    int free_idx = -1;
    int lru_idx = 0;
    uint64_t lru_clock = UINT64_MAX;
    for (int i = 0; i < GOBY_PL_VAAPI_TEX_CACHE_CAP; i++) {
        struct goby_pl_vaapi_tex_entry *e = &pool->vaapi[i];
        if (!e->used) {
            if (free_idx < 0) {
                free_idx = i;
            }
            continue;
        }
        if (e->hw_frames_data == frames_key &&
            e->surface_id == (uint32_t)surface_id &&
            e->writable == wflag) {
            if (!wflag) {
                (void)vaSyncSurface(va_dpy, surface_id);
            }
            e->last_used = ++pool->clock;
            for (int p = 0; p < 4; p++) {
                out_planes[p] = e->planes[p];
            }
            *out_num_planes = e->num_planes;
            *out_borrowed = true;
            return 0;
        }
        if (e->last_used < lru_clock) {
            lru_clock = e->last_used;
            lru_idx = i;
        }
    }

    /* Cache miss: export DMA-BUF and import Vulkan pl_tex once for this surface. */
    pl_tex imported[4] = {0};
    int num_planes = 0;
    int rc = goby_pl_vaapi_export_import_tex(gpu, va_frame, wflag, imported, &num_planes);
    if (rc != 0) {
        return rc;
    }

    int slot = (free_idx >= 0) ? free_idx : lru_idx;
    struct goby_pl_vaapi_tex_entry *dst_e = &pool->vaapi[slot];
    if (dst_e->used) {
        for (int p = 0; p < 4; p++) {
            if (dst_e->planes[p]) {
                pl_tex_destroy(gpu, &dst_e->planes[p]);
            }
        }
    }
    dst_e->used = 1;
    dst_e->hw_frames_data = frames_key;
    dst_e->surface_id = (uint32_t)surface_id;
    dst_e->writable = wflag;
    dst_e->num_planes = num_planes;
    for (int p = 0; p < 4; p++) {
        dst_e->planes[p] = imported[p];
        out_planes[p] = imported[p];
    }
    dst_e->last_used = ++pool->clock;
    *out_num_planes = num_planes;
    *out_borrowed = true;
    return 0;
}
#endif

static int goby_pl_render_internal(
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
) {
    if (!rr || !gpu || !src || !dst) {
        return -1;
    }

    pl_tex src_tex[4] = {0};
    pl_tex dst_tex[4] = {0};
    struct pl_frame src_frame = {0};
    struct pl_frame dst_frame = {0};
    bool src_mapped = false;
    bool dst_mapped = false;
    bool src_borrowed = false;
    bool dst_borrowed = false;
    bool dst_recreated = false;
    bool dst_is_vaapi = false;
    bool dst_is_vulkan = (dst->format == AV_PIX_FMT_VULKAN);
    bool src_is_vaapi = (src->format == AV_PIX_FMT_VAAPI);
    bool dst_cuda_sw_upload = false;
    AVFrame *drm_src = NULL;
    AVFrame *cuda_mapped_src = NULL;
    AVFrame *cuda_mapped_dst = NULL;
    int rc = 0;

    if (src->format == AV_PIX_FMT_VAAPI) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
        if (!allow_vaapi) {
            return -2;
        }
        /* For Dolby Vision VA-API inputs, prefer DRM_PRIME + pl_map_avframe_ex
         * so libplacebo maps AV_FRAME_DATA_DOVI_METADATA automatically. */
        if (av_frame_get_side_data(src, AV_FRAME_DATA_DOVI_METADATA) != NULL) {
            drm_src = av_frame_alloc();
            if (drm_src) {
                drm_src->format = AV_PIX_FMT_DRM_PRIME;
                if (av_hwframe_map(drm_src, src, AV_HWFRAME_MAP_READ) == 0 &&
                    av_frame_copy_props(drm_src, src) >= 0) {
                    struct pl_avframe_params map_src = {
                        .frame = drm_src,
                        .tex = src_tex,
                        .map_dovi = true,
                    };
                    if (pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
                        src_mapped = true;
                    } else {
                        for (int i = 0; i < 4; i++) {
                            pl_tex_destroy(gpu, &src_tex[i]);
                        }
                        av_frame_free(&drm_src);
                    }
                } else {
                    av_frame_free(&drm_src);
                }
            }
        }
        if (!src_mapped) {
            int src_num_planes = 0;
            if (goby_pl_vaapi_acquire_cached_tex(
                    tex_pool, gpu, src, 0, src_tex, &src_num_planes, &src_borrowed) != 0 ||
                goby_pl_frame_from_vaapi(&src_frame, src, src_tex, src_num_planes) != 0) {
                rc = -2;
                goto cleanup;
            }
        }
#else
        (void)allow_vaapi;
        return -2;
#endif
    } else if (src->format == AV_PIX_FMT_CUDA) {
        /* Prefer zero-copy CUDA -> Vulkan AVVkFrame mapping on the shared
         * VkDevice; latch failure in tex_pool so subsequent frames skip the
         * doomed av_hwframe_map call and go straight to CPU transfer. */
        cuda_mapped_src = av_frame_alloc();
        if (!cuda_mapped_src) {
            rc = -2;
            goto cleanup;
        }
        if (!tex_pool || !tex_pool->cuda_src_vk_failed) {
            cuda_mapped_src->format = AV_PIX_FMT_VULKAN;
            if (av_hwframe_map(cuda_mapped_src, src, AV_HWFRAME_MAP_READ) == 0 &&
                av_frame_copy_props(cuda_mapped_src, src) >= 0) {
                struct pl_avframe_params map_src = {
                    .frame = cuda_mapped_src,
                    .tex = src_tex,
                    .map_dovi = true,
                };
                if (pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
                    src_mapped = true;
                } else {
                    for (int i = 0; i < 4; i++) {
                        pl_tex_destroy(gpu, &src_tex[i]);
                    }
                    av_frame_unref(cuda_mapped_src);
                    if (tex_pool) {
                        tex_pool->cuda_src_vk_failed = 1;
                    }
                }
            } else {
                av_frame_unref(cuda_mapped_src);
                if (tex_pool) {
                    tex_pool->cuda_src_vk_failed = 1;
                }
            }
        }
        if (!src_mapped) {
            if (av_hwframe_transfer_data(cuda_mapped_src, src, 0) < 0 ||
                av_frame_copy_props(cuda_mapped_src, src) < 0) {
                rc = -2;
                goto cleanup;
            }
            pl_tex *sw_tex = tex_pool ? tex_pool->sw_src_tex : src_tex;
            struct pl_avframe_params map_src = {
                .frame = cuda_mapped_src,
                .tex = sw_tex,
                .map_dovi = true,
            };
            if (!pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
                rc = -2;
                goto cleanup;
            }
            src_mapped = true;
            src_borrowed = tex_pool != NULL;
        }
    } else {
        bool src_is_sw =
            (src->hw_frames_ctx == NULL &&
             src->format != AV_PIX_FMT_VULKAN &&
             src->format != AV_PIX_FMT_DRM_PRIME);
        pl_tex *use_src_tex = (tex_pool && src_is_sw) ? tex_pool->sw_src_tex : src_tex;
        struct pl_avframe_params map_src = {
            .frame = (AVFrame *)src,
            .tex = use_src_tex,
            .map_dovi = true,
        };
        if (!pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
            rc = -2;
            goto cleanup;
        }
        src_mapped = true;
        src_borrowed = (tex_pool && src_is_sw);
    }

    if (deinterlace != 0) {
        if (src->flags & AV_FRAME_FLAG_TOP_FIELD_FIRST) {
            src_frame.first_field = PL_FIELD_TOP;
        } else {
            src_frame.first_field = PL_FIELD_BOTTOM;
        }
    }

    if (dst->format == AV_PIX_FMT_VAAPI) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
        if (!allow_vaapi) {
            rc = -3;
            goto cleanup;
        }
        int dst_num_planes = 0;
        if (goby_pl_vaapi_acquire_cached_tex(
                tex_pool, gpu, dst, 1, dst_tex, &dst_num_planes, &dst_borrowed) != 0 ||
            goby_pl_frame_from_vaapi(&dst_frame, dst, dst_tex, dst_num_planes) != 0) {
            rc = -3;
            goto cleanup;
        }
        dst_is_vaapi = true;
#else
        (void)allow_vaapi;
        rc = -3;
        goto cleanup;
#endif
    } else if (dst->format == AV_PIX_FMT_CUDA) {
        cuda_mapped_dst = av_frame_alloc();
        if (!cuda_mapped_dst) {
            rc = -3;
            goto cleanup;
        }
        if (!tex_pool || !tex_pool->cuda_dst_vk_failed) {
            cuda_mapped_dst->format = AV_PIX_FMT_VULKAN;
            if (av_hwframe_map(cuda_mapped_dst, dst, AV_HWFRAME_MAP_WRITE) == 0) {
                struct pl_avframe_params map_dst = {
                    .frame = cuda_mapped_dst,
                    .tex = dst_tex,
                    .map_dovi = false,
                };
                if (pl_map_avframe_ex(gpu, &dst_frame, &map_dst)) {
                    dst_mapped = true;
                } else {
                    for (int i = 0; i < 4; i++) {
                        pl_tex_destroy(gpu, &dst_tex[i]);
                    }
                    av_frame_unref(cuda_mapped_dst);
                    if (tex_pool) {
                        tex_pool->cuda_dst_vk_failed = 1;
                    }
                }
            } else {
                av_frame_unref(cuda_mapped_dst);
                if (tex_pool) {
                    tex_pool->cuda_dst_vk_failed = 1;
                }
            }
        }
        if (!dst_mapped) {
            if (!dst->hw_frames_ctx || !dst->hw_frames_ctx->data) {
                rc = -3;
                goto cleanup;
            }
            const AVHWFramesContext *fc = (const AVHWFramesContext *)dst->hw_frames_ctx->data;
            cuda_mapped_dst->format = (int)fc->sw_format;
            cuda_mapped_dst->width = dst->width;
            cuda_mapped_dst->height = dst->height;
            pl_tex *sw_dst = tex_pool ? tex_pool->sw_dst_tex : dst_tex;
            if (av_frame_get_buffer(cuda_mapped_dst, 32) < 0 ||
                !pl_frame_recreate_from_avframe(gpu, &dst_frame, sw_dst, cuda_mapped_dst)) {
                rc = -3;
                goto cleanup;
            }
            dst_recreated = true;
            dst_borrowed = tex_pool != NULL;
            dst_cuda_sw_upload = true;
        }
    } else if (dst->format == AV_PIX_FMT_VULKAN) {
        struct pl_avframe_params map_dst = {
            .frame = dst,
            .tex = dst_tex,
            .map_dovi = false,
        };
        if (!pl_map_avframe_ex(gpu, &dst_frame, &map_dst)) {
            rc = -3;
            goto cleanup;
        }
        dst_mapped = true;
    } else {
        if (!dst->buf[0] && av_frame_get_buffer(dst, 32) < 0) {
            rc = -3;
            goto cleanup;
        }
        pl_tex *sw_dst = tex_pool ? tex_pool->sw_dst_tex : dst_tex;
        if (!pl_frame_recreate_from_avframe(gpu, &dst_frame, sw_dst, dst)) {
            rc = -3;
            goto cleanup;
        }
        dst_recreated = true;
        dst_borrowed = tex_pool != NULL;
    }

    bool src_is_hdr = pl_color_space_is_hdr(&src_frame.color) || src_frame.repr.dovi != NULL;
    bool do_tonemap = src_is_hdr && !preserve_hdr;

    if (do_tonemap) {
        dst_frame.color = pl_color_space_bt709;
        dst_frame.repr.sys = PL_COLOR_SYSTEM_BT_709;
        dst_frame.repr.levels = PL_COLOR_LEVELS_LIMITED;
    } else {
        /* Preserve source SDR color matrix/range/transfer (e.g. untagged BT.601
         * vs BT.709) or HDR10/HLG BT.2020 color space on PreserveHDR so SDR
         * transcodes never suffer spurious BT.601->BT.709 chroma shifts. */
        dst_frame.color = src_frame.color;
        dst_frame.repr.sys = src_frame.repr.sys;
        dst_frame.repr.levels = src_frame.repr.levels;
        dst_frame.repr.dovi = NULL;
    }

    struct pl_overlay overlays[2];
    int num_overlays = 0;
    if (bmp_cache && goby_pl_bitmap_prepare_overlay(bmp_cache, dst->width, dst->height, &overlays[num_overlays])) {
        num_overlays++;
    }
    if (mono_cache && goby_pl_mono_prepare_overlay(mono_cache, &overlays[num_overlays])) {
        num_overlays++;
    }
    if (num_overlays > 0) {
        dst_frame.overlays = overlays;
        dst_frame.num_overlays = num_overlays;
    }

    struct pl_render_params render_params;
    struct pl_color_map_params color_map;
    struct pl_peak_detect_params peak_detect;
    struct pl_deinterlace_params deint_params;
    goby_pl_init_render_params(
        &render_params, &color_map, &peak_detect, &deint_params, preset, do_tonemap ? 0 : 1, deinterlace
    );

    bool ok = pl_render_image(rr, &src_frame, &dst_frame, &render_params);
    if (ok && dst_is_vaapi) {
        if (sync_gpu || !dst_borrowed) {
            pl_gpu_finish(gpu);
        } else {
            pl_gpu_flush(gpu);
        }
    }
    if (ok && dst_recreated) {
        AVFrame *dl_target = dst_cuda_sw_upload ? cuda_mapped_dst : dst;
        ok = pl_download_avframe(gpu, &dst_frame, dl_target);
        if (ok && dst_cuda_sw_upload) {
            ok = av_hwframe_transfer_data(dst, cuda_mapped_dst, 0) >= 0;
        }
    }
    if (ok) {
        if (do_tonemap) {
            goby_pl_strip_hdr_side_data(dst);
            pl_avframe_set_color(dst, dst_frame.color);
            pl_avframe_set_repr(dst, dst_frame.repr);
        } else if (src_is_hdr) {
            pl_avframe_set_color(dst, dst_frame.color);
            pl_avframe_set_repr(dst, dst_frame.repr);
        } else {
            /* Keep source SDR color metadata verbatim on non-HDR frames. */
            dst->color_primaries = src->color_primaries;
            dst->color_trc = src->color_trc;
            dst->colorspace = src->colorspace;
            dst->color_range = src->color_range;
        }
    } else {
        rc = -4;
    }

cleanup:
    if (dst_mapped) {
        pl_unmap_avframe(gpu, &dst_frame);
    }
    if (src_mapped) {
        pl_unmap_avframe(gpu, &src_frame);
    }
    if (rc == 0 && dst_is_vulkan) {
        /* pl_unmap_avframe schedules the layout release and AVVkFrame.sem_value[]
         * timeline-semaphore signal in libplacebo's command queue. For VA-API
         * DMA-BUF sources (no Vulkan timeline semaphore), finish synchronously so
         * the VA-API surface cannot be recycled while Vulkan is still sampling it;
         * otherwise flush non-blockingly so vkQueueSubmit runs before Stage 3
         * hands `dst` to h264_vulkan/hevc_vulkan/av1_vulkan with zero CPU stall. */
        if (src_is_vaapi) {
            pl_gpu_finish(gpu);
        } else {
            pl_gpu_flush(gpu);
        }
    }
    if (!dst_borrowed) {
        for (int i = 0; i < 4; i++) {
            pl_tex_destroy(gpu, &dst_tex[i]);
        }
    }
    if (!src_borrowed) {
        for (int i = 0; i < 4; i++) {
            pl_tex_destroy(gpu, &src_tex[i]);
        }
    }
    if (cuda_mapped_dst) {
        av_frame_free(&cuda_mapped_dst);
    }
    if (cuda_mapped_src) {
        av_frame_free(&cuda_mapped_src);
    }
    if (drm_src) {
        av_frame_free(&drm_src);
    }
    return rc;
}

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
) {
    return goby_pl_render_internal(
        rr,
        gpu,
        tex_pool,
        src,
        dst,
        preset,
        preserve_hdr,
        deinterlace,
        allow_vaapi,
        bmp_cache,
        mono_cache,
        sync_gpu
    );
}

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
) {
    return goby_pl_render_internal(
        rr,
        gpu,
        tex_pool,
        src,
        dst,
        preset,
        preserve_hdr,
        deinterlace,
        allow_vaapi,
        bmp_cache,
        mono_cache,
        1
    );
}

void goby_pl_wait_vaapi_frame(
    pl_gpu gpu,
    struct goby_pl_tex_pool *pool,
    const struct AVFrame *dst
) {
    if (!gpu) {
        return;
    }
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (pool && dst &&
        dst->format == AV_PIX_FMT_VAAPI &&
        dst->hw_frames_ctx &&
        dst->hw_frames_ctx->data) {
        VASurfaceID surface_id = (VASurfaceID)(uintptr_t)dst->data[3];
        if (surface_id != VA_INVALID_SURFACE) {
            uintptr_t frames_key = (uintptr_t)dst->hw_frames_ctx->data;
            for (int i = 0; i < GOBY_PL_VAAPI_TEX_CACHE_CAP; i++) {
                struct goby_pl_vaapi_tex_entry *e = &pool->vaapi[i];
                if (e->used &&
                    e->hw_frames_data == frames_key &&
                    e->surface_id == (uint32_t)surface_id &&
                    e->writable == 1) {
                    for (int p = 0; p < e->num_planes && p < 4; p++) {
                        if (e->planes[p]) {
                            if (pl_tex_poll(gpu, e->planes[p], UINT64_MAX)) {
                                pl_gpu_finish(gpu);
                                return;
                            }
                        }
                    }
                    return;
                }
            }
        }
    }
#else
    (void)pool;
    (void)dst;
#endif
    pl_gpu_finish(gpu);
}

static int goby_pl_check_sw_luma(const struct AVFrame *frame) {
    if (!frame || frame->width <= 0 || frame->height <= 0 ||
        !frame->data[0] || frame->linesize[0] <= 0) {
        return 0;
    }
    const AVPixFmtDescriptor *desc = av_pix_fmt_desc_get((enum AVPixelFormat)frame->format);
    if (!desc || desc->nb_components < 1) {
        return 0;
    }
    int depth = desc->comp[0].depth;
    if (depth <= 0 || depth > 16) {
        return 0;
    }

    int w = frame->width;
    int h = frame->height;
    int ls = frame->linesize[0];
    uint8_t min_y = 255;
    uint8_t max_y = 0;
    double sum = 0.0;
    double sum_sq = 0.0;
    double count = (double)w * (double)h;

    if (depth <= 8) {
        if (ls < w) {
            return 0;
        }
        for (int r = 0; r < h; r++) {
            const uint8_t *row = frame->data[0] + (size_t)r * (size_t)ls;
            for (int c = 0; c < w; c++) {
                uint8_t px = row[c];
                if (px < min_y) {
                    min_y = px;
                }
                if (px > max_y) {
                    max_y = px;
                }
                double v = (double)px;
                sum += v;
                sum_sq += v * v;
            }
        }
    } else {
        if (ls < w * 2) {
            return 0;
        }
        int rshift = desc->comp[0].shift + depth - 8;
        if (rshift < 0) {
            rshift = 0;
        }
        for (int r = 0; r < h; r++) {
            const uint8_t *row = frame->data[0] + (size_t)r * (size_t)ls;
            for (int c = 0; c < w; c++) {
                uint16_t sample = (uint16_t)row[c * 2] | ((uint16_t)row[c * 2 + 1] << 8);
                uint8_t px = (uint8_t)((sample >> rshift) & 0xFFu);
                if (px < min_y) {
                    min_y = px;
                }
                if (px > max_y) {
                    max_y = px;
                }
                double v = (double)px;
                sum += v;
                sum_sq += v * v;
            }
        }
    }

    double mean = sum / count;
    double var = (sum_sq / count) - (mean * mean);
    if (var < 0.0) {
        var = 0.0;
    }
    return ((int)max_y - (int)min_y >= 8 && var >= 4.0) ? 1 : 0;
}

int goby_pl_check_non_blank_luma(const struct AVFrame *frame) {
    if (!frame || frame->width <= 0 || frame->height <= 0) {
        return 0;
    }
    if (frame->hw_frames_ctx != NULL) {
        AVFrame *sw = av_frame_alloc();
        if (!sw) {
            return 0;
        }
        int ok = 0;
        if (av_hwframe_transfer_data(sw, frame, 0) >= 0) {
            ok = goby_pl_check_sw_luma(sw);
        }
        av_frame_free(&sw);
        return ok;
    }
    return goby_pl_check_sw_luma(frame);
}
