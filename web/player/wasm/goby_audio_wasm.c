#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <emscripten/emscripten.h>
#include <libavcodec/avcodec.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/buffer.h>
#include <libavutil/channel_layout.h>
#include <libavutil/log.h>
#include <libavutil/opt.h>
#include <libavutil/samplefmt.h>
#include <libswresample/swresample.h>

#define GBRA_HEADER_SIZE 32
#define FLAC_STREAMINFO_SIZE 34
#define FLAC_INIT_SEGMENT_SIZE 611
#define MAX_WASM_BUF_BYTES (1 << 26)
#define MAX_WASM_FRAME_COUNT (1 << 20)
#define MAX_WASM_SAMPLE_RATE 768000
// Reserved prefix at the start of media_buf so moof + mdat header can be written
// directly in front of the staged FLAC payload with zero payload copy.
// 16384 bytes holds up to (16384 - 96) / 8 = 2036 FLAC frames (~48.8s @ 48kHz).
#define MEDIA_HDR_RESERVE_BYTES 16384u

typedef struct {
    int codec_tag;
    int target_channels;
    int sample_rate;
    int out_channels;
    int out_bits_per_sample;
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

    // Input format currently configured on swr_ctx for mid-stream change detection.
    AVChannelLayout swr_in_ch_layout;
    enum AVSampleFormat swr_in_fmt;
    int swr_in_sample_rate;
    int swr_configured;
    int swr_passthrough;

    // Reusable padded input packet buffer capacity (backed by in_pkt->buf).
    int in_pkt_cap;

    // Reusable swresample output buffer (grown only on demand, freed in destroy).
    uint8_t **swr_buf;
    int swr_buf_cap;
    int swr_buf_channels;
    enum AVSampleFormat swr_buf_fmt;
    int swr_buf_linesize;

    // Reusable per-segment FLAC frame table (payload is staged directly into media_buf).
    uint32_t *frame_durations;
    uint32_t *frame_sizes;
    int frame_cap;

    // Output ISO-BMFF CMAF FLAC init (ftyp+moov) and media (moof+mdat) buffers.
    uint8_t init_buf[FLAC_INIT_SEGMENT_SIZE];
    int init_len;
    uint8_t *media_buf;
    int media_cap;
    int media_offset;
    int media_len;

    // Incremental GBRA streaming state (goby_audio_stream_begin / feed / finish).
    uint8_t *stream_buf;
    int stream_cap;
    int stream_len;
    int stream_pos;
    int stream_active;
    int stream_header_parsed;
    int stream_codec_tag;
    uint16_t stream_src_channels;
    uint32_t stream_sample_rate;
    uint32_t stream_timescale;
    uint64_t stream_base_decode_time;
    uint32_t stream_pkt_count;
    uint32_t stream_cfg_len;
    uint32_t stream_pkts_done;
    int stream_target_channels;
    int stream_desired_ch;
    int stream_reset_state;
    int stream_need_init;
    uint32_t stream_seq_num;
    uint32_t stream_payload_pos;
    uint32_t stream_frame_count;
    uint64_t stream_emitted_samples;
    uint64_t stream_segment_base_pts;
    int stream_have_seg_base;

    // Direct planar Float32 PCM decode state (goby_audio_decode_gbra_pcm).
    // Planar layout in pcm_buf: [ch0: pcm_frames floats][ch1: pcm_frames floats]...
    SwrContext *pcm_swr_ctx;
    AVChannelLayout pcm_swr_in_ch_layout;
    enum AVSampleFormat pcm_swr_in_fmt;
    int pcm_swr_in_sample_rate;
    int pcm_swr_configured;
    int pcm_swr_passthrough;
    int pcm_out_channels;
    int pcm_out_sample_rate;
    AVAudioFifo *pcm_fifo;
    float *pcm_buf;
    int pcm_buf_cap_floats;
    int pcm_frames;
    int pcm_channels;
    int pcm_sample_rate;
    double pcm_first_pts_ms;
    uint64_t pcm_next_sample_pts;
    int pcm_has_pts;

    // Incremental Direct PCM GBRA streaming state
    // (goby_audio_pcm_stream_reset / goby_audio_feed_gbra_pcm_chunk / goby_audio_pcm_stream_flush).
    int pcm_stream_active;
    int pcm_stream_header_parsed;
    int pcm_stream_codec_id;
    int pcm_stream_max_channels;
    int pcm_stream_target_sr;
    int pcm_stream_codec_tag;
    uint16_t pcm_stream_src_channels;
    uint32_t pcm_stream_sample_rate;
    uint32_t pcm_stream_timescale;
    uint64_t pcm_stream_base_decode_time;
    uint32_t pcm_stream_pkt_count;
    uint32_t pcm_stream_pkts_done;
    int pcm_stream_desired_ch;
    int pcm_stream_out_sr;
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

static void write_tag(uint8_t *p, char a, char b, char c, char d) {
    p[0] = (uint8_t)a;
    p[1] = (uint8_t)b;
    p[2] = (uint8_t)c;
    p[3] = (uint8_t)d;
}

// Aligned strictly with the decoders enabled in scripts/build-audio-wasm.sh:
// truehd, mlp, dca (DTS), ac3, eac3.
static enum AVCodecID map_codec_tag(int tag) {
    switch (tag) {
    case 1: return AV_CODEC_ID_AC3;
    case 2: return AV_CODEC_ID_EAC3;
    case 3: return AV_CODEC_ID_DTS;
    case 4: return AV_CODEC_ID_TRUEHD;
    case 5: return AV_CODEC_ID_MLP;
    default: return AV_CODEC_ID_NONE;
    }
}

// Preserves 24-bit fidelity for high-resolution sources (TrueHD/DTS-HD MA S32/S32P
// and floating-point decoders) while keeping 16-bit S16 for <=16-bit sources.
static int detect_target_bits_per_sample(
    const AVCodecContext *dec_ctx,
    enum AVSampleFormat in_fmt
) {
    if (dec_ctx && dec_ctx->bits_per_raw_sample > 16) {
        return 24;
    }
    int bytes_per_sample = av_get_bytes_per_sample(in_fmt);
    if (bytes_per_sample > 2) {
        return 24;
    }
    return 16;
}

static void free_swr_buf(GobyAudioCtx *ctx) {
    if (ctx->swr_buf) {
        av_freep(&ctx->swr_buf[0]);
        av_freep(&ctx->swr_buf);
    }
    ctx->swr_buf_cap = 0;
    ctx->swr_buf_channels = 0;
    ctx->swr_buf_fmt = AV_SAMPLE_FMT_NONE;
    ctx->swr_buf_linesize = 0;
}

static int is_valid_sample_rate(uint32_t sr) {
    return sr >= 1u && sr <= (uint32_t)MAX_WASM_SAMPLE_RATE;
}

static int ensure_swr_buf(
    GobyAudioCtx *ctx,
    int channels,
    enum AVSampleFormat out_fmt,
    int nb_samples
) {
    if (channels <= 0 || channels > 16 || nb_samples <= 0 || nb_samples > MAX_WASM_FRAME_COUNT) {
        return -1;
    }
    if (
        ctx->swr_buf &&
        ctx->swr_buf_channels == channels &&
        ctx->swr_buf_fmt == out_fmt &&
        ctx->swr_buf_cap >= nb_samples
    ) {
        return 0;
    }
    free_swr_buf(ctx);
    int cap = nb_samples < 4096 ? 4096 : nb_samples;
    if (av_samples_alloc_array_and_samples(
            &ctx->swr_buf, &ctx->swr_buf_linesize, channels, cap, out_fmt, 0) < 0) {
        ctx->swr_buf = NULL;
        return -1;
    }
    ctx->swr_buf_cap = cap;
    ctx->swr_buf_channels = channels;
    ctx->swr_buf_fmt = out_fmt;
    return 0;
}

static int ensure_u8_buf(uint8_t **buf, int *cap, int need) {
    if (need < 0 || need > MAX_WASM_BUF_BYTES) return -1;
    if (need <= *cap) return 0;
    int next = *cap > 0 ? *cap : 65536;
    while (next < need) {
        if (next > (MAX_WASM_BUF_BYTES / 2)) {
            next = MAX_WASM_BUF_BYTES;
            break;
        }
        next *= 2;
    }
    if (next < need) return -1;
    uint8_t *grown = (uint8_t *)realloc(*buf, (size_t)next);
    if (!grown) return -1;
    *buf = grown;
    *cap = next;
    return 0;
}

static int ensure_f32_buf(float **buf, int *cap, int need) {
    const int max_floats = MAX_WASM_BUF_BYTES / (int)sizeof(float);
    if (need < 0 || need > max_floats) return -1;
    if (need <= *cap) return 0;
    int next = *cap > 0 ? *cap : 16384;
    while (next < need) {
        if (next > (max_floats / 2)) {
            next = max_floats;
            break;
        }
        next *= 2;
    }
    if (next < need) return -1;
    float *grown = (float *)realloc(*buf, (size_t)next * sizeof(float));
    if (!grown) return -1;
    *buf = grown;
    *cap = next;
    return 0;
}

static int ensure_frame_cap(GobyAudioCtx *ctx, int need) {
    if (need < 0 || need > MAX_WASM_FRAME_COUNT) return -1;
    if (need <= ctx->frame_cap) return 0;
    int next = ctx->frame_cap > 0 ? ctx->frame_cap : 256;
    while (next < need) {
        if (next > (MAX_WASM_FRAME_COUNT / 2)) {
            next = MAX_WASM_FRAME_COUNT;
            break;
        }
        next *= 2;
    }
    if (next < need) return -1;
    uint32_t *durs = (uint32_t *)realloc(ctx->frame_durations, (size_t)next * sizeof(uint32_t));
    if (!durs) return -1;
    ctx->frame_durations = durs;
    uint32_t *sizes = (uint32_t *)realloc(ctx->frame_sizes, (size_t)next * sizeof(uint32_t));
    if (!sizes) return -1;
    ctx->frame_sizes = sizes;
    ctx->frame_cap = next;
    return 0;
}

static int prepare_input_packet(GobyAudioCtx *ctx, const uint8_t *src, uint32_t pkt_size) {
    const uint32_t max_pkt = (uint32_t)(MAX_WASM_BUF_BYTES - AV_INPUT_BUFFER_PADDING_SIZE);
    if (pkt_size > max_pkt) {
        return -1;
    }
    int need = (int)pkt_size;
    if (!ctx->in_pkt->buf || ctx->in_pkt_cap < need || !av_buffer_is_writable(ctx->in_pkt->buf)) {
        av_packet_unref(ctx->in_pkt);
        ctx->in_pkt_cap = 0;
        int cap = 4096;
        while (cap < need) {
            if (cap > (int)(max_pkt / 2u)) {
                cap = (int)max_pkt;
                break;
            }
            cap *= 2;
        }
        if (cap < need) return -1;
        AVBufferRef *buf = av_buffer_alloc((size_t)cap + AV_INPUT_BUFFER_PADDING_SIZE);
        if (!buf) return -1;
        ctx->in_pkt->buf = buf;
        ctx->in_pkt_cap = cap;
    }
    uint8_t *dst = ctx->in_pkt->buf->data;
    if (pkt_size > 0) {
        memcpy(dst, src, (size_t)pkt_size);
    }
    memset(dst + pkt_size, 0, AV_INPUT_BUFFER_PADDING_SIZE);
    ctx->in_pkt->data = dst;
    ctx->in_pkt->size = (int)pkt_size;
    ctx->in_pkt->pts = AV_NOPTS_VALUE;
    ctx->in_pkt->dts = AV_NOPTS_VALUE;
    ctx->in_pkt->duration = 0;
    ctx->in_pkt->flags = 0;
    ctx->in_pkt->pos = -1;
    return 0;
}

static void reset_stream_state(GobyAudioCtx *ctx) {
    ctx->stream_len = 0;
    ctx->stream_pos = 0;
    ctx->stream_active = 0;
    ctx->stream_header_parsed = 0;
    ctx->stream_codec_tag = 0;
    ctx->stream_src_channels = 0;
    ctx->stream_sample_rate = 48000;
    ctx->stream_timescale = 48000;
    ctx->stream_base_decode_time = 0;
    ctx->stream_pkt_count = 0;
    ctx->stream_cfg_len = 0;
    ctx->stream_pkts_done = 0;
    ctx->stream_target_channels = 2;
    ctx->stream_desired_ch = 2;
    ctx->stream_reset_state = 0;
    ctx->stream_need_init = 0;
    ctx->stream_seq_num = 1;
    ctx->stream_payload_pos = 0;
    ctx->stream_frame_count = 0;
    ctx->stream_emitted_samples = 0;
    ctx->stream_segment_base_pts = 0;
    ctx->stream_have_seg_base = 0;
}

static void reset_pcm_swr(GobyAudioCtx *ctx) {
    if (ctx->pcm_swr_ctx) {
        swr_free(&ctx->pcm_swr_ctx);
    }
    av_channel_layout_uninit(&ctx->pcm_swr_in_ch_layout);
    ctx->pcm_swr_in_fmt = AV_SAMPLE_FMT_NONE;
    ctx->pcm_swr_in_sample_rate = 0;
    ctx->pcm_swr_configured = 0;
    ctx->pcm_swr_passthrough = 0;
}

static void reset_pcm_stream_state(GobyAudioCtx *ctx) {
    ctx->pcm_stream_active = 0;
    ctx->pcm_stream_header_parsed = 0;
    ctx->pcm_stream_codec_id = 0;
    ctx->pcm_stream_max_channels = 2;
    ctx->pcm_stream_target_sr = 0;
    ctx->pcm_stream_codec_tag = 0;
    ctx->pcm_stream_src_channels = 0;
    ctx->pcm_stream_sample_rate = 48000;
    ctx->pcm_stream_timescale = 48000;
    ctx->pcm_stream_base_decode_time = 0;
    ctx->pcm_stream_pkt_count = 0;
    ctx->pcm_stream_pkts_done = 0;
    ctx->pcm_stream_desired_ch = 2;
    ctx->pcm_stream_out_sr = 48000;
    if (!ctx->stream_active) {
        ctx->stream_len = 0;
        ctx->stream_pos = 0;
    }
}

static void reset_pcm_state(GobyAudioCtx *ctx) {
    if (ctx->pcm_fifo) {
        av_audio_fifo_free(ctx->pcm_fifo);
        ctx->pcm_fifo = NULL;
    }
    reset_pcm_swr(ctx);
    ctx->pcm_out_channels = 0;
    ctx->pcm_out_sample_rate = 0;
    ctx->pcm_frames = 0;
    ctx->pcm_channels = 0;
    ctx->pcm_sample_rate = 0;
    ctx->pcm_first_pts_ms = 0.0;
    ctx->pcm_next_sample_pts = 0;
    ctx->pcm_has_pts = 0;
}

static void reset_flac_encoder(GobyAudioCtx *ctx) {
    if (ctx->fifo) {
        av_audio_fifo_free(ctx->fifo);
        ctx->fifo = NULL;
    }
    if (ctx->swr_ctx) {
        swr_free(&ctx->swr_ctx);
    }
    av_channel_layout_uninit(&ctx->swr_in_ch_layout);
    ctx->swr_in_fmt = AV_SAMPLE_FMT_NONE;
    ctx->swr_in_sample_rate = 0;
    ctx->swr_configured = 0;
    ctx->swr_passthrough = 0;
    if (ctx->enc_ctx) {
        avcodec_free_context(&ctx->enc_ctx);
    }
    if (ctx->enc_frame) {
        av_frame_unref(ctx->enc_frame);
    }
}

static void close_codecs(GobyAudioCtx *ctx) {
    reset_flac_encoder(ctx);
    if (ctx->dec_ctx) {
        avcodec_free_context(&ctx->dec_ctx);
    }
    if (ctx->dec_frame) {
        av_frame_unref(ctx->dec_frame);
    }
    ctx->codec_tag = 0;
    ctx->target_channels = 0;
    ctx->sample_rate = 0;
    ctx->out_channels = 0;
    ctx->out_bits_per_sample = 16;
    ctx->next_sample_pts = 0;
    ctx->has_pts = 0;
    ctx->init_len = 0;
    ctx->media_offset = 0;
    ctx->media_len = 0;
    reset_stream_state(ctx);
    reset_pcm_stream_state(ctx);
    reset_pcm_state(ctx);
}

static int alloc_enc_frame(GobyAudioCtx *ctx, int fs) {
    av_frame_unref(ctx->enc_frame);
    ctx->enc_frame->sample_rate = ctx->enc_ctx->sample_rate;
    ctx->enc_frame->format = ctx->enc_ctx->sample_fmt;
    if (av_channel_layout_copy(&ctx->enc_frame->ch_layout, &ctx->enc_ctx->ch_layout) < 0) {
        return -10;
    }
    ctx->enc_frame->nb_samples = fs;
    if (av_frame_get_buffer(ctx->enc_frame, 0) < 0) {
        return -11;
    }
    return 0;
}

static int flush_swr_to_fifo(GobyAudioCtx *ctx) {
    if (!ctx->swr_ctx || !ctx->fifo || !ctx->enc_ctx || ctx->out_channels <= 0) return 0;
    while (1) {
        int max_out = swr_get_out_samples(ctx->swr_ctx, 0);
        if (max_out <= 0) max_out = 4096;
        if (ensure_swr_buf(ctx, ctx->out_channels, ctx->enc_ctx->sample_fmt, max_out) < 0) {
            return -25;
        }
        int conv_n = swr_convert(ctx->swr_ctx, ctx->swr_buf, max_out, NULL, 0);
        if (conv_n < 0) {
            return -25;
        }
        if (conv_n == 0) {
            break;
        }
        if (av_audio_fifo_realloc(ctx->fifo, av_audio_fifo_size(ctx->fifo) + conv_n) < 0) {
            return -26;
        }
        av_audio_fifo_write(ctx->fifo, (void **)ctx->swr_buf, conv_n);
    }
    return 0;
}

static int configure_swr(
    GobyAudioCtx *ctx,
    const AVChannelLayout *in_ch_layout,
    enum AVSampleFormat in_fmt,
    int in_sr
) {
    if (ctx->swr_ctx) {
        swr_free(&ctx->swr_ctx);
    }
    av_channel_layout_uninit(&ctx->swr_in_ch_layout);
    ctx->swr_configured = 0;
    ctx->swr_passthrough = 0;

    // Fast path: skip swresample entirely when sample format, sample rate, and
    // channel layout already match the FLAC encoder's input contract.
    if (
        in_fmt == ctx->enc_ctx->sample_fmt &&
        in_sr == ctx->enc_ctx->sample_rate &&
        av_channel_layout_compare(in_ch_layout, &ctx->enc_ctx->ch_layout) == 0
    ) {
        if (av_channel_layout_copy(&ctx->swr_in_ch_layout, in_ch_layout) < 0) {
            return -23;
        }
        ctx->swr_in_fmt = in_fmt;
        ctx->swr_in_sample_rate = in_sr;
        ctx->swr_passthrough = 1;
        ctx->swr_configured = 1;
        return 0;
    }

    if (swr_alloc_set_opts2(
            &ctx->swr_ctx,
            &ctx->enc_ctx->ch_layout,
            ctx->enc_ctx->sample_fmt,
            ctx->enc_ctx->sample_rate,
            in_ch_layout,
            in_fmt,
            in_sr,
            0,
            NULL) < 0 ||
        swr_init(ctx->swr_ctx) < 0) {
        if (ctx->swr_ctx) swr_free(&ctx->swr_ctx);
        return -23;
    }
    if (av_channel_layout_copy(&ctx->swr_in_ch_layout, in_ch_layout) < 0) {
        swr_free(&ctx->swr_ctx);
        return -23;
    }
    ctx->swr_in_fmt = in_fmt;
    ctx->swr_in_sample_rate = in_sr;
    ctx->swr_passthrough = 0;
    ctx->swr_configured = 1;
    return 0;
}

static int open_decoder_if_needed(
    GobyAudioCtx *ctx,
    int codec_tag,
    uint16_t src_channels,
    int desired_ch,
    const uint8_t *codec_cfg,
    uint32_t cfg_len,
    int reset_state
) {
    if (!reset_state && ctx->dec_ctx && ctx->codec_tag == codec_tag && ctx->target_channels == desired_ch) {
        return 0;
    }
    // Preserve streaming state across codec re-open if invoked mid-stream.
    int saved_active = ctx->stream_active;
    reset_flac_encoder(ctx);
    if (ctx->dec_ctx) avcodec_free_context(&ctx->dec_ctx);
    if (ctx->dec_frame) av_frame_unref(ctx->dec_frame);
    ctx->codec_tag = 0;
    ctx->target_channels = 0;
    ctx->sample_rate = 0;
    ctx->out_channels = 0;
    ctx->out_bits_per_sample = 16;
    ctx->next_sample_pts = 0;
    ctx->has_pts = 0;
    ctx->stream_active = saved_active;
    reset_pcm_state(ctx);

    enum AVCodecID cid = map_codec_tag(codec_tag);
    const AVCodec *dec = avcodec_find_decoder(cid);
    if (!dec) return -4;
    ctx->dec_ctx = avcodec_alloc_context3(dec);
    if (!ctx->dec_ctx) return -5;
    // GBRA bypasses libavformat. TrueHD needs the source channel count
    // before parsing the first major sync, not the requested mixdown.
    if (cid == AV_CODEC_ID_TRUEHD) {
        if (src_channels == 0 || src_channels > 16) {
            avcodec_free_context(&ctx->dec_ctx);
            return -6;
        }
        av_channel_layout_default(&ctx->dec_ctx->ch_layout, src_channels);
    }
    if (codec_cfg && cfg_len > 0) {
        if (cfg_len > (uint32_t)(MAX_WASM_BUF_BYTES - AV_INPUT_BUFFER_PADDING_SIZE)) {
            avcodec_free_context(&ctx->dec_ctx);
            return -6;
        }
        ctx->dec_ctx->extradata = (uint8_t *)av_mallocz((size_t)cfg_len + AV_INPUT_BUFFER_PADDING_SIZE);
        if (!ctx->dec_ctx->extradata) {
            avcodec_free_context(&ctx->dec_ctx);
            return -6;
        }
        memcpy(ctx->dec_ctx->extradata, codec_cfg, (size_t)cfg_len);
        ctx->dec_ctx->extradata_size = (int)cfg_len;
    }
    if (avcodec_open2(ctx->dec_ctx, dec, NULL) < 0) {
        avcodec_free_context(&ctx->dec_ctx);
        return -7;
    }
    ctx->codec_tag = codec_tag;
    ctx->target_channels = desired_ch;
    return 0;
}

// Writes an ISO/IEC 14496-12 + ISO-BMFF-FLAC CMAF audio-only init segment
// (`ftyp` + `moov`) into `out` (which must hold at least FLAC_INIT_SEGMENT_SIZE bytes).
static int write_flac_init_segment(
    uint8_t *out,
    uint32_t sample_rate,
    uint16_t channels,
    uint16_t bits_per_sample,
    const uint8_t *streaminfo34
) {
    memset(out, 0, FLAC_INIT_SEGMENT_SIZE);
    int off = 0;

    // ftyp (32 bytes)
    write_be32(out + off, 32);
    write_tag(out + off + 4, 'f', 't', 'y', 'p');
    write_tag(out + off + 8, 'i', 's', 'o', '5');
    write_be32(out + off + 12, 0x00000200u);
    write_tag(out + off + 16, 'i', 's', 'o', '5');
    write_tag(out + off + 20, 'i', 's', 'o', '6');
    write_tag(out + off + 24, 'm', 'p', '4', '1');
    write_tag(out + off + 28, 'c', 'm', 'f', 'c');
    off += 32;

    // moov (579 bytes)
    write_be32(out + off, 579);
    write_tag(out + off + 4, 'm', 'o', 'o', 'v');
    off += 8;

    // mvhd v0 (108 bytes = 12 hdr + 96 body)
    write_be32(out + off, 108);
    write_tag(out + off + 4, 'm', 'v', 'h', 'd');
    uint8_t *mvhd_body = out + off + 12;
    write_be32(mvhd_body + 8, sample_rate);
    write_be32(mvhd_body + 16, 0x00010000u); // rate 1.0
    write_be16(mvhd_body + 20, 0x0100u);     // volume 1.0
    write_be32(mvhd_body + 32, 0x00010000u); // identity matrix
    write_be32(mvhd_body + 48, 0x00010000u);
    write_be32(mvhd_body + 64, 0x40000000u);
    write_be32(mvhd_body + 92, 2u);          // next_track_ID
    off += 108;

    // trak (423 bytes)
    write_be32(out + off, 423);
    write_tag(out + off + 4, 't', 'r', 'a', 'k');
    off += 8;

    // tkhd v0, flags=3 (92 bytes = 12 hdr + 80 body)
    write_be32(out + off, 92);
    write_tag(out + off + 4, 't', 'k', 'h', 'd');
    write_be32(out + off + 8, 3u);
    uint8_t *tkhd_body = out + off + 12;
    write_be32(tkhd_body + 8, 1u);           // track_ID = 1
    write_be16(tkhd_body + 32, 0x0100u);     // volume = 1.0
    write_be32(tkhd_body + 36, 0x00010000u); // identity matrix
    write_be32(tkhd_body + 52, 0x00010000u);
    write_be32(tkhd_body + 68, 0x40000000u);
    off += 92;

    // mdia (323 bytes)
    write_be32(out + off, 323);
    write_tag(out + off + 4, 'm', 'd', 'i', 'a');
    off += 8;

    // mdhd v0 (32 bytes = 12 hdr + 20 body)
    write_be32(out + off, 32);
    write_tag(out + off + 4, 'm', 'd', 'h', 'd');
    uint8_t *mdhd_body = out + off + 12;
    write_be32(mdhd_body + 8, sample_rate);
    write_be16(mdhd_body + 16, 0x55c4u); // 'und'
    off += 32;

    // hdlr v0 (45 bytes)
    write_be32(out + off, 45);
    write_tag(out + off + 4, 'h', 'd', 'l', 'r');
    write_tag(out + off + 16, 's', 'o', 'u', 'n');
    memcpy(out + off + 32, "SoundHandler", 13);
    off += 45;

    // minf (238 bytes)
    write_be32(out + off, 238);
    write_tag(out + off + 4, 'm', 'i', 'n', 'f');
    off += 8;

    // smhd v0 (16 bytes)
    write_be32(out + off, 16);
    write_tag(out + off + 4, 's', 'm', 'h', 'd');
    off += 16;

    // dinf (36 bytes) -> dref (28 bytes) -> url  (12 bytes)
    write_be32(out + off, 36);
    write_tag(out + off + 4, 'd', 'i', 'n', 'f');
    off += 8;

    write_be32(out + off, 28);
    write_tag(out + off + 4, 'd', 'r', 'e', 'f');
    write_be32(out + off + 12, 1u); // entry_count = 1
    off += 16;

    write_be32(out + off, 12);
    write_tag(out + off + 4, 'u', 'r', 'l', ' ');
    write_be32(out + off + 8, 1u); // flags = 1 (self-contained)
    off += 12;

    // stbl (178 bytes)
    write_be32(out + off, 178);
    write_tag(out + off + 4, 's', 't', 'b', 'l');
    off += 8;

    // stsd v0 (102 bytes = 12 hdr + 4 entry_count + 86 fLaC)
    write_be32(out + off, 102);
    write_tag(out + off + 4, 's', 't', 's', 'd');
    write_be32(out + off + 12, 1u);
    off += 16;

    // fLaC AudioSampleEntry (86 bytes = 8 hdr + 28 fixed fields + 50 dfLa)
    write_be32(out + off, 86);
    write_tag(out + off + 4, 'f', 'L', 'a', 'C');
    uint8_t *ase = out + off + 8;
    write_be16(ase + 6, 1u); // data_reference_index = 1
    write_be16(ase + 16, channels);
    write_be16(ase + 18, bits_per_sample ? bits_per_sample : 16u);
    // ISO-BMFF-FLAC: AudioSampleEntry samplerate is 16.16 fixed point; write 0 when
    // sample_rate > 65535 (e.g. 96kHz/192kHz) so decoders read the 20-bit STREAMINFO rate.
    write_be32(ase + 24, sample_rate <= 0xFFFFu ? (sample_rate << 16) : 0u);
    off += 36;

    // dfLa v0 (50 bytes = 12 hdr + 4 FLAC metadata block header + 34 STREAMINFO)
    write_be32(out + off, 50);
    write_tag(out + off + 4, 'd', 'f', 'L', 'a');
    write_be32(out + off + 12, 0x80000022u); // last=1, type=0 (STREAMINFO), len=34
    memcpy(out + off + 16, streaminfo34, FLAC_STREAMINFO_SIZE);
    off += 50;

    // stts v0 (16 bytes)
    write_be32(out + off, 16);
    write_tag(out + off + 4, 's', 't', 't', 's');
    off += 16;

    // stsc v0 (16 bytes)
    write_be32(out + off, 16);
    write_tag(out + off + 4, 's', 't', 's', 'c');
    off += 16;

    // stsz v0 (20 bytes)
    write_be32(out + off, 20);
    write_tag(out + off + 4, 's', 't', 's', 'z');
    off += 20;

    // stco v0 (16 bytes)
    write_be32(out + off, 16);
    write_tag(out + off + 4, 's', 't', 'c', 'o');
    off += 16;

    // mvex (40 bytes) -> trex v0 (32 bytes)
    write_be32(out + off, 40);
    write_tag(out + off + 4, 'm', 'v', 'e', 'x');
    off += 8;

    write_be32(out + off, 32);
    write_tag(out + off + 4, 't', 'r', 'e', 'x');
    write_be32(out + off + 12, 1u); // track_ID = 1
    write_be32(out + off + 16, 1u); // default_sample_description_index = 1
    off += 32;

    return off;
}

// Writes one CMAF media segment (`moof` + `mdat`) in-place into `ctx->media_buf`
// directly in front of the already-staged FLAC payload.
static int build_flac_media_segment(
    GobyAudioCtx *ctx,
    uint32_t sequence_number,
    uint64_t base_sample_pts,
    uint32_t frame_count,
    uint32_t total_payload_bytes
) {
    if (frame_count == 0 || total_payload_bytes == 0) {
        ctx->media_offset = 0;
        ctx->media_len = 0;
        return 0;
    }

    if (frame_count > (uint32_t)MAX_WASM_FRAME_COUNT ||
        total_payload_bytes > (uint32_t)MAX_WASM_BUF_BYTES) {
        return -30;
    }

    const uint32_t mfhd_size = 16;
    const uint32_t tfhd_size = 16;
    const uint32_t tfdt_size = 20;
    const uint32_t trun_size = 20u + frame_count * 8u;
    const uint32_t traf_size = 8u + tfhd_size + tfdt_size + trun_size;
    const uint32_t moof_size = 8u + mfhd_size + traf_size;
    const uint32_t mdat_size = 8u + total_payload_bytes;
    const uint32_t hdr_size = moof_size + 8u;
    const uint32_t data_offset = hdr_size;
    if (hdr_size > (uint32_t)MAX_WASM_BUF_BYTES ||
        total_payload_bytes > (uint32_t)MAX_WASM_BUF_BYTES - hdr_size) {
        return -30;
    }
    const uint32_t total_size = hdr_size + total_payload_bytes;

    uint8_t *out;
    if (hdr_size <= MEDIA_HDR_RESERVE_BYTES) {
        ctx->media_offset = (int)(MEDIA_HDR_RESERVE_BYTES - hdr_size);
        out = ctx->media_buf + ctx->media_offset;
    } else {
        if (ensure_u8_buf(&ctx->media_buf, &ctx->media_cap, (int)total_size) < 0) {
            return -30;
        }
        memmove(
            ctx->media_buf + hdr_size,
            ctx->media_buf + MEDIA_HDR_RESERVE_BYTES,
            (size_t)total_payload_bytes);
        ctx->media_offset = 0;
        out = ctx->media_buf;
    }

    uint32_t off = 0;

    // moof
    write_be32(out + off, moof_size);
    write_tag(out + off + 4, 'm', 'o', 'o', 'f');
    off += 8;

    // mfhd v0
    write_be32(out + off, mfhd_size);
    write_tag(out + off + 4, 'm', 'f', 'h', 'd');
    write_be32(out + off + 8, 0u);
    write_be32(out + off + 12, sequence_number);
    off += mfhd_size;

    // traf
    write_be32(out + off, traf_size);
    write_tag(out + off + 4, 't', 'r', 'a', 'f');
    off += 8;

    // tfhd v0, flags = 0x020000 (default-base-is-moof)
    write_be32(out + off, tfhd_size);
    write_tag(out + off + 4, 't', 'f', 'h', 'd');
    write_be32(out + off + 8, 0x00020000u);
    write_be32(out + off + 12, 1u); // track_ID = 1
    off += tfhd_size;

    // tfdt v1 (64-bit baseMediaDecodeTime)
    write_be32(out + off, tfdt_size);
    write_tag(out + off + 4, 't', 'f', 'd', 't');
    write_be32(out + off + 8, 0x01000000u); // version=1, flags=0
    write_be64(out + off + 12, base_sample_pts);
    off += tfdt_size;

    // trun v0, flags = 0x000301 (data-offset | sample-duration | sample-size)
    write_be32(out + off, trun_size);
    write_tag(out + off + 4, 't', 'r', 'u', 'n');
    write_be32(out + off + 8, 0x00000301u);
    write_be32(out + off + 12, frame_count);
    write_be32(out + off + 16, data_offset);
    off += 20;

    for (uint32_t i = 0; i < frame_count; i++) {
        write_be32(out + off, ctx->frame_durations[i]);
        write_be32(out + off + 4, ctx->frame_sizes[i]);
        off += 8;
    }

    // mdat header — FLAC payload is already contiguous at out + off.
    write_be32(out + off, mdat_size);
    write_tag(out + off + 4, 'm', 'd', 'a', 't');
    off += 8;

    ctx->media_len = (int)(off + total_payload_bytes);
    return ctx->media_len;
}

static int stage_flac_packet(
    GobyAudioCtx *ctx,
    uint32_t *payload_pos,
    uint32_t *frame_count,
    const AVPacket *pkt,
    uint32_t nb_samples
) {
    if (pkt->size <= 0 || nb_samples == 0) return 0;
    if (*frame_count >= (uint32_t)MAX_WASM_FRAME_COUNT) return -1;
    if (ensure_frame_cap(ctx, (int)(*frame_count + 1u)) < 0) return -1;
    uint32_t pkt_sz = (uint32_t)pkt->size;
    if (pkt_sz > (uint32_t)MAX_WASM_BUF_BYTES ||
        *payload_pos > (uint32_t)MAX_WASM_BUF_BYTES - pkt_sz) {
        return -1;
    }
    uint32_t next_payload = *payload_pos + pkt_sz;
    if (next_payload > (uint32_t)MAX_WASM_BUF_BYTES - MEDIA_HDR_RESERVE_BYTES) {
        return -1;
    }
    uint32_t need_buf = MEDIA_HDR_RESERVE_BYTES + next_payload;
    if (ensure_u8_buf(&ctx->media_buf, &ctx->media_cap, (int)need_buf) < 0) {
        return -1;
    }
    ctx->frame_durations[*frame_count] = nb_samples;
    ctx->frame_sizes[*frame_count] = pkt_sz;
    memcpy(ctx->media_buf + MEDIA_HDR_RESERVE_BYTES + *payload_pos, pkt->data, (size_t)pkt_sz);
    *payload_pos = next_payload;
    (*frame_count)++;
    return 0;
}

static int drain_fifo_to_flac(
    GobyAudioCtx *ctx,
    uint32_t *payload_pos,
    uint32_t *frame_count,
    uint64_t *emitted_samples,
    int drain_partial
) {
    if (!ctx->enc_ctx || !ctx->fifo) return 0;
    int fs = ctx->enc_ctx->frame_size > 0 ? ctx->enc_ctx->frame_size : 1152;
    while (av_audio_fifo_size(ctx->fifo) >= fs || (drain_partial && av_audio_fifo_size(ctx->fifo) > 0)) {
        int take = av_audio_fifo_size(ctx->fifo);
        if (take > fs) take = fs;
        if (!ctx->enc_frame->buf[0]) {
            int aerr = alloc_enc_frame(ctx, fs);
            if (aerr < 0) return aerr;
        } else {
            ctx->enc_frame->nb_samples = fs;
            if (av_frame_make_writable(ctx->enc_frame) < 0) {
                return -11;
            }
        }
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
            if (stage_flac_packet(ctx, payload_pos, frame_count, ctx->out_pkt, dur) < 0) {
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
            if (stage_flac_packet(ctx, payload_pos, frame_count, ctx->out_pkt, dur) < 0) {
                av_packet_unref(ctx->out_pkt);
                return -14;
            }
            *emitted_samples += dur;
            av_packet_unref(ctx->out_pkt);
        }
    }
    return 0;
}

static int process_decoded_frame(
    GobyAudioCtx *ctx,
    uint32_t default_sample_rate,
    uint32_t timescale,
    uint64_t base_decode_time,
    int desired_ch,
    uint32_t *payload_pos,
    uint32_t *frame_count,
    uint64_t *emitted_samples,
    uint64_t *segment_base_pts,
    int *have_seg_base
) {
    int sr = ctx->dec_frame->sample_rate > 0 ? ctx->dec_frame->sample_rate : (int)default_sample_rate;
    if (sr <= 0 || sr > MAX_WASM_SAMPLE_RATE || timescale == 0) {
        return -22;
    }
    enum AVSampleFormat in_fmt = (enum AVSampleFormat)ctx->dec_frame->format;

    if (!ctx->enc_ctx) {
        const AVCodec *enc = avcodec_find_encoder(AV_CODEC_ID_FLAC);
        if (!enc) return -20;
        ctx->enc_ctx = avcodec_alloc_context3(enc);
        if (!ctx->enc_ctx) return -21;
        int target_bits = detect_target_bits_per_sample(ctx->dec_ctx, in_fmt);
        ctx->enc_ctx->sample_rate = sr;
        if (target_bits == 24) {
            ctx->enc_ctx->sample_fmt = AV_SAMPLE_FMT_S32;
            ctx->enc_ctx->bits_per_raw_sample = 24;
        } else {
            ctx->enc_ctx->sample_fmt = AV_SAMPLE_FMT_S16;
            ctx->enc_ctx->bits_per_raw_sample = 16;
        }
        av_channel_layout_default(&ctx->enc_ctx->ch_layout, desired_ch);
        ctx->enc_ctx->compression_level = 0;
        ctx->enc_ctx->frame_size = 1152;
        if (avcodec_open2(ctx->enc_ctx, enc, NULL) < 0) {
            reset_flac_encoder(ctx);
            return -22;
        }

        int fs = ctx->enc_ctx->frame_size > 0 ? ctx->enc_ctx->frame_size : 1152;
        int ferr = alloc_enc_frame(ctx, fs);
        if (ferr < 0) {
            reset_flac_encoder(ctx);
            return ferr;
        }

        int serr = configure_swr(ctx, &ctx->dec_frame->ch_layout, in_fmt, sr);
        if (serr < 0) {
            reset_flac_encoder(ctx);
            return serr;
        }

        ctx->fifo = av_audio_fifo_alloc(ctx->enc_ctx->sample_fmt, ctx->enc_ctx->ch_layout.nb_channels, 8192);
        if (!ctx->fifo) {
            reset_flac_encoder(ctx);
            return -24;
        }
        ctx->sample_rate = sr;
        ctx->out_channels = ctx->enc_ctx->ch_layout.nb_channels;
        ctx->out_bits_per_sample = target_bits;
    } else if (
        !ctx->swr_configured ||
        in_fmt != ctx->swr_in_fmt ||
        sr != ctx->swr_in_sample_rate ||
        av_channel_layout_compare(&ctx->dec_frame->ch_layout, &ctx->swr_in_ch_layout) != 0
    ) {
        // Mid-stream channel layout, sample format, or sample rate change:
        // flush buffered samples from the prior resampler before re-initializing.
        int flerr = flush_swr_to_fifo(ctx);
        if (flerr < 0) return flerr;
        int serr = configure_swr(ctx, &ctx->dec_frame->ch_layout, in_fmt, sr);
        if (serr < 0) return serr;
    }

    if (!(*have_seg_base)) {
        if (!ctx->has_pts) {
            ctx->next_sample_pts = (base_decode_time * (uint64_t)ctx->sample_rate) / (uint64_t)timescale;
            ctx->has_pts = 1;
        }
        *segment_base_pts = ctx->next_sample_pts;
        *have_seg_base = 1;
    }

    if (ctx->swr_passthrough) {
        int nb = ctx->dec_frame->nb_samples;
        if (nb > 0) {
            if (av_audio_fifo_realloc(ctx->fifo, av_audio_fifo_size(ctx->fifo) + nb) < 0) {
                return -26;
            }
            av_audio_fifo_write(ctx->fifo, (void **)ctx->dec_frame->data, nb);
        }
    } else {
        int max_out = swr_get_out_samples(ctx->swr_ctx, ctx->dec_frame->nb_samples);
        if (max_out <= 0) return 0;
        if (ensure_swr_buf(ctx, ctx->out_channels, ctx->enc_ctx->sample_fmt, max_out) < 0) {
            return -25;
        }
        int conv_n = swr_convert(
            ctx->swr_ctx,
            ctx->swr_buf,
            max_out,
            (const uint8_t **)ctx->dec_frame->data,
            ctx->dec_frame->nb_samples);
        if (conv_n < 0) {
            return -25;
        }
        if (conv_n > 0) {
            if (av_audio_fifo_realloc(ctx->fifo, av_audio_fifo_size(ctx->fifo) + conv_n) < 0) {
                return -26;
            }
            av_audio_fifo_write(ctx->fifo, (void **)ctx->swr_buf, conv_n);
        }
    }

    return drain_fifo_to_flac(ctx, payload_pos, frame_count, emitted_samples, 0);
}

static int emit_staged_segment(
    GobyAudioCtx *ctx,
    uint32_t sequence_number,
    uint64_t segment_base_pts,
    uint32_t frame_count,
    uint32_t payload_pos,
    uint64_t emitted_samples,
    int need_init
) {
    if (!ctx->enc_ctx || ctx->enc_ctx->extradata_size < FLAC_STREAMINFO_SIZE || frame_count == 0) {
        ctx->init_len = 0;
        ctx->media_offset = 0;
        ctx->media_len = 0;
        return 0;
    }

    ctx->next_sample_pts += emitted_samples;

    if (need_init) {
        ctx->init_len = write_flac_init_segment(
            ctx->init_buf,
            (uint32_t)ctx->sample_rate,
            (uint16_t)ctx->out_channels,
            (uint16_t)(ctx->out_bits_per_sample > 0 ? ctx->out_bits_per_sample : 16),
            ctx->enc_ctx->extradata);
    } else {
        ctx->init_len = 0;
    }

    return build_flac_media_segment(
        ctx, sequence_number, segment_base_pts, frame_count, payload_pos);
}

EMSCRIPTEN_KEEPALIVE
GobyAudioCtx *goby_audio_create(void) {
    av_log_set_level(AV_LOG_QUIET);
    GobyAudioCtx *ctx = (GobyAudioCtx *)calloc(1, sizeof(GobyAudioCtx));
    if (!ctx) return NULL;
    ctx->swr_in_fmt = AV_SAMPLE_FMT_NONE;
    ctx->swr_buf_fmt = AV_SAMPLE_FMT_NONE;
    ctx->pcm_swr_in_fmt = AV_SAMPLE_FMT_NONE;
    ctx->out_bits_per_sample = 16;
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
    free_swr_buf(ctx);
    if (ctx->in_pkt) av_packet_free(&ctx->in_pkt);
    if (ctx->out_pkt) av_packet_free(&ctx->out_pkt);
    if (ctx->dec_frame) av_frame_free(&ctx->dec_frame);
    if (ctx->enc_frame) av_frame_free(&ctx->enc_frame);
    if (ctx->frame_durations) free(ctx->frame_durations);
    if (ctx->frame_sizes) free(ctx->frame_sizes);
    if (ctx->media_buf) free(ctx->media_buf);
    if (ctx->stream_buf) free(ctx->stream_buf);
    if (ctx->pcm_buf) free(ctx->pcm_buf);
    free(ctx);
}

EMSCRIPTEN_KEEPALIVE
uint8_t *goby_audio_init_ptr(GobyAudioCtx *ctx) {
    return ctx ? ctx->init_buf : NULL;
}

EMSCRIPTEN_KEEPALIVE
int goby_audio_init_len(GobyAudioCtx *ctx) {
    return ctx ? ctx->init_len : 0;
}

EMSCRIPTEN_KEEPALIVE
uint8_t *goby_audio_media_ptr(GobyAudioCtx *ctx) {
    return (ctx && ctx->media_buf) ? (ctx->media_buf + ctx->media_offset) : NULL;
}

EMSCRIPTEN_KEEPALIVE
int goby_audio_media_len(GobyAudioCtx *ctx) {
    return ctx ? ctx->media_len : 0;
}

// Standalone helper exported for direct ISO-BMFF FLAC init segment verification.
EMSCRIPTEN_KEEPALIVE
int goby_audio_build_flac_init(
    GobyAudioCtx *ctx,
    uint32_t sample_rate,
    uint16_t channels,
    uint16_t bits_per_sample,
    const uint8_t *streaminfo,
    int streaminfo_len
) {
    if (!ctx || !streaminfo || streaminfo_len != FLAC_STREAMINFO_SIZE ||
        !is_valid_sample_rate(sample_rate) || channels == 0 || channels > 8) {
        return -1;
    }
    ctx->init_len = write_flac_init_segment(
        ctx->init_buf, sample_rate, channels, bits_per_sample, streaminfo);
    return ctx->init_len;
}

// Begins an incremental/streaming GBRA v1 decode session for one HTTP segment.
EMSCRIPTEN_KEEPALIVE
int goby_audio_stream_begin(
    GobyAudioCtx *ctx,
    uint32_t sequence_number,
    int target_channels,
    int reset_state,
    int need_init
) {
    if (!ctx) return -1;
    ctx->init_len = 0;
    ctx->media_offset = 0;
    ctx->media_len = 0;
    reset_stream_state(ctx);
    ctx->stream_active = 1;
    ctx->stream_seq_num = sequence_number > 0 ? sequence_number : 1u;
    ctx->stream_target_channels = target_channels;
    ctx->stream_reset_state = reset_state ? 1 : 0;
    ctx->stream_need_init = need_init ? 1 : 0;
    return 0;
}

// Feeds an arbitrary HTTP byte chunk into an active streaming GBRA decode session.
// Decodes every complete packet immediately; when `emit_threshold_frames > 0` and
// at least that many FLAC frames are staged, emits an immediate CMAF sub-fragment
// (init_buf + media_buf) and returns `media_len` (>0). Returns 0 when more bytes
// are needed, or negative on error.
EMSCRIPTEN_KEEPALIVE
int goby_audio_feed_gbra_chunk(
    GobyAudioCtx *ctx,
    const uint8_t *chunk,
    int chunk_len,
    int emit_threshold_frames
) {
    if (!ctx || !ctx->stream_active) return -1;
    ctx->init_len = 0;
    ctx->media_offset = 0;
    ctx->media_len = 0;
    if (chunk_len < 0 || (chunk_len > 0 && !chunk)) return -1;

    if (chunk_len > 0) {
        if (ctx->stream_pos > 0) {
            int rem = ctx->stream_len - ctx->stream_pos;
            if (rem > 0) {
                memmove(ctx->stream_buf, ctx->stream_buf + ctx->stream_pos, (size_t)rem);
            }
            ctx->stream_len = rem;
            ctx->stream_pos = 0;
        }
        if (ctx->stream_len > MAX_WASM_BUF_BYTES - chunk_len) {
            reset_stream_state(ctx);
            return -9;
        }
        if (ensure_u8_buf(&ctx->stream_buf, &ctx->stream_cap, ctx->stream_len + chunk_len) < 0) {
            reset_stream_state(ctx);
            return -9;
        }
        memcpy(ctx->stream_buf + ctx->stream_len, chunk, (size_t)chunk_len);
        ctx->stream_len += chunk_len;
    }

    if (!ctx->stream_header_parsed) {
        int avail = ctx->stream_len - ctx->stream_pos;
        if (avail < GBRA_HEADER_SIZE) {
            return 0;
        }
        const uint8_t *hdr = ctx->stream_buf + ctx->stream_pos;
        if (hdr[0] != 'G' || hdr[1] != 'B' || hdr[2] != 'R' || hdr[3] != 'A' || hdr[4] != 1) {
            reset_stream_state(ctx);
            return -2;
        }
        uint32_t cfg_len = read_be32(hdr + 28);
        if (cfg_len > (uint32_t)(MAX_WASM_BUF_BYTES - GBRA_HEADER_SIZE)) {
            reset_stream_state(ctx);
            return -3;
        }
        if ((uint32_t)avail < (uint32_t)GBRA_HEADER_SIZE + cfg_len) {
            return 0;
        }

        ctx->stream_codec_tag = (int)hdr[5];
        ctx->stream_src_channels = read_be16(hdr + 6);
        ctx->stream_sample_rate = read_be32(hdr + 8);
        ctx->stream_timescale = read_be32(hdr + 12);
        ctx->stream_base_decode_time = read_be64(hdr + 16);
        ctx->stream_pkt_count = read_be32(hdr + 24);
        ctx->stream_cfg_len = cfg_len;
        if (ctx->stream_sample_rate == 0) ctx->stream_sample_rate = 48000;
        if (!is_valid_sample_rate(ctx->stream_sample_rate)) {
            reset_stream_state(ctx);
            return -3;
        }
        if (ctx->stream_timescale == 0) ctx->stream_timescale = ctx->stream_sample_rate;
        ctx->stream_desired_ch =
            (ctx->stream_target_channels == 6 && ctx->stream_src_channels >= 6) ? 6 : 2;

        const uint8_t *codec_cfg = cfg_len > 0 ? (hdr + GBRA_HEADER_SIZE) : NULL;
        int derr = open_decoder_if_needed(
            ctx,
            ctx->stream_codec_tag,
            ctx->stream_src_channels,
            ctx->stream_desired_ch,
            codec_cfg,
            cfg_len,
            ctx->stream_reset_state);
        if (derr < 0) {
            reset_stream_state(ctx);
            return derr;
        }
        ctx->stream_pos += GBRA_HEADER_SIZE + (int)cfg_len;
        ctx->stream_header_parsed = 1;
    }

    while (ctx->stream_pkts_done < ctx->stream_pkt_count) {
        int avail = ctx->stream_len - ctx->stream_pos;
        if (avail < 8) break;
        const uint8_t *p = ctx->stream_buf + ctx->stream_pos;
        uint32_t pkt_size = read_be32(p + 4);
        if (pkt_size > (uint32_t)(MAX_WASM_BUF_BYTES - AV_INPUT_BUFFER_PADDING_SIZE)) {
            reset_stream_state(ctx);
            return -9;
        }
        if ((uint32_t)(avail - 8) < pkt_size) break;

        if (prepare_input_packet(ctx, p + 8, pkt_size) < 0) {
            reset_stream_state(ctx);
            return -9;
        }
        ctx->stream_pos += 8 + (int)pkt_size;
        ctx->stream_pkts_done++;

        if (avcodec_send_packet(ctx->dec_ctx, ctx->in_pkt) < 0) {
            continue;
        }
        while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
            int perr = process_decoded_frame(
                ctx,
                ctx->stream_sample_rate,
                ctx->stream_timescale,
                ctx->stream_base_decode_time,
                ctx->stream_desired_ch,
                &ctx->stream_payload_pos,
                &ctx->stream_frame_count,
                &ctx->stream_emitted_samples,
                &ctx->stream_segment_base_pts,
                &ctx->stream_have_seg_base);
            av_frame_unref(ctx->dec_frame);
            if (perr < 0) {
                reset_stream_state(ctx);
                return perr;
            }
        }
    }

    // Compact consumed prefix so stream_buf stays bounded to one incomplete packet.
    if (ctx->stream_pos > 0) {
        int rem = ctx->stream_len - ctx->stream_pos;
        if (rem > 0) {
            memmove(ctx->stream_buf, ctx->stream_buf + ctx->stream_pos, (size_t)rem);
        }
        ctx->stream_len = rem;
        ctx->stream_pos = 0;
    }

    if (
        emit_threshold_frames > 0 &&
        ctx->stream_frame_count >= (uint32_t)emit_threshold_frames &&
        ctx->enc_ctx &&
        ctx->enc_ctx->extradata_size >= FLAC_STREAMINFO_SIZE
    ) {
        int out_len = emit_staged_segment(
            ctx,
            ctx->stream_seq_num,
            ctx->stream_segment_base_pts,
            ctx->stream_frame_count,
            ctx->stream_payload_pos,
            ctx->stream_emitted_samples,
            ctx->stream_need_init);
        if (out_len < 0) {
            reset_stream_state(ctx);
            return out_len;
        }
        ctx->stream_seq_num++;
        ctx->stream_need_init = 0;
        ctx->stream_payload_pos = 0;
        ctx->stream_frame_count = 0;
        ctx->stream_emitted_samples = 0;
        ctx->stream_have_seg_base = 0;
        return out_len;
    }

    return 0;
}

