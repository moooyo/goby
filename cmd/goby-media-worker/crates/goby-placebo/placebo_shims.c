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
 * Stateless GPU Texture & VA-API Surface Primitives
 * (All atlas packing, slot LRU, and RAII ownership live in safe Rust.)
 * ============================================================================ */

pl_tex goby_pl_overlay_tex_create(pl_gpu gpu, int w, int h, int comps) {
    if (!gpu || w <= 0 || h <= 0 || (comps != 1 && comps != 4)) {
        return NULL;
    }
    pl_fmt fmt = pl_find_fmt(gpu, PL_FMT_UNORM, comps, 8, 8, PL_FMT_CAP_SAMPLEABLE);
    if (!fmt) {
        return NULL;
    }
    struct pl_tex_params tp = {
        .w = w,
        .h = h,
        .format = fmt,
        .sampleable = true,
        .host_writable = true,
    };
    return pl_tex_create(gpu, &tp);
}

int goby_pl_overlay_tex_upload(
    pl_gpu gpu,
    pl_tex tex,
    int w,
    int h,
    size_t row_pitch,
    const uint8_t *data
) {
    if (!gpu || !tex || !data || w <= 0 || h <= 0 || row_pitch == 0) {
        return -1;
    }
    struct pl_tex_transfer_params up = {
        .tex = tex,
        .rc = { .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
        .row_pitch = row_pitch,
        .ptr = (void *)data,
    };
    return pl_tex_upload(gpu, &up) ? 0 : -1;
}

void goby_pl_tex_destroy_one(pl_gpu gpu, pl_tex *tex) {
    if (!tex) {
        return;
    }
    if (gpu && *tex) {
        pl_tex_destroy(gpu, tex);
    } else {
        *tex = NULL;
    }
}

void goby_pl_tex_poll_planes(pl_gpu gpu, const pl_tex *planes, int num_planes) {
    if (!gpu) {
        return;
    }
    if (planes && num_planes > 0) {
        int limit = (num_planes > 4) ? 4 : num_planes;
        int polled_any = 0;
        for (int p = 0; p < limit; p++) {
            if (!planes[p]) {
                continue;
            }
            polled_any = 1;
            /* pl_tex_poll returns false once all GPU operations on planes[p]
             * have completed; only fall back to a full pl_gpu_finish stall if
             * a plane still reports busy. */
            if (pl_tex_poll(gpu, planes[p], UINT64_MAX)) {
                pl_gpu_finish(gpu);
                return;
            }
        }
        if (polled_any) {
            return;
        }
    }
    pl_gpu_finish(gpu);
}

int goby_pl_vaapi_frame_key(
    const struct AVFrame *va_frame,
    uint64_t *out_frames_data,
    uint32_t *out_surface_id
) {
    if (out_frames_data) {
        *out_frames_data = 0;
    }
    if (out_surface_id) {
        *out_surface_id = 0;
    }
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!va_frame ||
        va_frame->format != AV_PIX_FMT_VAAPI ||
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
    VASurfaceID surface_id = (VASurfaceID)(uintptr_t)va_frame->data[3];
    if (!va_dev->display || surface_id == VA_INVALID_SURFACE) {
        return -2;
    }
    if (out_frames_data) {
        *out_frames_data = (uint64_t)(uintptr_t)va_frame->hw_frames_ctx->data;
    }
    if (out_surface_id) {
        *out_surface_id = (uint32_t)surface_id;
    }
    return 0;
#else
    (void)va_frame;
    return -1;
#endif
}

void goby_pl_vaapi_sync_surface(const struct AVFrame *va_frame) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!va_frame ||
        va_frame->format != AV_PIX_FMT_VAAPI ||
        !va_frame->hw_frames_ctx ||
        !va_frame->hw_frames_ctx->data) {
        return;
    }
    const AVHWFramesContext *fc = (const AVHWFramesContext *)va_frame->hw_frames_ctx->data;
    if (!fc->device_ctx ||
        fc->device_ctx->type != AV_HWDEVICE_TYPE_VAAPI ||
        !fc->device_ctx->hwctx) {
        return;
    }
    const AVVAAPIDeviceContext *va_dev = (const AVVAAPIDeviceContext *)fc->device_ctx->hwctx;
    VASurfaceID surface_id = (VASurfaceID)(uintptr_t)va_frame->data[3];
    if (va_dev->display && surface_id != VA_INVALID_SURFACE) {
        (void)vaSyncSurface(va_dev->display, surface_id);
    }
#else
    (void)va_frame;
#endif
}

/* ============================================================================
 * Log, Cache, and Vulkan Device Wrappers
 * ============================================================================ */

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

