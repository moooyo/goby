#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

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
    int was_unchanged = (!size_changed && detect_change == 0 && ctx->has_rendered && ctx->num_rects > 0);
    ctx->num_rects = idx;
    ctx->has_rendered = 1;
    if (out_rects) *out_rects = ctx->rects;
    if (out_count) *out_count = ctx->num_rects;
    return was_unchanged ? 1 : 2;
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