// Finishes an active streaming GBRA decode session, optionally draining EOF
// buffers, and emits any remaining staged FLAC frames into media_buf.
EMSCRIPTEN_KEEPALIVE
int goby_audio_stream_finish(GobyAudioCtx *ctx, int flush_eof) {
    if (!ctx || !ctx->stream_active) return -1;
    ctx->init_len = 0;
    ctx->media_offset = 0;
    ctx->media_len = 0;

    if (!ctx->stream_header_parsed || ctx->stream_pkts_done < ctx->stream_pkt_count) {
        reset_stream_state(ctx);
        return -9;
    }

    if (flush_eof) {
        if (ctx->dec_ctx) {
            avcodec_send_packet(ctx->dec_ctx, NULL);
            while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
                int perr = process_decoded_frame(
                    ctx,
                    ctx->stream_sample_rate,
                    ctx->stream_timescale,
                    ctx->stream_base_decode_time,
                    ctx->stream_desired_ch,
                    &ctx->stream_payload_pos,
                    &ctx->stream_frame_count,
                    &ctx->stream_emitted_samples,
                    &ctx->stream_segment_base_pts,
                    &ctx->stream_have_seg_base);
                av_frame_unref(ctx->dec_frame);
                if (perr < 0) {
                    avcodec_flush_buffers(ctx->dec_ctx);
                    reset_stream_state(ctx);
                    return perr;
                }
            }
            avcodec_flush_buffers(ctx->dec_ctx);
        }
        if (ctx->enc_ctx) {
            int flerr = flush_swr_to_fifo(ctx);
            if (flerr < 0) {
                reset_flac_encoder(ctx);
                reset_stream_state(ctx);
                return flerr;
            }
            int derr = drain_fifo_to_flac(
                ctx,
                &ctx->stream_payload_pos,
                &ctx->stream_frame_count,
                &ctx->stream_emitted_samples,
                1);
            if (derr < 0) {
                reset_flac_encoder(ctx);
                reset_stream_state(ctx);
                return derr;
            }
        }
    }

    int out_len = emit_staged_segment(
        ctx,
        ctx->stream_seq_num,
        ctx->stream_segment_base_pts,
        ctx->stream_frame_count,
        ctx->stream_payload_pos,
        ctx->stream_emitted_samples,
        ctx->stream_need_init);
    if (flush_eof && ctx->enc_ctx) {
        if (ctx->enc_ctx->codec &&
            (ctx->enc_ctx->codec->capabilities & AV_CODEC_CAP_ENCODER_FLUSH)) {
            avcodec_flush_buffers(ctx->enc_ctx);
        } else {
            // FFmpeg's FLAC encoder lacks AV_CODEC_CAP_ENCODER_FLUSH, so
            // avcodec_flush_buffers leaves it stuck in AVERROR_EOF. Reset the
            // encoder/swr/fifo after emitting the segment while preserving
            // init_buf, media_buf, and next_sample_pts.
            reset_flac_encoder(ctx);
        }
    }
    reset_stream_state(ctx);
    return out_len;
}

