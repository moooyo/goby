#ifndef GOBY_ASS_SHIMS_H
#define GOBY_ASS_SHIMS_H

#include <stddef.h>
#include <stdint.h>

struct AVFrame;
struct goby_ass_ctx;

struct goby_ass_glyph_rect {
    int dst_x;
    int dst_y;
    int w;
    int h;
    int stride;
    uint32_t color_rgba;
    const uint8_t *bitmap;
};

int goby_ass_has_libass(void);

struct goby_ass_ctx *goby_ass_create_from_file(
    const char *sub_path,
    const char *fonts_dir,
    int frame_w,
    int frame_h
);

struct goby_ass_ctx *goby_ass_create_from_memory(
    const uint8_t *data,
    size_t len,
    const char *fonts_dir,
    int frame_w,
    int frame_h
);

void goby_ass_destroy(struct goby_ass_ctx **ctx);

/*
 * Rasterizes ASS glyphs at frame_ms for canvas (dst_w, dst_h).
 * Return value:
 *   0  -> no active glyphs
 *   1  -> unchanged from previous render at the same canvas size
 *   2  -> updated glyphs written to (*out_rects, *out_count), valid until next render/destroy
 *  <0  -> error
 */
int goby_ass_render_glyphs(
    struct goby_ass_ctx *ctx,
    int64_t frame_ms,
    int dst_w,
    int dst_h,
    const struct goby_ass_glyph_rect **out_rects,
    int *out_count
);

int goby_ass_render_cpu_frame(
    struct goby_ass_ctx *ctx,
    int64_t frame_ms,
    struct AVFrame *yuv_frame
);

#endif
