#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <emscripten/emscripten.h>
#include <libavcodec/avcodec.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/channel_layout.h>
#include <libavutil/log.h>
#include <libavutil/opt.h>
#include <libswresample/swresample.h>

#define GBRA_HEADER_SIZE 32
#define GBFO_HEADER_SIZE 58

typedef struct {
    int codec_tag;
    int target_channels;
    int sample_rate;
    int out_channels;
    uint64_t next_sample_pts;
    int has_pts;

    AVCodecContext *dec_ctx;
    AVCodecContext *enc_ctx;
    SwrContext *swr_ctx;
    AVAudioFifo *fifo;
    AVPacket *in_pkt;
    AVPacket *out_pkt;
    AVFrame *dec_frame;
    AVFrame *enc_frame;

    uint8_t *out_buf;
    int out_cap;
} GobyAudioCtx;

static uint16_t read_be16(const uint8_t *p) {
    return (uint16_t)(((uint16_t)p[0] << 8) | (uint16_t)p[1]);
}

static uint32_t read_be32(const uint8_t *p) {
    return ((uint32_t)p[0] << 24) | ((uint32_t)p[1] << 16) | ((uint32_t)p[2] << 8) | (uint32_t)p[3];
}

static uint64_t read_be64(const uint8_t *p) {
    return ((uint64_t)read_be32(p) << 32) | (uint64_t)read_be32(p + 4);
}

static void write_be16(uint8_t *p, uint16_t v) {
    p[0] = (uint8_t)(v >> 8);
    p[1] = (uint8_t)(v & 0xFF);
}

static void write_be32(uint8_t *p, uint32_t v) {
    p[0] = (uint8_t)(v >> 24);
    p[1] = (uint8_t)((v >> 16) & 0xFF);
    p[2] = (uint8_t)((v >> 8) & 0xFF);
    p[3] = (uint8_t)(v & 0xFF);
}

static void write_be64(uint8_t *p, uint64_t v) {
    write_be32(p, (uint32_t)(v >> 32));
    write_be32(p + 4, (uint32_t)(v & 0xFFFFFFFFu));
}

static enum AVCodecID map_codec_tag(int tag) {
    switch (tag) {
    case 1: return AV_CODEC_ID_AC3;
    case 2: return AV_CODEC_ID_EAC3;
    case 3: return AV_CODEC_ID_DTS;
    case 4: return AV_CODEC_ID_TRUEHD;
    case 5: return AV_CODEC_ID_MLP;
    case 6: return AV_CODEC_ID_FLAC;
    default: return AV_CODEC_ID_NONE;
    }
}

static void close_codecs(GobyAudioCtx *ctx) {
    if (ctx->fifo) {
        av_audio_fifo_free(ctx->fifo);
        ctx->fifo = NULL;
    }
    if (ctx->swr_ctx) {
        swr_free(&ctx->swr_ctx);
    }
    if (ctx->enc_ctx) {
        avcodec_free_context(&ctx->enc_ctx);
    }
    if (ctx->dec_ctx) {
        avcodec_free_context(&ctx->dec_ctx);
    }
    ctx->codec_tag = 0;
    ctx->target_channels = 0;
    ctx->sample_rate = 0;
    ctx->out_channels = 0;
    ctx->next_sample_pts = 0;
    ctx->has_pts = 0;
}

static int ensure_out_cap(GobyAudioCtx *ctx, int need) {
    if (need <= ctx->out_cap) return 0;
    int next = ctx->out_cap > 0 ? ctx->out_cap : 65536;
    while (next < need) {
        if (next > (1 << 26)) return -1;
        next *= 2;
    }
    uint8_t *grown = (uint8_t *)realloc(ctx->out_buf, (size_t)next);
    if (!grown) return -1;
    ctx->out_buf = grown;
    ctx->out_cap = next;
    return 0;
}

static int append_flac_packet(GobyAudioCtx *ctx, int *out_pos, uint32_t *frame_count, const AVPacket *pkt, uint32_t nb_samples) {
    int need = *out_pos + 8 + pkt->size;
    if (ensure_out_cap(ctx, need) < 0) return -1;
    write_be32(ctx->out_buf + *out_pos, nb_samples);
    write_be32(ctx->out_buf + *out_pos + 4, (uint32_t)pkt->size);
    memcpy(ctx->out_buf + *out_pos + 8, pkt->data, (size_t)pkt->size);
    *out_pos += 8 + pkt->size;
    (*frame_count)++;
    return 0;
}

