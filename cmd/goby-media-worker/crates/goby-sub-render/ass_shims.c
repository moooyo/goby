#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
#include <pthread.h>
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

enum goby_ass_bom_state {
    GOBY_ASS_BOM_0 = 0,
    GOBY_ASS_BOM_EF,
    GOBY_ASS_BOM_EF_BB,
    GOBY_ASS_BOM_FF,
    GOBY_ASS_BOM_FE,
    GOBY_ASS_BOM_DONE
};

enum goby_ass_line_state {
    GOBY_ASS_LINE_START = 0,
    GOBY_ASS_LINE_MATCH,
    GOBY_ASS_LINE_MATCHED_TRAIL,
    GOBY_ASS_LINE_SKIP
};

struct goby_ass_font_scan {
    enum goby_ass_bom_state bom_state;
    enum goby_ass_line_state line_state;
    size_t match_pos;
    int found;
};

static inline uint8_t goby_ass_ascii_lower(uint8_t b) {
    return (b >= (uint8_t)'A' && b <= (uint8_t)'Z') ? (uint8_t)(b + ('a' - 'A')) : b;
}

static inline int goby_ass_is_hspace(uint8_t b) {
    return b == (uint8_t)' ' || b == (uint8_t)'\t' || b == (uint8_t)'\v' || b == (uint8_t)'\f';
}

static void goby_ass_font_scan_init(struct goby_ass_font_scan *s) {
    s->bom_state = GOBY_ASS_BOM_0;
    s->line_state = GOBY_ASS_LINE_START;
    s->match_pos = 0;
    s->found = 0;
}

