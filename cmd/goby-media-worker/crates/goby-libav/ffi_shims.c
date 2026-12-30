#define _GNU_SOURCE

#include "ffi_shims.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>

#include <libavformat/avformat.h>
#include <libavutil/avutil.h>
#include <libavutil/error.h>
#include <libavutil/version.h>

int goby_averror_eagain(void)      { return AVERROR(EAGAIN); }
int goby_averror_enomem(void)      { return AVERROR(ENOMEM); }
int goby_averror_eio(void)         { return AVERROR(EIO); }
int goby_averror_invaliddata(void) { return AVERROR_INVALIDDATA; }
int goby_averror_eof(void)         { return AVERROR_EOF; }
int goby_averror_exit(void)        { return AVERROR_EXIT; }
int goby_averror_unknown(void)     { return AVERROR_UNKNOWN; }
int64_t goby_av_nopts_value(void) { return AV_NOPTS_VALUE; }

enum AVSampleFormat goby_pick_audio_sample_fmt(const AVCodecContext *ctx, const AVCodec *enc) {
#if LIBAVCODEC_VERSION_INT >= AV_VERSION_INT(61, 13, 0)
    const enum AVSampleFormat *fmts = NULL;
    int num_fmts = 0;
    if (avcodec_get_supported_config(ctx, enc, AV_CODEC_CONFIG_SAMPLE_FORMAT,
                                     0, (const void **)&fmts, &num_fmts) >= 0 &&
        fmts != NULL && num_fmts > 0) {
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == AV_SAMPLE_FMT_FLTP) return AV_SAMPLE_FMT_FLTP;
        }
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == AV_SAMPLE_FMT_FLT) return AV_SAMPLE_FMT_FLT;
        }
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == AV_SAMPLE_FMT_S16) return AV_SAMPLE_FMT_S16;
        }
        return fmts[0];
    }
#else
    (void)ctx;
    if (enc->sample_fmts) {
        for (const enum AVSampleFormat *p = enc->sample_fmts; *p != AV_SAMPLE_FMT_NONE; p++) {
            if (*p == AV_SAMPLE_FMT_FLTP) return AV_SAMPLE_FMT_FLTP;
        }
        for (const enum AVSampleFormat *p = enc->sample_fmts; *p != AV_SAMPLE_FMT_NONE; p++) {
            if (*p == AV_SAMPLE_FMT_FLT) return AV_SAMPLE_FMT_FLT;
        }
        for (const enum AVSampleFormat *p = enc->sample_fmts; *p != AV_SAMPLE_FMT_NONE; p++) {
            if (*p == AV_SAMPLE_FMT_S16) return AV_SAMPLE_FMT_S16;
        }
        return enc->sample_fmts[0];
    }
#endif
    return AV_SAMPLE_FMT_FLTP;
}

int goby_pick_audio_sample_rate(const AVCodecContext *ctx, const AVCodec *enc, int desired) {
    if (desired <= 0) {
        desired = 48000;
    }
#if LIBAVCODEC_VERSION_INT >= AV_VERSION_INT(61, 13, 0)
    const int *rates = NULL;
    int num_rates = 0;
    if (avcodec_get_supported_config(ctx, enc, AV_CODEC_CONFIG_SAMPLE_RATE,
                                     0, (const void **)&rates, &num_rates) >= 0 &&
        rates != NULL && num_rates > 0) {
        int best = rates[0];
        int best_diff = abs(best - desired);
        for (int i = 0; i < num_rates; i++) {
            if (rates[i] == desired) return desired;
            int diff = abs(rates[i] - desired);
            if (diff < best_diff) {
                best = rates[i];
                best_diff = diff;
            }
        }
        return best;
    }
#else
    (void)ctx;
    if (enc->supported_samplerates) {
        int best = enc->supported_samplerates[0];
        int best_diff = abs(best - desired);
        for (const int *p = enc->supported_samplerates; *p != 0; p++) {
            if (*p == desired) return desired;
            int diff = abs(*p - desired);
            if (diff < best_diff) {
                best = *p;
                best_diff = diff;
            }
        }
        return best;
    }
#endif
    return desired;
}

void goby_frame_set_key(AVFrame *frame, int is_key) {
#if LIBAVUTIL_VERSION_INT >= AV_VERSION_INT(58, 7, 100)
    if (is_key) {
        frame->flags |= AV_FRAME_FLAG_KEY;
    } else {
        frame->flags &= ~AV_FRAME_FLAG_KEY;
    }
#else
    frame->key_frame = is_key ? 1 : 0;
#endif
}

#if LIBAVFORMAT_VERSION_MAJOR < 61
typedef struct {
    void *user_opaque;
    goby_avio_write_fn write_fn;
    goby_avio_seek_fn seek_fn;
} goby_avio_v6_bridge;

static int goby_avio_v6_write(void *opaque, uint8_t *buf, int buf_size) {
    goby_avio_v6_bridge *b = (goby_avio_v6_bridge *)opaque;
    return b->write_fn(b->user_opaque, (const uint8_t *)buf, buf_size);
}

static int64_t goby_avio_v6_seek(void *opaque, int64_t offset, int whence) {
    goby_avio_v6_bridge *b = (goby_avio_v6_bridge *)opaque;
    return b->seek_fn ? b->seek_fn(b->user_opaque, offset, whence) : AVERROR(ENOSYS);
}
#endif

AVIOContext *goby_avio_alloc_write_context(
    unsigned char *buffer,
    int buffer_size,
    void *opaque,
    goby_avio_write_fn write_packet,
    goby_avio_seek_fn seek
) {
    AVIOContext *ctx = NULL;
#if LIBAVFORMAT_VERSION_MAJOR >= 61
    ctx = avio_alloc_context(buffer, buffer_size, 1, opaque, NULL, write_packet, seek);
#else
    goby_avio_v6_bridge *b = (goby_avio_v6_bridge *)malloc(sizeof(goby_avio_v6_bridge));
    if (!b) {
        return NULL;
    }
    b->user_opaque = opaque;
    b->write_fn = write_packet;
    b->seek_fn = seek;
    ctx = avio_alloc_context(
        buffer,
        buffer_size,
        1,
        b,
        NULL,
        write_packet ? goby_avio_v6_write : NULL,
        seek ? goby_avio_v6_seek : NULL
    );
    if (!ctx) {
        free(b);
        return NULL;
    }
#endif
    if (ctx && seek) {
        ctx->seekable = AVIO_SEEKABLE_NORMAL;
    }
    return ctx;
}

void goby_avio_free_write_context(AVIOContext **ctx) {
    if (!ctx || !*ctx) {
        return;
    }
#if LIBAVFORMAT_VERSION_MAJOR < 61
    free((*ctx)->opaque);
    (*ctx)->opaque = NULL;
#endif
    av_freep(&(*ctx)->buffer);
    avio_context_free(ctx);
}

void goby_libav_version_string(char *buf, size_t cap) {
    if (!buf || cap == 0) {
        return;
    }
    unsigned int avc = avcodec_version();
    unsigned int avf = avformat_version();
    snprintf(buf, cap, "ffmpeg-%s (lavc %u.%u.%u, lavf %u.%u.%u)",
             av_version_info(),
             AV_VERSION_MAJOR(avc), AV_VERSION_MINOR(avc), AV_VERSION_MICRO(avc),
             AV_VERSION_MAJOR(avf), AV_VERSION_MINOR(avf), AV_VERSION_MICRO(avf));
}