// Transcodes one complete GBRA v1 segment directly into ISO-BMFF FLAC CMAF init
// (ftyp+moov when need_init != 0) and media (moof+mdat) segments stored in
// ctx->init_buf and ctx->media_buf. Returns media segment byte length (>=0), or
// negative on error. Preserved for backward compatibility with whole-segment callers.
EMSCRIPTEN_KEEPALIVE
int goby_audio_transcode_gbra(
    GobyAudioCtx *ctx,
    const uint8_t *gbra,
    int gbra_len,
    uint32_t sequence_number,
    int target_channels,
    int reset_state,
    int flush_eof,
    int need_init
) {
    if (!ctx) return -1;
    ctx->init_len = 0;
    ctx->media_offset = 0;
    ctx->media_len = 0;
    if (!gbra || gbra_len < GBRA_HEADER_SIZE) return -1;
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
    if (!is_valid_sample_rate(sample_rate)) return -3;
    if (timescale == 0) timescale = sample_rate;
    int desired_ch = (target_channels == 6 && src_channels >= 6) ? 6 : 2;

    int pos = GBRA_HEADER_SIZE;
    if (cfg_len > (uint32_t)(gbra_len - pos)) return -3;
    const uint8_t *codec_cfg = cfg_len > 0 ? (gbra + pos) : NULL;
    pos += (int)cfg_len;

    int oerr = open_decoder_if_needed(
        ctx, codec_tag, src_channels, desired_ch, codec_cfg, cfg_len, reset_state);
    if (oerr < 0) return oerr;

    uint32_t payload_pos = 0;
    uint32_t frame_count = 0;
    uint64_t emitted_samples = 0;
    uint64_t segment_base_pts = 0;
    int have_seg_base = 0;

    for (uint32_t i = 0; i < pkt_count; i++) {
        if (gbra_len - pos < 8) return -9;
        uint32_t pkt_size = read_be32(gbra + pos + 4);
        pos += 8;
        if (pkt_size > (uint32_t)(gbra_len - pos)) return -9;

        if (prepare_input_packet(ctx, gbra + pos, pkt_size) < 0) {
            return -9;
        }
        pos += (int)pkt_size;

        if (avcodec_send_packet(ctx->dec_ctx, ctx->in_pkt) < 0) {
            continue;
        }
        while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
            int perr = process_decoded_frame(
                ctx,
                sample_rate,
                timescale,
                base_decode_time,
                desired_ch,
                &payload_pos,
                &frame_count,
                &emitted_samples,
                &segment_base_pts,
                &have_seg_base);
            av_frame_unref(ctx->dec_frame);
            if (perr < 0) return perr;
        }
    }

    if (flush_eof) {
        if (ctx->dec_ctx) {
            avcodec_send_packet(ctx->dec_ctx, NULL);
            while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
                int perr = process_decoded_frame(
                    ctx,
                    sample_rate,
                    timescale,
                    base_decode_time,
                    desired_ch,
                    &payload_pos,
                    &frame_count,
                    &emitted_samples,
                    &segment_base_pts,
                    &have_seg_base);
                av_frame_unref(ctx->dec_frame);
                if (perr < 0) {
                    avcodec_flush_buffers(ctx->dec_ctx);
                    return perr;
                }
            }
            avcodec_flush_buffers(ctx->dec_ctx);
        }
        if (ctx->enc_ctx) {
            int flerr = flush_swr_to_fifo(ctx);
            if (flerr < 0) {
                reset_flac_encoder(ctx);
                return flerr;
            }
            int derr = drain_fifo_to_flac(ctx, &payload_pos, &frame_count, &emitted_samples, 1);
            if (derr < 0) {
                reset_flac_encoder(ctx);
                return derr;
            }
        }
    }

    int out_len = emit_staged_segment(
        ctx,
        sequence_number,
        segment_base_pts,
        frame_count,
        payload_pos,
        emitted_samples,
        need_init);
    if (flush_eof && ctx->enc_ctx) {
        if (ctx->enc_ctx->codec &&
            (ctx->enc_ctx->codec->capabilities & AV_CODEC_CAP_ENCODER_FLUSH)) {
            avcodec_flush_buffers(ctx->enc_ctx);
        } else {
            reset_flac_encoder(ctx);
        }
    }
    return out_len;
}