static int drain_fifo_to_flac(GobyAudioCtx *ctx, int *out_pos, uint32_t *frame_count, uint64_t *emitted_samples, int drain_partial) {
    if (!ctx->enc_ctx || !ctx->fifo) return 0;
    int fs = ctx->enc_ctx->frame_size > 0 ? ctx->enc_ctx->frame_size : 1152;
    while (av_audio_fifo_size(ctx->fifo) >= fs || (drain_partial && av_audio_fifo_size(ctx->fifo) > 0)) {
        int take = av_audio_fifo_size(ctx->fifo);
        if (take > fs) take = fs;
        av_frame_unref(ctx->enc_frame);
        ctx->enc_frame->sample_rate = ctx->enc_ctx->sample_rate;
        ctx->enc_frame->format = ctx->enc_ctx->sample_fmt;
        if (av_channel_layout_copy(&ctx->enc_frame->ch_layout, &ctx->enc_ctx->ch_layout) < 0) return -10;
        ctx->enc_frame->nb_samples = take;
        if (av_frame_get_buffer(ctx->enc_frame, 0) < 0) return -11;
        int read_n = av_audio_fifo_read(ctx->fifo, (void **)ctx->enc_frame->data, take);
        if (read_n <= 0) break;
        ctx->enc_frame->nb_samples = read_n;
        if (avcodec_send_frame(ctx->enc_ctx, ctx->enc_frame) < 0) return -12;
        while (avcodec_receive_packet(ctx->enc_ctx, ctx->out_pkt) == 0) {
            if (ctx->out_pkt->size <= 0) {
                av_packet_unref(ctx->out_pkt);
                continue;
            }
            uint32_t dur = ctx->out_pkt->duration > 0 ? (uint32_t)ctx->out_pkt->duration : (uint32_t)read_n;
            if (append_flac_packet(ctx, out_pos, frame_count, ctx->out_pkt, dur) < 0) {
                av_packet_unref(ctx->out_pkt);
                return -13;
            }
            *emitted_samples += dur;
            av_packet_unref(ctx->out_pkt);
        }
    }
    if (drain_partial && ctx->enc_ctx) {
        avcodec_send_frame(ctx->enc_ctx, NULL);
        while (avcodec_receive_packet(ctx->enc_ctx, ctx->out_pkt) == 0) {
            if (ctx->out_pkt->size <= 0) {
                av_packet_unref(ctx->out_pkt);
                continue;
            }
            uint32_t dur = ctx->out_pkt->duration > 0 ? (uint32_t)ctx->out_pkt->duration : (uint32_t)fs;
            if (append_flac_packet(ctx, out_pos, frame_count, ctx->out_pkt, dur) < 0) {
                av_packet_unref(ctx->out_pkt);
                return -14;
            }
            *emitted_samples += dur;
            av_packet_unref(ctx->out_pkt);
        }
    }
    return 0;
}

EMSCRIPTEN_KEEPALIVE
GobyAudioCtx *goby_audio_create(void) {
    av_log_set_level(AV_LOG_QUIET);
    GobyAudioCtx *ctx = (GobyAudioCtx *)calloc(1, sizeof(GobyAudioCtx));
    if (!ctx) return NULL;
    ctx->in_pkt = av_packet_alloc();
    ctx->out_pkt = av_packet_alloc();
    ctx->dec_frame = av_frame_alloc();
    ctx->enc_frame = av_frame_alloc();
    if (!ctx->in_pkt || !ctx->out_pkt || !ctx->dec_frame || !ctx->enc_frame) {
        if (ctx->in_pkt) av_packet_free(&ctx->in_pkt);
        if (ctx->out_pkt) av_packet_free(&ctx->out_pkt);
        if (ctx->dec_frame) av_frame_free(&ctx->dec_frame);
        if (ctx->enc_frame) av_frame_free(&ctx->enc_frame);
        free(ctx);
        return NULL;
    }
    return ctx;
}

EMSCRIPTEN_KEEPALIVE
void goby_audio_reset(GobyAudioCtx *ctx) {
    if (!ctx) return;
    close_codecs(ctx);
}

EMSCRIPTEN_KEEPALIVE
void goby_audio_destroy(GobyAudioCtx *ctx) {
    if (!ctx) return;
    close_codecs(ctx);
    if (ctx->in_pkt) av_packet_free(&ctx->in_pkt);
    if (ctx->out_pkt) av_packet_free(&ctx->out_pkt);
    if (ctx->dec_frame) av_frame_free(&ctx->dec_frame);
    if (ctx->enc_frame) av_frame_free(&ctx->enc_frame);
    if (ctx->out_buf) free(ctx->out_buf);
    free(ctx);
}

