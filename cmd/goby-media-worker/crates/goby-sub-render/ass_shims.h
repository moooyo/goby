#ifndef GOBY_ASS_SHIMS_H
#define GOBY_ASS_SHIMS_H

#include <stddef.h>
#include <stdint.h>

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

/*
 * Returns the cumulative number of process-wide warm (ASS_Library, ASS_Renderer)
 * cache checkouts that bypassed Fontconfig re-scanning.
 */
uint64_t goby_ass_warm_cache_hits(void);

/*
 * Scans an in-memory ASS/SSA buffer line-by-line (skipping an optional UTF-8
 * BOM and leading ASCII whitespace) for a case-insensitive `[Fonts]` section
 * header. Returns 1 if an embedded fonts section (or non-UTF-8 Unicode BOM) is
 * detected, or 0 otherwise.
 */
int goby_ass_buf_has_embedded_fonts(const char *data, size_t len);

/*
 * Scans an ASS/SSA file on disk for an embedded `[Fonts]` section header.
 * Returns 1 if an embedded fonts section is detected or if the file cannot be
 * opened/read cleanly (conservative fallback), or 0 otherwise.
 */
int goby_ass_file_has_embedded_fonts(const char *sub_path);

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

#endif