static int flush_pcm_swr_to_fifo(GobyAudioCtx *ctx) {
    if (!ctx->pcm_swr_ctx || !ctx->pcm_fifo || ctx->pcm_out_channels <= 0) return 0;
    while (1) {
        int max_out = swr_get_out_samples(ctx->pcm_swr_ctx, 0);
        if (max_out <= 0) max_out = 4096;
        if (ensure_swr_buf(ctx, ctx->pcm_out_channels, AV_SAMPLE_FMT_FLTP, max_out) < 0) {
            return -25;
        }
        int conv_n = swr_convert(ctx->pcm_swr_ctx, ctx->swr_buf, max_out, NULL, 0);
        if (conv_n < 0) {
            return -25;
        }
        if (conv_n == 0) {
            break;
        }
        if (av_audio_fifo_realloc(ctx->pcm_fifo, av_audio_fifo_size(ctx->pcm_fifo) + conv_n) < 0) {
            return -26;
        }
        av_audio_fifo_write(ctx->pcm_fifo, (void **)ctx->swr_buf, conv_n);
    }
    return 0;
}

static int configure_pcm_swr(
    GobyAudioCtx *ctx,
    const AVChannelLayout *in_ch_layout,
    enum AVSampleFormat in_fmt,
    int in_sr,
    int out_channels,
    int out_sr
) {
    reset_pcm_swr(ctx);

    AVChannelLayout out_ch_layout = {0};
    av_channel_layout_default(&out_ch_layout, out_channels);

    // Fast path: AC-3/E-AC-3 already decode to AV_SAMPLE_FMT_FLTP; skip swresample
    // when sample format, rate, and channel layout already match the Web Audio output.
    if (
        in_fmt == AV_SAMPLE_FMT_FLTP &&
        in_sr == out_sr &&
        av_channel_layout_compare(in_ch_layout, &out_ch_layout) == 0
    ) {
        av_channel_layout_uninit(&out_ch_layout);
        if (av_channel_layout_copy(&ctx->pcm_swr_in_ch_layout, in_ch_layout) < 0) {
            return -23;
        }
        ctx->pcm_swr_in_fmt = in_fmt;
        ctx->pcm_swr_in_sample_rate = in_sr;
        ctx->pcm_swr_passthrough = 1;
        ctx->pcm_swr_configured = 1;
        return 0;
    }

    int rc = swr_alloc_set_opts2(
        &ctx->pcm_swr_ctx,
        &out_ch_layout,
        AV_SAMPLE_FMT_FLTP,
        out_sr,
        in_ch_layout,
        in_fmt,
        in_sr,
        0,
        NULL);
    av_channel_layout_uninit(&out_ch_layout);
    if (rc < 0 || swr_init(ctx->pcm_swr_ctx) < 0) {
        if (ctx->pcm_swr_ctx) swr_free(&ctx->pcm_swr_ctx);
        return -23;
    }
    if (av_channel_layout_copy(&ctx->pcm_swr_in_ch_layout, in_ch_layout) < 0) {
        swr_free(&ctx->pcm_swr_ctx);
        return -23;
    }
    ctx->pcm_swr_in_fmt = in_fmt;
    ctx->pcm_swr_in_sample_rate = in_sr;
    ctx->pcm_swr_passthrough = 0;
    ctx->pcm_swr_configured = 1;
    return 0;
}

