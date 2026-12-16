#include <stdlib.h>
#include <string.h>
#include <stdint.h>

#include <harfbuzz/hb.h>
#include <harfbuzz/hb-ot.h>
#include <harfbuzz/hb-subset.h>

static int is_sfnt_or_ttc_magic(const uint8_t *data, size_t len) {
    if (!data || len < 12) {
        return 0;
    }
    uint32_t tag = ((uint32_t)data[0] << 24) |
                   ((uint32_t)data[1] << 16) |
                   ((uint32_t)data[2] << 8) |
                   ((uint32_t)data[3]);
    return tag == 0x00010000U || /* TrueType 1.0 */
           tag == 0x74727565U || /* 'true' */
           tag == 0x4F54544FU || /* 'OTTO' */
           tag == 0x74746366U;   /* 'ttcf' */
}

/*
 * Subsets a single SFNT face (from TTF, OTF, or TTC input bytes) to the given
 * Unicode codepoints using HarfBuzz's production hb_subset engine.
 *
 * Input bytes are wrapped directly via HB_MEMORY_MODE_READONLY (zero input
 * copy; callers may pass an mmap()ed read-only view). The subsetted SFNT
 * payload is returned as an owned hb_blob_t handle (*out_blob) with a direct
 * read-only pointer (*out_data, *out_len) so callers can write/encode without
 * an intermediate malloc+memcpy. Release *out_blob with goby_hb_blob_destroy.
 *
 * Preserves all language IDs in the `name` table (essential so libass/JASSUB
 * can still match localized CJK font family names like "方正兰亭黑_GBK"),
 * preserves OpenType layout features (vert/vrt2/locl/kern/liga), and retains
 * the .notdef outline.
 *
 * Returns 0 on success and non-zero on error.
 */
int goby_hb_subset_font(const uint8_t *in_data,
                        size_t in_len,
                        uint32_t face_index,
                        const uint32_t *codepoints,
                        size_t num_codepoints,
                        void **out_blob,
                        const uint8_t **out_data,
                        size_t *out_len,
                        uint32_t *out_face_count) {
    if (!in_data || in_len == 0 || !out_blob || !out_data || !out_len) {
        return -1;
    }
    *out_blob = NULL;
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

    hb_blob_t *result_blob = hb_face_reference_blob(subset_face);
    hb_face_destroy(subset_face);
    if (!result_blob) {
        return -8;
    }

    unsigned int blob_len = 0;
    const char *blob_ptr = hb_blob_get_data(result_blob, &blob_len);
    if (!blob_ptr || blob_len == 0) {
        hb_blob_destroy(result_blob);
        return -9;
    }

    *out_blob = (void *)result_blob;
    *out_data = (const uint8_t *)blob_ptr;
    *out_len = (size_t)blob_len;
    return 0;
}

void goby_hb_blob_destroy(void *blob) {
    if (blob) {
        hb_blob_destroy((hb_blob_t *)blob);
    }
}

typedef void (*goby_hb_name_cb)(uint32_t face_index,
                                uint32_t name_id,
                                const char *utf8_ptr,
                                size_t utf8_len,
                                void *user_data);

/*
 * Scans all SFNT faces inside a TTF, OTF, TTC, or OTC byte slice using a
 * zero-copy HB_MEMORY_MODE_READONLY hb_blob_t and emits UTF-8 decoded names
 * for NameID 1 (FONT_FAMILY), 4 (FULL_NAME), 6 (POSTSCRIPT_NAME), and 16
 * (TYPOGRAPHIC_FAMILY) across all languages via cb.
 *
 * Returns 0 on valid SFNT/TTC input (with *out_face_count set), 1 when input
 * is not a valid SFNT/TTC (e.g. WOFF/WOFF2/garbage), or negative on error.
 */
int goby_hb_scan_font_names(const uint8_t *in_data,
                            size_t in_len,
                            uint32_t max_faces,
                            goby_hb_name_cb cb,
                            void *user_data,
                            uint32_t *out_face_count) {
    if (!in_data || in_len == 0 || !cb) {
        return -1;
    }
    if (out_face_count) {
        *out_face_count = 0;
    }
    if (in_len > (size_t)0x7fffffffU) {
        return -2;
    }
    if (!is_sfnt_or_ttc_magic(in_data, in_len)) {
        return 1;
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
    if (face_count == 0) {
        hb_blob_destroy(blob);
        return 1;
    }
    if (max_faces > 0 && face_count > max_faces) {
        face_count = max_faces;
    }
    if (out_face_count) {
        *out_face_count = (uint32_t)face_count;
    }

    unsigned int valid_faces = 0;
    for (unsigned int fi = 0; fi < face_count; fi++) {
        hb_face_t *face = hb_face_create(blob, fi);
        if (!face || face == hb_face_get_empty()) {
            if (face) {
                hb_face_destroy(face);
            }
            continue;
        }

        hb_tag_t probe_tag = 0;
        unsigned int tag_count = 1;
        unsigned int total_tables = hb_face_get_table_tags(face, 0, &tag_count, &probe_tag);
        if (total_tables == 0) {
            hb_face_destroy(face);
            continue;
        }
        valid_faces++;

        unsigned int num_entries = 0;
        const hb_ot_name_entry_t *entries = hb_ot_name_list_names(face, &num_entries);
        if (entries && num_entries > 0) {
            for (unsigned int ei = 0; ei < num_entries; ei++) {
                hb_ot_name_id_t nid = entries[ei].name_id;
                if (nid != HB_OT_NAME_ID_FONT_FAMILY &&
                    nid != HB_OT_NAME_ID_FULL_NAME &&
                    nid != HB_OT_NAME_ID_POSTSCRIPT_NAME &&
                    nid != HB_OT_NAME_ID_TYPOGRAPHIC_FAMILY) {
                    continue;
                }

                char stack_buf[512];
                unsigned int text_size = (unsigned int)sizeof(stack_buf);
                unsigned int total_len = hb_ot_name_get_utf8(
                    face, nid, entries[ei].language, &text_size, stack_buf);
                if (total_len == 0) {
                    continue;
                }
                if (total_len < (unsigned int)sizeof(stack_buf)) {
                    cb((uint32_t)fi, (uint32_t)nid, stack_buf, (size_t)text_size, user_data);
                } else if (total_len <= 4096U) {
                    unsigned int alloc_sz = total_len + 1U;
                    char *heap_buf = (char *)malloc((size_t)alloc_sz);
                    if (heap_buf) {
                        unsigned int out_sz = alloc_sz;
                        unsigned int got = hb_ot_name_get_utf8(
                            face, nid, entries[ei].language, &out_sz, heap_buf);
                        if (got > 0 && out_sz > 0) {
                            cb((uint32_t)fi, (uint32_t)nid, heap_buf, (size_t)out_sz, user_data);
                        }
                        free(heap_buf);
                    }
                }
            }
        }

        hb_face_destroy(face);
    }

    hb_blob_destroy(blob);
    return valid_faces > 0 ? 0 : 1;
}

void goby_font_free(uint8_t *ptr) {
    free(ptr);
}
