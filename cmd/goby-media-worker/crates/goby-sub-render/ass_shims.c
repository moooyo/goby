#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <libavutil/frame.h>
#include <libavutil/pixfmt.h>

#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
#include <ass/ass.h>
#endif

#include "ass_shims.h"

int goby_ass_has_libass(void) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    return 1;
#else
    return 0;
#endif
}

#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
static void goby_ass_silent_msg_cb(int level, const char *fmt, va_list args, void *data) {
    (void)level;
    (void)fmt;
    (void)args;
    (void)data;
}

struct goby_ass_ctx {
    ASS_Library *lib;
    ASS_Renderer *renderer;
    ASS_Track *track;
    int frame_w;
    int frame_h;
    int has_rendered;
    struct goby_ass_glyph_rect *rects;
    int num_rects;
    int cap_rects;
};

static struct goby_ass_ctx *goby_ass_init_common(
    const char *fonts_dir,
    int frame_w,
    int frame_h
) {
    if (frame_w <= 0 || frame_h <= 0) {
        return NULL;
    }
    struct goby_ass_ctx *c = (struct goby_ass_ctx *)calloc(1, sizeof(struct goby_ass_ctx));
    if (!c) {
        return NULL;
    }
    c->lib = ass_library_init();
    if (!c->lib) {
        free(c);
        return NULL;
    }
    ass_set_message_cb(c->lib, goby_ass_silent_msg_cb, NULL);
    ass_set_extract_fonts(c->lib, 1);
    if (fonts_dir && fonts_dir[0] != '\0') {
        ass_set_fonts_dir(c->lib, fonts_dir);
    }
    c->renderer = ass_renderer_init(c->lib);
    if (!c->renderer) {
        ass_library_done(c->lib);
        free(c);
        return NULL;
    }
    ass_set_frame_size(c->renderer, frame_w, frame_h);
    ass_set_storage_size(c->renderer, frame_w, frame_h);
    ass_set_fonts(c->renderer, NULL, "sans-serif", ASS_FONTPROVIDER_AUTODETECT, NULL, 1);
    c->frame_w = frame_w;
    c->frame_h = frame_h;
    return c;
}
#endif

struct goby_ass_ctx *goby_ass_create_from_file(
    const char *sub_path,
    const char *fonts_dir,
    int frame_w,
    int frame_h
) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    if (!sub_path || sub_path[0] == '\0') {
        return NULL;
    }
    struct goby_ass_ctx *c = goby_ass_init_common(fonts_dir, frame_w, frame_h);
    if (!c) {
        return NULL;
    }
    c->track = ass_read_file(c->lib, (char *)sub_path, NULL);
    if (!c->track) {
        goby_ass_destroy(&c);
        return NULL;
    }
    return c;
#else
    (void)sub_path;
    (void)fonts_dir;
    (void)frame_w;
    (void)frame_h;
    return NULL;
#endif
}

struct goby_ass_ctx *goby_ass_create_from_memory(
    const uint8_t *data,
    size_t len,
    const char *fonts_dir,
    int frame_w,
    int frame_h
) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    if (!data || len == 0) {
        return NULL;
    }
    struct goby_ass_ctx *c = goby_ass_init_common(fonts_dir, frame_w, frame_h);
    if (!c) {
        return NULL;
    }
    c->track = ass_read_memory(c->lib, (char *)data, len, NULL);
    if (!c->track) {
        goby_ass_destroy(&c);
        return NULL;
    }
    return c;
#else
    (void)data;
    (void)len;
    (void)fonts_dir;
    (void)frame_w;
    (void)frame_h;
    return NULL;
#endif
}

void goby_ass_destroy(struct goby_ass_ctx **ctx) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    if (!ctx || !*ctx) {
        return;
    }
    struct goby_ass_ctx *c = *ctx;
    free(c->rects);
    if (c->track) {
        ass_free_track(c->track);
    }
    if (c->renderer) {
        ass_renderer_done(c->renderer);
    }
    if (c->lib) {
        ass_library_done(c->lib);
    }
    free(c);
    *ctx = NULL;