EMSCRIPTEN_KEEPALIVE
uint8_t *goby_audio_output_ptr(GobyAudioCtx *ctx) {
    return ctx ? ctx->out_buf : NULL;
}

// Transcodes one GBRA v1 segment into a GBFO v1 FLAC frame envelope stored in
// ctx->out_buf. Returns total output byte length (>0), or negative on error.
EMSCRIPTEN_KEEPALIVE
int goby_audio_transcode_gbra(
    GobyAudioCtx *ctx,
    const uint8_t *gbra,
    int gbra_len,
    int target_channels,
    int reset_state,
    int flush_eof
) {
    if (!ctx || !gbra || gbra_len < GBRA_HEADER_SIZE) return -1;
    if (gbra[0] != 'G' || gbra[1] != 'B' || gbra[2] != 'R' || gbra[3] != 'A' || gbra[4] != 1) {
        return -2;
    }

    int codec_tag = (int)gbra[5];
    uint16_t src_channels = read_be16(gbra + 6);
    uint32_t sample_rate = read_be32(gbra + 8);
    uint32_t timescale = read_be32(gbra + 12);
    uint64_t base_decode_time = read_be64(gbra + 16);
    uint32_t pkt_count = read_be32(gbra + 24);
    uint32_t cfg_len = read_be32(gbra + 28);

    if (sample_rate == 0) sample_rate = 48000;
    if (timescale == 0) timescale = sample_rate;
    int desired_ch = (target_channels == 6 && src_channels >= 6) ? 6 : 2;

    int pos = GBRA_HEADER_SIZE;
    if (cfg_len > (uint32_t)(gbra_len - pos)) return -3;
    const uint8_t *codec_cfg = cfg_len > 0 ? (gbra + pos) : NULL;
    pos += (int)cfg_len;

    if (reset_state || !ctx->dec_ctx || ctx->codec_tag != codec_tag || ctx->target_channels != desired_ch) {
        close_codecs(ctx);
        enum AVCodecID cid = map_codec_tag(codec_tag);
        const AVCodec *dec = avcodec_find_decoder(cid);
        if (!dec) return -4;
        ctx->dec_ctx = avcodec_alloc_context3(dec);
        if (!ctx->dec_ctx) return -5;
        // GBRA bypasses libavformat. TrueHD needs the source channel count
        // before parsing the first major sync, not the requested mixdown.
        if (cid == AV_CODEC_ID_TRUEHD) {
            if (src_channels == 0 || src_channels > 16) return -6;
            av_channel_layout_default(&ctx->dec_ctx->ch_layout, src_channels);
        }
        if (codec_cfg && cfg_len > 0) {
            ctx->dec_ctx->extradata = (uint8_t *)av_mallocz((size_t)cfg_len + AV_INPUT_BUFFER_PADDING_SIZE);
            if (!ctx->dec_ctx->extradata) return -6;
            memcpy(ctx->dec_ctx->extradata, codec_cfg, (size_t)cfg_len);
            ctx->dec_ctx->extradata_size = (int)cfg_len;
        }
        if (avcodec_open2(ctx->dec_ctx, dec, NULL) < 0) return -7;
        ctx->codec_tag = codec_tag;
        ctx->target_channels = desired_ch;
    }

    if (ensure_out_cap(ctx, GBFO_HEADER_SIZE + 4096) < 0) return -8;
    int out_pos = GBFO_HEADER_SIZE;
    uint32_t frame_count = 0;
    uint64_t emitted_samples = 0;
    uint64_t segment_base_pts = 0;
    int have_seg_base = 0;

    for (uint32_t i = 0; i < pkt_count; i++) {
        if (pos + 8 > gbra_len) return -9;
        uint32_t pkt_size = read_be32(gbra + pos + 4);
        pos += 8;
        if (pkt_size > (uint32_t)(gbra_len - pos)) return -9;

        av_packet_unref(ctx->in_pkt);
        if (av_new_packet(ctx->in_pkt, (int)pkt_size) < 0) {
            return -9;
        }
        memcpy(ctx->in_pkt->data, gbra + pos, (size_t)pkt_size);
        pos += (int)pkt_size;

        if (avcodec_send_packet(ctx->dec_ctx, ctx->in_pkt) < 0) {
            continue;
        }
        while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
            int sr = ctx->dec_frame->sample_rate > 0 ? ctx->dec_frame->sample_rate : (int)sample_rate;
            if (!ctx->enc_ctx) {
                const AVCodec *enc = avcodec_find_encoder(AV_CODEC_ID_FLAC);
                if (!enc) return -20;
                ctx->enc_ctx = avcodec_alloc_context3(enc);
                if (!ctx->enc_ctx) return -21;
                ctx->enc_ctx->sample_rate = sr;
                ctx->enc_ctx->sample_fmt = AV_SAMPLE_FMT_S16;
                av_channel_layout_default(&ctx->enc_ctx->ch_layout, desired_ch);
                ctx->enc_ctx->compression_level = 0;
                ctx->enc_ctx->frame_size = 1152;
                if (avcodec_open2(ctx->enc_ctx, enc, NULL) < 0) return -22;
                if (swr_alloc_set_opts2(
                        &ctx->swr_ctx,
                        &ctx->enc_ctx->ch_layout,
                        ctx->enc_ctx->sample_fmt,
                        ctx->enc_ctx->sample_rate,
                        &ctx->dec_frame->ch_layout,
                        (enum AVSampleFormat)ctx->dec_frame->format,
                        sr,
                        0,
                        NULL) < 0 ||
                    swr_init(ctx->swr_ctx) < 0) {
                    return -23;
                }
                ctx->fifo = av_audio_fifo_alloc(ctx->enc_ctx->sample_fmt, ctx->enc_ctx->ch_layout.nb_channels, 8192);
                if (!ctx->fifo) return -24;
                ctx->sample_rate = sr;
                ctx->out_channels = ctx->enc_ctx->ch_layout.nb_channels;
            }
            if (!have_seg_base) {
                if (!ctx->has_pts) {
                    ctx->next_sample_pts = (base_decode_time * (uint64_t)ctx->sample_rate) / (uint64_t)timescale;
                    ctx->has_pts = 1;
                }
                segment_base_pts = ctx->next_sample_pts;
                have_seg_base = 1;
            }

            int max_out = swr_get_out_samples(ctx->swr_ctx, ctx->dec_frame->nb_samples);
            if (max_out <= 0) continue;
            uint8_t **conv_data = NULL;
            int conv_linesize = 0;
            if (av_samples_alloc_array_and_samples(
                    &conv_data, &conv_linesize, ctx->out_channels, max_out, ctx->enc_ctx->sample_fmt, 0) < 0) {
                return -25;
            }
            int conv_n = swr_convert(
                ctx->swr_ctx,
                conv_data,
                max_out,
                (const uint8_t **)ctx->dec_frame->data,
                ctx->dec_frame->nb_samples);
            if (conv_n > 0) {
                if (av_audio_fifo_realloc(ctx->fifo, av_audio_fifo_size(ctx->fifo) + conv_n) < 0) {
                    av_freep(&conv_data[0]);
                    av_freep(&conv_data);
                    return -26;
                }
                av_audio_fifo_write(ctx->fifo, (void **)conv_data, conv_n);
            }
            av_freep(&conv_data[0]);
            av_freep(&conv_data);

            int derr = drain_fifo_to_flac(ctx, &out_pos, &frame_count, &emitted_samples, 0);
            if (derr < 0) return derr;
        }
    }

    if (flush_eof && ctx->enc_ctx) {
        int derr = drain_fifo_to_flac(ctx, &out_pos, &frame_count, &emitted_samples, 1);
        if (derr < 0) return derr;
    }

    if (!ctx->enc_ctx || ctx->enc_ctx->extradata_size < 34) {
        // Segment decoded 0 frames (e.g. tail or preroll); return valid 0-frame GBFO header.
        ctx->out_buf[0] = 'G';
        ctx->out_buf[1] = 'B';
        ctx->out_buf[2] = 'F';
        ctx->out_buf[3] = 'O';
        write_be32(ctx->out_buf + 4, sample_rate);
        write_be16(ctx->out_buf + 8, (uint16_t)desired_ch);
        write_be16(ctx->out_buf + 10, 16);
        write_be64(ctx->out_buf + 12, segment_base_pts);
        write_be32(ctx->out_buf + 20, 0);
        memset(ctx->out_buf + 24, 0, 34);
        return GBFO_HEADER_SIZE;
    }

    ctx->next_sample_pts += emitted_samples;

    ctx->out_buf[0] = 'G';
    ctx->out_buf[1] = 'B';
    ctx->out_buf[2] = 'F';
    ctx->out_buf[3] = 'O';
    write_be32(ctx->out_buf + 4, (uint32_t)ctx->sample_rate);
    write_be16(ctx->out_buf + 8, (uint16_t)ctx->out_channels);
    write_be16(ctx->out_buf + 10, 16);
    write_be64(ctx->out_buf + 12, segment_base_pts);
    write_be32(ctx->out_buf + 20, frame_count);
    memcpy(ctx->out_buf + 24, ctx->enc_ctx->extradata, 34);
    return out_pos;
}