/* ============================================================================
 * Hardware Output Frame Pool Constructors & VA-API DMA-BUF Import
 * ============================================================================ */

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
    uint32_t *out_sub_h,
    int *out_swap_rg
) {
    *out_swap_rg = 0;
    switch (drm_format) {
    case DRM_FORMAT_R8:
        *out_comps = 1;
        *out_depth = 8;
        *out_pixel_bytes = 1;
        *out_sub_w = (layer_idx > 0) ? 2u : 1u;
        *out_sub_h = (layer_idx > 0) ? 2u : 1u;
        return 0;
    case DRM_FORMAT_GR88:
        /* Little-endian [byte0=R, byte1=G] matches Vulkan R8G8 directly. */
        *out_comps = 2;
        *out_depth = 8;
        *out_pixel_bytes = 2;
        *out_sub_w = 2u;
        *out_sub_h = 2u;
        return 0;
    case DRM_FORMAT_RG88:
        /* Little-endian [byte0=G, byte1=R] is swapped relative to Vulkan R8G8. */
        *out_comps = 2;
        *out_depth = 8;
        *out_pixel_bytes = 2;
        *out_sub_w = 2u;
        *out_sub_h = 2u;
        *out_swap_rg = 1;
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
        *out_comps = 2;
        *out_depth = 16;
        *out_pixel_bytes = 4;
        *out_sub_w = 2u;
        *out_sub_h = 2u;
        return 0;
#endif
#ifdef DRM_FORMAT_RG1616
    case DRM_FORMAT_RG1616:
        *out_comps = 2;
        *out_depth = 16;
        *out_pixel_bytes = 4;
        *out_sub_w = 2u;
        *out_sub_h = 2u;
        *out_swap_rg = 1;
        return 0;
#endif
    default:
        return -1;
    }
}

static int goby_pl_frame_from_vaapi(
    struct pl_frame *out,
    struct pl_dovi_metadata *dovi_buf,
    const struct AVFrame *va_frame,
    pl_tex planes[4],
    int num_planes,
    uint32_t swap_mask
) {
    if (!out || !va_frame || !va_frame->hw_frames_ctx || !va_frame->hw_frames_ctx->data) {
        return -1;
    }
    const AVHWFramesContext *fc = (const AVHWFramesContext *)va_frame->hw_frames_ctx->data;
    AVFrame sw_proxy = *va_frame;
    sw_proxy.format = (int)fc->sw_format;
    sw_proxy.hw_frames_ctx = NULL;

    /* sw_proxy inherits va_frame->side_data (MDCV, CLL, HDR10+, Dolby Vision),
     * so pl_frame_from_avframe preserves mastering/CLL/HDR10+ metadata directly. */
    memset(out, 0, sizeof(*out));
    pl_frame_from_avframe(out, &sw_proxy);
    if (out->num_planes <= 0 || num_planes != out->num_planes) {
        return -3;
    }
    for (int i = 0; i < num_planes; i++) {
        out->planes[i].texture = planes[i];
        if ((swap_mask & (1u << i)) != 0u && out->planes[i].components >= 2) {
            int tmp = out->planes[i].component_mapping[0];
            out->planes[i].component_mapping[0] = out->planes[i].component_mapping[1];
            out->planes[i].component_mapping[1] = tmp;
        }
    }

#ifdef PL_HAVE_LAV_DOLBY_VISION
    if (dovi_buf) {
        const AVFrameSideData *sd =
            av_frame_get_side_data(va_frame, AV_FRAME_DATA_DOVI_METADATA);
        if (sd && sd->data && sd->size >= sizeof(AVDOVIMetadata)) {
            const AVDOVIMetadata *metadata = (const AVDOVIMetadata *)sd->data;
            memset(dovi_buf, 0, sizeof(*dovi_buf));
            pl_map_avdovi_metadata(&out->color, &out->repr, dovi_buf, metadata);
        }
    }
#else
    (void)dovi_buf;
#endif
    return 0;
}
#endif