#else
    (void)ctx;
#endif
}

int goby_ass_render_glyphs(
    struct goby_ass_ctx *ctx,
    int64_t frame_ms,
    int dst_w,
    int dst_h,
    const struct goby_ass_glyph_rect **out_rects,
    int *out_count
) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    if (out_rects) *out_rects = NULL;
    if (out_count) *out_count = 0;
    if (!ctx || !ctx->renderer || !ctx->track || dst_w <= 0 || dst_h <= 0) {
        return -1;
    }
    int size_changed = 0;
    if (ctx->frame_w != dst_w || ctx->frame_h != dst_h) {
        ass_set_frame_size(ctx->renderer, dst_w, dst_h);
        ass_set_storage_size(ctx->renderer, dst_w, dst_h);
        ctx->frame_w = dst_w;
        ctx->frame_h = dst_h;
        ctx->has_rendered = 0;
        size_changed = 1;
    }

    int detect_change = 0;
    ASS_Image *head = ass_render_frame(ctx->renderer, ctx->track, (long long)frame_ms, &detect_change);
    if (!head) {
        ctx->num_rects = 0;
        ctx->has_rendered = 1;
        return 0;
    }
    if (!size_changed && detect_change == 0 && ctx->has_rendered && ctx->num_rects > 0) {
        if (out_rects) *out_rects = ctx->rects;
        if (out_count) *out_count = ctx->num_rects;
        return 1;
    }

    int count = 0;
    for (ASS_Image *img = head; img != NULL; img = img->next) {
        if (img->w > 0 && img->h > 0 && img->bitmap) {
            count++;
        }
    }
    if (count == 0) {
        ctx->num_rects = 0;
        ctx->has_rendered = 1;
        return 0;
    }
    if (count > ctx->cap_rects) {
        struct goby_ass_glyph_rect *nr = (struct goby_ass_glyph_rect *)realloc(
            ctx->rects, (size_t)count * sizeof(struct goby_ass_glyph_rect)
        );
        if (!nr) {
            return -2;
        }
        ctx->rects = nr;
        ctx->cap_rects = count;
    }

    int idx = 0;
    for (ASS_Image *img = head; img != NULL; img = img->next) {
        if (img->w <= 0 || img->h <= 0 || !img->bitmap) {
            continue;
        }
        ctx->rects[idx].dst_x = img->dst_x;
        ctx->rects[idx].dst_y = img->dst_y;
        ctx->rects[idx].w = img->w;
        ctx->rects[idx].h = img->h;
        ctx->rects[idx].stride = img->stride;
        ctx->rects[idx].color_rgba = img->color;
        ctx->rects[idx].bitmap = img->bitmap;
        idx++;
    }
    ctx->num_rects = idx;
    ctx->has_rendered = 1;
    if (out_rects) *out_rects = ctx->rects;
    if (out_count) *out_count = ctx->num_rects;
    return 2;
#else
    (void)ctx;
    (void)frame_ms;
    (void)dst_w;
    (void)dst_h;
    (void)out_rects;
    (void)out_count;
    return -1;
#endif
}

