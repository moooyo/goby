#include <cstdlib>
#include <cstdint>
#include <cstring>

#include <woff2/encode.h>

extern "C" int goby_ttf_to_woff2(const uint8_t *in_data,
                                 size_t in_len,
                                 uint8_t **out_data,
                                 size_t *out_len) {
    if (!in_data || in_len == 0 || !out_data || !out_len) {
        return -1;
    }
    *out_data = nullptr;
    *out_len = 0;

    uint8_t *buf = nullptr;
    try {
        size_t max_len = woff2::MaxWOFF2CompressedSize(in_data, in_len);
        if (max_len == 0) {
            return -2;
        }

        buf = static_cast<uint8_t *>(std::malloc(max_len));
        if (!buf) {
            return -3;
        }

        size_t compressed_len = max_len;
        woff2::WOFF2Params params;
        params.brotli_quality = 6; // fast encode (~10-30ms) with ~98% of max ratio
        if (!woff2::ConvertTTFToWOFF2(in_data, in_len, buf, &compressed_len, params) ||
            compressed_len == 0 || compressed_len >= in_len) {
            std::free(buf);
            return -4;
        }

        *out_data = buf;
        *out_len = compressed_len;
        return 0;
    } catch (...) {
        std::free(buf);
        return -5;
    }
}