static int goby_ass_font_scan_feed(
    struct goby_ass_font_scan *s,
    const uint8_t *buf,
    size_t len
) {
    static const uint8_t target[7] = { '[', 'f', 'o', 'n', 't', 's', ']' };

    if (s->found) {
        return 1;
    }

    for (size_t i = 0; i < len; i++) {
        uint8_t b = buf[i];

        if (s->bom_state != GOBY_ASS_BOM_DONE) {
            switch (s->bom_state) {
            case GOBY_ASS_BOM_0:
                if (b == 0xEFu) {
                    s->bom_state = GOBY_ASS_BOM_EF;
                    continue;
                }
                if (b == 0xFFu) {
                    s->bom_state = GOBY_ASS_BOM_FF;
                    continue;
                }
                if (b == 0xFEu) {
                    s->bom_state = GOBY_ASS_BOM_FE;
                    continue;
                }
                if (b == 0x00u) {
                    /* Leading NUL indicates UTF-16BE / UTF-32BE or binary input; fail safe. */
                    s->found = 1;
                    return 1;
                }
                s->bom_state = GOBY_ASS_BOM_DONE;
                break;
            case GOBY_ASS_BOM_EF:
                if (b == 0xBBu) {
                    s->bom_state = GOBY_ASS_BOM_EF_BB;
                } else {
                    s->bom_state = GOBY_ASS_BOM_DONE;
                    s->line_state = (b == (uint8_t)'\r' || b == (uint8_t)'\n')
                        ? GOBY_ASS_LINE_START
                        : GOBY_ASS_LINE_SKIP;
                }
                continue;
            case GOBY_ASS_BOM_EF_BB:
                s->bom_state = GOBY_ASS_BOM_DONE;
                if (b == 0xBFu || b == (uint8_t)'\r' || b == (uint8_t)'\n') {
                    /* Valid UTF-8 BOM consumed, or newline after partial sequence. */
                    s->line_state = GOBY_ASS_LINE_START;
                } else {
                    s->line_state = GOBY_ASS_LINE_SKIP;
                }
                continue;
            case GOBY_ASS_BOM_FF:
                if (b == 0xFEu) {
                    /* UTF-16LE / UTF-32LE BOM; fail safe so libass can recode and extract fonts. */
                    s->found = 1;
                    return 1;
                }
                s->bom_state = GOBY_ASS_BOM_DONE;
                s->line_state = (b == (uint8_t)'\r' || b == (uint8_t)'\n')
                    ? GOBY_ASS_LINE_START
                    : GOBY_ASS_LINE_SKIP;
                continue;
            case GOBY_ASS_BOM_FE:
                if (b == 0xFFu) {
                    /* UTF-16BE BOM; fail safe so libass can recode and extract fonts. */
                    s->found = 1;
                    return 1;
                }
                s->bom_state = GOBY_ASS_BOM_DONE;
                s->line_state = (b == (uint8_t)'\r' || b == (uint8_t)'\n')
                    ? GOBY_ASS_LINE_START
                    : GOBY_ASS_LINE_SKIP;
                continue;
            case GOBY_ASS_BOM_DONE:
                break;
            }
        }

        switch (s->line_state) {
        case GOBY_ASS_LINE_START:
            if (b == (uint8_t)'\r' || b == (uint8_t)'\n' || goby_ass_is_hspace(b)) {
                break;
            }
            if (b == target[0]) {
                s->line_state = GOBY_ASS_LINE_MATCH;
                s->match_pos = 1;
            } else {
                s->line_state = GOBY_ASS_LINE_SKIP;
            }
            break;
        case GOBY_ASS_LINE_MATCH:
            if (b == (uint8_t)'\r' || b == (uint8_t)'\n') {
                s->line_state = GOBY_ASS_LINE_START;
            } else if (goby_ass_ascii_lower(b) == target[s->match_pos]) {
                s->match_pos++;
                if (s->match_pos == sizeof(target)) {
                    s->line_state = GOBY_ASS_LINE_MATCHED_TRAIL;
                }
            } else {
                s->line_state = GOBY_ASS_LINE_SKIP;
            }
            break;
        case GOBY_ASS_LINE_MATCHED_TRAIL:
            if (b == (uint8_t)'\r' || b == (uint8_t)'\n') {
                s->found = 1;
                return 1;
            }
            if (!goby_ass_is_hspace(b)) {
                s->line_state = GOBY_ASS_LINE_SKIP;
            }
            break;
        case GOBY_ASS_LINE_SKIP:
            if (b == (uint8_t)'\r' || b == (uint8_t)'\n') {
                s->line_state = GOBY_ASS_LINE_START;
            }
            break;
        }
    }

    return 0;
}

static int goby_ass_font_scan_finish(const struct goby_ass_font_scan *s) {
    return (s->found || s->line_state == GOBY_ASS_LINE_MATCHED_TRAIL) ? 1 : 0;
}

int goby_ass_buf_has_embedded_fonts(const char *data, size_t len) {
    if (!data || len == 0) {
        return 0;
    }
    struct goby_ass_font_scan scan;
    goby_ass_font_scan_init(&scan);
    if (goby_ass_font_scan_feed(&scan, (const uint8_t *)data, len)) {
        return 1;
    }
    return goby_ass_font_scan_finish(&scan);
}

int goby_ass_file_has_embedded_fonts(const char *sub_path) {
    if (!sub_path || sub_path[0] == '\0') {
        return 1;
    }
    FILE *fp = fopen(sub_path, "rb");
    if (!fp) {
        return 1;
    }
    struct goby_ass_font_scan scan;
    goby_ass_font_scan_init(&scan);
    uint8_t buf[8192];
    for (;;) {
        size_t n = fread(buf, 1, sizeof(buf), fp);
        if (n > 0) {
            if (goby_ass_font_scan_feed(&scan, buf, n)) {
                fclose(fp);
                return 1;
            }
        }
        if (n < sizeof(buf)) {
            if (ferror(fp)) {
                fclose(fp);
                return 1;
            }
            break;
        }
    }
    fclose(fp);
    return goby_ass_font_scan_finish(&scan);
}

#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
static void goby_ass_silent_msg_cb(int level, const char *fmt, va_list args, void *data) {
    (void)level;
    (void)fmt;
    (void)args;
    (void)data;
}

