#define PL_LIBAV_IMPLEMENTATION 1

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include <libavutil/buffer.h>
#include <libavutil/frame.h>
#include <libavutil/hwcontext.h>
#include <libavutil/hwcontext_vulkan.h>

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

int goby_pl_render_avframe(
    pl_renderer rr,
    pl_gpu gpu,
    const struct AVFrame *src,
    struct AVFrame *dst,
    int preset,
    int preserve_hdr
) {
    if (!rr || !gpu || !src || !dst) {
        return -1;
    }

    pl_tex src_tex[4] = {0};
    struct pl_avframe_params map_src = {
        .frame = (AVFrame *)src,
        .tex = src_tex,
        .map_dovi = true,
    };
    struct pl_frame src_frame = {0};
    if (!pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
        return -2;
    }

    pl_tex dst_tex[4] = {0};
    struct pl_avframe_params map_dst = {
        .frame = dst,
        .tex = dst_tex,
        .map_dovi = false,
    };
    struct pl_frame dst_frame = {0};
    if (!pl_map_avframe_ex(gpu, &dst_frame, &map_dst)) {
        pl_unmap_avframe(gpu, &src_frame);
        for (int i = 0; i < 4; i++) {
            pl_tex_destroy(gpu, &src_tex[i]);
        }
        return -3;
    }

    if (!preserve_hdr) {
        dst_frame.color = pl_color_space_bt709;
        dst_frame.repr.sys = PL_COLOR_SYSTEM_BT_709;
        dst_frame.repr.levels = PL_COLOR_LEVELS_LIMITED;
    }

    struct pl_render_params render_params =
        (preset == GOBY_PL_PRESET_FAST) ? pl_render_fast_params : pl_render_default_params;
    struct pl_color_map_params color_map = pl_color_map_default_params;
    struct pl_peak_detect_params peak_detect = pl_peak_detect_default_params;

    color_map.tone_mapping_function = &pl_tone_map_bt2390;
    color_map.gamut_mapping = &pl_gamut_map_perceptual;
    peak_detect.smoothing_period = 20.0f;
    peak_detect.scene_threshold_low = 1.0f;
    peak_detect.scene_threshold_high = 3.0f;

    render_params.color_map_params = &color_map;
    render_params.peak_detect_params = preserve_hdr ? NULL : &peak_detect;

    if (preset == GOBY_PL_PRESET_BALANCED) {
        render_params.upscaler = &pl_filter_spline36;
        render_params.downscaler = &pl_filter_hermite;
    } else if (preset == GOBY_PL_PRESET_QUALITY) {
        render_params.upscaler = &pl_filter_ewa_lanczos;
        render_params.downscaler = &pl_filter_mitchell;
    }

    bool ok = pl_render_image(rr, &src_frame, &dst_frame, &render_params);
    if (ok && !preserve_hdr) {
        goby_pl_strip_hdr_side_data(dst);
        pl_avframe_set_color(dst, dst_frame.color);
        pl_avframe_set_repr(dst, dst_frame.repr);
    }

    pl_unmap_avframe(gpu, &dst_frame);
    pl_unmap_avframe(gpu, &src_frame);
    for (int i = 0; i < 4; i++) {
        pl_tex_destroy(gpu, &dst_tex[i]);
        pl_tex_destroy(gpu, &src_tex[i]);
    }
    return ok ? 0 : -4;
}