int goby_pl_vaapi_export_import_tex(
    pl_gpu gpu,
    const struct AVFrame *va_frame,
    int writable,
    pl_tex out_planes[4],
    int *out_num_planes,
    uint32_t *out_swap_mask
) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!gpu || !va_frame || !out_planes || !out_num_planes) {
        return -1;
    }
    for (int i = 0; i < 4; i++) {
        out_planes[i] = NULL;
    }
    *out_num_planes = 0;
    if (out_swap_mask) {
        *out_swap_mask = 0;
    }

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
    uint32_t swap_mask = 0;

    for (uint32_t l = 0; l < desc.num_layers; l++) {
        int num_comps = 0;
        int depth = 0;
        uint32_t pixel_bytes = 0;
        uint32_t sub_w = 1;
        uint32_t sub_h = 1;
        int swap_rg = 0;
        if (goby_pl_drm_format_info(
                desc.layers[l].drm_format,
                l,
                &num_comps,
                &depth,
                &pixel_bytes,
                &sub_w,
                &sub_h,
                &swap_rg) != 0) {
            rc = -5;
            goto cleanup;
        }
        if (swap_rg) {
            swap_mask |= (1u << l);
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
    if (out_swap_mask) {
        *out_swap_mask = swap_mask;
    }

cleanup:
    if (rc != 0) {
        for (int i = 0; i < 4; i++) {
            if (out_planes[i]) {
                pl_tex_destroy(gpu, &out_planes[i]);
            }
        }
        *out_num_planes = 0;
        if (out_swap_mask) {
            *out_swap_mask = 0;
        }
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
    if (out_swap_mask) {
        *out_swap_mask = 0;
    }
    return -1;
#endif
}

struct AVBufferRef *goby_pl_qsv_create_output_frames(
    struct AVBufferRef *vaapi_dev_ref,
    struct AVBufferRef *qsv_dev_ref,
    int sw_pix_fmt,
    int width,
    int height,
    int pool_size
) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!vaapi_dev_ref || !qsv_dev_ref || width <= 0 || height <= 0) {
        return NULL;
    }
    AVBufferRef *va_frames_ref = goby_pl_vaapi_create_output_frames(
        vaapi_dev_ref, sw_pix_fmt, width, height, pool_size
    );
    if (!va_frames_ref) {
        return NULL;
    }
    AVBufferRef *qsv_frames_ref = NULL;
    if (av_hwframe_ctx_create_derived(
            &qsv_frames_ref,
            AV_PIX_FMT_QSV,
            qsv_dev_ref,
            va_frames_ref,
            0) < 0 || !qsv_frames_ref) {
        av_buffer_unref(&va_frames_ref);
        av_buffer_unref(&qsv_frames_ref);
        return NULL;
    }
    /* qsv_frames_ref retains its own reference to va_frames_ref via source_frames. */
    av_buffer_unref(&va_frames_ref);

    /* Probe one frame with av_hwframe_map(VAAPI <- QSV) up front so any driver
     * lacking QSV<->VA-API reverse mapping fails pool creation cleanly and lets
     * the caller fall back to CpuVideoPipeline before encoding begins. */
    AVFrame *probe_qsv = av_frame_alloc();
    AVFrame *probe_va = av_frame_alloc();
    int map_ok = 0;
    if (probe_qsv && probe_va) {
        if (av_hwframe_get_buffer(qsv_frames_ref, probe_qsv, 0) >= 0) {
            probe_va->format = AV_PIX_FMT_VAAPI;
            if (av_hwframe_map(probe_va, probe_qsv, AV_HWFRAME_MAP_WRITE) == 0) {
                map_ok = 1;
            }
        }
    }
    av_frame_free(&probe_va);
    av_frame_free(&probe_qsv);
    if (!map_ok) {
        av_buffer_unref(&qsv_frames_ref);
        return NULL;
    }
    return qsv_frames_ref;
#else
    (void)vaapi_dev_ref;
    (void)qsv_dev_ref;
    (void)sw_pix_fmt;
    (void)width;
    (void)height;
    (void)pool_size;
    return NULL;
#endif
}