static int process_decoded_frame_pcm(
    GobyAudioCtx *ctx,
    uint32_t default_sample_rate,
    int out_channels,
    int out_sr
) {
    int in_sr = ctx->dec_frame->sample_rate > 0 ? ctx->dec_frame->sample_rate : (int)default_sample_rate;
    if (in_sr <= 0 || in_sr > MAX_WASM_SAMPLE_RATE || out_sr <= 0 || out_sr > MAX_WASM_SAMPLE_RATE) {
        return -23;
    }
    enum AVSampleFormat in_fmt = (enum AVSampleFormat)ctx->dec_frame->format;

    if (
        !ctx->pcm_swr_configured ||
        in_fmt != ctx->pcm_swr_in_fmt ||
        in_sr != ctx->pcm_swr_in_sample_rate ||
        av_channel_layout_compare(&ctx->dec_frame->ch_layout, &ctx->pcm_swr_in_ch_layout) != 0
    ) {
        if (ctx->pcm_swr_configured && !ctx->pcm_swr_passthrough) {
            int flerr = flush_pcm_swr_to_fifo(ctx);
            if (flerr < 0) return flerr;
        }
        int serr = configure_pcm_swr(ctx, &ctx->dec_frame->ch_layout, in_fmt, in_sr, out_channels, out_sr);
        if (serr < 0) return serr;
    }

    if (ctx->pcm_swr_passthrough) {
        int nb = ctx->dec_frame->nb_samples;
        if (nb > 0) {
            if (av_audio_fifo_realloc(ctx->pcm_fifo, av_audio_fifo_size(ctx->pcm_fifo) + nb) < 0) {
                return -26;
            }
            av_audio_fifo_write(ctx->pcm_fifo, (void **)ctx->dec_frame->data, nb);
        }
        return 0;
    }

    int max_out = swr_get_out_samples(ctx->pcm_swr_ctx, ctx->dec_frame->nb_samples);
    if (max_out <= 0) return 0;
    if (ensure_swr_buf(ctx, out_channels, AV_SAMPLE_FMT_FLTP, max_out) < 0) {
        return -25;
    }
    int conv_n = swr_convert(
        ctx->pcm_swr_ctx,
        ctx->swr_buf,
        max_out,
        (const uint8_t **)ctx->dec_frame->data,
        ctx->dec_frame->nb_samples);
    if (conv_n < 0) {
        return -25;
    }
    if (conv_n > 0) {
        if (av_audio_fifo_realloc(ctx->pcm_fifo, av_audio_fifo_size(ctx->pcm_fifo) + conv_n) < 0) {
            return -26;
        }
        av_audio_fifo_write(ctx->pcm_fifo, (void **)ctx->swr_buf, conv_n);
    }
    return 0;
}