int goby_ass_render_cpu_frame(
    struct goby_ass_ctx *ctx,
    int64_t frame_ms,
    struct AVFrame *yuv_frame
) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    if (!ctx || !ctx->renderer || !ctx->track || !yuv_frame) {
        return -1;
    }
    int dst_w = yuv_frame->width;
    int dst_h = yuv_frame->height;
    if (dst_w <= 0 || dst_h <= 0) {
        return -1;
    }
    if (ctx->frame_w != dst_w || ctx->frame_h != dst_h) {
        ass_set_frame_size(ctx->renderer, dst_w, dst_h);
        ass_set_storage_size(ctx->renderer, dst_w, dst_h);
        ctx->frame_w = dst_w;
        ctx->frame_h = dst_h;
        ctx->has_rendered = 0;
    }

    ASS_Image *head = ass_render_frame(ctx->renderer, ctx->track, (long long)frame_ms, NULL);
    if (!head) {
        return 0;
    }

    int mk_rc = av_frame_make_writable(yuv_frame);
    if (mk_rc < 0) {
        return mk_rc;
    }

    enum AVPixelFormat fmt = (enum AVPixelFormat)yuv_frame->format;
    if (fmt != AV_PIX_FMT_YUV420P && fmt != AV_PIX_FMT_NV12
        && fmt != AV_PIX_FMT_YUV420P10LE && fmt != AV_PIX_FMT_P010LE) {
        return -2;
    }

    for (ASS_Image *img = head; img != NULL; img = img->next) {
        if (img->w <= 0 || img->h <= 0 || !img->bitmap) {
            continue;
        }
        uint32_t inv_a = 255u - (img->color & 0xFFu);
        if (inv_a == 0u) {
            continue;
        }
        int r = (int)((img->color >> 24) & 0xFFu);
        int g = (int)((img->color >> 16) & 0xFFu);
        int b = (int)((img->color >> 8) & 0xFFu);

        /* BT.709 limited-range YUV (8-bit). */
        int y8 = 16 + ((47 * r + 157 * g + 16 * b + 128) >> 8);
        int u8 = 128 + ((-26 * r - 87 * g + 112 * b + 128) >> 8);
        int v8 = 128 + ((112 * r - 102 * g - 10 * b + 128) >> 8);
        if (y8 < 16) y8 = 16; else if (y8 > 235) y8 = 235;
        if (u8 < 16) u8 = 16; else if (u8 > 240) u8 = 240;
        if (v8 < 16) v8 = 16; else if (v8 > 240) v8 = 240;

        int x0 = img->dst_x < 0 ? 0 : img->dst_x;
        int y0 = img->dst_y < 0 ? 0 : img->dst_y;
        int x1 = img->dst_x + img->w;
        int y1 = img->dst_y + img->h;
        if (x1 > dst_w) x1 = dst_w;
        if (y1 > dst_h) y1 = dst_h;
        if (x0 >= x1 || y0 >= y1) {
            continue;
        }

        int src_x0 = x0 - img->dst_x;
        int src_y0 = y0 - img->dst_y;
        int stride = img->stride;

        if (fmt == AV_PIX_FMT_YUV420P || fmt == AV_PIX_FMT_NV12) {
            uint8_t *y_plane = yuv_frame->data[0];
            int y_ls = yuv_frame->linesize[0];
            uint8_t *u_plane = yuv_frame->data[1];
            int u_ls = yuv_frame->linesize[1];
            uint8_t *v_plane = yuv_frame->data[2];
            int v_ls = yuv_frame->linesize[2];

            for (int dy = y0; dy < y1; dy++) {
                const uint8_t *srow = img->bitmap + (size_t)(src_y0 + (dy - y0)) * (size_t)stride;
                uint8_t *yrow = y_plane + (size_t)dy * (size_t)y_ls;
                for (int dx = x0; dx < x1; dx++) {
                    uint32_t cov = srow[src_x0 + (dx - x0)];
                    if (cov == 0u) {
                        continue;
                    }
                    uint32_t a = (cov * inv_a + 127u) / 255u;
                    if (a == 0u) {
                        continue;
                    }
                    uint32_t cur_y = yrow[dx];
                    yrow[dx] = (uint8_t)((cur_y * (255u - a) + (uint32_t)y8 * a + 127u) / 255u);
                    if (((dx & 1) == 0) && ((dy & 1) == 0)) {
                        int cx = dx >> 1;
                        int cy = dy >> 1;
                        if (fmt == AV_PIX_FMT_YUV420P) {
                            uint8_t *up = u_plane + (size_t)cy * (size_t)u_ls + cx;
                            uint8_t *vp = v_plane + (size_t)cy * (size_t)v_ls + cx;
                            *up = (uint8_t)(((*up) * (255u - a) + (uint32_t)u8 * a + 127u) / 255u);
                            *vp = (uint8_t)(((*vp) * (255u - a) + (uint32_t)v8 * a + 127u) / 255u);
                        } else {
                            uint8_t *uvp = u_plane + (size_t)cy * (size_t)u_ls + (cx * 2);
                            uvp[0] = (uint8_t)((uvp[0] * (255u - a) + (uint32_t)u8 * a + 127u) / 255u);
                            uvp[1] = (uint8_t)((uvp[1] * (255u - a) + (uint32_t)v8 * a + 127u) / 255u);
                        }
                    }
                }
            }
        } else {
            uint32_t y10 = (uint32_t)(y8 << 2);
            uint32_t u10 = (uint32_t)(u8 << 2);
            uint32_t v10 = (uint32_t)(v8 << 2);
            uint32_t shift = (fmt == AV_PIX_FMT_P010LE) ? 6u : 0u;

            uint8_t *y_plane = yuv_frame->data[0];
            int y_ls = yuv_frame->linesize[0];
            uint8_t *u_plane = yuv_frame->data[1];
            int u_ls = yuv_frame->linesize[1];
            uint8_t *v_plane = yuv_frame->data[2];
            int v_ls = yuv_frame->linesize[2];

            for (int dy = y0; dy < y1; dy++) {
                const uint8_t *srow = img->bitmap + (size_t)(src_y0 + (dy - y0)) * (size_t)stride;
                uint16_t *yrow = (uint16_t *)(void *)(y_plane + (size_t)dy * (size_t)y_ls);
                for (int dx = x0; dx < x1; dx++) {
                    uint32_t cov = srow[src_x0 + (dx - x0)];
                    if (cov == 0u) {
                        continue;
                    }
                    uint32_t a = (cov * inv_a + 127u) / 255u;
                    if (a == 0u) {
                        continue;
                    }
                    uint32_t cur_y = ((uint32_t)yrow[dx]) >> shift;
                    uint32_t out_y = (cur_y * (255u - a) + y10 * a + 127u) / 255u;
                    yrow[dx] = (uint16_t)(out_y << shift);
                    if (((dx & 1) == 0) && ((dy & 1) == 0)) {
                        int cx = dx >> 1;
                        int cy = dy >> 1;
                        if (fmt == AV_PIX_FMT_YUV420P10LE) {
                            uint16_t *up = (uint16_t *)(void *)(u_plane + (size_t)cy * (size_t)u_ls) + cx;
                            uint16_t *vp = (uint16_t *)(void *)(v_plane + (size_t)cy * (size_t)v_ls) + cx;
                            *up = (uint16_t)(((*up) * (255u - a) + u10 * a + 127u) / 255u);
                            *vp = (uint16_t)(((*vp) * (255u - a) + v10 * a + 127u) / 255u);
                        } else {
                            uint16_t *uvp = (uint16_t *)(void *)(u_plane + (size_t)cy * (size_t)u_ls) + (cx * 2);
                            uint32_t cur_u = ((uint32_t)uvp[0]) >> 6u;
                            uint32_t cur_v = ((uint32_t)uvp[1]) >> 6u;
                            uvp[0] = (uint16_t)(((cur_u * (255u - a) + u10 * a + 127u) / 255u) << 6u);
                            uvp[1] = (uint16_t)(((cur_v * (255u - a) + v10 * a + 127u) / 255u) << 6u);
                        }
                    }
                }
            }
        }
    }
    return 0;
#else
    (void)ctx;
    (void)frame_ms;
    (void)yuv_frame;
    return -1;
#endif
}