int goby_pl_qsv_map_to_vaapi(
    struct AVFrame *va_out,
    const struct AVFrame *qsv_frame,
    int writable,
    struct AVBufferRef *vaapi_dev_ref,
    struct AVBufferRef **cached_va_frames,
    uint64_t *cached_qsv_frames_key
) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!va_out || !qsv_frame ||
        qsv_frame->format != AV_PIX_FMT_QSV ||
        !qsv_frame->hw_frames_ctx ||
        !qsv_frame->hw_frames_ctx->data) {
        return -1;
    }
    av_frame_unref(va_out);
    int flags = writable ? AV_HWFRAME_MAP_WRITE : AV_HWFRAME_MAP_READ;

    /* Fast path: QSV frame belongs to a pool derived from VA-API (e.g. our QSV
     * output pool); av_hwframe_map unwraps directly to the underlying VASurfaceID. */
    va_out->format = AV_PIX_FMT_VAAPI;
    if (av_hwframe_map(va_out, qsv_frame, flags) == 0) {
        if (!writable && av_frame_copy_props(va_out, qsv_frame) < 0) {
            av_frame_unref(va_out);
            return -2;
        }
        return 0;
    }
    av_frame_unref(va_out);

    /* Derived path: native QSV decoder pool without source_frames; derive and
     * cache a VA-API AVHWFramesContext on vaapi_dev_ref once per pool. */
    if (vaapi_dev_ref && cached_va_frames && cached_qsv_frames_key) {
        uint64_t key = (uint64_t)(uintptr_t)qsv_frame->hw_frames_ctx->data;
        if (!*cached_va_frames || *cached_qsv_frames_key != key) {
            av_buffer_unref(cached_va_frames);
            *cached_qsv_frames_key = 0;
            AVBufferRef *derived = NULL;
            if (av_hwframe_ctx_create_derived(
                    &derived,
                    AV_PIX_FMT_VAAPI,
                    vaapi_dev_ref,
                    qsv_frame->hw_frames_ctx,
                    0) == 0 && derived) {
                *cached_va_frames = derived;
                *cached_qsv_frames_key = key;
            } else {
                av_buffer_unref(&derived);
            }
        }
        if (*cached_va_frames) {
            va_out->format = AV_PIX_FMT_VAAPI;
            va_out->hw_frames_ctx = av_buffer_ref(*cached_va_frames);
            if (va_out->hw_frames_ctx &&
                av_hwframe_map(va_out, qsv_frame, flags) == 0) {
                if (!writable && av_frame_copy_props(va_out, qsv_frame) < 0) {
                    av_frame_unref(va_out);
                    return -2;
                }
                return 0;
            }
            av_frame_unref(va_out);
        }
    }
    return -3;
#else
    (void)va_out;
    (void)qsv_frame;
    (void)writable;
    (void)vaapi_dev_ref;
    (void)cached_va_frames;
    (void)cached_qsv_frames_key;
    return -1;
#endif
}

int goby_pl_qsv_transfer_to_sw(
    struct AVFrame *sw_out,
    const struct AVFrame *qsv_frame
) {
    if (!sw_out || !qsv_frame) {
        return -1;
    }
    av_frame_unref(sw_out);
    if (av_hwframe_transfer_data(sw_out, qsv_frame, 0) < 0 ||
        av_frame_copy_props(sw_out, qsv_frame) < 0) {
        av_frame_unref(sw_out);
        return -2;
    }
    return 0;
}

static void goby_pl_copy_side_data_type(
    struct AVFrame *dst,
    const struct AVFrame *src,
    enum AVFrameSideDataType sd_type
) {
    if (!dst || !src || dst == src) {
        return;
    }
    av_frame_remove_side_data(dst, sd_type);
    const AVFrameSideData *sd = av_frame_get_side_data(src, sd_type);
    if (sd && sd->data && sd->size > 0) {
        AVFrameSideData *dst_sd = av_frame_new_side_data(dst, sd_type, sd->size);
        if (dst_sd && dst_sd->data) {
            memcpy(dst_sd->data, sd->data, sd->size);
        }
    }
}