static int prepare_pcm_segment_timeline(
    GobyAudioCtx *ctx,
    int desired_ch,
    int out_sr,
    uint64_t base_decode_time,
    uint32_t timescale
) {
    if (desired_ch <= 0 || desired_ch > 8 || out_sr <= 0 || out_sr > MAX_WASM_SAMPLE_RATE || timescale == 0) {
        return -3;
    }
    if (
        !ctx->pcm_fifo ||
        ctx->pcm_out_channels != desired_ch ||
        ctx->pcm_out_sample_rate != out_sr
    ) {
        reset_pcm_state(ctx);
        ctx->pcm_fifo = av_audio_fifo_alloc(AV_SAMPLE_FMT_FLTP, desired_ch, 16384);
        if (!ctx->pcm_fifo) return -24;
        ctx->pcm_out_channels = desired_ch;
        ctx->pcm_out_sample_rate = out_sr;
    } else {
        av_audio_fifo_reset(ctx->pcm_fifo);
    }

    double hdr_pts_ms = ((double)base_decode_time * 1000.0) / (double)timescale;
    if (!ctx->pcm_has_pts) {
        ctx->pcm_next_sample_pts = (uint64_t)((hdr_pts_ms * (double)out_sr) / 1000.0 + 0.5);
        ctx->pcm_first_pts_ms = hdr_pts_ms;
        ctx->pcm_has_pts = 1;
    } else {
        double cont_pts_ms = ((double)ctx->pcm_next_sample_pts * 1000.0) / (double)out_sr;
        double diff_ms = hdr_pts_ms - cont_pts_ms;
        if (diff_ms > 50.0 || diff_ms < -50.0) {
            // Seek discontinuity: flush residual MDCT/filterbank overlap frames
            // from the decoder and reset the resampler so pre-seek delay samples
            // cannot bleed into the head of the post-seek PCM buffer.
            if (ctx->dec_ctx) {
                avcodec_flush_buffers(ctx->dec_ctx);
            }
            reset_pcm_swr(ctx);
            ctx->pcm_next_sample_pts = (uint64_t)((hdr_pts_ms * (double)out_sr) / 1000.0 + 0.5);
            ctx->pcm_first_pts_ms = hdr_pts_ms;
            ctx->pcm_has_pts = 1;
        } else {
            ctx->pcm_first_pts_ms = cont_pts_ms;
        }
    }
    return 0;
}