#define GOBY_ASS_WARM_SLOTS 2

struct goby_ass_warm_slot {
    ASS_Library *lib;
    ASS_Renderer *renderer;
    char *fonts_dir;
    uint64_t lru_seq;
};

static pthread_mutex_t goby_ass_cache_mu = PTHREAD_MUTEX_INITIALIZER;
static struct goby_ass_warm_slot goby_ass_warm_slots[GOBY_ASS_WARM_SLOTS];
static uint64_t goby_ass_warm_hits = 0;
static uint64_t goby_ass_warm_lru_clock = 0;

static char *goby_ass_strdup(const char *s) {
    if (!s) {
        s = "";
    }
    size_t len = strlen(s);
    char *copy = (char *)malloc(len + 1);
    if (!copy) {
        return NULL;
    }
    memcpy(copy, s, len + 1);
    return copy;
}

static int goby_ass_checkout_warm(
    const char *norm_dir,
    ASS_Library **out_lib,
    ASS_Renderer **out_renderer
) {
    pthread_mutex_lock(&goby_ass_cache_mu);
    int best = -1;
    for (int i = 0; i < GOBY_ASS_WARM_SLOTS; i++) {
        struct goby_ass_warm_slot *slot = &goby_ass_warm_slots[i];
        if (slot->lib && slot->renderer && slot->fonts_dir &&
            strcmp(slot->fonts_dir, norm_dir) == 0) {
            if (best < 0 || slot->lru_seq > goby_ass_warm_slots[best].lru_seq) {
                best = i;
            }
        }
    }
    if (best >= 0) {
        struct goby_ass_warm_slot *slot = &goby_ass_warm_slots[best];
        *out_lib = slot->lib;
        *out_renderer = slot->renderer;
        free(slot->fonts_dir);
        slot->lib = NULL;
        slot->renderer = NULL;
        slot->fonts_dir = NULL;
        slot->lru_seq = 0;
        goby_ass_warm_hits++;
        pthread_mutex_unlock(&goby_ass_cache_mu);
        return 1;
    }
    pthread_mutex_unlock(&goby_ass_cache_mu);
    return 0;
}

/*
 * Returns ownership of a poolable (lib, renderer, fonts_dir) tuple to the
 * 2-slot LRU warm cache. Pooled libraries are strictly created with
 * ass_set_extract_fonts(lib, 0), so lib->fontdata remains permanently empty
 * and ass_clear_fonts() is never called while renderer is alive.
 * When all slots are occupied, evicts the least-recently-used slot and tears
 * it down outside the mutex in strict renderer -> library -> fonts_dir order.
 * Returns 1 if cached (caller must NOT free the incoming tuple), or 0 on
 * invalid NULL arguments.
 */
static int goby_ass_return_warm(
    ASS_Library *lib,
    ASS_Renderer *renderer,
    char *fonts_dir
) {
    if (!lib || !renderer || !fonts_dir) {
        return 0;
    }

    ASS_Library *evict_lib = NULL;
    ASS_Renderer *evict_renderer = NULL;
    char *evict_dir = NULL;

    pthread_mutex_lock(&goby_ass_cache_mu);
    int target = -1;
    for (int i = 0; i < GOBY_ASS_WARM_SLOTS; i++) {
        if (!goby_ass_warm_slots[i].lib) {
            target = i;
            break;
        }
    }
    if (target < 0) {
        target = 0;
        for (int i = 1; i < GOBY_ASS_WARM_SLOTS; i++) {
            if (goby_ass_warm_slots[i].lru_seq < goby_ass_warm_slots[target].lru_seq) {
                target = i;
            }
        }
        evict_lib = goby_ass_warm_slots[target].lib;
        evict_renderer = goby_ass_warm_slots[target].renderer;
        evict_dir = goby_ass_warm_slots[target].fonts_dir;
    }
    goby_ass_warm_slots[target].lib = lib;
    goby_ass_warm_slots[target].renderer = renderer;
    goby_ass_warm_slots[target].fonts_dir = fonts_dir;
    goby_ass_warm_slots[target].lru_seq = ++goby_ass_warm_lru_clock;
    pthread_mutex_unlock(&goby_ass_cache_mu);

    if (evict_renderer) {
        ass_renderer_done(evict_renderer);
    }
    if (evict_lib) {
        ass_library_done(evict_lib);
    }
    free(evict_dir);
    return 1;
}