void goby_pl_copy_color_props(
    struct AVFrame *dst,
    const struct AVFrame *src,
    int strip_hdr
) {
    if (!dst || !src) {
        return;
    }
    if (strip_hdr) {
        goby_pl_strip_hdr_side_data(dst);
    } else {
        av_frame_remove_side_data(dst, AV_FRAME_DATA_DOVI_RPU_BUFFER);
        av_frame_remove_side_data(dst, AV_FRAME_DATA_DOVI_METADATA);
        goby_pl_copy_side_data_type(dst, src, AV_FRAME_DATA_MASTERING_DISPLAY_METADATA);
        goby_pl_copy_side_data_type(dst, src, AV_FRAME_DATA_CONTENT_LIGHT_LEVEL);
    }
    dst->color_primaries = src->color_primaries;
    dst->color_trc = src->color_trc;
    dst->colorspace = src->colorspace;
    dst->color_range = src->color_range;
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

int goby_pl_cuda_frame_pool_key(
    const struct AVFrame *cuda_frame,
    uint64_t *out_frames_data
) {
    if (out_frames_data) {
        *out_frames_data = 0;
    }
    if (!cuda_frame ||
        cuda_frame->format != AV_PIX_FMT_CUDA ||
        !cuda_frame->hw_frames_ctx ||
        !cuda_frame->hw_frames_ctx->data) {
        return -1;
    }
    if (out_frames_data) {
        *out_frames_data = (uint64_t)(uintptr_t)cuda_frame->hw_frames_ctx->data;
    }
    return 0;
}

struct AVBufferRef *goby_pl_cuda_derive_vulkan_frames(
    struct AVBufferRef *vk_dev_ref,
    struct AVBufferRef *cuda_frames_ref
) {
#if defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
    if (!vk_dev_ref || !cuda_frames_ref || !cuda_frames_ref->data) {
        return NULL;
    }
    AVBufferRef *vk_frames_ref = NULL;
    if (av_hwframe_ctx_create_derived(
            &vk_frames_ref,
            AV_PIX_FMT_VULKAN,
            vk_dev_ref,
            cuda_frames_ref,
            0) < 0 || !vk_frames_ref) {
        av_buffer_unref(&vk_frames_ref);
        return NULL;
    }
    return vk_frames_ref;
#else
    (void)vk_dev_ref;
    (void)cuda_frames_ref;
    return NULL;
#endif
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

/* ============================================================================
 * Stateless Frame Rendering (HDR Tone-Map / Scale / Deinterlace / Overlays)
 * ============================================================================ */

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
) {
    if (!rr || !gpu || !src || !dst) {
        return -1;
    }

    pl_tex src_tex[4] = {0};
    pl_tex dst_tex[4] = {0};
    struct pl_frame src_frame = {0};
    struct pl_frame dst_frame = {0};
    struct pl_dovi_metadata src_dovi = {0};
    struct pl_overlay_part *heap_parts[2] = {NULL, NULL};
    bool src_mapped = false;
    bool dst_mapped = false;
    bool src_borrowed = false;
    bool dst_borrowed = false;
    bool dst_recreated = false;
    bool dst_is_vaapi = false;
    bool dst_is_vulkan = (dst->format == AV_PIX_FMT_VULKAN);
    bool src_is_vaapi = (src->format == AV_PIX_FMT_VAAPI);
    bool dst_cuda_sw_upload = false;
    bool cuda_src_borrowed = false;
    bool cuda_dst_borrowed = false;
    AVFrame *drm_src = NULL;
    AVFrame *cuda_mapped_src = NULL;
    AVFrame *cuda_mapped_dst = NULL;
    /* When preserving HDR10 output (e.g. DV Profile 7 / 8.1 compatible base
     * layer), skip Dolby Vision reshaping so libplacebo treats the frame as
     * native BT.2020 PQ HDR10 instead of PL_COLOR_SYSTEM_DOLBYVISION. */
    bool map_dovi = (preserve_hdr == 0);
    int rc = 0;

    if (src->format == AV_PIX_FMT_VAAPI) {
#if defined(GOBY_PL_HAVE_VAAPI) && GOBY_PL_HAVE_VAAPI && defined(PL_HAVE_VULKAN) && PL_HAVE_VULKAN
        if (!allow_vaapi) {
            rc = -2;
            goto cleanup;
        }
        /* Prefer cached PlTexPool VA-API planes (including Dolby Vision frames,
         * which now map AV_FRAME_DATA_DOVI_METADATA directly into src_dovi).
         * Only attempt legacy DRM_PRIME mapping if explicitly requested with no
         * cached planes provided. */
        int try_dovi = (io != NULL) ? (io->try_dovi_drm_prime != 0) : 0;
        if (try_dovi && (!io || io->src_vaapi_num_planes <= 0)) {
            drm_src = av_frame_alloc();
            if (drm_src) {
                drm_src->format = AV_PIX_FMT_DRM_PRIME;
                if (av_hwframe_map(drm_src, src, AV_HWFRAME_MAP_READ) == 0 &&
                    av_frame_copy_props(drm_src, src) >= 0) {
                    struct pl_avframe_params map_src = {
                        .frame = drm_src,
                        .tex = src_tex,
                        .map_dovi = map_dovi,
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
            struct pl_dovi_metadata *dovi_dst = map_dovi ? &src_dovi : NULL;
            if (io && io->src_vaapi_num_planes > 0) {
                for (int i = 0; i < 4; i++) {
                    src_tex[i] = io->src_vaapi_planes[i];
                }
                src_borrowed = true;
                if (goby_pl_frame_from_vaapi(
                        &src_frame,
                        dovi_dst,
                        src,
                        src_tex,
                        io->src_vaapi_num_planes,
                        io->src_vaapi_swap_mask) != 0) {
                    rc = -2;
                    goto cleanup;
                }
            } else if (io && io->try_dovi_drm_prime) {
                rc = GOBY_PL_ERR_DOVI_DRM_PRIME_FALLBACK;
                goto cleanup;
            } else {
                int src_num_planes = 0;
                uint32_t src_swap_mask = 0;
                if (goby_pl_vaapi_export_import_tex(
                        gpu, src, 0, src_tex, &src_num_planes, &src_swap_mask) != 0 ||
                    goby_pl_frame_from_vaapi(
                        &src_frame,
                        dovi_dst,
                        src,
                        src_tex,
                        src_num_planes,
                        src_swap_mask) != 0) {
                    rc = -2;
                    goto cleanup;
                }
            }
        }
#else
        (void)allow_vaapi;
        (void)src_dovi;
        rc = -2;
        goto cleanup;
#endif
    } else if (src->format == AV_PIX_FMT_CUDA) {
        if (io && io->scratch_src_frame) {
            cuda_mapped_src = io->scratch_src_frame;
            cuda_src_borrowed = true;
            av_frame_unref(cuda_mapped_src);
        } else {
            cuda_mapped_src = av_frame_alloc();
            if (!cuda_mapped_src) {
                rc = -2;
                goto cleanup;
            }
        }
        if (!io || !io->cuda_src_vk_failed) {
            cuda_mapped_src->format = AV_PIX_FMT_VULKAN;
            if (io && io->cuda_src_vk_frames) {
                cuda_mapped_src->hw_frames_ctx = av_buffer_ref(io->cuda_src_vk_frames);
            }
            if (av_hwframe_map(cuda_mapped_src, src, AV_HWFRAME_MAP_READ) == 0 &&
                av_frame_copy_props(cuda_mapped_src, src) >= 0) {
                struct pl_avframe_params map_src = {
                    .frame = cuda_mapped_src,
                    .tex = src_tex,
                    .map_dovi = map_dovi,
                };
                if (pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
                    src_mapped = true;
                } else {
                    for (int i = 0; i < 4; i++) {
                        pl_tex_destroy(gpu, &src_tex[i]);
                    }
                    av_frame_unref(cuda_mapped_src);
                    if (io) {
                        io->cuda_src_vk_failed = 1;
                    }
                }
            } else {
                av_frame_unref(cuda_mapped_src);
                if (io) {
                    io->cuda_src_vk_failed = 1;
                }
            }
        }
        if (!src_mapped) {
            if (av_hwframe_transfer_data(cuda_mapped_src, src, 0) < 0 ||
                av_frame_copy_props(cuda_mapped_src, src) < 0) {
                rc = -2;
                goto cleanup;
            }
            pl_tex *sw_tex = (io && io->sw_src_tex) ? io->sw_src_tex : src_tex;
            struct pl_avframe_params map_src = {
                .frame = cuda_mapped_src,
                .tex = sw_tex,
                .map_dovi = map_dovi,
            };
            if (!pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
                rc = -2;
                goto cleanup;
            }
            src_mapped = true;
            src_borrowed = (io && io->sw_src_tex != NULL);
        }
    } else {
        bool src_is_sw =
            (src->hw_frames_ctx == NULL &&
             src->format != AV_PIX_FMT_VULKAN &&
             src->format != AV_PIX_FMT_DRM_PRIME);
        pl_tex *use_src_tex = (io && io->sw_src_tex && src_is_sw) ? io->sw_src_tex : src_tex;
        struct pl_avframe_params map_src = {
            .frame = (AVFrame *)src,
            .tex = use_src_tex,
            .map_dovi = map_dovi,
        };
        if (!pl_map_avframe_ex(gpu, &src_frame, &map_src)) {
            rc = -2;
            goto cleanup;
        }
        src_mapped = true;
        src_borrowed = (io && io->sw_src_tex != NULL && src_is_sw);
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
        if (io && io->dst_vaapi_num_planes > 0) {
            for (int i = 0; i < 4; i++) {
                dst_tex[i] = io->dst_vaapi_planes[i];
            }
            dst_borrowed = true;
            if (goby_pl_frame_from_vaapi(
                    &dst_frame,
                    NULL,
                    dst,
                    dst_tex,
                    io->dst_vaapi_num_planes,
                    io->dst_vaapi_swap_mask) != 0) {
                rc = -3;
                goto cleanup;
            }
        } else {
            int dst_num_planes = 0;
            uint32_t dst_swap_mask = 0;
            if (goby_pl_vaapi_export_import_tex(
                    gpu, dst, 1, dst_tex, &dst_num_planes, &dst_swap_mask) != 0 ||
                goby_pl_frame_from_vaapi(
                    &dst_frame,
                    NULL,
                    dst,
                    dst_tex,
                    dst_num_planes,
                    dst_swap_mask) != 0) {
                rc = -3;
                goto cleanup;
            }
        }
        dst_is_vaapi = true;
#else
        (void)allow_vaapi;
        rc = -3;
        goto cleanup;
#endif
    } else if (dst->format == AV_PIX_FMT_CUDA) {
        if (io && io->scratch_dst_frame) {
            cuda_mapped_dst = io->scratch_dst_frame;
            cuda_dst_borrowed = true;
            av_frame_unref(cuda_mapped_dst);
        } else {
            cuda_mapped_dst = av_frame_alloc();
            if (!cuda_mapped_dst) {
                rc = -3;
                goto cleanup;
            }
        }
        if (!io || !io->cuda_dst_vk_failed) {
            cuda_mapped_dst->format = AV_PIX_FMT_VULKAN;
            if (io && io->cuda_dst_vk_frames) {
                cuda_mapped_dst->hw_frames_ctx = av_buffer_ref(io->cuda_dst_vk_frames);
            }
            if (av_hwframe_map(cuda_mapped_dst, dst, AV_HWFRAME_MAP_WRITE) == 0) {
                struct pl_avframe_params map_dst = {
                    .frame = cuda_mapped_dst,
                    .tex = dst_tex,
                    .map_dovi = false,
                };
                if (pl_map_avframe_ex(gpu, &dst_frame, &map_dst)) {
                    dst_mapped = true;
                    dst_is_vulkan = true;
                } else {
                    for (int i = 0; i < 4; i++) {
                        pl_tex_destroy(gpu, &dst_tex[i]);
                    }
                    av_frame_unref(cuda_mapped_dst);
                    if (io) {
                        io->cuda_dst_vk_failed = 1;
                    }
                }
            } else {
                av_frame_unref(cuda_mapped_dst);
                if (io) {
                    io->cuda_dst_vk_failed = 1;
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
            pl_tex *sw_dst = (io && io->sw_dst_tex) ? io->sw_dst_tex : dst_tex;
            if (av_frame_get_buffer(cuda_mapped_dst, 32) < 0 ||
                !pl_frame_recreate_from_avframe(gpu, &dst_frame, sw_dst, cuda_mapped_dst)) {
                rc = -3;
                goto cleanup;
            }
            dst_recreated = true;
            dst_borrowed = (io && io->sw_dst_tex != NULL);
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
        pl_tex *sw_dst = (io && io->sw_dst_tex) ? io->sw_dst_tex : dst_tex;
        if (!pl_frame_recreate_from_avframe(gpu, &dst_frame, sw_dst, dst)) {
            rc = -3;
            goto cleanup;
        }
        dst_recreated = true;
        dst_borrowed = (io && io->sw_dst_tex != NULL);
    }

    if (preserve_hdr && !pl_color_space_is_hdr(&src_frame.color) &&
        (dst->color_trc == AVCOL_TRC_SMPTE2084 || dst->color_trc == AVCOL_TRC_ARIB_STD_B67)) {
        struct pl_frame dst_hint = {0};
        pl_frame_from_avframe(&dst_hint, dst);
        src_frame.color = dst_hint.color;
        if (src_frame.repr.sys == PL_COLOR_SYSTEM_UNKNOWN) {
            src_frame.repr.sys = dst_hint.repr.sys;
        }
        if (src_frame.repr.levels == PL_COLOR_LEVELS_UNKNOWN) {
            src_frame.repr.levels = dst_hint.repr.levels;
        }
    }

    bool src_is_hdr = pl_color_space_is_hdr(&src_frame.color) || src_frame.repr.dovi != NULL;
    bool do_tonemap = src_is_hdr && !preserve_hdr;

    if (do_tonemap) {
        dst_frame.color = pl_color_space_bt709;
        dst_frame.repr.sys = PL_COLOR_SYSTEM_BT_709;
        dst_frame.repr.levels = PL_COLOR_LEVELS_LIMITED;
    } else {
        dst_frame.color = src_frame.color;
        dst_frame.repr.sys = (src_frame.repr.sys == PL_COLOR_SYSTEM_DOLBYVISION)
            ? PL_COLOR_SYSTEM_BT_2020_NC
            : src_frame.repr.sys;
        dst_frame.repr.levels = src_frame.repr.levels;
        dst_frame.repr.dovi = NULL;
    }

    struct pl_overlay pl_overlays[2];
    struct pl_overlay_part stack_parts[2][64];
    int num_pl_overlays = 0;
    if (overlays && num_overlays > 0) {
        int limit = (num_overlays > 2) ? 2 : num_overlays;
        for (int i = 0; i < limit; i++) {
            const struct goby_pl_overlay_desc *desc = &overlays[i];
            if (!desc->tex || !desc->parts || desc->num_parts <= 0) {
                continue;
            }
            struct pl_overlay_part *parts_buf = NULL;
            if (desc->num_parts <= 64) {
                parts_buf = stack_parts[num_pl_overlays];
            } else {
                heap_parts[num_pl_overlays] = (struct pl_overlay_part *)calloc(
                    (size_t)desc->num_parts, sizeof(struct pl_overlay_part)
                );
                if (!heap_parts[num_pl_overlays]) {
                    rc = -4;
                    goto cleanup;
                }
                parts_buf = heap_parts[num_pl_overlays];
            }
            for (int j = 0; j < desc->num_parts; j++) {
                const struct goby_pl_overlay_part_desc *p = &desc->parts[j];
                memset(&parts_buf[j], 0, sizeof(parts_buf[j]));
                parts_buf[j].src = (struct pl_rect2df){
                    .x0 = p->src_x0,
                    .y0 = p->src_y0,
                    .x1 = p->src_x1,
                    .y1 = p->src_y1,
                };
                parts_buf[j].dst = (struct pl_rect2df){
                    .x0 = p->dst_x0,
                    .y0 = p->dst_y0,
                    .x1 = p->dst_x1,
                    .y1 = p->dst_y1,
                };
                parts_buf[j].color[0] = p->color[0];
                parts_buf[j].color[1] = p->color[1];
                parts_buf[j].color[2] = p->color[2];
                parts_buf[j].color[3] = p->color[3];
            }
            struct pl_overlay *ov = &pl_overlays[num_pl_overlays];
            memset(ov, 0, sizeof(*ov));
            ov->tex = desc->tex;
            ov->mode = desc->is_monochrome ? PL_OVERLAY_MONOCHROME : PL_OVERLAY_NORMAL;
            ov->repr.sys = PL_COLOR_SYSTEM_RGB;
            ov->repr.levels = PL_COLOR_LEVELS_FULL;
            ov->repr.alpha = PL_ALPHA_INDEPENDENT;
            ov->repr.bits.sample_depth = 8;
            ov->repr.bits.color_depth = 8;
            ov->color = pl_color_space_srgb;
            ov->parts = parts_buf;
            ov->num_parts = desc->num_parts;
            num_pl_overlays++;
        }
    }
    if (num_pl_overlays > 0) {
        dst_frame.overlays = pl_overlays;
        dst_frame.num_overlays = num_pl_overlays;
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
        pl_gpu_flush(gpu);
        if (sync_gpu || !dst_borrowed) {
            goby_pl_tex_poll_planes(gpu, dst_tex, dst_frame.num_planes);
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
            /* HDR10 preservation drops DV RPU/metadata so downstream encoders
             * emit clean HDR10 (BT.2020 PQ + MDCV/CLL) without stale DV RPU. */
            av_frame_remove_side_data(dst, AV_FRAME_DATA_DOVI_RPU_BUFFER);
            av_frame_remove_side_data(dst, AV_FRAME_DATA_DOVI_METADATA);
            pl_avframe_set_color(dst, dst_frame.color);
            pl_avframe_set_repr(dst, dst_frame.repr);
            goby_pl_copy_side_data_type(dst, src, AV_FRAME_DATA_MASTERING_DISPLAY_METADATA);
            goby_pl_copy_side_data_type(dst, src, AV_FRAME_DATA_CONTENT_LIGHT_LEVEL);
        } else {
            dst->color_primaries = src->color_primaries;
            dst->color_trc = src->color_trc;
            dst->colorspace = src->colorspace;
            dst->color_range = src->color_range;
        }
    } else {
        rc = -4;
    }

cleanup:
    for (int i = 0; i < 2; i++) {
        free(heap_parts[i]);
    }
    if (dst_mapped) {
        pl_unmap_avframe(gpu, &dst_frame);
    }
    if (src_mapped) {
        pl_unmap_avframe(gpu, &src_frame);
    }
    if (rc == 0 && dst_is_vulkan) {
        pl_gpu_flush(gpu);
        if (sync_gpu) {
            pl_gpu_finish(gpu);
        } else if (src_is_vaapi) {
            if (!src_mapped) {
                goby_pl_tex_poll_planes(gpu, src_tex, src_frame.num_planes);
            } else {
                pl_gpu_finish(gpu);
            }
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
        if (cuda_dst_borrowed) {
            av_frame_unref(cuda_mapped_dst);
        } else {
            av_frame_free(&cuda_mapped_dst);
        }
    }
    if (cuda_mapped_src) {
        if (cuda_src_borrowed) {
            av_frame_unref(cuda_mapped_src);
        } else {
            av_frame_free(&cuda_mapped_src);
        }
    }
    if (drm_src) {
        av_frame_free(&drm_src);
    }
    return rc;
}

/* ============================================================================
 * Startup Non-Blank Luma Sanity Check
 * ============================================================================ */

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