static int drain_pcm_fifo_to_buf(GobyAudioCtx *ctx, int desired_ch, int out_sr) {
    int total_frames = ctx->pcm_fifo ? av_audio_fifo_size(ctx->pcm_fifo) : 0;
    ctx->pcm_channels = desired_ch;
    ctx->pcm_sample_rate = out_sr;
    if (total_frames <= 0) {
        ctx->pcm_frames = 0;
        return 0;
    }

    const int max_floats = MAX_WASM_BUF_BYTES / (int)sizeof(float);
    if (total_frames > max_floats / desired_ch) {
        return -30;
    }
    int total_floats = total_frames * desired_ch;
    if (ensure_f32_buf(&ctx->pcm_buf, &ctx->pcm_buf_cap_floats, total_floats) < 0) {
        return -30;
    }

    void *planes[8] = {0};
    for (int c = 0; c < desired_ch; c++) {
        planes[c] = ctx->pcm_buf + (size_t)c * (size_t)total_frames;
    }
    int read_n = av_audio_fifo_read(ctx->pcm_fifo, planes, total_frames);
    if (read_n < 0) {
        return -31;
    }
    ctx->pcm_first_pts_ms = ((double)ctx->pcm_next_sample_pts * 1000.0) / (double)out_sr;
    ctx->pcm_frames = read_n;
    ctx->pcm_next_sample_pts += (uint64_t)read_n;
    return read_n;
}

// Begins/resets an incremental streaming Direct PCM decode session for one GBRA v1 segment.
EMSCRIPTEN_KEEPALIVE
int goby_audio_pcm_stream_reset(
    GobyAudioCtx *ctx,
    int codec_id,
    int max_channels,
    int target_sample_rate,
    int reset_state
) {
    if (!ctx) return -1;
    if (reset_state) {
        close_codecs(ctx);
    } else {
        reset_stream_state(ctx);
        reset_pcm_stream_state(ctx);
    }
    ctx->pcm_frames = 0;
    ctx->pcm_channels = 0;
    ctx->pcm_sample_rate = 0;
    ctx->pcm_first_pts_ms = 0.0;
    ctx->pcm_stream_active = 1;
    ctx->pcm_stream_codec_id = codec_id;
    ctx->pcm_stream_max_channels = max_channels;
    ctx->pcm_stream_target_sr = target_sample_rate;
    return 0;
}

