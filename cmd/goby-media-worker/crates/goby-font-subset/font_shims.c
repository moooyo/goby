#include <stdlib.h>
#include <string.h>
#include <stdint.h>

#include <harfbuzz/hb.h>
#include <harfbuzz/hb-subset.h>

/*
 * Subsets a single SFNT face (from TTF, OTF, or TTC input bytes) to the given
 * Unicode codepoints using HarfBuzz's production hb_subset engine.
 *
 * Preserves all language IDs in the `name` table (essential so libass/JASSUB
 * can still match localized CJK font family names like "方正兰亭黑_GBK"),
 * preserves OpenType layout features (vert/vrt2/locl/kern/liga), and retains
 * the .notdef outline.
 *
 * Returns 0 on success and populates *out_data (malloc-owned, release with
 * goby_font_free), *out_len, and *out_face_count. Returns non-zero on error.
 */
int goby_hb_subset_font(const uint8_t *in_data,
                        size_t in_len,
                        uint32_t face_index,
                        const uint32_t *codepoints,
                        size_t num_codepoints,
                        uint8_t **out_data,
                        size_t *out_len,
                        uint32_t *out_face_count) {
    if (!in_data || in_len == 0 || !out_data || !out_len) {
        return -1;
    }
    *out_data = NULL;
    *out_len = 0;
    if (out_face_count) {
        *out_face_count = 0;
    }

    if (in_len > (size_t)0x7fffffffU) {
        return -2;
    }

    hb_blob_t *blob = hb_blob_create((const char *)in_data,
                                     (unsigned int)in_len,
                                     HB_MEMORY_MODE_READONLY,
                                     NULL,
                                     NULL);
    if (!blob) {
        return -3;
    }

    unsigned int face_count = hb_face_count(blob);
    if (out_face_count) {
        *out_face_count = (uint32_t)face_count;
    }
    if (face_count == 0 || face_index >= face_count) {
        hb_blob_destroy(blob);
        return -4;
    }

    hb_face_t *face = hb_face_create(blob, face_index);
    hb_blob_destroy(blob);
    if (!face || face == hb_face_get_empty()) {
        if (face) {
            hb_face_destroy(face);
        }
        return -5;
    }

    hb_subset_input_t *input = hb_subset_input_create_or_fail();
    if (!input) {
        hb_face_destroy(face);
        return -6;
    }

    /* Retain .notdef outline so missing fallback glyphs render predictably. */
    hb_subset_input_set_flags(input, HB_SUBSET_FLAGS_NOTDEF_OUTLINE);

    /* Retain standard family/full/PostScript/typographic NameIDs across ALL
       languages so libass matches localized Chinese/Japanese family names. */
    hb_set_t *name_ids = hb_subset_input_set(input, HB_SUBSET_SETS_NAME_ID);
    if (name_ids) {
        static const uint32_t keep_ids[] = {0, 1, 2, 3, 4, 6, 16, 17, 21, 22};
        for (size_t i = 0; i < sizeof(keep_ids) / sizeof(keep_ids[0]); i++) {
            hb_set_add(name_ids, keep_ids[i]);
        }
    }
    hb_set_t *name_langs = hb_subset_input_set(input, HB_SUBSET_SETS_NAME_LANG_ID);
    if (name_langs) {
        hb_set_clear(name_langs);
        hb_set_invert(name_langs);
    }

    /* Retain all OpenType layout features (vert, vrt2, locl, kern, liga, etc.)
       so ASS vertical text and CJK shaping match the full font identically. */
    hb_set_t *layout_features = hb_subset_input_set(input, HB_SUBSET_SETS_LAYOUT_FEATURE_TAG);
    if (layout_features) {
        hb_set_clear(layout_features);
        hb_set_invert(layout_features);
    }

    hb_set_t *unicodes = hb_subset_input_unicode_set(input);
    if (unicodes && codepoints && num_codepoints > 0) {
        for (size_t i = 0; i < num_codepoints; i++) {
            hb_set_add(unicodes, codepoints[i]);
        }
    }

    hb_face_t *subset_face = hb_subset_or_fail(face, input);
    hb_subset_input_destroy(input);
    hb_face_destroy(face);
    if (!subset_face) {
        return -7;
    }

    hb_blob_t *out_blob = hb_face_reference_blob(subset_face);
    hb_face_destroy(subset_face);
    if (!out_blob) {
        return -8;
    }

    unsigned int blob_len = 0;
    const char *blob_ptr = hb_blob_get_data(out_blob, &blob_len);
    if (!blob_ptr || blob_len == 0) {
        hb_blob_destroy(out_blob);
        return -9;
    }

    uint8_t *copy = (uint8_t *)malloc((size_t)blob_len);
    if (!copy) {
        hb_blob_destroy(out_blob);
        return -10;
    }
    memcpy(copy, blob_ptr, (size_t)blob_len);
    hb_blob_destroy(out_blob);

    *out_data = copy;
    *out_len = (size_t)blob_len;
    return 0;
}

void goby_font_free(uint8_t *ptr) {
    free(ptr);
}