struct goby_ass_ctx {
    ASS_Library *lib;
    ASS_Renderer *renderer;
    ASS_Track *track;
    char *fonts_dir;
    int frame_w;
    int frame_h;
    int has_rendered;
    int poolable;
    struct goby_ass_glyph_rect *rects;
    int num_rects;
    int cap_rects;
};

static struct goby_ass_ctx *goby_ass_init_common(
    const char *fonts_dir,
    int frame_w,
    int frame_h,
    int extract_fonts
) {
    if (frame_w <= 0 || frame_h <= 0) {
        return NULL;
    }
    struct goby_ass_ctx *c = (struct goby_ass_ctx *)calloc(1, sizeof(struct goby_ass_ctx));
    if (!c) {
        return NULL;
    }
    const char *norm_dir = (fonts_dir && fonts_dir[0] != '\0') ? fonts_dir : "";
    c->fonts_dir = goby_ass_strdup(norm_dir);
    if (!c->fonts_dir) {
        free(c);
        return NULL;
    }
    c->poolable = extract_fonts ? 0 : 1;

    if (c->poolable && goby_ass_checkout_warm(norm_dir, &c->lib, &c->renderer)) {
        ass_set_frame_size(c->renderer, frame_w, frame_h);
        ass_set_storage_size(c->renderer, frame_w, frame_h);
        c->frame_w = frame_w;
        c->frame_h = frame_h;
        return c;
    }

    c->lib = ass_library_init();
    if (!c->lib) {
        free(c->fonts_dir);
        free(c);
        return NULL;
    }
    ass_set_message_cb(c->lib, goby_ass_silent_msg_cb, NULL);
    ass_set_extract_fonts(c->lib, extract_fonts ? 1 : 0);
    if (norm_dir[0] != '\0') {
        ass_set_fonts_dir(c->lib, norm_dir);
    }
    c->renderer = ass_renderer_init(c->lib);
    if (!c->renderer) {
        ass_library_done(c->lib);
        free(c->fonts_dir);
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

uint64_t goby_ass_warm_cache_hits(void) {
#if defined(GOBY_SUB_HAVE_LIBASS) && GOBY_SUB_HAVE_LIBASS
    pthread_mutex_lock(&goby_ass_cache_mu);
    uint64_t hits = goby_ass_warm_hits;
    pthread_mutex_unlock(&goby_ass_cache_mu);
    return hits;
#else
    return 0;
#endif
}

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
    int has_embedded_fonts = goby_ass_file_has_embedded_fonts(sub_path);
    struct goby_ass_ctx *c = goby_ass_init_common(
        fonts_dir, frame_w, frame_h, has_embedded_fonts
    );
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
    int has_embedded_fonts = goby_ass_buf_has_embedded_fonts((const char *)data, len);
    struct goby_ass_ctx *c = goby_ass_init_common(
        fonts_dir, frame_w, frame_h, has_embedded_fonts
    );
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
        c->track = NULL;
    }
    if (!c->poolable || !goby_ass_return_warm(c->lib, c->renderer, c->fonts_dir)) {
        /* Tear down strictly in order: track -> renderer -> library so FreeType
         * FT_Face handles inside renderer are freed before lib->fontdata. */
        if (c->renderer) {
            ass_renderer_done(c->renderer);
        }
        if (c->lib) {
            ass_library_done(c->lib);
        }
        free(c->fonts_dir);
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