// Feeds an arbitrary HTTP byte chunk into an active streaming Direct PCM session.
// Parses complete GBRA frames incrementally, decodes each audio packet into planar
// Float32 PCM (`ctx->pcm_buf`), and returns the number of decoded frames per channel
// ready to read (>= 0) via goby_audio_pcm_ptr / goby_audio_pcm_channel_ptr, or < 0 on error.
EMSCRIPTEN_KEEPALIVE
int goby_audio_feed_gbra_pcm_chunk(
    GobyAudioCtx *ctx,
    const uint8_t *chunk,
    int chunk_len
) {
    if (!ctx || !ctx->pcm_stream_active) return -1;
    ctx->pcm_frames = 0;
    if (chunk_len < 0 || (chunk_len > 0 && !chunk)) return -1;

    if (chunk_len > 0) {
        if (ctx->stream_pos > 0) {
            int rem = ctx->stream_len - ctx->stream_pos;
            if (rem > 0) {
                memmove(ctx->stream_buf, ctx->stream_buf + ctx->stream_pos, (size_t)rem);
            }
            ctx->stream_len = rem;
            ctx->stream_pos = 0;
        }
        if (ctx->stream_len > MAX_WASM_BUF_BYTES - chunk_len) {
            reset_pcm_stream_state(ctx);
            return -9;
        }
        if (ensure_u8_buf(&ctx->stream_buf, &ctx->stream_cap, ctx->stream_len + chunk_len) < 0) {
            reset_pcm_stream_state(ctx);
            return -9;
        }
        memcpy(ctx->stream_buf + ctx->stream_len, chunk, (size_t)chunk_len);
        ctx->stream_len += chunk_len;
    }

    if (!ctx->pcm_stream_header_parsed) {
        int avail = ctx->stream_len - ctx->stream_pos;
        if (avail < GBRA_HEADER_SIZE) {
            return 0;
        }
        const uint8_t *hdr = ctx->stream_buf + ctx->stream_pos;
        if (hdr[0] != 'G' || hdr[1] != 'B' || hdr[2] != 'R' || hdr[3] != 'A' || hdr[4] != 1) {
            reset_pcm_stream_state(ctx);
            return -2;
        }
        uint32_t cfg_len = read_be32(hdr + 28);
        if (cfg_len > (uint32_t)(MAX_WASM_BUF_BYTES - GBRA_HEADER_SIZE)) {
            reset_pcm_stream_state(ctx);
            return -3;
        }
        if ((uint32_t)avail < (uint32_t)GBRA_HEADER_SIZE + cfg_len) {
            return 0;
        }

        ctx->pcm_stream_codec_tag =
            ctx->pcm_stream_codec_id > 0 ? ctx->pcm_stream_codec_id : (int)hdr[5];
        ctx->pcm_stream_src_channels = read_be16(hdr + 6);
        ctx->pcm_stream_sample_rate = read_be32(hdr + 8);
        ctx->pcm_stream_timescale = read_be32(hdr + 12);
        ctx->pcm_stream_base_decode_time = read_be64(hdr + 16);
        ctx->pcm_stream_pkt_count = read_be32(hdr + 24);
        if (ctx->pcm_stream_sample_rate == 0) ctx->pcm_stream_sample_rate = 48000;
        if (!is_valid_sample_rate(ctx->pcm_stream_sample_rate)) {
            reset_pcm_stream_state(ctx);
            return -3;
        }
        if (ctx->pcm_stream_timescale == 0) ctx->pcm_stream_timescale = ctx->pcm_stream_sample_rate;
        int ch_cap = ctx->pcm_stream_max_channels > 0
            ? (ctx->pcm_stream_max_channels > 8 ? 8 : ctx->pcm_stream_max_channels)
            : 2;
        ctx->pcm_stream_desired_ch =
            (ctx->pcm_stream_src_channels > 0 && (int)ctx->pcm_stream_src_channels < ch_cap)
                ? (int)ctx->pcm_stream_src_channels
                : ch_cap;
        ctx->pcm_stream_out_sr =
            ctx->pcm_stream_target_sr > 0
                ? ctx->pcm_stream_target_sr
                : (int)ctx->pcm_stream_sample_rate;
        if (ctx->pcm_stream_out_sr <= 0 || ctx->pcm_stream_out_sr > MAX_WASM_SAMPLE_RATE) {
            reset_pcm_stream_state(ctx);
            return -3;
        }

        const uint8_t *codec_cfg = cfg_len > 0 ? (hdr + GBRA_HEADER_SIZE) : NULL;
        int oerr = open_decoder_if_needed(
            ctx,
            ctx->pcm_stream_codec_tag,
            ctx->pcm_stream_src_channels,
            ctx->pcm_stream_desired_ch,
            codec_cfg,
            cfg_len,
            0);
        if (oerr < 0) {
            reset_pcm_stream_state(ctx);
            return oerr;
        }
        int terr = prepare_pcm_segment_timeline(
            ctx,
            ctx->pcm_stream_desired_ch,
            ctx->pcm_stream_out_sr,
            ctx->pcm_stream_base_decode_time,
            ctx->pcm_stream_timescale);
        if (terr < 0) {
            reset_pcm_stream_state(ctx);
            return terr;
        }
        ctx->stream_pos += GBRA_HEADER_SIZE + (int)cfg_len;
        ctx->pcm_stream_header_parsed = 1;
    }

    while (ctx->pcm_stream_pkts_done < ctx->pcm_stream_pkt_count) {
        int avail = ctx->stream_len - ctx->stream_pos;
        if (avail < 8) break;
        const uint8_t *p = ctx->stream_buf + ctx->stream_pos;
        uint32_t pkt_size = read_be32(p + 4);
        if (pkt_size > (uint32_t)(MAX_WASM_BUF_BYTES - AV_INPUT_BUFFER_PADDING_SIZE)) {
            reset_pcm_stream_state(ctx);
            return -9;
        }
        if ((uint32_t)(avail - 8) < pkt_size) break;

        if (prepare_input_packet(ctx, p + 8, pkt_size) < 0) {
            reset_pcm_stream_state(ctx);
            return -9;
        }
        ctx->stream_pos += 8 + (int)pkt_size;
        ctx->pcm_stream_pkts_done++;

        if (avcodec_send_packet(ctx->dec_ctx, ctx->in_pkt) < 0) {
            continue;
        }
        while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
            int perr = process_decoded_frame_pcm(
                ctx,
                ctx->pcm_stream_sample_rate,
                ctx->pcm_stream_desired_ch,
                ctx->pcm_stream_out_sr);
            av_frame_unref(ctx->dec_frame);
            if (perr < 0) {
                reset_pcm_stream_state(ctx);
                return perr;
            }
        }
    }

    if (ctx->stream_pos > 0) {
        int rem = ctx->stream_len - ctx->stream_pos;
        if (rem > 0) {
            memmove(ctx->stream_buf, ctx->stream_buf + ctx->stream_pos, (size_t)rem);
        }
        ctx->stream_len = rem;
        ctx->stream_pos = 0;
    }

    int out_frames = drain_pcm_fifo_to_buf(
        ctx, ctx->pcm_stream_desired_ch, ctx->pcm_stream_out_sr);
    if (out_frames < 0) {
        reset_pcm_stream_state(ctx);
        return out_frames;
    }
    return out_frames;
}

// Finishes an active streaming Direct PCM decode session, optionally draining
// EOF decoder/resampler delay buffers, and returns any trailing frames ready (>= 0).
EMSCRIPTEN_KEEPALIVE
int goby_audio_pcm_stream_flush(GobyAudioCtx *ctx, int flush_eof) {
    if (!ctx || !ctx->pcm_stream_active) return -1;
    ctx->pcm_frames = 0;

    if (!ctx->pcm_stream_header_parsed || ctx->pcm_stream_pkts_done < ctx->pcm_stream_pkt_count) {
        reset_pcm_stream_state(ctx);
        return -9;
    }

    if (flush_eof) {
        if (ctx->dec_ctx) {
            avcodec_send_packet(ctx->dec_ctx, NULL);
            while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
                int perr = process_decoded_frame_pcm(
                    ctx,
                    ctx->pcm_stream_sample_rate,
                    ctx->pcm_stream_desired_ch,
                    ctx->pcm_stream_out_sr);
                av_frame_unref(ctx->dec_frame);
                if (perr < 0) {
                    avcodec_flush_buffers(ctx->dec_ctx);
                    reset_pcm_stream_state(ctx);
                    return perr;
                }
            }
            avcodec_flush_buffers(ctx->dec_ctx);
        }
        if (ctx->pcm_swr_configured && !ctx->pcm_swr_passthrough) {
            int flerr = flush_pcm_swr_to_fifo(ctx);
            reset_pcm_swr(ctx);
            if (flerr < 0) {
                reset_pcm_stream_state(ctx);
                return flerr;
            }
        }
    }

    int out_frames = drain_pcm_fifo_to_buf(
        ctx, ctx->pcm_stream_desired_ch, ctx->pcm_stream_out_sr);
    reset_pcm_stream_state(ctx);
    return out_frames;
}

// Decodes one GBRA v1 segment directly to contiguous planar Float32 PCM
// ([ch0: N floats][ch1: N floats]...) in ctx->pcm_buf, bypassing FLAC encoding
// and ISO-BMFF muxing completely. Returns 0 on success or negative on error.
EMSCRIPTEN_KEEPALIVE
int goby_audio_decode_gbra_pcm(
    GobyAudioCtx *ctx,
    const uint8_t *gbra,
    int gbra_len,
    int codec_id,
    int max_channels,
    int target_sample_rate
) {
    if (!ctx) return -1;
    ctx->pcm_frames = 0;
    ctx->pcm_channels = 0;
    ctx->pcm_sample_rate = 0;
    ctx->pcm_first_pts_ms = 0.0;
    if (!gbra || gbra_len < GBRA_HEADER_SIZE) return -1;
    if (gbra[0] != 'G' || gbra[1] != 'B' || gbra[2] != 'R' || gbra[3] != 'A' || gbra[4] != 1) {
        return -2;
    }

    int codec_tag = codec_id > 0 ? codec_id : (int)gbra[5];
    uint16_t src_channels = read_be16(gbra + 6);
    uint32_t sample_rate = read_be32(gbra + 8);
    uint32_t timescale = read_be32(gbra + 12);
    uint64_t base_decode_time = read_be64(gbra + 16);
    uint32_t pkt_count = read_be32(gbra + 24);
    uint32_t cfg_len = read_be32(gbra + 28);

    if (sample_rate == 0) sample_rate = 48000;
    if (!is_valid_sample_rate(sample_rate)) return -3;
    if (timescale == 0) timescale = sample_rate;
    int ch_cap = max_channels > 0 ? (max_channels > 8 ? 8 : max_channels) : 2;
    int desired_ch = (src_channels > 0 && (int)src_channels < ch_cap) ? (int)src_channels : ch_cap;
    int out_sr = target_sample_rate > 0 ? target_sample_rate : (int)sample_rate;
    if (out_sr <= 0 || out_sr > MAX_WASM_SAMPLE_RATE) return -3;

    int pos = GBRA_HEADER_SIZE;
    if (cfg_len > (uint32_t)(gbra_len - pos)) return -3;
    const uint8_t *codec_cfg = cfg_len > 0 ? (gbra + pos) : NULL;
    pos += (int)cfg_len;

    int oerr = open_decoder_if_needed(
        ctx, codec_tag, src_channels, desired_ch, codec_cfg, cfg_len, 0);
    if (oerr < 0) return oerr;

    int terr = prepare_pcm_segment_timeline(
        ctx, desired_ch, out_sr, base_decode_time, timescale);
    if (terr < 0) return terr;

    for (uint32_t i = 0; i < pkt_count; i++) {
        if (gbra_len - pos < 8) return -9;
        uint32_t pkt_size = read_be32(gbra + pos + 4);
        pos += 8;
        if (pkt_size > (uint32_t)(gbra_len - pos)) return -9;

        if (prepare_input_packet(ctx, gbra + pos, pkt_size) < 0) {
            return -9;
        }
        pos += (int)pkt_size;

        if (avcodec_send_packet(ctx->dec_ctx, ctx->in_pkt) < 0) {
            continue;
        }
        while (avcodec_receive_frame(ctx->dec_ctx, ctx->dec_frame) == 0) {
            int perr = process_decoded_frame_pcm(ctx, sample_rate, desired_ch, out_sr);
            av_frame_unref(ctx->dec_frame);
            if (perr < 0) return perr;
        }
    }

    int read_n = drain_pcm_fifo_to_buf(ctx, desired_ch, out_sr);
    if (read_n < 0) return read_n;
    return 0;
}

EMSCRIPTEN_KEEPALIVE
float *goby_audio_pcm_ptr(GobyAudioCtx *ctx) {
    return (ctx && ctx->pcm_buf && ctx->pcm_frames > 0) ? ctx->pcm_buf : NULL;
}

EMSCRIPTEN_KEEPALIVE
float *goby_audio_pcm_channel_ptr(GobyAudioCtx *ctx, int channel) {
    if (!ctx || !ctx->pcm_buf || ctx->pcm_frames <= 0) return NULL;
    if (channel < 0 || channel >= ctx->pcm_channels) return NULL;
    return ctx->pcm_buf + (size_t)channel * (size_t)ctx->pcm_frames;
}

EMSCRIPTEN_KEEPALIVE
int goby_audio_pcm_frames(GobyAudioCtx *ctx) {
    return ctx ? ctx->pcm_frames : 0;
}

EMSCRIPTEN_KEEPALIVE
int goby_audio_pcm_channels(GobyAudioCtx *ctx) {
    return ctx ? ctx->pcm_channels : 0;
}

EMSCRIPTEN_KEEPALIVE
int goby_audio_pcm_sample_rate(GobyAudioCtx *ctx) {
    return ctx ? ctx->pcm_sample_rate : 0;
}

EMSCRIPTEN_KEEPALIVE
double goby_audio_pcm_first_pts_ms(GobyAudioCtx *ctx) {
    return ctx ? ctx->pcm_first_pts_ms : 0.0;
}
