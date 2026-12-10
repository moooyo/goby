#define _POSIX_C_SOURCE 200809L

#include <ctype.h>
#include <errno.h>
#include <inttypes.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>
#include <unistd.h>

#include <libavcodec/avcodec.h>
#include <libavfilter/avfilter.h>
#include <libavfilter/buffersink.h>
#include <libavfilter/buffersrc.h>
#include <libavformat/avformat.h>
#include <libavformat/avio.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/avutil.h>
#include <libavutil/buffer.h>
#include <libavutil/channel_layout.h>
#include <libavutil/dict.h>
#include <libavutil/error.h>
#include <libavutil/frame.h>
#include <libavutil/hwcontext.h>
#include <libavutil/log.h>
#include <libavutil/mathematics.h>
#include <libavutil/mem.h>
#include <libavutil/opt.h>
#include <libavutil/pixdesc.h>
#include <libavutil/pixfmt.h>
#include <libavutil/rational.h>
#include <libavutil/samplefmt.h>
#include <libswresample/swresample.h>

/* -------------------------------------------------------------------------- */
/* Wire protocol constants (matches internal/kernel/helperwire/helperwire.go) */
/* -------------------------------------------------------------------------- */

enum {
    FRAME_HEADER_BYTES = 5,
    MAX_PAYLOAD_BYTES  = 16u * 1024u * 1024u,

    /* Host -> Helper */
    MSG_HELLO          = 0x01,
    MSG_JOB_START      = 0x02,
    MSG_INPUT_CHUNK    = 0x03,
    MSG_INPUT_EOF      = 0x04,
    MSG_JOB_CANCEL     = 0x05,
    MSG_PING           = 0x06,
    MSG_SHUTDOWN       = 0x07,

    /* Helper -> Host */
    MSG_READY          = 0x81,
    MSG_OUTPUT_CHUNK   = 0x82,
    MSG_JOB_DONE       = 0x83,
    MSG_JOB_ERROR      = 0x84,
    MSG_PONG           = 0x85,

    INPUT_QUEUE_CAP    = 4u * 1024u * 1024u,
    INPUT_STASH_CAP    = 256u * 1024u,
    AVIO_BUF_SIZE      = 65536
};

/* -------------------------------------------------------------------------- */
/* Payload structs                                                            */
/* -------------------------------------------------------------------------- */

typedef struct {
    char hw_backend[64];
    char hw_device[256];
    char cache_dir[512];
} hello_payload_t;

typedef struct {
    char    job_id[128];
    char    mode[32];
    char    input_mode[32];
    char    input_url[2048];
    char    input_format[64];
    int64_t start_ms;
    int64_t pre_roll_ms;
    int64_t duration_ms;
    int64_t grid_duration_ms;
    int64_t chunk_duration_ms;
    int     video_stream_index;
    bool    has_video_stream_index;
    int     audio_stream_index;
    bool    has_audio_stream_index;
    char    video_codec[32];
    char    audio_codec[32];
    int     target_width;
    int     target_height;
    int64_t video_bitrate_bps;
    int     target_bit_depth;
    int     audio_channels;
    int64_t audio_bitrate_bps;
    int     audio_sample_rate;
    char    source_codec[32];
    int     source_bit_depth;
    char    source_hdr[32];
    bool    source_interlaced;
    bool    preserve_hdr;
    char    decode_backend[32];
    char    filter_backend[32];
    char    encode_backend[32];
    char    filter_graph[1024];
    int     threads;
} job_start_t;

typedef struct {
    bool    ok;
    bool    canceled;
    bool    fallback_ok;
    int64_t frames;
    char    code[64];
    char    message[512];
} job_result_t;

/* -------------------------------------------------------------------------- */
/* Bounded thread-safe input byte queue (stdin -> AVIOContext)                */
/* -------------------------------------------------------------------------- */

typedef struct {
    uint8_t        *buf;
    size_t          cap;
    size_t          head;
    size_t          tail;
    size_t          len;
    bool            eof;
    bool            discard;
    pthread_mutex_t mu;
    pthread_cond_t  not_empty;
    pthread_cond_t  not_full;
} input_queue_t;

/* -------------------------------------------------------------------------- */
/* Global resident process state                                              */
/* -------------------------------------------------------------------------- */

static AVBufferRef        *g_hw_device_ctx  = NULL;
static AVBufferRef        *g_vulkan_ctx     = NULL;
static enum AVHWDeviceType g_hw_device_type = AV_HWDEVICE_TYPE_NONE;
static bool                g_hw_context_warm = false;
static char                g_hw_backend[64] = "software";
static char                g_hw_device[256] = "";

typedef struct {
    AVBufferRef        *frames_ctx;
    enum AVHWDeviceType hw_type;
    enum AVPixelFormat  sw_format;
    int                 width;
    int                 height;
} cached_dec_hw_frames_t;

typedef struct {
    AVFilterGraph      *graph;
    AVFilterContext    *src_ctx;
    AVFilterContext    *sink_ctx;
    const void         *hw_frames_data;
    char                filter_descr[1024];
    int                 width;
    int                 height;
    int                 format;
    enum AVPixelFormat  sw_format;
    enum AVColorSpace   color_space;
    enum AVColorRange   color_range;
    enum AVColorPrimaries color_primaries;
    enum AVColorTransferCharacteristic color_trc;
    int                 tb_num;
    int                 tb_den;
    int                 sar_num;
    int                 sar_den;
    int                 fr_num;
    int                 fr_den;
    bool                use_vulkan_hdr;
    bool                preserve_hdr;
    int                 threads;
    int64_t             last_pushed_pts;
    bool                valid;
} cached_vgraph_t;

static cached_dec_hw_frames_t g_cached_dec_hw_frames;
static cached_vgraph_t        g_cached_vgraph;

static void cached_vgraph_invalidate(void) {
    if (g_cached_vgraph.graph) {
        avfilter_graph_free(&g_cached_vgraph.graph);
    }
    memset(&g_cached_vgraph, 0, sizeof(g_cached_vgraph));
    g_cached_vgraph.last_pushed_pts = AV_NOPTS_VALUE;
}

static void cached_dec_hw_frames_invalidate(void) {
    av_buffer_unref(&g_cached_dec_hw_frames.frames_ctx);
    memset(&g_cached_dec_hw_frames, 0, sizeof(g_cached_dec_hw_frames));
    g_cached_dec_hw_frames.hw_type = AV_HWDEVICE_TYPE_NONE;
    g_cached_dec_hw_frames.sw_format = AV_PIX_FMT_NONE;
}

static void release_persistent_caches(void) {
    cached_vgraph_invalidate();
    cached_dec_hw_frames_invalidate();
}

static pthread_mutex_t     g_stdout_mu      = PTHREAD_MUTEX_INITIALIZER;
static atomic_int          g_cancel         = 0;
static atomic_int          g_shutdown       = 0;

static input_queue_t       g_input_q;

static pthread_mutex_t     g_state_mu       = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t      g_job_ready_cond = PTHREAD_COND_INITIALIZER;
static pthread_cond_t      g_job_done_cond  = PTHREAD_COND_INITIALIZER;
static bool                g_job_running    = false;
static bool                g_has_pending    = false;
static uint8_t            *g_pending_buf    = NULL;
static uint32_t            g_pending_len    = 0;

/* -------------------------------------------------------------------------- */
/* Utility helpers                                                            */
/* -------------------------------------------------------------------------- */

static int64_t monotonic_ms(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) {
        return 0;
    }
    return (int64_t)ts.tv_sec * 1000 + (int64_t)(ts.tv_nsec / 1000000);
}

static void copy_cstr(char *dst, size_t dst_cap, const char *src) {
    if (dst_cap == 0) {
        return;
    }
    if (!src) {
        dst[0] = '\0';
        return;
    }
    size_t n = strlen(src);
    if (n >= dst_cap) {
        n = dst_cap - 1;
    }
    memcpy(dst, src, n);
    dst[n] = '\0';
}

static void format_av_err(int errnum, char *buf, size_t buf_cap) {
    if (buf_cap == 0) {
        return;
    }
    if (av_strerror(errnum, buf, buf_cap) < 0) {
        snprintf(buf, buf_cap, "libav error %d", errnum);
    }
}

static void set_job_error(job_result_t *res, const char *code, bool fallback_ok,
                          const char *fmt, ...) {
    res->ok = false;
    res->fallback_ok = fallback_ok;
    copy_cstr(res->code, sizeof(res->code), code);
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(res->message, sizeof(res->message), fmt, ap);
    va_end(ap);
}

static bool is_canceled_or_shutdown(void) {
    return atomic_load(&g_cancel) != 0 || atomic_load(&g_shutdown) != 0;
}

static int avio_interrupt_cb(void *opaque) {
    (void)opaque;
    return is_canceled_or_shutdown() ? 1 : 0;
}

/* -------------------------------------------------------------------------- */
/* Input queue implementation                                                 */
/* -------------------------------------------------------------------------- */

static int input_queue_init(input_queue_t *q, size_t cap) {
    memset(q, 0, sizeof(*q));
    q->buf = (uint8_t *)malloc(cap);
    if (!q->buf) {
        return -1;
    }
    q->cap = cap;
    q->discard = true;
    pthread_mutex_init(&q->mu, NULL);
    pthread_cond_init(&q->not_empty, NULL);
    pthread_cond_init(&q->not_full, NULL);
    return 0;
}

static void input_queue_destroy(input_queue_t *q) {
    pthread_cond_destroy(&q->not_full);
    pthread_cond_destroy(&q->not_empty);
    pthread_mutex_destroy(&q->mu);
    free(q->buf);
    q->buf = NULL;
}

static void input_queue_reset(input_queue_t *q) {
    pthread_mutex_lock(&q->mu);
    q->head = 0;
    q->tail = 0;
    q->len = 0;
    q->eof = false;
    q->discard = false;
    pthread_cond_broadcast(&q->not_full);
    pthread_mutex_unlock(&q->mu);
}

static void input_queue_discard(input_queue_t *q) {
    pthread_mutex_lock(&q->mu);
    q->discard = true;
    q->head = 0;
    q->tail = 0;
    q->len = 0;
    pthread_cond_broadcast(&q->not_full);
    pthread_cond_broadcast(&q->not_empty);
    pthread_mutex_unlock(&q->mu);
}

static void input_queue_set_eof(input_queue_t *q) {
    pthread_mutex_lock(&q->mu);
    q->eof = true;
    pthread_cond_broadcast(&q->not_empty);
    pthread_mutex_unlock(&q->mu);
}

static struct timespec realtime_after_ms(int ms) {
    struct timespec ts;
    clock_gettime(CLOCK_REALTIME, &ts);
    ts.tv_sec += ms / 1000;
    ts.tv_nsec += (long)(ms % 1000) * 1000000L;
    if (ts.tv_nsec >= 1000000000L) {
        ts.tv_sec += 1;
        ts.tv_nsec -= 1000000000L;
    }
    return ts;
}

static size_t input_queue_push_nonblock(input_queue_t *q, const uint8_t *data, size_t n, bool *aborted) {
    *aborted = false;
    pthread_mutex_lock(&q->mu);
    if (q->discard || is_canceled_or_shutdown()) {
        *aborted = true;
        pthread_mutex_unlock(&q->mu);
        return 0;
    }
    size_t avail = q->cap - q->len;
    if (avail == 0) {
        pthread_mutex_unlock(&q->mu);
        return 0;
    }
    size_t take = (n < avail) ? n : avail;
    size_t first = q->cap - q->tail;
    if (first > take) {
        first = take;
    }
    memcpy(q->buf + q->tail, data, first);
    if (take > first) {
        memcpy(q->buf, data + first, take - first);
    }
    q->tail = (q->tail + take) % q->cap;
    q->len += take;
    pthread_cond_signal(&q->not_empty);
    pthread_mutex_unlock(&q->mu);
    return take;
}

static bool input_queue_wait_space_ms(input_queue_t *q, int timeout_ms) {
    pthread_mutex_lock(&q->mu);
    if (q->len < q->cap || q->discard || is_canceled_or_shutdown()) {
        pthread_mutex_unlock(&q->mu);
        return true;
    }
    struct timespec deadline = realtime_after_ms(timeout_ms);
    (void)pthread_cond_timedwait(&q->not_full, &q->mu, &deadline);
    bool ready = (q->len < q->cap || q->discard || is_canceled_or_shutdown());
    pthread_mutex_unlock(&q->mu);
    return ready;
}

static int stdin_avio_read(void *opaque, uint8_t *dst, int buf_size) {
    input_queue_t *q = (input_queue_t *)opaque;
    if (buf_size <= 0) {
        return 0;
    }

    pthread_mutex_lock(&q->mu);
    while (q->len == 0 && !q->eof && !q->discard && !is_canceled_or_shutdown()) {
        pthread_cond_wait(&q->not_empty, &q->mu);
    }
    if (is_canceled_or_shutdown()) {
        pthread_mutex_unlock(&q->mu);
        return AVERROR_EXIT;
    }
    if (q->len == 0) {
        pthread_mutex_unlock(&q->mu);
        return AVERROR_EOF;
    }

    size_t take = ((size_t)buf_size < q->len) ? (size_t)buf_size : q->len;
    size_t first = q->cap - q->head;
    if (first > take) {
        first = take;
    }
    memcpy(dst, q->buf + q->head, first);
    if (take > first) {
        memcpy(dst + first, q->buf, take - first);
    }
    q->head = (q->head + take) % q->cap;
    q->len -= take;
    pthread_cond_signal(&q->not_full);
    pthread_mutex_unlock(&q->mu);
    return (int)take;
}

/* -------------------------------------------------------------------------- */
/* Binary frame I/O (strictly STDIN_FILENO / STDOUT_FILENO)                   */
/* -------------------------------------------------------------------------- */

static int read_exact(int fd, uint8_t *buf, size_t n) {
    size_t got = 0;
    while (got < n) {
        ssize_t r = read(fd, buf + got, n - got);
        if (r < 0) {
            if (errno == EINTR) {
                continue;
            }
            return -1;
        }
        if (r == 0) {
            return (got == 0) ? 0 : -1;
        }
        got += (size_t)r;
    }
    return 1;
}

static int write_exact(int fd, const uint8_t *buf, size_t n) {
    size_t sent = 0;
    while (sent < n) {
        ssize_t w = write(fd, buf + sent, n - sent);
        if (w < 0) {
            if (errno == EINTR) {
                continue;
            }
            return -1;
        }
        if (w == 0) {
            return -1;
        }
        sent += (size_t)w;
    }
    return 0;
}

static int read_frame(uint8_t *out_type, uint8_t **out_payload, uint32_t *out_len) {
    uint8_t hdr[FRAME_HEADER_BYTES];
    int rc = read_exact(STDIN_FILENO, hdr, sizeof(hdr));
    if (rc <= 0) {
        return rc;
    }
    uint32_t len = ((uint32_t)hdr[1] << 24) |
                   ((uint32_t)hdr[2] << 16) |
                   ((uint32_t)hdr[3] << 8)  |
                   ((uint32_t)hdr[4]);
    if (len > MAX_PAYLOAD_BYTES) {
        fprintf(stderr, "goby-gpu-helper: frame payload too large: %" PRIu32 "\n", len);
        return -1;
    }
    uint8_t *payload = NULL;
    if (len > 0) {
        payload = (uint8_t *)malloc((size_t)len + 1);
        if (!payload) {
            return -1;
        }
        if (read_exact(STDIN_FILENO, payload, len) != 1) {
            free(payload);
            return -1;
        }
        payload[len] = '\0';
    }
    *out_type = hdr[0];
    *out_payload = payload;
    *out_len = len;
    return 1;
}

static int write_frame(uint8_t msg_type, const uint8_t *payload, uint32_t len) {
    if (len > MAX_PAYLOAD_BYTES) {
        return -1;
    }
    uint8_t hdr[FRAME_HEADER_BYTES];
    hdr[0] = msg_type;
    hdr[1] = (uint8_t)((len >> 24) & 0xFFu);
    hdr[2] = (uint8_t)((len >> 16) & 0xFFu);
    hdr[3] = (uint8_t)((len >> 8)  & 0xFFu);
    hdr[4] = (uint8_t)(len & 0xFFu);

    pthread_mutex_lock(&g_stdout_mu);
    int rc = write_exact(STDOUT_FILENO, hdr, sizeof(hdr));
    if (rc == 0 && len > 0) {
        rc = write_exact(STDOUT_FILENO, payload, len);
    }
    pthread_mutex_unlock(&g_stdout_mu);
    return rc;
}

/* -------------------------------------------------------------------------- */
/* Zero-dependency safe JSON builder & top-level object parser                */
/* -------------------------------------------------------------------------- */

typedef struct {
    char  *data;
    size_t len;
    size_t cap;
} jbuf_t;

static void jbuf_init(jbuf_t *b, char *storage, size_t cap) {
    b->data = storage;
    b->len = 0;
    b->cap = cap;
    if (cap > 0) {
        b->data[0] = '\0';
    }
}

static void jbuf_putc(jbuf_t *b, char c) {
    if (b->len + 1 < b->cap) {
        b->data[b->len++] = c;
        b->data[b->len] = '\0';
    }
}

static void jbuf_puts(jbuf_t *b, const char *s) {
    while (*s) {
        jbuf_putc(b, *s++);
    }
}

static void jbuf_printf(jbuf_t *b, const char *fmt, ...) {
    if (b->len + 1 >= b->cap) {
        return;
    }
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(b->data + b->len, b->cap - b->len, fmt, ap);
    va_end(ap);
    if (n > 0) {
        size_t avail = b->cap - 1 - b->len;
        b->len += ((size_t)n < avail) ? (size_t)n : avail;
    }
}

static void jbuf_append_json_str(jbuf_t *b, const char *s) {
    jbuf_putc(b, '"');
    if (s) {
        for (const unsigned char *p = (const unsigned char *)s; *p; p++) {
            unsigned char c = *p;
            switch (c) {
            case '"':  jbuf_puts(b, "\\\""); break;
            case '\\': jbuf_puts(b, "\\\\"); break;
            case '\b': jbuf_puts(b, "\\b");  break;
            case '\f': jbuf_puts(b, "\\f");  break;
            case '\n': jbuf_puts(b, "\\n");  break;
            case '\r': jbuf_puts(b, "\\r");  break;
            case '\t': jbuf_puts(b, "\\t");  break;
            default:
                if (c < 0x20u) {
                    jbuf_printf(b, "\\u%04x", (unsigned int)c);
                } else {
                    jbuf_putc(b, (char)c);
                }
                break;
            }
        }
    }
    jbuf_putc(b, '"');
}

static const char *json_skip_ws(const char *p, const char *end) {
    while (p < end && (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r')) {
        p++;
    }
    return p;
}

static int hex_val(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return 10 + (c - 'a');
    if (c >= 'A' && c <= 'F') return 10 + (c - 'A');
    return -1;
}

static void append_utf8(char *dst, size_t cap, size_t *pos, uint32_t cp) {
    if (cp <= 0x7Fu) {
        if (*pos + 1 < cap) dst[(*pos)++] = (char)cp;
    } else if (cp <= 0x7FFu) {
        if (*pos + 2 < cap) {
            dst[(*pos)++] = (char)(0xC0u | (cp >> 6));
            dst[(*pos)++] = (char)(0x80u | (cp & 0x3Fu));
        }
    } else {
        if (*pos + 3 < cap) {
            dst[(*pos)++] = (char)(0xE0u | (cp >> 12));
            dst[(*pos)++] = (char)(0x80u | ((cp >> 6) & 0x3Fu));
            dst[(*pos)++] = (char)(0x80u | (cp & 0x3Fu));
        }
    }
}

static int json_parse_string(const char **pp, const char *end, char *out, size_t out_cap) {
    const char *p = json_skip_ws(*pp, end);
    if (p >= end || *p != '"') {
        return -1;
    }
    p++;
    size_t pos = 0;
    while (p < end && *p != '"') {
        char c = *p++;
        if (c == '\\') {
            if (p >= end) {
                return -1;
            }
            char esc = *p++;
            switch (esc) {
            case '"':  if (out && pos + 1 < out_cap) out[pos++] = '"';  break;
            case '\\': if (out && pos + 1 < out_cap) out[pos++] = '\\'; break;
            case '/':  if (out && pos + 1 < out_cap) out[pos++] = '/';  break;
            case 'b':  if (out && pos + 1 < out_cap) out[pos++] = '\b'; break;
            case 'f':  if (out && pos + 1 < out_cap) out[pos++] = '\f'; break;
            case 'n':  if (out && pos + 1 < out_cap) out[pos++] = '\n'; break;
            case 'r':  if (out && pos + 1 < out_cap) out[pos++] = '\r'; break;
            case 't':  if (out && pos + 1 < out_cap) out[pos++] = '\t'; break;
            case 'u': {
                if (end - p < 4) {
                    return -1;
                }
                int h0 = hex_val(p[0]);
                int h1 = hex_val(p[1]);
                int h2 = hex_val(p[2]);
                int h3 = hex_val(p[3]);
                if (h0 < 0 || h1 < 0 || h2 < 0 || h3 < 0) {
                    return -1;
                }
                uint32_t cp = ((uint32_t)h0 << 12) | ((uint32_t)h1 << 8) |
                              ((uint32_t)h2 << 4)  | (uint32_t)h3;
                p += 4;
                if (out) {
                    append_utf8(out, out_cap, &pos, cp);
                }
                break;
            }
            default:
                return -1;
            }
        } else {
            if (out && pos + 1 < out_cap) {
                out[pos++] = c;
            }
        }
    }
    if (p >= end || *p != '"') {
        return -1;
    }
    if (out && out_cap > 0) {
        out[pos] = '\0';
    }
    *pp = p + 1;
    return 0;
}

static int json_skip_value(const char **pp, const char *end, int depth) {
    if (depth > 32) {
        return -1;
    }
    const char *p = json_skip_ws(*pp, end);
    if (p >= end) {
        return -1;
    }
    if (*p == '"') {
        *pp = p;
        return json_parse_string(pp, end, NULL, 0);
    }
    if (*p == '{') {
        p = json_skip_ws(p + 1, end);
        if (p < end && *p == '}') {
            *pp = p + 1;
            return 0;
        }
        for (;;) {
            *pp = p;
            if (json_parse_string(pp, end, NULL, 0) != 0) return -1;
            p = json_skip_ws(*pp, end);
            if (p >= end || *p != ':') return -1;
            *pp = p + 1;
            if (json_skip_value(pp, end, depth + 1) != 0) return -1;
            p = json_skip_ws(*pp, end);
            if (p >= end) return -1;
            if (*p == ',') {
                p = json_skip_ws(p + 1, end);
                continue;
            }
            if (*p == '}') {
                *pp = p + 1;
                return 0;
            }
            return -1;
        }
    }
    if (*p == '[') {
        p = json_skip_ws(p + 1, end);
        if (p < end && *p == ']') {
            *pp = p + 1;
            return 0;
        }
        for (;;) {
            *pp = p;
            if (json_skip_value(pp, end, depth + 1) != 0) return -1;
            p = json_skip_ws(*pp, end);
            if (p >= end) return -1;
            if (*p == ',') {
                p = json_skip_ws(p + 1, end);
                continue;
            }
            if (*p == ']') {
                *pp = p + 1;
                return 0;
            }
            return -1;
        }
    }
    if (end - p >= 4 && memcmp(p, "true", 4) == 0) {
        *pp = p + 4;
        return 0;
    }
    if (end - p >= 5 && memcmp(p, "false", 5) == 0) {
        *pp = p + 5;
        return 0;
    }
    if (end - p >= 4 && memcmp(p, "null", 4) == 0) {
        *pp = p + 4;
        return 0;
    }
    if (*p == '-' || (*p >= '0' && *p <= '9')) {
        if (*p == '-') p++;
        if (p >= end || !isdigit((unsigned char)*p)) return -1;
        while (p < end && isdigit((unsigned char)*p)) p++;
        if (p < end && *p == '.') {
            p++;
            while (p < end && isdigit((unsigned char)*p)) p++;
        }
        if (p < end && (*p == 'e' || *p == 'E')) {
            p++;
            if (p < end && (*p == '+' || *p == '-')) p++;
            while (p < end && isdigit((unsigned char)*p)) p++;
        }
        *pp = p;
        return 0;
    }
    return -1;
}

static int json_parse_int64(const char **pp, const char *end, int64_t *out) {
    const char *p = json_skip_ws(*pp, end);
    if (p >= end) {
        return -1;
    }
    if (end - p >= 4 && memcmp(p, "null", 4) == 0) {
        *out = 0;
        *pp = p + 4;
        return 0;
    }
    bool neg = false;
    if (*p == '-') {
        neg = true;
        p++;
    }
    if (p >= end || !isdigit((unsigned char)*p)) {
        return -1;
    }
    uint64_t acc = 0;
    while (p < end && isdigit((unsigned char)*p)) {
        uint64_t d = (uint64_t)(*p - '0');
        if (acc <= (UINT64_MAX - d) / 10u) {
            acc = acc * 10u + d;
        }
        p++;
    }
    if (p < end && *p == '.') {
        p++;
        while (p < end && isdigit((unsigned char)*p)) p++;
    }
    if (p < end && (*p == 'e' || *p == 'E')) {
        p++;
        if (p < end && (*p == '+' || *p == '-')) p++;
        while (p < end && isdigit((unsigned char)*p)) p++;
    }
    if (neg) {
        if (acc >= (uint64_t)INT64_MAX + 1u) {
            *out = INT64_MIN;
        } else {
            *out = -(int64_t)acc;
        }
    } else {
        *out = (acc > (uint64_t)INT64_MAX) ? INT64_MAX : (int64_t)acc;
    }
    *pp = p;
    return 0;
}

static int json_parse_int(const char **pp, const char *end, int *out) {
    int64_t v = 0;
    if (json_parse_int64(pp, end, &v) != 0) {
        return -1;
    }
    if (v < INT_MIN) v = INT_MIN;
    if (v > INT_MAX) v = INT_MAX;
    *out = (int)v;
    return 0;
}

static int json_parse_bool(const char **pp, const char *end, bool *out) {
    const char *p = json_skip_ws(*pp, end);
    if (end - p >= 4 && memcmp(p, "true", 4) == 0) {
        *out = true;
        *pp = p + 4;
        return 0;
    }
    if (end - p >= 5 && memcmp(p, "false", 5) == 0) {
        *out = false;
        *pp = p + 5;
        return 0;
    }
    if (end - p >= 4 && memcmp(p, "null", 4) == 0) {
        *out = false;
        *pp = p + 4;
        return 0;
    }
    return -1;
}

static int json_parse_string_or_null(const char **pp, const char *end, char *out, size_t out_cap) {
    const char *p = json_skip_ws(*pp, end);
    if (end - p >= 4 && memcmp(p, "null", 4) == 0) {
        if (out && out_cap > 0) out[0] = '\0';
        *pp = p + 4;
        return 0;
    }
    *pp = p;
    return json_parse_string(pp, end, out, out_cap);
}

static int parse_hello_payload(const uint8_t *buf, uint32_t len, hello_payload_t *out) {
    memset(out, 0, sizeof(*out));
    if (!buf || len == 0) {
        return 0;
    }
    const char *p = (const char *)buf;
    const char *end = p + len;
    p = json_skip_ws(p, end);
    if (p >= end || *p != '{') {
        return -1;
    }
    p = json_skip_ws(p + 1, end);
    if (p < end && *p == '}') {
        return 0;
    }
    for (;;) {
        char key[64];
        if (json_parse_string(&p, end, key, sizeof(key)) != 0) return -1;
        p = json_skip_ws(p, end);
        if (p >= end || *p != ':') return -1;
        p++;

        int rc = 0;
        if (strcmp(key, "hw_backend") == 0) {
            rc = json_parse_string_or_null(&p, end, out->hw_backend, sizeof(out->hw_backend));
        } else if (strcmp(key, "hw_device") == 0) {
            rc = json_parse_string_or_null(&p, end, out->hw_device, sizeof(out->hw_device));
        } else if (strcmp(key, "cache_dir") == 0) {
            rc = json_parse_string_or_null(&p, end, out->cache_dir, sizeof(out->cache_dir));
        } else {
            rc = json_skip_value(&p, end, 0);
        }
        if (rc != 0) return -1;

        p = json_skip_ws(p, end);
        if (p >= end) return -1;
        if (*p == ',') {
            p = json_skip_ws(p + 1, end);
            continue;
        }
        if (*p == '}') {
            return 0;
        }
        return -1;
    }
}

static int parse_job_start_payload(const uint8_t *buf, uint32_t len, job_start_t *out) {
    memset(out, 0, sizeof(*out));
    out->video_stream_index = -1;
    out->audio_stream_index = -1;
    if (!buf || len == 0) {
        return -1;
    }
    const char *p = (const char *)buf;
    const char *end = p + len;
    p = json_skip_ws(p, end);
    if (p >= end || *p != '{') {
        return -1;
    }
    p = json_skip_ws(p + 1, end);
    if (p < end && *p == '}') {
        return 0;
    }
    for (;;) {
        char key[64];
        if (json_parse_string(&p, end, key, sizeof(key)) != 0) return -1;
        p = json_skip_ws(p, end);
        if (p >= end || *p != ':') return -1;
        p++;

        int rc = 0;
        if (strcmp(key, "job_id") == 0) {
            rc = json_parse_string_or_null(&p, end, out->job_id, sizeof(out->job_id));
        } else if (strcmp(key, "mode") == 0) {
            rc = json_parse_string_or_null(&p, end, out->mode, sizeof(out->mode));
        } else if (strcmp(key, "input_mode") == 0) {
            rc = json_parse_string_or_null(&p, end, out->input_mode, sizeof(out->input_mode));
        } else if (strcmp(key, "input_url") == 0) {
            rc = json_parse_string_or_null(&p, end, out->input_url, sizeof(out->input_url));
        } else if (strcmp(key, "input_format") == 0) {
            rc = json_parse_string_or_null(&p, end, out->input_format, sizeof(out->input_format));
        } else if (strcmp(key, "start_ms") == 0) {
            rc = json_parse_int64(&p, end, &out->start_ms);
        } else if (strcmp(key, "pre_roll_ms") == 0) {
            rc = json_parse_int64(&p, end, &out->pre_roll_ms);
        } else if (strcmp(key, "duration_ms") == 0) {
            rc = json_parse_int64(&p, end, &out->duration_ms);
        } else if (strcmp(key, "grid_duration_ms") == 0) {
            rc = json_parse_int64(&p, end, &out->grid_duration_ms);
        } else if (strcmp(key, "chunk_duration_ms") == 0) {
            rc = json_parse_int64(&p, end, &out->chunk_duration_ms);
        } else if (strcmp(key, "video_stream_index") == 0) {
            rc = json_parse_int(&p, end, &out->video_stream_index);
            out->has_video_stream_index = true;
        } else if (strcmp(key, "audio_stream_index") == 0) {
            rc = json_parse_int(&p, end, &out->audio_stream_index);
            out->has_audio_stream_index = true;
        } else if (strcmp(key, "video_codec") == 0) {
            rc = json_parse_string_or_null(&p, end, out->video_codec, sizeof(out->video_codec));
        } else if (strcmp(key, "audio_codec") == 0) {
            rc = json_parse_string_or_null(&p, end, out->audio_codec, sizeof(out->audio_codec));
        } else if (strcmp(key, "target_width") == 0) {
            rc = json_parse_int(&p, end, &out->target_width);
        } else if (strcmp(key, "target_height") == 0) {
            rc = json_parse_int(&p, end, &out->target_height);
        } else if (strcmp(key, "video_bitrate_bps") == 0) {
            rc = json_parse_int64(&p, end, &out->video_bitrate_bps);
        } else if (strcmp(key, "target_bit_depth") == 0) {
            rc = json_parse_int(&p, end, &out->target_bit_depth);
        } else if (strcmp(key, "audio_channels") == 0) {
            rc = json_parse_int(&p, end, &out->audio_channels);
        } else if (strcmp(key, "audio_bitrate_bps") == 0) {
            rc = json_parse_int64(&p, end, &out->audio_bitrate_bps);
        } else if (strcmp(key, "audio_sample_rate") == 0) {
            rc = json_parse_int(&p, end, &out->audio_sample_rate);
        } else if (strcmp(key, "source_codec") == 0) {
            rc = json_parse_string_or_null(&p, end, out->source_codec, sizeof(out->source_codec));
        } else if (strcmp(key, "source_bit_depth") == 0) {
            rc = json_parse_int(&p, end, &out->source_bit_depth);
        } else if (strcmp(key, "source_hdr") == 0) {
            rc = json_parse_string_or_null(&p, end, out->source_hdr, sizeof(out->source_hdr));
        } else if (strcmp(key, "source_interlaced") == 0) {
            rc = json_parse_bool(&p, end, &out->source_interlaced);
        } else if (strcmp(key, "preserve_hdr") == 0) {
            rc = json_parse_bool(&p, end, &out->preserve_hdr);
        } else if (strcmp(key, "decode_backend") == 0) {
            rc = json_parse_string_or_null(&p, end, out->decode_backend, sizeof(out->decode_backend));
        } else if (strcmp(key, "filter_backend") == 0) {
            rc = json_parse_string_or_null(&p, end, out->filter_backend, sizeof(out->filter_backend));
        } else if (strcmp(key, "encode_backend") == 0) {
            rc = json_parse_string_or_null(&p, end, out->encode_backend, sizeof(out->encode_backend));
        } else if (strcmp(key, "filter_graph") == 0) {
            rc = json_parse_string_or_null(&p, end, out->filter_graph, sizeof(out->filter_graph));
        } else if (strcmp(key, "threads") == 0) {
            rc = json_parse_int(&p, end, &out->threads);
        } else {
            rc = json_skip_value(&p, end, 0);
        }
        if (rc != 0) return -1;

        p = json_skip_ws(p, end);
        if (p >= end) return -1;
        if (*p == ',') {
            p = json_skip_ws(p + 1, end);
            continue;
        }
        if (*p == '}') {
            return 0;
        }
        return -1;
    }
}

/* -------------------------------------------------------------------------- */
/* Control response emitters                                                  */
/* -------------------------------------------------------------------------- */

static int emit_ready(void) {
    char libav_ver[128];
    unsigned int avc = avcodec_version();
    unsigned int avf = avformat_version();
    snprintf(libav_ver, sizeof(libav_ver), "ffmpeg-%s (lavc %u.%u.%u, lavf %u.%u.%u)",
             av_version_info(),
             AV_VERSION_MAJOR(avc), AV_VERSION_MINOR(avc), AV_VERSION_MICRO(avc),
             AV_VERSION_MAJOR(avf), AV_VERSION_MINOR(avf), AV_VERSION_MICRO(avf));

    char buf[1024];
    jbuf_t jb;
    jbuf_init(&jb, buf, sizeof(buf));
    jbuf_printf(&jb, "{\"pid\":%d,\"hw_backend\":", (int)getpid());
    jbuf_append_json_str(&jb, g_hw_backend);
    jbuf_puts(&jb, ",\"hw_device\":");
    jbuf_append_json_str(&jb, g_hw_device);
    jbuf_printf(&jb, ",\"hw_context_warm\":%s,\"libav_version\":",
                g_hw_context_warm ? "true" : "false");
    jbuf_append_json_str(&jb, libav_ver);
    jbuf_putc(&jb, '}');
    return write_frame(MSG_READY, (const uint8_t *)jb.data, (uint32_t)jb.len);
}

static int emit_job_done(const char *job_id, bool canceled, int64_t encode_ms, int64_t frames) {
    char buf[512];
    jbuf_t jb;
    jbuf_init(&jb, buf, sizeof(buf));
    jbuf_puts(&jb, "{\"job_id\":");
    jbuf_append_json_str(&jb, job_id);
    jbuf_printf(&jb, ",\"canceled\":%s,\"encode_ms\":%" PRId64 ",\"frames\":%" PRId64 "}",
                canceled ? "true" : "false", encode_ms, frames);
    return write_frame(MSG_JOB_DONE, (const uint8_t *)jb.data, (uint32_t)jb.len);
}

static int emit_job_error(const char *job_id, const char *code, const char *msg, bool fallback_ok) {
    char buf[1536];
    jbuf_t jb;
    jbuf_init(&jb, buf, sizeof(buf));
    jbuf_puts(&jb, "{\"job_id\":");
    jbuf_append_json_str(&jb, job_id);
    jbuf_puts(&jb, ",\"code\":");
    jbuf_append_json_str(&jb, code);
    jbuf_puts(&jb, ",\"message\":");
    jbuf_append_json_str(&jb, msg);
    jbuf_printf(&jb, ",\"fallback_ok\":%s}", fallback_ok ? "true" : "false");
    return write_frame(MSG_JOB_ERROR, (const uint8_t *)jb.data, (uint32_t)jb.len);
}

/* -------------------------------------------------------------------------- */
/* Persistent GPU hardware context initialization                             */
/* -------------------------------------------------------------------------- */

static enum AVHWDeviceType parse_hw_backend_type(const char *name) {
    if (!name || !name[0]) return AV_HWDEVICE_TYPE_NONE;
    if (strcasecmp(name, "vaapi") == 0)  return AV_HWDEVICE_TYPE_VAAPI;
    if (strcasecmp(name, "cuda") == 0)   return AV_HWDEVICE_TYPE_CUDA;
    if (strcasecmp(name, "nvenc") == 0)  return AV_HWDEVICE_TYPE_CUDA;
    if (strcasecmp(name, "qsv") == 0)    return AV_HWDEVICE_TYPE_QSV;
    if (strcasecmp(name, "vulkan") == 0) return AV_HWDEVICE_TYPE_VULKAN;
    return AV_HWDEVICE_TYPE_NONE;
}

static bool is_hw_backend_name(const char *name) {
    return parse_hw_backend_type(name) != AV_HWDEVICE_TYPE_NONE;
}

static void init_persistent_hw(const hello_payload_t *hello) {
    release_persistent_caches();
    av_buffer_unref(&g_vulkan_ctx);
    av_buffer_unref(&g_hw_device_ctx);

    if (hello->cache_dir[0] != '\0') {
        const char *suffix = "/xdg_cache";
        size_t clen = strlen(hello->cache_dir);
        size_t slen = strlen(suffix);
        if (clen >= slen && strcmp(hello->cache_dir + (clen - slen), suffix) == 0) {
            setenv("XDG_CACHE_HOME", hello->cache_dir, 1);
        } else {
            char xdg_path[sizeof(hello->cache_dir) + 16];
            snprintf(xdg_path, sizeof(xdg_path), "%s/xdg_cache", hello->cache_dir);
            setenv("XDG_CACHE_HOME", xdg_path, 1);
        }
    }

    if (hello->hw_backend[0] != '\0') {
        copy_cstr(g_hw_backend, sizeof(g_hw_backend), hello->hw_backend);
    } else {
        copy_cstr(g_hw_backend, sizeof(g_hw_backend), "software");
    }
    copy_cstr(g_hw_device, sizeof(g_hw_device), hello->hw_device);

    enum AVHWDeviceType req_type = parse_hw_backend_type(g_hw_backend);
    if (req_type == AV_HWDEVICE_TYPE_NONE) {
        g_hw_device_type = AV_HWDEVICE_TYPE_NONE;
        g_hw_context_warm = false;
        return;
    }

    const char *dev = g_hw_device[0] ? g_hw_device : NULL;
    if (!dev) {
        if (req_type == AV_HWDEVICE_TYPE_VAAPI || req_type == AV_HWDEVICE_TYPE_QSV) {
            dev = "/dev/dri/renderD128";
            copy_cstr(g_hw_device, sizeof(g_hw_device), dev);
        } else if (req_type == AV_HWDEVICE_TYPE_CUDA) {
            dev = "0";
            copy_cstr(g_hw_device, sizeof(g_hw_device), dev);
        }
    }

    int err = av_hwdevice_ctx_create(&g_hw_device_ctx, req_type, dev, NULL, 0);
    if (err < 0 && req_type == AV_HWDEVICE_TYPE_QSV && dev != NULL) {
        /* On Linux, QSV frequently derives from a VA-API DRM render node. */
        AVBufferRef *va_ctx = NULL;
        if (av_hwdevice_ctx_create(&va_ctx, AV_HWDEVICE_TYPE_VAAPI, dev, NULL, 0) >= 0) {
            err = av_hwdevice_ctx_create_derived(&g_hw_device_ctx, AV_HWDEVICE_TYPE_QSV, va_ctx, 0);
            av_buffer_unref(&va_ctx);
        }
    }

    if (err < 0) {
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        fprintf(stderr, "goby-gpu-helper: failed to init %s device '%s': %s\n",
                g_hw_backend, dev ? dev : "", errbuf);
        av_buffer_unref(&g_hw_device_ctx);
        g_hw_device_type = AV_HWDEVICE_TYPE_NONE;
        g_hw_context_warm = false;
        return;
    }

    g_hw_device_type = req_type;
    g_hw_context_warm = true;

    if (req_type == AV_HWDEVICE_TYPE_VAAPI) {
        /* Best-effort pre-derive Vulkan context so RADV/libplacebo stays warm in RAM. */
        int vk_err = av_hwdevice_ctx_create_derived(&g_vulkan_ctx, AV_HWDEVICE_TYPE_VULKAN,
                                                    g_hw_device_ctx, 0);
        if (vk_err < 0) {
            char errbuf[128];
            format_av_err(vk_err, errbuf, sizeof(errbuf));
            fprintf(stderr, "goby-gpu-helper: optional Vulkan derive skipped: %s\n", errbuf);
            g_vulkan_ctx = NULL;
        }
    } else if (req_type == AV_HWDEVICE_TYPE_VULKAN) {
        g_vulkan_ctx = av_buffer_ref(g_hw_device_ctx);
    }
}

/* -------------------------------------------------------------------------- */
/* Custom stdout AVIO write callback                                          */
/* -------------------------------------------------------------------------- */

typedef struct {
    bool write_failed;
} output_avio_state_t;

#if LIBAVFORMAT_VERSION_MAJOR >= 61
static int stdout_avio_write(void *opaque, const uint8_t *buf, int buf_size)
#else
static int stdout_avio_write(void *opaque, uint8_t *buf, int buf_size)
#endif
{
    output_avio_state_t *st = (output_avio_state_t *)opaque;
    if (is_canceled_or_shutdown()) {
        return AVERROR_EXIT;
    }
    if (buf_size <= 0) {
        return 0;
    }
    if (write_frame(MSG_OUTPUT_CHUNK, buf, (uint32_t)buf_size) != 0) {
        if (st) st->write_failed = true;
        return AVERROR(EPIPE);
    }
    return buf_size;
}

/* -------------------------------------------------------------------------- */
/* Common input/output format setup helpers                                   */
/* -------------------------------------------------------------------------- */

static int open_job_input(const job_start_t *job, AVFormatContext **out_fmt,
                          AVIOContext **out_pb, job_result_t *res) {
    *out_fmt = NULL;
    *out_pb = NULL;

    AVFormatContext *fmt = avformat_alloc_context();
    if (!fmt) {
        set_job_error(res, "oom", false, "failed to allocate input format context");
        return -1;
    }
    fmt->interrupt_callback.callback = avio_interrupt_cb;
    fmt->interrupt_callback.opaque = NULL;

    const AVInputFormat *ifmt = NULL;
    if (job->input_format[0] != '\0') {
        ifmt = av_find_input_format(job->input_format);
    }

    int err = 0;
    if (strcmp(job->input_mode, "demux_stream") == 0) {
        uint8_t *io_buf = (uint8_t *)av_malloc(AVIO_BUF_SIZE);
        if (!io_buf) {
            avformat_free_context(fmt);
            set_job_error(res, "oom", false, "failed to allocate input AVIO buffer");
            return -1;
        }
        AVIOContext *pb = avio_alloc_context(io_buf, AVIO_BUF_SIZE, 0,
                                             &g_input_q, stdin_avio_read, NULL, NULL);
        if (!pb) {
            av_free(io_buf);
            avformat_free_context(fmt);
            set_job_error(res, "oom", false, "failed to allocate input AVIOContext");
            return -1;
        }
        fmt->pb = pb;
        fmt->flags |= AVFMT_FLAG_CUSTOM_IO;
        *out_pb = pb;

        err = avformat_open_input(&fmt, NULL, ifmt, NULL);
    } else if (strcmp(job->input_mode, "range_url") == 0) {
        if (job->input_url[0] == '\0') {
            avformat_free_context(fmt);
            set_job_error(res, "invalid_request", false, "range_url requires non-empty input_url");
            return -1;
        }
        err = avformat_open_input(&fmt, job->input_url, ifmt, NULL);
    } else {
        avformat_free_context(fmt);
        set_job_error(res, "unsupported", true, "unsupported input_mode '%s'", job->input_mode);
        return -1;
    }

    if (err < 0) {
        if (*out_pb) {
            av_freep(&(*out_pb)->buffer);
            avio_context_free(out_pb);
        }
        if (is_canceled_or_shutdown()) {
            res->canceled = true;
            return -1;
        }
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "input_open_failed", true, "avformat_open_input failed: %s", errbuf);
        return -1;
    }

    err = avformat_find_stream_info(fmt, NULL);
    if (err < 0) {
        avformat_close_input(&fmt);
        if (*out_pb) {
            av_freep(&(*out_pb)->buffer);
            avio_context_free(out_pb);
        }
        if (is_canceled_or_shutdown()) {
            res->canceled = true;
            return -1;
        }
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "probe_failed", true, "avformat_find_stream_info failed: %s", errbuf);
        return -1;
    }

    *out_fmt = fmt;
    return 0;
}

static int open_cmaf_output(AVFormatContext **out_fmt, AVIOContext **out_pb,
                            output_avio_state_t *io_state, job_result_t *res) {
    *out_fmt = NULL;
    *out_pb = NULL;

    AVFormatContext *ofmt = NULL;
    int err = avformat_alloc_output_context2(&ofmt, NULL, "mp4", NULL);
    if (err < 0 || !ofmt) {
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "mux_init_failed", true, "alloc mp4 output failed: %s", errbuf);
        return -1;
    }

    uint8_t *out_buf = (uint8_t *)av_malloc(AVIO_BUF_SIZE);
    if (!out_buf) {
        avformat_free_context(ofmt);
        set_job_error(res, "oom", false, "failed to allocate output AVIO buffer");
        return -1;
    }
    AVIOContext *pb = avio_alloc_context(out_buf, AVIO_BUF_SIZE, 1,
                                         io_state, NULL, stdout_avio_write, NULL);
    if (!pb) {
        av_free(out_buf);
        avformat_free_context(ofmt);
        set_job_error(res, "oom", false, "failed to allocate output AVIOContext");
        return -1;
    }
    ofmt->pb = pb;
    ofmt->flags |= AVFMT_FLAG_CUSTOM_IO;
    *out_fmt = ofmt;
    *out_pb = pb;
    return 0;
}

/* -------------------------------------------------------------------------- */
/* Audio encoder config helpers (FFmpeg 6.x & 7.1+ deprecation-clean)         */
/* -------------------------------------------------------------------------- */

static enum AVSampleFormat pick_audio_sample_fmt(const AVCodecContext *ctx,
                                                 const AVCodec *enc) {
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
        return enc->sample_fmts[0];
    }
#endif
    return AV_SAMPLE_FMT_FLTP;
}

static int pick_audio_sample_rate(const AVCodecContext *ctx, const AVCodec *enc, int desired) {
    if (desired <= 0) desired = 48000;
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

/* -------------------------------------------------------------------------- */
/* Reusable audio transcoder pipeline (used by audio_cmaf & window_cmaf)      */
/* -------------------------------------------------------------------------- */

typedef struct {
    bool             enabled;
    bool             copy_mode;
    int              in_stream_idx;
    AVStream        *in_stream;
    AVStream        *out_stream;
    AVCodecContext  *dec_ctx;
    AVCodecContext  *enc_ctx;
    SwrContext      *swr_ctx;
    AVAudioFifo     *fifo;
    AVFrame         *dec_frame;
    AVFrame         *enc_frame;
    AVPacket        *enc_pkt;
    int              frame_size;
    int64_t          start_ms;
    bool             pts_anchored;
    int64_t          next_pts;
    int64_t          total_samples;
    int64_t          max_samples;
    bool             reached_end;
    int64_t          encoded_frames;

    /* Pending packets buffered before muxer header is written (window_cmaf). */
    AVPacket       **pending_pkts;
    size_t           pending_count;
    size_t           pending_cap;
} audio_pipe_t;

static void audio_pipe_cleanup(audio_pipe_t *ap) {
    if (!ap) return;
    if (ap->pending_pkts) {
        for (size_t i = 0; i < ap->pending_count; i++) {
            av_packet_free(&ap->pending_pkts[i]);
        }
        free(ap->pending_pkts);
        ap->pending_pkts = NULL;
        ap->pending_count = 0;
        ap->pending_cap = 0;
    }
    av_packet_free(&ap->enc_pkt);
    av_frame_free(&ap->enc_frame);
    av_frame_free(&ap->dec_frame);
    if (ap->fifo) {
        av_audio_fifo_free(ap->fifo);
        ap->fifo = NULL;
    }
    swr_free(&ap->swr_ctx);
    avcodec_free_context(&ap->enc_ctx);
    avcodec_free_context(&ap->dec_ctx);
    ap->enabled = false;
}

static int audio_pipe_queue_or_write_pkt(audio_pipe_t *ap, AVFormatContext *ofmt,
                                         bool header_written, AVPacket *pkt) {
    if (!header_written) {
        if (ap->pending_count == ap->pending_cap) {
            size_t new_cap = ap->pending_cap ? ap->pending_cap * 2 : 64;
            if (new_cap > 4096) {
                av_packet_unref(pkt);
                return 0;
            }
            AVPacket **arr = (AVPacket **)realloc(ap->pending_pkts, new_cap * sizeof(AVPacket *));
            if (!arr) {
                av_packet_unref(pkt);
                return AVERROR(ENOMEM);
            }
            ap->pending_pkts = arr;
            ap->pending_cap = new_cap;
        }
        AVPacket *cloned = av_packet_alloc();
        if (!cloned) {
            av_packet_unref(pkt);
            return AVERROR(ENOMEM);
        }
        av_packet_move_ref(cloned, pkt);
        ap->pending_pkts[ap->pending_count++] = cloned;
        return 0;
    }

    av_packet_rescale_ts(pkt, ap->copy_mode ? ap->in_stream->time_base : ap->enc_ctx->time_base,
                         ap->out_stream->time_base);
    pkt->stream_index = ap->out_stream->index;
    int err = av_interleaved_write_frame(ofmt, pkt);
    av_packet_unref(pkt);
    return err;
}

static int audio_pipe_flush_pending(audio_pipe_t *ap, AVFormatContext *ofmt) {
    if (!ap || !ap->enabled) return 0;
    for (size_t i = 0; i < ap->pending_count; i++) {
        AVPacket *pkt = ap->pending_pkts[i];
        ap->pending_pkts[i] = NULL;
        av_packet_rescale_ts(pkt, ap->copy_mode ? ap->in_stream->time_base : ap->enc_ctx->time_base,
                             ap->out_stream->time_base);
        pkt->stream_index = ap->out_stream->index;
        int err = av_interleaved_write_frame(ofmt, pkt);
        av_packet_free(&pkt);
        if (err < 0) {
            return err;
        }
    }
    ap->pending_count = 0;
    return 0;
}

static int audio_pipe_init(audio_pipe_t *ap, const job_start_t *job,
                           AVFormatContext *ifmt, AVFormatContext *ofmt,
                           bool required, job_result_t *res) {
    memset(ap, 0, sizeof(*ap));
    ap->in_stream_idx = -1;

    if (job->audio_codec[0] == '\0' || job->audio_stream_index < 0) {
        if (required) {
            set_job_error(res, "invalid_request", true,
                          "audio stream index or audio_codec missing");
            return -1;
        }
        return 0;
    }

    if ((unsigned int)job->audio_stream_index >= ifmt->nb_streams ||
        ifmt->streams[job->audio_stream_index]->codecpar->codec_type != AVMEDIA_TYPE_AUDIO) {
        if (required) {
            set_job_error(res, "invalid_stream", true,
                          "audio_stream_index %d is not a valid audio stream",
                          job->audio_stream_index);
            return -1;
        }
        return 0;
    }

    ap->in_stream_idx = job->audio_stream_index;
    ap->in_stream = ifmt->streams[ap->in_stream_idx];

    if (strcasecmp(job->audio_codec, "copy") == 0) {
        if (required) {
            set_job_error(res, "unsupported", true, "audio_cmaf does not support copy mode");
            return -1;
        }
        ap->copy_mode = true;
        ap->out_stream = avformat_new_stream(ofmt, NULL);
        if (!ap->out_stream) {
            set_job_error(res, "oom", false, "failed to allocate output audio stream");
            return -1;
        }
        int err = avcodec_parameters_copy(ap->out_stream->codecpar, ap->in_stream->codecpar);
        if (err < 0) {
            set_job_error(res, "audio_init_failed", true, "failed to copy audio codecpar");
            return -1;
        }
        ap->out_stream->codecpar->codec_tag = 0;
        ap->out_stream->time_base = ap->in_stream->time_base;
        ap->enabled = true;
        return 0;
    }

    const char *enc_name = NULL;
    bool is_opus = false;
    if (strcasecmp(job->audio_codec, "aac") == 0) {
        enc_name = "aac";
    } else if (strcasecmp(job->audio_codec, "opus") == 0 ||
               strcasecmp(job->audio_codec, "libopus") == 0) {
        enc_name = "libopus";
        is_opus = true;
    } else {
        set_job_error(res, "unsupported", true, "unsupported audio_codec '%s'", job->audio_codec);
        return -1;
    }

    const AVCodec *dec = avcodec_find_decoder(ap->in_stream->codecpar->codec_id);
    if (!dec) {
        set_job_error(res, "unsupported", true, "audio decoder not found for codec_id %d",
                      (int)ap->in_stream->codecpar->codec_id);
        return -1;
    }
    ap->dec_ctx = avcodec_alloc_context3(dec);
    if (!ap->dec_ctx) {
        set_job_error(res, "oom", false, "failed to alloc audio decoder context");
        return -1;
    }
    int err = avcodec_parameters_to_context(ap->dec_ctx, ap->in_stream->codecpar);
    if (err < 0) {
        set_job_error(res, "audio_init_failed", true, "audio parameters_to_context failed");
        audio_pipe_cleanup(ap);
        return -1;
    }
    ap->dec_ctx->thread_count = job->threads > 0 ? job->threads : 2;
    err = avcodec_open2(ap->dec_ctx, dec, NULL);
    if (err < 0) {
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "audio_init_failed", true, "open audio decoder failed: %s", errbuf);
        audio_pipe_cleanup(ap);
        return -1;
    }

    const AVCodec *enc = avcodec_find_encoder_by_name(enc_name);
    if (!enc) {
        set_job_error(res, "unsupported", true, "audio encoder '%s' not available", enc_name);
        audio_pipe_cleanup(ap);
        return -1;
    }
    ap->enc_ctx = avcodec_alloc_context3(enc);
    if (!ap->enc_ctx) {
        set_job_error(res, "oom", false, "failed to alloc audio encoder context");
        audio_pipe_cleanup(ap);
        return -1;
    }

    int channels = job->audio_channels > 0 ? job->audio_channels : 2;
    int desired_sr = job->audio_sample_rate > 0 ? job->audio_sample_rate : 48000;
    int sample_rate = pick_audio_sample_rate(ap->enc_ctx, enc, desired_sr);
    enum AVSampleFormat sample_fmt = pick_audio_sample_fmt(ap->enc_ctx, enc);
    int64_t bitrate = job->audio_bitrate_bps > 0 ? job->audio_bitrate_bps
                                                 : (is_opus ? 128000 : 192000);

    av_channel_layout_default(&ap->enc_ctx->ch_layout, channels);
    ap->enc_ctx->sample_rate = sample_rate;
    ap->enc_ctx->sample_fmt = sample_fmt;
    ap->enc_ctx->bit_rate = bitrate;
    ap->enc_ctx->time_base = (AVRational){1, sample_rate};
    ap->enc_ctx->thread_count = job->threads > 0 ? job->threads : 2;
    if (ofmt->oformat->flags & AVFMT_GLOBALHEADER) {
        ap->enc_ctx->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    }

    AVDictionary *aopts = NULL;
    if (is_opus) {
        av_dict_set(&aopts, "vbr", "on", 0);
    } else {
        av_dict_set(&aopts, "profile", "aac_low", 0);
    }
    err = avcodec_open2(ap->enc_ctx, enc, &aopts);
    av_dict_free(&aopts);
    if (err < 0) {
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "audio_init_failed", true, "open audio encoder '%s' failed: %s",
                      enc_name, errbuf);
        audio_pipe_cleanup(ap);
        return -1;
    }

    ap->out_stream = avformat_new_stream(ofmt, NULL);
    if (!ap->out_stream) {
        set_job_error(res, "oom", false, "failed to create output audio stream");
        audio_pipe_cleanup(ap);
        return -1;
    }
    err = avcodec_parameters_from_context(ap->out_stream->codecpar, ap->enc_ctx);
    if (err < 0) {
        set_job_error(res, "audio_init_failed", true, "audio parameters_from_context failed");
        audio_pipe_cleanup(ap);
        return -1;
    }
    ap->out_stream->codecpar->codec_tag = 0;
    ap->out_stream->time_base = ap->enc_ctx->time_base;

    ap->frame_size = ap->enc_ctx->frame_size > 0 ? ap->enc_ctx->frame_size : 1024;
    ap->fifo = av_audio_fifo_alloc(ap->enc_ctx->sample_fmt,
                                   ap->enc_ctx->ch_layout.nb_channels,
                                   ap->frame_size * 4);
    ap->dec_frame = av_frame_alloc();
    ap->enc_frame = av_frame_alloc();
    ap->enc_pkt = av_packet_alloc();
    if (!ap->fifo || !ap->dec_frame || !ap->enc_frame || !ap->enc_pkt) {
        set_job_error(res, "oom", false, "failed to allocate audio pipeline buffers");
        audio_pipe_cleanup(ap);
        return -1;
    }

    ap->start_ms = job->start_ms;
    ap->pts_anchored = false;
    ap->next_pts = av_rescale_q(job->start_ms * 1000, (AVRational){1, 1000000},
                                ap->enc_ctx->time_base);
    if (job->duration_ms > 0) {
        ap->max_samples = av_rescale_q(job->duration_ms, (AVRational){1, 1000},
                                       ap->enc_ctx->time_base);
    }
    ap->enabled = true;
    return 0;
}

static int audio_pipe_ensure_swr(audio_pipe_t *ap, const AVFrame *in_frame) {
    if (ap->swr_ctx) {
        return 0;
    }
    AVChannelLayout in_layout;
    memset(&in_layout, 0, sizeof(in_layout));
    if (in_frame->ch_layout.nb_channels > 0) {
        if (av_channel_layout_copy(&in_layout, &in_frame->ch_layout) < 0) {
            return AVERROR(ENOMEM);
        }
    } else if (ap->dec_ctx->ch_layout.nb_channels > 0) {
        if (av_channel_layout_copy(&in_layout, &ap->dec_ctx->ch_layout) < 0) {
            return AVERROR(ENOMEM);
        }
    } else {
        av_channel_layout_default(&in_layout, 2);
    }

    int in_sr = in_frame->sample_rate > 0 ? in_frame->sample_rate : ap->dec_ctx->sample_rate;
    enum AVSampleFormat in_fmt = (in_frame->format >= 0) ? (enum AVSampleFormat)in_frame->format
                                                         : ap->dec_ctx->sample_fmt;

    int err = swr_alloc_set_opts2(&ap->swr_ctx,
                                  &ap->enc_ctx->ch_layout, ap->enc_ctx->sample_fmt,
                                  ap->enc_ctx->sample_rate,
                                  &in_layout, in_fmt, in_sr,
                                  0, NULL);
    av_channel_layout_uninit(&in_layout);
    if (err < 0) {
        return err;
    }
    err = swr_init(ap->swr_ctx);
    if (err < 0) {
        swr_free(&ap->swr_ctx);
        return err;
    }
    return 0;
}

static int audio_pipe_drain_encoder(audio_pipe_t *ap, AVFormatContext *ofmt, bool header_written) {
    for (;;) {
        if (is_canceled_or_shutdown()) {
            return AVERROR_EXIT;
        }
        int err = avcodec_receive_packet(ap->enc_ctx, ap->enc_pkt);
        if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) {
            return 0;
        }
        if (err < 0) {
            return err;
        }
        err = audio_pipe_queue_or_write_pkt(ap, ofmt, header_written, ap->enc_pkt);
        if (err < 0) {
            return err;
        }
    }
}

static int audio_pipe_encode_fifo(audio_pipe_t *ap, AVFormatContext *ofmt,
                                  bool header_written, bool flush_partial) {
    while (av_audio_fifo_size(ap->fifo) >= ap->frame_size ||
           (flush_partial && av_audio_fifo_size(ap->fifo) > 0)) {
        if (is_canceled_or_shutdown()) {
            return AVERROR_EXIT;
        }
        if (ap->max_samples > 0 && ap->total_samples >= ap->max_samples) {
            ap->reached_end = true;
            return 0;
        }
        int avail = av_audio_fifo_size(ap->fifo);
        int nb = (avail < ap->frame_size) ? avail : ap->frame_size;
        if (ap->max_samples > 0 && ap->total_samples + nb > ap->max_samples) {
            nb = (int)(ap->max_samples - ap->total_samples);
            if (nb <= 0) {
                ap->reached_end = true;
                return 0;
            }
        }

        av_frame_unref(ap->enc_frame);
        ap->enc_frame->nb_samples = nb;
        if (av_channel_layout_copy(&ap->enc_frame->ch_layout, &ap->enc_ctx->ch_layout) < 0) {
            return AVERROR(ENOMEM);
        }
        ap->enc_frame->format = ap->enc_ctx->sample_fmt;
        ap->enc_frame->sample_rate = ap->enc_ctx->sample_rate;
        int err = av_frame_get_buffer(ap->enc_frame, 0);
        if (err < 0) {
            return err;
        }
        if (av_audio_fifo_read(ap->fifo, (void **)ap->enc_frame->data, nb) < nb) {
            return AVERROR_UNKNOWN;
        }
        ap->enc_frame->pts = ap->next_pts;
        ap->next_pts += nb;
        ap->total_samples += nb;
        ap->encoded_frames++;

        err = avcodec_send_frame(ap->enc_ctx, ap->enc_frame);
        if (err < 0) {
            return err;
        }
        err = audio_pipe_drain_encoder(ap, ofmt, header_written);
        if (err < 0) {
            return err;
        }
        if (ap->max_samples > 0 && ap->total_samples >= ap->max_samples) {
            ap->reached_end = true;
            return 0;
        }
    }
    return 0;
}

static int audio_pipe_feed_frame(audio_pipe_t *ap, const AVFrame *in_frame,
                                 AVFormatContext *ofmt, bool header_written,
                                 bool trim_enabled, int64_t target_start_us) {
    int64_t ts = in_frame->best_effort_timestamp;
    if (ts == AV_NOPTS_VALUE) ts = in_frame->pts;

    int64_t frame_us = AV_NOPTS_VALUE;
    int64_t dur_us = 0;
    if (ts != AV_NOPTS_VALUE) {
        frame_us = av_rescale_q(ts, ap->in_stream->time_base, (AVRational){1, 1000000});
        int in_sr = in_frame->sample_rate > 0 ? in_frame->sample_rate : ap->dec_ctx->sample_rate;
        if (in_sr > 0 && in_frame->nb_samples > 0) {
            dur_us = (int64_t)in_frame->nb_samples * 1000000 / in_sr;
        }
        if (trim_enabled && frame_us + dur_us <= target_start_us) {
            return 0;
        }
    }

    int err = audio_pipe_ensure_swr(ap, in_frame);
    if (err < 0) {
        return err;
    }

    int64_t skip_out_samples = 0;
    if (!ap->pts_anchored) {
        ap->pts_anchored = true;
        if (frame_us != AV_NOPTS_VALUE) {
            int64_t rel_us = frame_us - target_start_us;
            if (trim_enabled && rel_us < 0) {
                skip_out_samples = av_rescale_q(-rel_us, (AVRational){1, 1000000},
                                                ap->enc_ctx->time_base);
                rel_us = 0;
            }
            int64_t anchored_us = ap->start_ms * 1000 + rel_us;
            if (anchored_us < 0) anchored_us = 0;
            ap->next_pts = av_rescale_q(anchored_us, (AVRational){1, 1000000},
                                        ap->enc_ctx->time_base);
        }
    }

    int64_t delay = swr_get_delay(ap->swr_ctx, in_frame->sample_rate > 0
                                                   ? in_frame->sample_rate
                                                   : ap->dec_ctx->sample_rate);
    int out_cap = (int)av_rescale_rnd(delay + in_frame->nb_samples,
                                      ap->enc_ctx->sample_rate,
                                      in_frame->sample_rate > 0 ? in_frame->sample_rate
                                                                : ap->dec_ctx->sample_rate,
                                      AV_ROUND_UP);
    if (out_cap <= 0) {
        return 0;
    }

    uint8_t **conv_data = NULL;
    int conv_linesize = 0;
    err = av_samples_alloc_array_and_samples(&conv_data, &conv_linesize,
                                             ap->enc_ctx->ch_layout.nb_channels,
                                             out_cap, ap->enc_ctx->sample_fmt, 0);
    if (err < 0) {
        return err;
    }
    int converted = swr_convert(ap->swr_ctx, conv_data, out_cap,
                                (const uint8_t **)in_frame->extended_data,
                                in_frame->nb_samples);
    if (converted < 0) {
        av_freep(&conv_data[0]);
        av_freep(&conv_data);
        return converted;
    }
    if (converted > 0) {
        int want = av_audio_fifo_size(ap->fifo) + converted;
        if (av_audio_fifo_realloc(ap->fifo, want) < 0) {
            av_freep(&conv_data[0]);
            av_freep(&conv_data);
            return AVERROR(ENOMEM);
        }
        if (av_audio_fifo_write(ap->fifo, (void **)conv_data, converted) < converted) {
            av_freep(&conv_data[0]);
            av_freep(&conv_data);
            return AVERROR_UNKNOWN;
        }
        if (skip_out_samples > 0) {
            int avail = av_audio_fifo_size(ap->fifo);
            int drain = (skip_out_samples > avail) ? avail : (int)skip_out_samples;
            if (drain > 0) {
                av_audio_fifo_drain(ap->fifo, drain);
            }
        }
    }
    av_freep(&conv_data[0]);
    av_freep(&conv_data);

    return audio_pipe_encode_fifo(ap, ofmt, header_written, false);
}

static int audio_pipe_process_packet(audio_pipe_t *ap, AVPacket *pkt,
                                     AVFormatContext *ofmt, bool header_written,
                                     bool trim_enabled, int64_t target_start_us,
                                     int64_t start_ms, int64_t duration_ms) {
    if (!ap->enabled || ap->reached_end) {
        return 0;
    }
    if (ap->copy_mode) {
        int64_t ts = (pkt->pts != AV_NOPTS_VALUE) ? pkt->pts : pkt->dts;
        if (ts != AV_NOPTS_VALUE) {
            int64_t pkt_us = av_rescale_q(ts, ap->in_stream->time_base, (AVRational){1, 1000000});
            if (trim_enabled && pkt_us < target_start_us) {
                return 0;
            }
            int64_t rel_us = pkt_us - target_start_us;
            if (duration_ms > 0 && rel_us >= duration_ms * 1000) {
                ap->reached_end = true;
                return 0;
            }
        }
        int64_t offset_tb = av_rescale_q(start_ms * 1000 - target_start_us,
                                         (AVRational){1, 1000000},
                                         ap->in_stream->time_base);
        AVPacket *dup = av_packet_alloc();
        if (!dup) return AVERROR(ENOMEM);
        int err = av_packet_ref(dup, pkt);
        if (err < 0) {
            av_packet_free(&dup);
            return err;
        }
        if (dup->pts != AV_NOPTS_VALUE) dup->pts += offset_tb;
        if (dup->dts != AV_NOPTS_VALUE) dup->dts += offset_tb;
        if (dup->pts != AV_NOPTS_VALUE && dup->dts != AV_NOPTS_VALUE && dup->dts > dup->pts) {
            dup->dts = dup->pts;
        }
        ap->encoded_frames++;
        err = audio_pipe_queue_or_write_pkt(ap, ofmt, header_written, dup);
        av_packet_free(&dup);
        return err;
    }

    int err = avcodec_send_packet(ap->dec_ctx, pkt);
    if (err < 0 && err != AVERROR(EAGAIN)) {
        return err;
    }
    for (;;) {
        if (is_canceled_or_shutdown()) {
            return AVERROR_EXIT;
        }
        err = avcodec_receive_frame(ap->dec_ctx, ap->dec_frame);
        if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) {
            return 0;
        }
        if (err < 0) {
            return err;
        }
        err = audio_pipe_feed_frame(ap, ap->dec_frame, ofmt, header_written,
                                    trim_enabled, target_start_us);
        av_frame_unref(ap->dec_frame);
        if (err < 0) {
            return err;
        }
        if (ap->reached_end) {
            return 0;
        }
    }
}

static int audio_pipe_flush(audio_pipe_t *ap, AVFormatContext *ofmt, bool header_written,
                            bool trim_enabled, int64_t target_start_us) {
    if (!ap->enabled || ap->copy_mode) {
        return 0;
    }
    /* Flush audio decoder */
    if (!ap->reached_end) {
        (void)avcodec_send_packet(ap->dec_ctx, NULL);
        for (;;) {
            if (is_canceled_or_shutdown()) return AVERROR_EXIT;
            int err = avcodec_receive_frame(ap->dec_ctx, ap->dec_frame);
            if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) break;
            if (err < 0) return err;
            err = audio_pipe_feed_frame(ap, ap->dec_frame, ofmt, header_written,
                                        trim_enabled, target_start_us);
            av_frame_unref(ap->dec_frame);
            if (err < 0) return err;
            if (ap->reached_end) break;
        }
    }
    /* Drain resampler delay buffer */
    if (ap->swr_ctx && !ap->reached_end) {
        for (;;) {
            if (is_canceled_or_shutdown()) return AVERROR_EXIT;
            int out_cap = 1024;
            uint8_t **conv_data = NULL;
            int conv_linesize = 0;
            int err = av_samples_alloc_array_and_samples(&conv_data, &conv_linesize,
                                                         ap->enc_ctx->ch_layout.nb_channels,
                                                         out_cap, ap->enc_ctx->sample_fmt, 0);
            if (err < 0) return err;
            int got = swr_convert(ap->swr_ctx, conv_data, out_cap, NULL, 0);
            if (got <= 0) {
                av_freep(&conv_data[0]);
                av_freep(&conv_data);
                break;
            }
            int want = av_audio_fifo_size(ap->fifo) + got;
            if (av_audio_fifo_realloc(ap->fifo, want) >= 0) {
                (void)av_audio_fifo_write(ap->fifo, (void **)conv_data, got);
            }
            av_freep(&conv_data[0]);
            av_freep(&conv_data);
            err = audio_pipe_encode_fifo(ap, ofmt, header_written, false);
            if (err < 0 || ap->reached_end) break;
        }
    }
    /* Encode any remaining partial frame */
    if (!ap->reached_end) {
        int err = audio_pipe_encode_fifo(ap, ofmt, header_written, true);
        if (err < 0) return err;
    }
    /* Flush audio encoder */
    int err = avcodec_send_frame(ap->enc_ctx, NULL);
    if (err < 0 && err != AVERROR_EOF) {
        return err;
    }
    return audio_pipe_drain_encoder(ap, ofmt, header_written);
}

/* -------------------------------------------------------------------------- */
/* Tier 2: audio_cmaf execution                                               */
/* -------------------------------------------------------------------------- */

static void run_audio_cmaf(const job_start_t *job, job_result_t *res) {
    AVFormatContext    *ifmt = NULL;
    AVIOContext        *in_pb = NULL;
    AVFormatContext    *ofmt = NULL;
    AVIOContext        *out_pb = NULL;
    output_avio_state_t io_state = {false};
    audio_pipe_t        ap;
    memset(&ap, 0, sizeof(ap));
    AVPacket           *pkt = NULL;
    bool                header_written = false;

    if (open_job_input(job, &ifmt, &in_pb, res) != 0) {
        goto cleanup;
    }
    if (open_cmaf_output(&ofmt, &out_pb, &io_state, res) != 0) {
        goto cleanup;
    }

    job_start_t adj = *job;
    if (!adj.has_audio_stream_index) {
        adj.audio_stream_index = av_find_best_stream(ifmt, AVMEDIA_TYPE_AUDIO, -1, -1, NULL, 0);
    }
    if (adj.audio_codec[0] == '\0') {
        copy_cstr(adj.audio_codec, sizeof(adj.audio_codec), "aac");
    }

    if (audio_pipe_init(&ap, &adj, ifmt, ofmt, true, res) != 0) {
        goto cleanup;
    }

    bool is_range = (strcmp(job->input_mode, "range_url") == 0);
    int64_t base_us = (ifmt->start_time != AV_NOPTS_VALUE) ? ifmt->start_time : 0;
    bool trim_enabled = false;
    int64_t target_start_us = base_us;

    if (is_range && job->start_ms > 0) {
        int64_t seek_ms = job->start_ms;
        if (job->pre_roll_ms > 0) {
            seek_ms = (job->pre_roll_ms < job->start_ms) ? (job->start_ms - job->pre_roll_ms) : 0;
        }
        if (seek_ms > 0) {
            (void)av_seek_frame(ifmt, -1, base_us + seek_ms * 1000, AVSEEK_FLAG_BACKWARD);
        }
        trim_enabled = true;
        target_start_us = base_us + job->start_ms * 1000;
    } else if (!is_range && job->pre_roll_ms > 0) {
        trim_enabled = true;
        target_start_us = base_us + job->pre_roll_ms * 1000;
    }

    int64_t frag_ms = job->grid_duration_ms > 0 ? job->grid_duration_ms : 4000;
    char frag_us_buf[32];
    snprintf(frag_us_buf, sizeof(frag_us_buf), "%" PRId64, frag_ms * 1000);

    AVDictionary *mux_opts = NULL;
    av_dict_set(&mux_opts, "movflags",
                "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont", 0);
    av_dict_set(&mux_opts, "frag_duration", frag_us_buf, 0);
    int err = avformat_write_header(ofmt, &mux_opts);
    av_dict_free(&mux_opts);
    if (err < 0) {
        if (is_canceled_or_shutdown()) {
            res->canceled = true;
        } else {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "mux_header_failed", true, "avformat_write_header failed: %s", errbuf);
        }
        goto cleanup;
    }
    header_written = true;

    pkt = av_packet_alloc();
    if (!pkt) {
        set_job_error(res, "oom", false, "failed to allocate AVPacket");
        goto cleanup;
    }

    bool first_ts_seen = (ifmt->start_time != AV_NOPTS_VALUE);
    while (!ap.reached_end) {
        if (is_canceled_or_shutdown()) {
            res->canceled = true;
            goto cleanup;
        }
        err = av_read_frame(ifmt, pkt);
        if (err == AVERROR_EOF) {
            break;
        }
        if (err < 0) {
            if (is_canceled_or_shutdown()) {
                res->canceled = true;
            } else {
                char errbuf[128];
                format_av_err(err, errbuf, sizeof(errbuf));
                set_job_error(res, "read_failed", false, "av_read_frame failed: %s", errbuf);
            }
            goto cleanup;
        }
        if (pkt->stream_index != ap.in_stream_idx) {
            av_packet_unref(pkt);
            continue;
        }
        if (!first_ts_seen) {
            int64_t pkt_ts = (pkt->pts != AV_NOPTS_VALUE) ? pkt->pts : pkt->dts;
            if (pkt_ts != AV_NOPTS_VALUE) {
                first_ts_seen = true;
                base_us = av_rescale_q(pkt_ts, ap.in_stream->time_base, (AVRational){1, 1000000});
                target_start_us = (!is_range && job->pre_roll_ms > 0)
                                      ? (base_us + job->pre_roll_ms * 1000)
                                      : base_us;
            }
        }
        err = audio_pipe_process_packet(&ap, pkt, ofmt, true, trim_enabled,
                                        target_start_us, job->start_ms, job->duration_ms);
        av_packet_unref(pkt);
        if (err < 0) {
            if (is_canceled_or_shutdown()) {
                res->canceled = true;
            } else {
                char errbuf[128];
                format_av_err(err, errbuf, sizeof(errbuf));
                set_job_error(res, "audio_encode_failed", true, "audio transcode failed: %s", errbuf);
            }
            goto cleanup;
        }
    }

    if (is_canceled_or_shutdown()) {
        res->canceled = true;
        goto cleanup;
    }

    err = audio_pipe_flush(&ap, ofmt, true, trim_enabled, target_start_us);
    if (err < 0) {
        if (is_canceled_or_shutdown()) {
            res->canceled = true;
        } else {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "audio_flush_failed", false, "audio flush failed: %s", errbuf);
        }
        goto cleanup;
    }

    if (header_written && !is_canceled_or_shutdown()) {
        err = av_write_trailer(ofmt);
        if (err < 0 && !is_canceled_or_shutdown()) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "mux_trailer_failed", false, "av_write_trailer failed: %s", errbuf);
            goto cleanup;
        }
        if (ofmt->pb) {
            avio_flush(ofmt->pb);
        }
    }

    res->frames = ap.encoded_frames;
    if (is_canceled_or_shutdown()) {
        res->canceled = true;
    } else if (!io_state.write_failed) {
        res->ok = true;
    } else {
        set_job_error(res, "output_write_failed", false, "stdout pipe write failed");
    }

cleanup:
    av_packet_free(&pkt);
    audio_pipe_cleanup(&ap);
    if (ofmt) {
        avformat_free_context(ofmt);
    }
    if (out_pb) {
        av_freep(&out_pb->buffer);
        avio_context_free(&out_pb);
    }
    if (ifmt) {
        avformat_close_input(&ifmt);
    }
    if (in_pb) {
        av_freep(&in_pb->buffer);
        avio_context_free(&in_pb);
    }
}

/* -------------------------------------------------------------------------- */
/* Tier 3: window_cmaf execution (SW & zero-copy GPU VA-API / NVENC / QSV)    */
/* -------------------------------------------------------------------------- */

typedef struct {
    enum AVPixelFormat hw_pix_fmt;
} hw_decode_opaque_t;

static void attach_cached_vaapi_dec_frames(AVCodecContext *ctx) {
    int w = ctx->coded_width > 0 ? ctx->coded_width : ctx->width;
    int h = ctx->coded_height > 0 ? ctx->coded_height : ctx->height;
    if (w <= 0 || h <= 0) {
        return;
    }

    enum AVPixelFormat sw_fmt = AV_PIX_FMT_NV12;
    if (ctx->sw_pix_fmt == AV_PIX_FMT_YUV420P10LE ||
        ctx->sw_pix_fmt == AV_PIX_FMT_YUV420P10BE ||
        ctx->sw_pix_fmt == AV_PIX_FMT_P010LE ||
        ctx->sw_pix_fmt == AV_PIX_FMT_P010BE) {
        sw_fmt = AV_PIX_FMT_P010LE;
    } else if (ctx->sw_pix_fmt != AV_PIX_FMT_NONE) {
        const AVPixFmtDescriptor *desc = av_pix_fmt_desc_get(ctx->sw_pix_fmt);
        if (desc && desc->nb_components > 0) {
            if (desc->log2_chroma_w != 1 || desc->log2_chroma_h != 1) {
                /* Non-4:2:0 chroma subsampling: let libavcodec allocate default frames. */
                return;
            }
            if (desc->comp[0].depth == 10) {
                sw_fmt = AV_PIX_FMT_P010LE;
            } else if (desc->comp[0].depth > 10) {
                return;
            }
        }
    }

    if (g_cached_dec_hw_frames.frames_ctx != NULL &&
        g_cached_dec_hw_frames.hw_type == AV_HWDEVICE_TYPE_VAAPI &&
        g_cached_dec_hw_frames.sw_format == sw_fmt &&
        g_cached_dec_hw_frames.width == w &&
        g_cached_dec_hw_frames.height == h) {
        av_buffer_unref(&ctx->hw_frames_ctx);
        ctx->hw_frames_ctx = av_buffer_ref(g_cached_dec_hw_frames.frames_ctx);
        return;
    }

    AVBufferRef *frames_ref = av_hwframe_ctx_alloc(g_hw_device_ctx);
    if (!frames_ref) {
        return;
    }
    AVHWFramesContext *frames_ctx = (AVHWFramesContext *)frames_ref->data;
    frames_ctx->format = AV_PIX_FMT_VAAPI;
    frames_ctx->sw_format = sw_fmt;
    frames_ctx->width = w;
    frames_ctx->height = h;
    frames_ctx->initial_pool_size = 32;

    if (av_hwframe_ctx_init(frames_ref) < 0) {
        av_buffer_unref(&frames_ref);
        av_buffer_unref(&ctx->hw_frames_ctx);
        return;
    }

    /* New decoder surface pool: invalidate cached filter graph before replacing pool. */
    cached_vgraph_invalidate();
    av_buffer_unref(&g_cached_dec_hw_frames.frames_ctx);
    g_cached_dec_hw_frames.frames_ctx = frames_ref;
    g_cached_dec_hw_frames.hw_type = AV_HWDEVICE_TYPE_VAAPI;
    g_cached_dec_hw_frames.sw_format = sw_fmt;
    g_cached_dec_hw_frames.width = w;
    g_cached_dec_hw_frames.height = h;

    av_buffer_unref(&ctx->hw_frames_ctx);
    ctx->hw_frames_ctx = av_buffer_ref(g_cached_dec_hw_frames.frames_ctx);
}

static enum AVPixelFormat hw_get_format(AVCodecContext *ctx,
                                        const enum AVPixelFormat *pix_fmts) {
    const hw_decode_opaque_t *op = (const hw_decode_opaque_t *)ctx->opaque;
    if (op && op->hw_pix_fmt != AV_PIX_FMT_NONE) {
        for (const enum AVPixelFormat *p = pix_fmts; *p != AV_PIX_FMT_NONE; p++) {
            if (*p == op->hw_pix_fmt) {
                if (*p == AV_PIX_FMT_VAAPI &&
                    g_hw_device_ctx != NULL &&
                    g_hw_device_type == AV_HWDEVICE_TYPE_VAAPI) {
                    attach_cached_vaapi_dec_frames(ctx);
                }
                return *p;
            }
        }
    }
    /* Graceful fallback to first offered software format. */
    return pix_fmts[0];
}

static bool is_hdr_source(const char *hdr) {
    return hdr && hdr[0] != '\0' &&
           strcasecmp(hdr, "none") != 0 &&
           strcasecmp(hdr, "sdr") != 0;
}

static bool is_dolby_vision_source(const char *hdr) {
    if (!hdr || !hdr[0]) return false;
    return strcasecmp(hdr, "dolbyvision") == 0 ||
           strcasecmp(hdr, "dolby_vision") == 0 ||
           strcasecmp(hdr, "dovi") == 0 ||
           strcasecmp(hdr, "dv") == 0;
}

static bool is_hlg_source(const char *hdr) {
    if (!hdr || !hdr[0]) return false;
    return strcasecmp(hdr, "hlg") == 0 ||
           strcasecmp(hdr, "arib-std-b67") == 0;
}

static bool should_preserve_hdr(const job_start_t *job) {
    if (!job || !job->preserve_hdr) return false;
    if (!is_hdr_source(job->source_hdr)) return false;
    if (is_dolby_vision_source(job->source_hdr)) return false;
    if (strcasecmp(job->video_codec, "h264") == 0 ||
        strcasecmp(job->video_codec, "avc") == 0) {
        return false;
    }
    return true;
}

static bool can_run_vulkan_hdr(const job_start_t *job) {
    if (!job || !is_hdr_source(job->source_hdr)) return false;
    if (should_preserve_hdr(job)) return false;
    if (job->source_interlaced) return false;
    if (!g_vulkan_ctx) return false;
    if (strcasecmp(job->filter_backend, "vulkan") != 0) return false;
    if (!avfilter_get_by_name("libplacebo")) return false;
    return true;
}

static bool has_unsupported_filter_graph(const char *fg, bool allow_vulkan_hdr) {
    if (!fg || !fg[0]) return false;
    if (strstr(fg, "subtitles=") != NULL) return true;
    if (strstr(fg, "zscale") != NULL) return true;
    if (strstr(fg, "bwdif") != NULL) return true;
    if (strstr(fg, "yadif") != NULL) return true;
    if (!allow_vulkan_hdr) {
        if (strstr(fg, "libplacebo") != NULL) return true;
        if (strstr(fg, "tonemap") != NULL) return true;
    }
    return false;
}

static const char *resolve_video_encoder_name(const char *codec, const char *encode_backend) {
    bool is_sw = (!encode_backend[0] || strcasecmp(encode_backend, "software") == 0);
    if (is_sw) {
        if (strcasecmp(codec, "h264") == 0 || strcasecmp(codec, "avc") == 0)  return "libx264";
        if (strcasecmp(codec, "hevc") == 0 || strcasecmp(codec, "h265") == 0) return "libx265";
        if (strcasecmp(codec, "av1") == 0)  return "libsvtav1";
        if (strcasecmp(codec, "vp9") == 0)  return "libvpx-vp9";
        if (strcasecmp(codec, "mpeg4") == 0) return "mpeg4";
        return NULL;
    }
    if (strcasecmp(encode_backend, "vaapi") == 0) {
        if (strcasecmp(codec, "h264") == 0 || strcasecmp(codec, "avc") == 0)  return "h264_vaapi";
        if (strcasecmp(codec, "hevc") == 0 || strcasecmp(codec, "h265") == 0) return "hevc_vaapi";
        if (strcasecmp(codec, "av1") == 0)  return "av1_vaapi";
        return NULL;
    }
    if (strcasecmp(encode_backend, "nvenc") == 0 || strcasecmp(encode_backend, "cuda") == 0) {
        if (strcasecmp(codec, "h264") == 0 || strcasecmp(codec, "avc") == 0)  return "h264_nvenc";
        if (strcasecmp(codec, "hevc") == 0 || strcasecmp(codec, "h265") == 0) return "hevc_nvenc";
        if (strcasecmp(codec, "av1") == 0)  return "av1_nvenc";
        return NULL;
    }
    if (strcasecmp(encode_backend, "qsv") == 0) {
        if (strcasecmp(codec, "h264") == 0 || strcasecmp(codec, "avc") == 0)  return "h264_qsv";
        if (strcasecmp(codec, "hevc") == 0 || strcasecmp(codec, "h265") == 0) return "hevc_qsv";
        if (strcasecmp(codec, "av1") == 0)  return "av1_qsv";
        return NULL;
    }
    return NULL;
}

typedef struct {
    AVFilterGraph   *graph;
    AVFilterContext *src_ctx;
    AVFilterContext *sink_ctx;
    bool             owns_graph;
    bool             filter_failed;
    AVRational       src_tb;
    int64_t          pts_offset;
    bool             pts_offset_set;
    AVCodecContext  *enc_ctx;
    AVStream        *out_stream;
    bool             initialized;
    int64_t          next_kf_rel_us;
    int64_t          last_enc_pts;
    int64_t          encoded_frames;
    int64_t          grid_ms;
    int64_t          chunk_ms;
    int64_t          next_chunk_flush_us;
    bool             has_unflushed_video;
} video_enc_pipe_t;

static int64_t resolve_chunk_duration_ms(int64_t grid_ms, int64_t chunk_ms) {
    if (grid_ms <= 0) {
        grid_ms = 4000;
    }
    if (chunk_ms < 0) {
        return 0;
    }
    if (chunk_ms == 0) {
        return (grid_ms >= 2000) ? 500 : 0;
    }
    return (chunk_ms < grid_ms) ? chunk_ms : 0;
}

static int write_window_cmaf_header(AVFormatContext *ofmt, int64_t chunk_ms) {
    AVDictionary *mux_opts = NULL;
    if (chunk_ms > 0) {
        char frag_us_buf[32];
        snprintf(frag_us_buf, sizeof(frag_us_buf), "%" PRId64, chunk_ms * 1000);
        av_dict_set(&mux_opts, "movflags",
                    "empty_moov+delay_moov+default_base_moof+frag_discont", 0);
        av_dict_set(&mux_opts, "frag_duration", frag_us_buf, 0);
        ofmt->flush_packets = 1;
    } else {
        av_dict_set(&mux_opts, "movflags",
                    "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont", 0);
    }
    int err = avformat_write_header(ofmt, &mux_opts);
    av_dict_free(&mux_opts);
    return err;
}

static void video_enc_pipe_cleanup(video_enc_pipe_t *vp) {
    if (!vp) return;
    if (vp->owns_graph) {
        avfilter_graph_free(&vp->graph);
    } else if (vp->graph) {
        if (vp->filter_failed) {
            cached_vgraph_invalidate();
        } else if (vp->sink_ctx) {
            AVFrame *tmp = av_frame_alloc();
            bool drained = false;
            if (tmp) {
                for (int i = 0; i < 32; i++) {
                    int rc = av_buffersink_get_frame(vp->sink_ctx, tmp);
                    av_frame_unref(tmp);
                    if (rc == AVERROR(EAGAIN)) {
                        drained = true;
                        break;
                    }
                    if (rc < 0) {
                        break;
                    }
                }
                av_frame_free(&tmp);
            }
            if (!drained) {
                /* Unexpected error, EOF, or un-drained frames: invalidate cache. */
                cached_vgraph_invalidate();
            }
        }
        vp->graph = NULL;
    }
    vp->src_ctx = NULL;
    vp->sink_ctx = NULL;
    vp->owns_graph = false;
    vp->filter_failed = false;
    vp->pts_offset = 0;
    vp->pts_offset_set = false;
    avcodec_free_context(&vp->enc_ctx);
    vp->initialized = false;
}

static int video_enc_pipe_init(video_enc_pipe_t *vp, const job_start_t *job,
                               AVFormatContext *ifmt, AVStream *in_vstream,
                               AVFormatContext *ofmt, const AVFrame *first_frame,
                               const char *enc_name, bool use_hw_encode,
                               job_result_t *res) {
    vp->grid_ms = job->grid_duration_ms > 0 ? job->grid_duration_ms : 4000;
    vp->chunk_ms = resolve_chunk_duration_ms(vp->grid_ms, job->chunk_duration_ms);
    vp->next_kf_rel_us = 0;
    vp->next_chunk_flush_us = AV_NOPTS_VALUE;
    vp->has_unflushed_video = false;
    vp->last_enc_pts = AV_NOPTS_VALUE;

    bool preserve_hdr = should_preserve_hdr(job);
    int dst_depth = (job->target_bit_depth == 10 || preserve_hdr) ? 10 : 8;
    const char *dst_hw_fmt = (dst_depth == 10) ? "p010le" : "nv12";
    const char *dst_sw_fmt = (dst_depth == 10) ? "yuv420p10le" : "yuv420p";

    bool decoded_hw = (first_frame->hw_frames_ctx != NULL);
    enum AVPixelFormat src_sw_fmt = (enum AVPixelFormat)first_frame->format;
    if (decoded_hw) {
        const AVHWFramesContext *hwfc = (const AVHWFramesContext *)first_frame->hw_frames_ctx->data;
        if (hwfc) {
            src_sw_fmt = hwfc->sw_format;
        }
    }

    int target_w = job->target_width;
    int target_h = job->target_height;
    bool need_scale = (target_w > 0 && target_h > 0 &&
                       (target_w != first_frame->width || target_h != first_frame->height));
    bool use_vulkan_hdr = can_run_vulkan_hdr(job);

    char filter_descr[1024];
    if (use_vulkan_hdr) {
        /* Persistent Vulkan libplacebo HDR->SDR BT.2390 tone-mapping + fused GPU scale.
         * Uses plain 'hwmap' (not derive_device=vulkan) and 'hwupload' (not derive_device=vaapi)
         * because each filter node receives a ref to the already-open persistent g_vulkan_ctx
         * or g_hw_device_ctx, eliminating per-job vkCreateDevice / vaInitialize overhead.
         * Keeps post-downscale hwdownload before VA-API upload to avoid the AMD RADV gfx1150
         * reverse-hwmap target->texture.renderable bug. */
        const char *lp_fmt = use_hw_encode ? dst_hw_fmt : dst_sw_fmt;
        int apply_dv = is_dolby_vision_source(job->source_hdr) ? 1 : 0;
        char scale_part[64];
        if (target_w > 0 && target_h > 0) {
            snprintf(scale_part, sizeof(scale_part), "w=%d:h=%d:", target_w, target_h);
        } else {
            scale_part[0] = '\0';
        }
        const char *hdr_strip =
            "sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA,"
            "sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL,"
            "sidedata=mode=delete:type=DYNAMIC_HDR_PLUS,"
            "sidedata=mode=delete:type=DOVI_RPU_BUFFER,"
            "sidedata=mode=delete:type=DOVI_METADATA";

        char upload_part[96];
        if (use_hw_encode && (strcasecmp(job->encode_backend, "vaapi") == 0 ||
                              strcasecmp(job->encode_backend, "qsv") == 0)) {
            snprintf(upload_part, sizeof(upload_part), ",hwupload=extra_hw_frames=64");
        } else {
            upload_part[0] = '\0';
        }

        if (decoded_hw && first_frame->format == AV_PIX_FMT_VAAPI) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "hwmap,libplacebo=%sformat=%s:colorspace=bt709:color_primaries=bt709:"
                     "color_trc=bt709:range=tv:apply_dolbyvision=%d:tonemapping=bt.2390:peak_detect=0,"
                     "hwdownload,format=%s,%s%s",
                     scale_part, lp_fmt, apply_dv, lp_fmt, hdr_strip, upload_part);
        } else if (decoded_hw) {
            const char *dl_fmt = av_get_pix_fmt_name(src_sw_fmt);
            if (!dl_fmt) dl_fmt = "p010le";
            snprintf(filter_descr, sizeof(filter_descr),
                     "hwdownload,format=%s,libplacebo=%sformat=%s:colorspace=bt709:color_primaries=bt709:"
                     "color_trc=bt709:range=tv:apply_dolbyvision=%d:tonemapping=bt.2390:peak_detect=0,"
                     "format=%s,%s%s",
                     dl_fmt, scale_part, lp_fmt, apply_dv, lp_fmt, hdr_strip, upload_part);
        } else {
            snprintf(filter_descr, sizeof(filter_descr),
                     "libplacebo=%sformat=%s:colorspace=bt709:color_primaries=bt709:"
                     "color_trc=bt709:range=tv:apply_dolbyvision=%d:tonemapping=bt.2390:peak_detect=0,"
                     "format=%s,%s%s",
                     scale_part, lp_fmt, apply_dv, lp_fmt, hdr_strip, upload_part);
        }
    } else if (decoded_hw && first_frame->format == AV_PIX_FMT_VAAPI &&
               use_hw_encode && strcasecmp(job->encode_backend, "vaapi") == 0) {
        /* 100% zero-copy GPU VA-API decode -> scale_vaapi -> VA-API encode */
        enum AVPixelFormat want_sw = (dst_depth == 10) ? AV_PIX_FMT_P010LE : AV_PIX_FMT_NV12;
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "scale_vaapi=w=%d:h=%d:format=%s", target_w, target_h, dst_hw_fmt);
        } else if (src_sw_fmt != want_sw) {
            snprintf(filter_descr, sizeof(filter_descr), "scale_vaapi=format=%s", dst_hw_fmt);
        } else {
            copy_cstr(filter_descr, sizeof(filter_descr), "null");
        }
    } else if (!decoded_hw && use_hw_encode && strcasecmp(job->encode_backend, "vaapi") == 0) {
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "format=%s,hwupload=extra_hw_frames=64,scale_vaapi=w=%d:h=%d:format=%s",
                     dst_hw_fmt, target_w, target_h, dst_hw_fmt);
        } else {
            snprintf(filter_descr, sizeof(filter_descr),
                     "format=%s,hwupload=extra_hw_frames=64", dst_hw_fmt);
        }
    } else if (decoded_hw && first_frame->format == AV_PIX_FMT_CUDA &&
               use_hw_encode && (strcasecmp(job->encode_backend, "nvenc") == 0 ||
                                 strcasecmp(job->encode_backend, "cuda") == 0)) {
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "scale_cuda=w=%d:h=%d:format=%s", target_w, target_h, dst_hw_fmt);
        } else {
            copy_cstr(filter_descr, sizeof(filter_descr), "null");
        }
    } else if (!decoded_hw && use_hw_encode && (strcasecmp(job->encode_backend, "nvenc") == 0 ||
                                                strcasecmp(job->encode_backend, "cuda") == 0)) {
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "scale=w=%d:h=%d,format=%s", target_w, target_h, dst_hw_fmt);
        } else {
            snprintf(filter_descr, sizeof(filter_descr), "format=%s", dst_hw_fmt);
        }
    } else if (decoded_hw && first_frame->format == AV_PIX_FMT_QSV &&
               use_hw_encode && strcasecmp(job->encode_backend, "qsv") == 0) {
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "scale_qsv=w=%d:h=%d:format=%s", target_w, target_h, dst_hw_fmt);
        } else {
            copy_cstr(filter_descr, sizeof(filter_descr), "null");
        }
    } else if (!decoded_hw && use_hw_encode && strcasecmp(job->encode_backend, "qsv") == 0) {
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "scale=w=%d:h=%d,format=%s,hwupload=extra_hw_frames=64",
                     target_w, target_h, dst_hw_fmt);
        } else {
            snprintf(filter_descr, sizeof(filter_descr),
                     "format=%s,hwupload=extra_hw_frames=64", dst_hw_fmt);
        }
    } else if (decoded_hw && !use_hw_encode) {
        const char *dl_fmt = av_get_pix_fmt_name(src_sw_fmt);
        if (!dl_fmt) dl_fmt = "nv12";
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "hwdownload,format=%s,scale=w=%d:h=%d,format=%s",
                     dl_fmt, target_w, target_h, dst_sw_fmt);
        } else {
            snprintf(filter_descr, sizeof(filter_descr),
                     "hwdownload,format=%s,format=%s", dl_fmt, dst_sw_fmt);
        }
    } else {
        /* Pure software filter graph */
        if (need_scale) {
            snprintf(filter_descr, sizeof(filter_descr),
                     "scale=w=%d:h=%d,format=%s", target_w, target_h, dst_sw_fmt);
        } else {
            snprintf(filter_descr, sizeof(filter_descr), "format=%s", dst_sw_fmt);
        }
    }

    const void *hw_frames_data = first_frame->hw_frames_ctx ? first_frame->hw_frames_ctx->data : NULL;
    bool hw_frames_cacheable =
        !decoded_hw ||
        (g_cached_dec_hw_frames.frames_ctx != NULL &&
         first_frame->hw_frames_ctx != NULL &&
         first_frame->hw_frames_ctx->data == g_cached_dec_hw_frames.frames_ctx->data);

    AVRational src_tb = in_vstream->time_base;
    AVRational src_sar = first_frame->sample_aspect_ratio;
    AVRational src_fr = av_guess_frame_rate(ifmt, in_vstream, NULL);
    enum AVColorSpace color_space = first_frame->colorspace != AVCOL_SPC_UNSPECIFIED
                                        ? first_frame->colorspace
                                        : in_vstream->codecpar->color_space;
    enum AVColorRange color_range = first_frame->color_range != AVCOL_RANGE_UNSPECIFIED
                                        ? first_frame->color_range
                                        : in_vstream->codecpar->color_range;
    enum AVColorPrimaries color_primaries = first_frame->color_primaries != AVCOL_PRI_UNSPECIFIED
                                                ? first_frame->color_primaries
                                                : in_vstream->codecpar->color_primaries;
    enum AVColorTransferCharacteristic color_trc = first_frame->color_trc != AVCOL_TRC_UNSPECIFIED
                                                       ? first_frame->color_trc
                                                       : in_vstream->codecpar->color_trc;
    int graph_threads = job->threads > 0 ? job->threads : 2;

    vp->src_tb = src_tb;
    vp->pts_offset = 0;
    vp->pts_offset_set = false;
    vp->filter_failed = false;

    if (g_cached_vgraph.valid &&
        g_cached_vgraph.last_pushed_pts != AV_NOPTS_VALUE &&
        g_cached_vgraph.last_pushed_pts > (INT64_MAX / 4)) {
        cached_vgraph_invalidate();
    }

    int err = 0;
    bool graph_cache_hit =
        hw_frames_cacheable &&
        g_cached_vgraph.valid &&
        g_cached_vgraph.graph != NULL &&
        g_cached_vgraph.src_ctx != NULL &&
        g_cached_vgraph.sink_ctx != NULL &&
        g_cached_vgraph.hw_frames_data == hw_frames_data &&
        g_cached_vgraph.width == first_frame->width &&
        g_cached_vgraph.height == first_frame->height &&
        g_cached_vgraph.format == first_frame->format &&
        g_cached_vgraph.sw_format == src_sw_fmt &&
        g_cached_vgraph.color_space == color_space &&
        g_cached_vgraph.color_range == color_range &&
        g_cached_vgraph.color_primaries == color_primaries &&
        g_cached_vgraph.color_trc == color_trc &&
        g_cached_vgraph.tb_num == src_tb.num &&
        g_cached_vgraph.tb_den == src_tb.den &&
        g_cached_vgraph.sar_num == src_sar.num &&
        g_cached_vgraph.sar_den == src_sar.den &&
        g_cached_vgraph.fr_num == src_fr.num &&
        g_cached_vgraph.fr_den == src_fr.den &&
        g_cached_vgraph.use_vulkan_hdr == use_vulkan_hdr &&
        g_cached_vgraph.preserve_hdr == preserve_hdr &&
        g_cached_vgraph.threads == graph_threads &&
        strcmp(g_cached_vgraph.filter_descr, filter_descr) == 0;

    if (graph_cache_hit) {
        /* Reuse resident AVFilterGraph (zero parse/config/libplacebo pipeline creation). */
        vp->graph = g_cached_vgraph.graph;
        vp->src_ctx = g_cached_vgraph.src_ctx;
        vp->sink_ctx = g_cached_vgraph.sink_ctx;
        vp->owns_graph = false;
    } else {
        if (hw_frames_cacheable) {
            cached_vgraph_invalidate();
        }
        vp->owns_graph = true;

        vp->graph = avfilter_graph_alloc();
        if (!vp->graph) {
            set_job_error(res, "oom", false, "failed to allocate AVFilterGraph");
            return -1;
        }
        vp->graph->nb_threads = graph_threads;

        const AVFilter *buffersrc = avfilter_get_by_name("buffer");
        const AVFilter *buffersink = avfilter_get_by_name("buffersink");
        if (!buffersrc || !buffersink) {
            set_job_error(res, "filter_init_failed", true, "buffer/buffersink filters unavailable");
            video_enc_pipe_cleanup(vp);
            return -1;
        }

        vp->src_ctx = avfilter_graph_alloc_filter(vp->graph, buffersrc, "in");
        if (!vp->src_ctx) {
            set_job_error(res, "oom", false, "failed to alloc buffer filter");
            video_enc_pipe_cleanup(vp);
            return -1;
        }

        AVBufferSrcParameters *par = av_buffersrc_parameters_alloc();
        if (!par) {
            set_job_error(res, "oom", false, "failed to alloc AVBufferSrcParameters");
            video_enc_pipe_cleanup(vp);
            return -1;
        }
        par->format = first_frame->format;
        par->time_base = src_tb;
        par->width = first_frame->width;
        par->height = first_frame->height;
        par->sample_aspect_ratio = src_sar;
        par->frame_rate = src_fr;
#if LIBAVFILTER_VERSION_MAJOR >= 9
        par->color_space = color_space;
        par->color_range = color_range;
#endif
        /* Borrowed pointer: av_buffersrc_parameters_set creates its own av_buffer_ref. */
        par->hw_frames_ctx = first_frame->hw_frames_ctx;

        err = av_buffersrc_parameters_set(vp->src_ctx, par);
        av_free(par);
        if (err < 0) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "filter_init_failed", true, "buffersrc_parameters_set failed: %s", errbuf);
            video_enc_pipe_cleanup(vp);
            return -1;
        }
        err = avfilter_init_str(vp->src_ctx, NULL);
        if (err < 0) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "filter_init_failed", true, "buffersrc init failed: %s", errbuf);
            video_enc_pipe_cleanup(vp);
            return -1;
        }

        err = avfilter_graph_create_filter(&vp->sink_ctx, buffersink, "out", NULL, NULL, vp->graph);
        if (err < 0) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "filter_init_failed", true, "buffersink create failed: %s", errbuf);
            video_enc_pipe_cleanup(vp);
            return -1;
        }

        AVFilterInOut *outputs = avfilter_inout_alloc();
        AVFilterInOut *inputs = avfilter_inout_alloc();
        if (!outputs || !inputs) {
            avfilter_inout_free(&outputs);
            avfilter_inout_free(&inputs);
            set_job_error(res, "oom", false, "failed to alloc AVFilterInOut");
            video_enc_pipe_cleanup(vp);
            return -1;
        }
        outputs->name = av_strdup("in");
        outputs->filter_ctx = vp->src_ctx;
        outputs->pad_idx = 0;
        outputs->next = NULL;

        inputs->name = av_strdup("out");
        inputs->filter_ctx = vp->sink_ctx;
        inputs->pad_idx = 0;
        inputs->next = NULL;

        if (!outputs->name || !inputs->name) {
            avfilter_inout_free(&inputs);
            avfilter_inout_free(&outputs);
            set_job_error(res, "oom", false, "failed to duplicate filter pad names");
            video_enc_pipe_cleanup(vp);
            return -1;
        }

        err = avfilter_graph_parse_ptr(vp->graph, filter_descr, &inputs, &outputs, NULL);
        avfilter_inout_free(&inputs);
        avfilter_inout_free(&outputs);
        if (err < 0) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "filter_init_failed", true,
                          "filter graph '%s' parse failed: %s", filter_descr, errbuf);
            video_enc_pipe_cleanup(vp);
            return -1;
        }

        /* Attach persistent GPU device contexts per filter node (zero device re-open).
         * For Vulkan HDR graphs, hwmap and libplacebo bind directly to persistent
         * g_vulkan_ctx while hwupload binds to persistent VA-API/QSV g_hw_device_ctx. */
        for (unsigned int i = 0; i < vp->graph->nb_filters; i++) {
            AVFilterContext *fc = vp->graph->filters[i];
            const char *fname = (fc->filter && fc->filter->name) ? fc->filter->name : "";
            AVBufferRef *dev = g_hw_device_ctx;
            if (use_vulkan_hdr && g_vulkan_ctx &&
                (strcmp(fname, "hwmap") == 0 || strcmp(fname, "libplacebo") == 0)) {
                dev = g_vulkan_ctx;
            }
            if (dev) {
                av_buffer_unref(&fc->hw_device_ctx);
                fc->hw_device_ctx = av_buffer_ref(dev);
            }
        }

        err = avfilter_graph_config(vp->graph, NULL);
        if (err < 0) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "filter_init_failed", true,
                          "filter graph '%s' config failed: %s", filter_descr, errbuf);
            video_enc_pipe_cleanup(vp);
            return -1;
        }
    }

    /* Open video encoder reusing persistent g_hw_device_ctx & buffersink hw_frames_ctx. */
    const AVCodec *venc = avcodec_find_encoder_by_name(enc_name);
    if (!venc && strcmp(enc_name, "libsvtav1") == 0) {
        venc = avcodec_find_encoder_by_name("libaom-av1");
        enc_name = "libaom-av1";
    }
    if (!venc) {
        set_job_error(res, "unsupported", true, "video encoder '%s' not found", enc_name);
        video_enc_pipe_cleanup(vp);
        return -1;
    }

    vp->enc_ctx = avcodec_alloc_context3(venc);
    if (!vp->enc_ctx) {
        set_job_error(res, "oom", false, "failed to alloc video encoder context");
        video_enc_pipe_cleanup(vp);
        return -1;
    }

    vp->enc_ctx->width = av_buffersink_get_w(vp->sink_ctx);
    vp->enc_ctx->height = av_buffersink_get_h(vp->sink_ctx);
    vp->enc_ctx->pix_fmt = (enum AVPixelFormat)av_buffersink_get_format(vp->sink_ctx);
    vp->enc_ctx->sample_aspect_ratio = av_buffersink_get_sample_aspect_ratio(vp->sink_ctx);
    vp->enc_ctx->time_base = (AVRational){1, 90000};

    AVRational fr = av_buffersink_get_frame_rate(vp->sink_ctx);
    if (fr.num <= 0 || fr.den <= 0) {
        fr = av_guess_frame_rate(ifmt, in_vstream, NULL);
    }
    if (fr.num <= 0 || fr.den <= 0) {
        fr = (AVRational){30, 1};
    }
    vp->enc_ctx->framerate = fr;

    int64_t gop = av_rescale_q(vp->grid_ms, (AVRational){1, 1000}, av_inv_q(fr)) + 15;
    if (gop < 12) gop = 12;
    if (gop > 600) gop = 600;
    vp->enc_ctx->gop_size = (int)gop;

    int64_t bitrate = job->video_bitrate_bps > 0 ? job->video_bitrate_bps : 4000000;
    bool sw_crf_mode = !use_hw_encode &&
                       (strcmp(enc_name, "libx264") == 0 || strcmp(enc_name, "libx265") == 0);
    vp->enc_ctx->bit_rate = sw_crf_mode ? 0 : bitrate;
    vp->enc_ctx->rc_max_rate = bitrate;
    int64_t bufsize = bitrate * 2;
    vp->enc_ctx->rc_buffer_size = (bufsize > INT_MAX) ? INT_MAX : (int)bufsize;
    vp->enc_ctx->thread_count = job->threads > 0 ? job->threads : 2;
    vp->enc_ctx->flags |= AV_CODEC_FLAG_CLOSED_GOP;
    if (ofmt->oformat->flags & AVFMT_GLOBALHEADER) {
        vp->enc_ctx->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    }

    if (use_vulkan_hdr) {
        vp->enc_ctx->color_primaries = AVCOL_PRI_BT709;
        vp->enc_ctx->color_trc = AVCOL_TRC_BT709;
        vp->enc_ctx->colorspace = AVCOL_SPC_BT709;
        vp->enc_ctx->color_range = AVCOL_RANGE_MPEG;
    } else if (preserve_hdr) {
        vp->enc_ctx->color_primaries = AVCOL_PRI_BT2020;
        vp->enc_ctx->color_trc = is_hlg_source(job->source_hdr)
                                     ? AVCOL_TRC_ARIB_STD_B67
                                     : AVCOL_TRC_SMPTE2084;
        vp->enc_ctx->colorspace = AVCOL_SPC_BT2020_NCL;
        vp->enc_ctx->color_range = AVCOL_RANGE_MPEG;
    }

    AVBufferRef *sink_hw_frames = av_buffersink_get_hw_frames_ctx(vp->sink_ctx);
    if (sink_hw_frames) {
        vp->enc_ctx->hw_frames_ctx = av_buffer_ref(sink_hw_frames);
    }
    if (use_hw_encode && g_hw_device_ctx) {
        vp->enc_ctx->hw_device_ctx = av_buffer_ref(g_hw_device_ctx);
    }

    AVDictionary *vopts = NULL;
    if (!use_hw_encode) {
        if (strcmp(enc_name, "libx264") == 0) {
            av_dict_set(&vopts, "preset", "veryfast", 0);
            av_dict_set(&vopts, "crf", "21", 0);
            av_dict_set(&vopts, "sc_threshold", "0", 0);
            if (dst_depth == 8) {
                av_dict_set(&vopts, "profile", "high", 0);
            }
        } else if (strcmp(enc_name, "libx265") == 0) {
            av_dict_set(&vopts, "preset", "veryfast", 0);
            av_dict_set(&vopts, "crf", "21", 0);
            av_dict_set(&vopts, "forced-idr", "1", 0);
            av_dict_set(&vopts, "x265-params", "open-gop=0:scenecut=0:repeat-headers=1", 0);
            av_dict_set(&vopts, "profile", dst_depth == 10 ? "main10" : "main", 0);
        } else if (strcmp(enc_name, "libsvtav1") == 0) {
            av_dict_set(&vopts, "preset", "10", 0);
            av_dict_set(&vopts, "svtav1-params", "tune=0:enable-overlays=0", 0);
        } else if (strcmp(enc_name, "libaom-av1") == 0) {
            av_dict_set(&vopts, "usage", "realtime", 0);
            av_dict_set(&vopts, "cpu-used", "8", 0);
            av_dict_set(&vopts, "row-mt", "1", 0);
            av_dict_set(&vopts, "lag-in-frames", "0", 0);
        } else if (strcmp(enc_name, "libvpx-vp9") == 0) {
            av_dict_set(&vopts, "deadline", "realtime", 0);
            av_dict_set(&vopts, "cpu-used", "6", 0);
            av_dict_set(&vopts, "row-mt", "1", 0);
        }
    } else if (strcasecmp(job->encode_backend, "vaapi") == 0) {
        av_dict_set(&vopts, "idr_interval", "0", 0);
        if (strcasecmp(job->video_codec, "h264") == 0) {
            av_dict_set(&vopts, "profile", "high", 0);
        } else if (strcasecmp(job->video_codec, "hevc") == 0) {
            av_dict_set(&vopts, "profile", dst_depth == 10 ? "main10" : "main", 0);
        }
    } else if (strcasecmp(job->encode_backend, "nvenc") == 0 ||
               strcasecmp(job->encode_backend, "cuda") == 0) {
        av_dict_set(&vopts, "preset", "p4", 0);
        av_dict_set(&vopts, "forced-idr", "1", 0);
        av_dict_set(&vopts, "no-scenecut", "1", 0);
    } else if (strcasecmp(job->encode_backend, "qsv") == 0) {
        av_dict_set(&vopts, "idr_interval", "0", 0);
        av_dict_set(&vopts, "forced_idr", "1", 0);
    }

    err = avcodec_open2(vp->enc_ctx, venc, &vopts);
    av_dict_free(&vopts);
    if (err < 0) {
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "video_enc_open_failed", true,
                      "open video encoder '%s' failed: %s", enc_name, errbuf);
        video_enc_pipe_cleanup(vp);
        return -1;
    }

    if (!vp->out_stream) {
        vp->out_stream = avformat_new_stream(ofmt, NULL);
        if (!vp->out_stream) {
            set_job_error(res, "oom", false, "failed to create output video stream");
            video_enc_pipe_cleanup(vp);
            return -1;
        }
    }
    err = avcodec_parameters_from_context(vp->out_stream->codecpar, vp->enc_ctx);
    if (err < 0) {
        set_job_error(res, "video_enc_init_failed", true, "video parameters_from_context failed");
        video_enc_pipe_cleanup(vp);
        return -1;
    }
    vp->out_stream->time_base = vp->enc_ctx->time_base;

    if (strcasecmp(job->video_codec, "hevc") == 0 || strcasecmp(job->video_codec, "h265") == 0) {
        vp->out_stream->codecpar->codec_tag = MKTAG('h', 'v', 'c', '1');
    } else {
        vp->out_stream->codecpar->codec_tag = 0;
    }

    if (vp->owns_graph && hw_frames_cacheable) {
        g_cached_vgraph.graph = vp->graph;
        g_cached_vgraph.src_ctx = vp->src_ctx;
        g_cached_vgraph.sink_ctx = vp->sink_ctx;
        g_cached_vgraph.hw_frames_data = hw_frames_data;
        copy_cstr(g_cached_vgraph.filter_descr, sizeof(g_cached_vgraph.filter_descr), filter_descr);
        g_cached_vgraph.width = first_frame->width;
        g_cached_vgraph.height = first_frame->height;
        g_cached_vgraph.format = first_frame->format;
        g_cached_vgraph.sw_format = src_sw_fmt;
        g_cached_vgraph.color_space = color_space;
        g_cached_vgraph.color_range = color_range;
        g_cached_vgraph.color_primaries = color_primaries;
        g_cached_vgraph.color_trc = color_trc;
        g_cached_vgraph.tb_num = src_tb.num;
        g_cached_vgraph.tb_den = src_tb.den;
        g_cached_vgraph.sar_num = src_sar.num;
        g_cached_vgraph.sar_den = src_sar.den;
        g_cached_vgraph.fr_num = src_fr.num;
        g_cached_vgraph.fr_den = src_fr.den;
        g_cached_vgraph.use_vulkan_hdr = use_vulkan_hdr;
        g_cached_vgraph.preserve_hdr = preserve_hdr;
        g_cached_vgraph.threads = graph_threads;
        g_cached_vgraph.last_pushed_pts = AV_NOPTS_VALUE;
        g_cached_vgraph.valid = true;
        vp->owns_graph = false;
    }

    vp->initialized = true;
    return 0;
}

static int video_push_frame_to_graph(video_enc_pipe_t *vp, AVFrame *frame) {
    if (!vp->owns_graph && frame->pts != AV_NOPTS_VALUE) {
        if (!vp->pts_offset_set) {
            vp->pts_offset_set = true;
            if (g_cached_vgraph.valid &&
                g_cached_vgraph.last_pushed_pts != AV_NOPTS_VALUE &&
                frame->pts <= g_cached_vgraph.last_pushed_pts) {
                int64_t step = 1;
                if (vp->src_tb.num > 0 && vp->src_tb.den > 0) {
                    step = av_rescale_q(1, (AVRational){1, 1}, vp->src_tb);
                    if (step < 1) step = 1;
                }
                vp->pts_offset = (g_cached_vgraph.last_pushed_pts + step) - frame->pts;
            } else {
                vp->pts_offset = 0;
            }
        }
        frame->pts += vp->pts_offset;
        if (g_cached_vgraph.valid &&
            (g_cached_vgraph.last_pushed_pts == AV_NOPTS_VALUE ||
             frame->pts > g_cached_vgraph.last_pushed_pts)) {
            g_cached_vgraph.last_pushed_pts = frame->pts;
        }
    }
    int err = av_buffersrc_add_frame_flags(vp->src_ctx, frame,
                                           AV_BUFFERSRC_FLAG_KEEP_REF |
                                           AV_BUFFERSRC_FLAG_PUSH);
    if (err < 0) {
        vp->filter_failed = true;
    }
    return err;
}

static int video_drain_encoder(video_enc_pipe_t *vp, AVFormatContext *ofmt, AVPacket *enc_pkt) {
    for (;;) {
        if (is_canceled_or_shutdown()) {
            return AVERROR_EXIT;
        }
        int err = avcodec_receive_packet(vp->enc_ctx, enc_pkt);
        if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) {
            return 0;
        }
        if (err < 0) {
            return err;
        }
        av_packet_rescale_ts(enc_pkt, vp->enc_ctx->time_base, vp->out_stream->time_base);
        enc_pkt->stream_index = vp->out_stream->index;
        int64_t pkt_ts = (enc_pkt->dts != AV_NOPTS_VALUE) ? enc_pkt->dts : enc_pkt->pts;
        int64_t pkt_us = (pkt_ts != AV_NOPTS_VALUE)
                             ? av_rescale_q(pkt_ts, vp->out_stream->time_base, (AVRational){1, 1000000})
                             : AV_NOPTS_VALUE;
        if (vp->chunk_ms > 0 && vp->has_unflushed_video) {
            bool is_kf = (enc_pkt->flags & AV_PKT_FLAG_KEY) != 0;
            bool hit_chunk = (pkt_us != AV_NOPTS_VALUE &&
                              vp->next_chunk_flush_us != AV_NOPTS_VALUE &&
                              pkt_us >= vp->next_chunk_flush_us);
            if (is_kf || hit_chunk) {
                err = av_write_frame(ofmt, NULL);
                if (err < 0) {
                    av_packet_unref(enc_pkt);
                    return err;
                }
                if (ofmt->pb) {
                    avio_flush(ofmt->pb);
                }
                vp->has_unflushed_video = false;
                vp->next_chunk_flush_us = AV_NOPTS_VALUE;
            }
        }
        err = av_interleaved_write_frame(ofmt, enc_pkt);
        av_packet_unref(enc_pkt);
        if (err < 0) {
            return err;
        }
        if (vp->chunk_ms > 0) {
            vp->has_unflushed_video = true;
            if (vp->next_chunk_flush_us == AV_NOPTS_VALUE && pkt_us != AV_NOPTS_VALUE) {
                vp->next_chunk_flush_us = pkt_us + vp->chunk_ms * 1000;
            }
        }
    }
}

static int video_pull_and_encode(video_enc_pipe_t *vp, const job_start_t *job,
                                 AVFormatContext *ofmt, AVFrame *filt_frame,
                                 AVPacket *enc_pkt, int64_t target_start_us,
                                 bool *rel_origin_set, int64_t *rel_origin_us,
                                 bool *reached_end) {
    AVRational sink_tb = av_buffersink_get_time_base(vp->sink_ctx);
    for (;;) {
        if (is_canceled_or_shutdown()) {
            return AVERROR_EXIT;
        }
        int err = av_buffersink_get_frame(vp->sink_ctx, filt_frame);
        if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) {
            if (err == AVERROR_EOF && !vp->owns_graph) {
                vp->filter_failed = true;
            }
            return 0;
        }
        if (err < 0) {
            vp->filter_failed = true;
            return err;
        }

        if (vp->pts_offset != 0 && filt_frame->pts != AV_NOPTS_VALUE) {
            int64_t off_sink = (sink_tb.num == vp->src_tb.num && sink_tb.den == vp->src_tb.den)
                                   ? vp->pts_offset
                                   : av_rescale_q(vp->pts_offset, vp->src_tb, sink_tb);
            filt_frame->pts -= off_sink;
        }

        int64_t frame_us = 0;
        if (filt_frame->pts != AV_NOPTS_VALUE) {
            frame_us = av_rescale_q(filt_frame->pts, sink_tb, (AVRational){1, 1000000});
        } else {
            AVRational fr = vp->enc_ctx->framerate;
            int64_t step_us = (fr.num > 0 && fr.den > 0)
                                  ? av_rescale_q(1, av_inv_q(fr), (AVRational){1, 1000000})
                                  : 33333;
            frame_us = (*rel_origin_set ? *rel_origin_us : target_start_us) +
                       vp->encoded_frames * step_us;
        }

        if (!*rel_origin_set) {
            *rel_origin_set = true;
            *rel_origin_us = target_start_us;
            if (frame_us < *rel_origin_us) {
                *rel_origin_us = frame_us;
            }
        }

        int64_t rel_us = frame_us - *rel_origin_us;
        if (rel_us < 0) rel_us = 0;

        if (job->duration_ms > 0 && rel_us >= job->duration_ms * 1000) {
            *reached_end = true;
            av_frame_unref(filt_frame);
            return 0;
        }

        /* Enforce deterministic closed-GOP keyframes on every grid_duration_ms boundary. */
        if (rel_us >= vp->next_kf_rel_us) {
            filt_frame->pict_type = AV_PICTURE_TYPE_I;
#if LIBAVUTIL_VERSION_INT >= AV_VERSION_INT(58, 7, 100)
            filt_frame->flags |= AV_FRAME_FLAG_KEY;
#else
            filt_frame->key_frame = 1;
#endif
            int64_t grid_us = vp->grid_ms * 1000;
            vp->next_kf_rel_us = ((rel_us / grid_us) + 1) * grid_us;
        } else {
            filt_frame->pict_type = AV_PICTURE_TYPE_NONE;
#if LIBAVUTIL_VERSION_INT >= AV_VERSION_INT(58, 7, 100)
            filt_frame->flags &= ~AV_FRAME_FLAG_KEY;
#else
            filt_frame->key_frame = 0;
#endif
        }

        int64_t out_pts = av_rescale_q(rel_us + job->start_ms * 1000,
                                       (AVRational){1, 1000000},
                                       vp->enc_ctx->time_base);
        if (vp->last_enc_pts != AV_NOPTS_VALUE && out_pts <= vp->last_enc_pts) {
            out_pts = vp->last_enc_pts + 1;
        }
        vp->last_enc_pts = out_pts;
        filt_frame->pts = out_pts;

        err = avcodec_send_frame(vp->enc_ctx, filt_frame);
        av_frame_unref(filt_frame);
        if (err < 0) {
            return err;
        }
        vp->encoded_frames++;

        err = video_drain_encoder(vp, ofmt, enc_pkt);
        if (err < 0) {
            return err;
        }
    }
}

static void run_window_cmaf(const job_start_t *job, job_result_t *res) {
    /* Graceful fallback checks for complex paths better handled by CLI FFmpeg. */
    bool preserve_hdr = should_preserve_hdr(job);
    bool allow_vk_hdr = can_run_vulkan_hdr(job);
    if (is_hdr_source(job->source_hdr) && !preserve_hdr && !allow_vk_hdr) {
        set_job_error(res, "unsupported", true,
                      "HDR source '%s' requires Vulkan libplacebo or CLI tone-mapping fallback",
                      job->source_hdr);
        return;
    }
    if (job->source_interlaced) {
        set_job_error(res, "unsupported", true,
                      "interlaced source requires deinterlace pipeline; fallback to CLI");
        return;
    }
    if ((strcasecmp(job->filter_backend, "vulkan") == 0 && !allow_vk_hdr) ||
        has_unsupported_filter_graph(job->filter_graph, allow_vk_hdr)) {
        set_job_error(res, "unsupported", true,
                      "custom/vulkan filter graph requires CLI FFmpeg fallback");
        return;
    }

    const char *vcodec = job->video_codec[0] ? job->video_codec : "h264";
    bool use_hw_encode = is_hw_backend_name(job->encode_backend);
    if (use_hw_encode) {
        enum AVHWDeviceType want = parse_hw_backend_type(job->encode_backend);
        if (!g_hw_device_ctx || want != g_hw_device_type) {
            set_job_error(res, "unsupported", true,
                          "requested encode_backend '%s' unavailable on warm helper (active '%s')",
                          job->encode_backend, g_hw_backend);
            return;
        }
    }
    bool want_hw_decode = is_hw_backend_name(job->decode_backend);
    enum AVHWDeviceType dec_hw_type = parse_hw_backend_type(job->decode_backend);
    if (want_hw_decode && (!g_hw_device_ctx || dec_hw_type != g_hw_device_type)) {
        set_job_error(res, "unsupported", true,
                      "requested decode_backend '%s' unavailable on warm helper (active '%s')",
                      job->decode_backend, g_hw_backend);
        return;
    }

    const char *enc_name = resolve_video_encoder_name(vcodec, job->encode_backend);
    if (!enc_name) {
        set_job_error(res, "unsupported", true,
                      "unsupported video_codec '%s' for backend '%s'",
                      vcodec, job->encode_backend);
        return;
    }
    if (!avcodec_find_encoder_by_name(enc_name) &&
        !(strcmp(enc_name, "libsvtav1") == 0 && avcodec_find_encoder_by_name("libaom-av1"))) {
        set_job_error(res, "unsupported", true,
                      "video encoder '%s' not compiled into libavcodec", enc_name);
        return;
    }

    AVFormatContext    *ifmt = NULL;
    AVIOContext        *in_pb = NULL;
    AVFormatContext    *ofmt = NULL;
    AVIOContext        *out_pb = NULL;
    output_avio_state_t io_state = {false};
    AVCodecContext     *vdec_ctx = NULL;
    hw_decode_opaque_t  hw_dec_op = {AV_PIX_FMT_NONE};
    video_enc_pipe_t    vp;
    memset(&vp, 0, sizeof(vp));
    audio_pipe_t        ap;
    memset(&ap, 0, sizeof(ap));

    AVPacket           *pkt = NULL;
    AVPacket           *venc_pkt = NULL;
    AVFrame            *vdec_frame = NULL;
    AVFrame            *vfilt_frame = NULL;
    bool                header_written = false;

    if (open_job_input(job, &ifmt, &in_pb, res) != 0) {
        goto cleanup;
    }
    if (open_cmaf_output(&ofmt, &out_pb, &io_state, res) != 0) {
        goto cleanup;
    }

    int vidx = job->has_video_stream_index
                   ? job->video_stream_index
                   : av_find_best_stream(ifmt, AVMEDIA_TYPE_VIDEO, -1, -1, NULL, 0);
    if (vidx < 0 || (unsigned int)vidx >= ifmt->nb_streams ||
        ifmt->streams[vidx]->codecpar->codec_type != AVMEDIA_TYPE_VIDEO) {
        set_job_error(res, "invalid_stream", true,
                      "video_stream_index %d is not a valid video stream", vidx);
        goto cleanup;
    }
    AVStream *in_vstream = ifmt->streams[vidx];

    /* Open video decoder (reusing persistent g_hw_device_ctx when HW decode requested). */
    const AVCodec *vdec = avcodec_find_decoder(in_vstream->codecpar->codec_id);
    if (!vdec) {
        set_job_error(res, "unsupported", true,
                      "video decoder not found for codec_id %d",
                      (int)in_vstream->codecpar->codec_id);
        goto cleanup;
    }
    vdec_ctx = avcodec_alloc_context3(vdec);
    if (!vdec_ctx) {
        set_job_error(res, "oom", false, "failed to alloc video decoder context");
        goto cleanup;
    }
    int err = avcodec_parameters_to_context(vdec_ctx, in_vstream->codecpar);
    if (err < 0) {
        set_job_error(res, "video_dec_init_failed", true, "video parameters_to_context failed");
        goto cleanup;
    }
    vdec_ctx->thread_count = job->threads > 0 ? job->threads : 2;

    if (want_hw_decode && g_hw_device_ctx) {
        for (int i = 0;; i++) {
            const AVCodecHWConfig *cfg = avcodec_get_hw_config(vdec, i);
            if (!cfg) break;
            if ((cfg->methods & AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX) &&
                cfg->device_type == dec_hw_type) {
                hw_dec_op.hw_pix_fmt = cfg->pix_fmt;
                break;
            }
        }
        if (hw_dec_op.hw_pix_fmt != AV_PIX_FMT_NONE) {
            vdec_ctx->hw_device_ctx = av_buffer_ref(g_hw_device_ctx);
            vdec_ctx->opaque = &hw_dec_op;
            vdec_ctx->get_format = hw_get_format;
            vdec_ctx->extra_hw_frames = 16;
        }
    }

    err = avcodec_open2(vdec_ctx, vdec, NULL);
    if (err < 0) {
        char errbuf[128];
        format_av_err(err, errbuf, sizeof(errbuf));
        set_job_error(res, "video_dec_open_failed", true,
                      "open video decoder failed: %s", errbuf);
        goto cleanup;
    }

    /* Reserve stream 0 for video before adding optional audio track (stream 1). */
    vp.out_stream = avformat_new_stream(ofmt, NULL);
    if (!vp.out_stream) {
        set_job_error(res, "oom", false, "failed to allocate output video stream");
        goto cleanup;
    }

    /* Optional audio track in window_cmaf (enabled only if audio_codec && audio_stream_index >= 0). */
    if (job->audio_codec[0] != '\0' && job->audio_stream_index >= 0) {
        if (audio_pipe_init(&ap, job, ifmt, ofmt, false, res) != 0) {
            goto cleanup;
        }
    }

    bool is_range = (strcmp(job->input_mode, "range_url") == 0);
    int64_t base_us = (ifmt->start_time != AV_NOPTS_VALUE) ? ifmt->start_time : 0;
    bool trim_enabled = false;
    int64_t target_start_us = base_us;

    if (is_range && job->start_ms > 0) {
        int64_t seek_ms = job->start_ms;
        if (job->pre_roll_ms > 0) {
            seek_ms = (job->pre_roll_ms < job->start_ms) ? (job->start_ms - job->pre_roll_ms) : 0;
        }
        if (seek_ms > 0) {
            (void)av_seek_frame(ifmt, -1, base_us + seek_ms * 1000, AVSEEK_FLAG_BACKWARD);
        }
        trim_enabled = true;
        target_start_us = base_us + job->start_ms * 1000;
    } else if (!is_range && job->pre_roll_ms > 0) {
        trim_enabled = true;
        target_start_us = base_us + job->pre_roll_ms * 1000;
    }

    pkt = av_packet_alloc();
    venc_pkt = av_packet_alloc();
    vdec_frame = av_frame_alloc();
    vfilt_frame = av_frame_alloc();
    if (!pkt || !venc_pkt || !vdec_frame || !vfilt_frame) {
        set_job_error(res, "oom", false, "failed to allocate video packet/frame buffers");
        goto cleanup;
    }

    bool first_ts_seen = (ifmt->start_time != AV_NOPTS_VALUE);
    bool rel_origin_set = trim_enabled;
    int64_t rel_origin_us = target_start_us;
    bool video_reached_end = false;

    while (!video_reached_end) {
        if (is_canceled_or_shutdown()) {
            res->canceled = true;
            goto cleanup;
        }
        err = av_read_frame(ifmt, pkt);
        if (err == AVERROR_EOF) {
            break;
        }
        if (err < 0) {
            if (is_canceled_or_shutdown()) {
                res->canceled = true;
            } else {
                char errbuf[128];
                format_av_err(err, errbuf, sizeof(errbuf));
                set_job_error(res, "read_failed", false, "av_read_frame failed: %s", errbuf);
            }
            goto cleanup;
        }

        if (pkt->stream_index == vidx) {
            if (!first_ts_seen) {
                int64_t pkt_ts = (pkt->pts != AV_NOPTS_VALUE) ? pkt->pts : pkt->dts;
                if (pkt_ts != AV_NOPTS_VALUE) {
                    first_ts_seen = true;
                    base_us = av_rescale_q(pkt_ts, in_vstream->time_base, (AVRational){1, 1000000});
                    target_start_us = (!is_range && job->pre_roll_ms > 0)
                                          ? (base_us + job->pre_roll_ms * 1000)
                                          : base_us;
                    rel_origin_us = target_start_us;
                }
            }
            err = avcodec_send_packet(vdec_ctx, pkt);
            av_packet_unref(pkt);
            if (err < 0 && err != AVERROR(EAGAIN)) {
                char errbuf[128];
                format_av_err(err, errbuf, sizeof(errbuf));
                set_job_error(res, "video_decode_failed", true,
                              "avcodec_send_packet failed: %s", errbuf);
                goto cleanup;
            }

            for (;;) {
                if (is_canceled_or_shutdown()) {
                    res->canceled = true;
                    goto cleanup;
                }
                err = avcodec_receive_frame(vdec_ctx, vdec_frame);
                if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) {
                    break;
                }
                if (err < 0) {
                    char errbuf[128];
                    format_av_err(err, errbuf, sizeof(errbuf));
                    set_job_error(res, "video_decode_failed", true,
                                  "avcodec_receive_frame failed: %s", errbuf);
                    goto cleanup;
                }

                int64_t fts = vdec_frame->best_effort_timestamp;
                if (fts == AV_NOPTS_VALUE) fts = vdec_frame->pts;
                vdec_frame->pts = fts;

                if (trim_enabled && fts != AV_NOPTS_VALUE) {
                    int64_t frame_us = av_rescale_q(fts, in_vstream->time_base,
                                                    (AVRational){1, 1000000});
                    if (frame_us < target_start_us) {
                        av_frame_unref(vdec_frame);
                        continue;
                    }
                }

                if (!vp.initialized) {
                    if (video_enc_pipe_init(&vp, job, ifmt, in_vstream, ofmt, vdec_frame,
                                            enc_name, use_hw_encode, res) != 0) {
                        av_frame_unref(vdec_frame);
                        goto cleanup;
                    }
                    err = write_window_cmaf_header(ofmt, vp.chunk_ms);
                    if (err < 0) {
                        av_frame_unref(vdec_frame);
                        if (is_canceled_or_shutdown()) {
                            res->canceled = true;
                        } else {
                            char errbuf[128];
                            format_av_err(err, errbuf, sizeof(errbuf));
                            set_job_error(res, "mux_header_failed", true,
                                          "avformat_write_header failed: %s", errbuf);
                        }
                        goto cleanup;
                    }
                    header_written = true;
                    if (ap.enabled) {
                        err = audio_pipe_flush_pending(&ap, ofmt);
                        if (err < 0) {
                            av_frame_unref(vdec_frame);
                            if (is_canceled_or_shutdown()) {
                                res->canceled = true;
                            } else {
                                set_job_error(res, "mux_write_failed", false,
                                              "failed flushing pending audio packets");
                            }
                            goto cleanup;
                        }
                    }
                }

                err = video_push_frame_to_graph(&vp, vdec_frame);
                av_frame_unref(vdec_frame);
                if (err < 0) {
                    char errbuf[128];
                    format_av_err(err, errbuf, sizeof(errbuf));
                    set_job_error(res, "filter_failed", true,
                                  "buffersrc_add_frame failed: %s", errbuf);
                    goto cleanup;
                }

                err = video_pull_and_encode(&vp, job, ofmt, vfilt_frame, venc_pkt,
                                            target_start_us, &rel_origin_set,
                                            &rel_origin_us, &video_reached_end);
                if (err < 0) {
                    if (is_canceled_or_shutdown()) {
                        res->canceled = true;
                    } else {
                        char errbuf[128];
                        format_av_err(err, errbuf, sizeof(errbuf));
                        set_job_error(res, "video_encode_failed", false,
                                      "video encode failed: %s", errbuf);
                    }
                    goto cleanup;
                }
                if (video_reached_end) {
                    break;
                }
            }
        } else if (ap.enabled && pkt->stream_index == ap.in_stream_idx) {
            if (!first_ts_seen) {
                int64_t pkt_ts = (pkt->pts != AV_NOPTS_VALUE) ? pkt->pts : pkt->dts;
                if (pkt_ts != AV_NOPTS_VALUE) {
                    first_ts_seen = true;
                    base_us = av_rescale_q(pkt_ts, ap.in_stream->time_base, (AVRational){1, 1000000});
                    target_start_us = (!is_range && job->pre_roll_ms > 0)
                                          ? (base_us + job->pre_roll_ms * 1000)
                                          : base_us;
                    rel_origin_us = target_start_us;
                }
            }
            err = audio_pipe_process_packet(&ap, pkt, ofmt, header_written,
                                            trim_enabled, target_start_us,
                                            job->start_ms, job->duration_ms);
            av_packet_unref(pkt);
            if (err < 0) {
                if (is_canceled_or_shutdown()) {
                    res->canceled = true;
                } else {
                    char errbuf[128];
                    format_av_err(err, errbuf, sizeof(errbuf));
                    set_job_error(res, "audio_encode_failed", false,
                                  "window audio encode failed: %s", errbuf);
                }
                goto cleanup;
            }
        } else {
            av_packet_unref(pkt);
        }
    }

    if (is_canceled_or_shutdown()) {
        res->canceled = true;
        goto cleanup;
    }

    /* Flush video decoder -> filter graph -> encoder */
    if (!video_reached_end) {
        (void)avcodec_send_packet(vdec_ctx, NULL);
        for (;;) {
            if (is_canceled_or_shutdown()) {
                res->canceled = true;
                goto cleanup;
            }
            err = avcodec_receive_frame(vdec_ctx, vdec_frame);
            if (err == AVERROR(EAGAIN) || err == AVERROR_EOF) break;
            if (err < 0) break;

            int64_t fts = vdec_frame->best_effort_timestamp;
            if (fts == AV_NOPTS_VALUE) fts = vdec_frame->pts;
            vdec_frame->pts = fts;

            if (trim_enabled && fts != AV_NOPTS_VALUE) {
                int64_t frame_us = av_rescale_q(fts, in_vstream->time_base,
                                                (AVRational){1, 1000000});
                if (frame_us < target_start_us) {
                    av_frame_unref(vdec_frame);
                    continue;
                }
            }
            if (!vp.initialized) {
                if (video_enc_pipe_init(&vp, job, ifmt, in_vstream, ofmt, vdec_frame,
                                        enc_name, use_hw_encode, res) != 0) {
                    av_frame_unref(vdec_frame);
                    goto cleanup;
                }
                err = write_window_cmaf_header(ofmt, vp.chunk_ms);
                if (err < 0) {
                    av_frame_unref(vdec_frame);
                    set_job_error(res, "mux_header_failed", true, "avformat_write_header failed");
                    goto cleanup;
                }
                header_written = true;
                if (ap.enabled) {
                    (void)audio_pipe_flush_pending(&ap, ofmt);
                }
            }
            err = video_push_frame_to_graph(&vp, vdec_frame);
            av_frame_unref(vdec_frame);
            if (err < 0) break;
            err = video_pull_and_encode(&vp, job, ofmt, vfilt_frame, venc_pkt,
                                        target_start_us, &rel_origin_set,
                                        &rel_origin_us, &video_reached_end);
            if (err < 0 || video_reached_end) break;
        }
    }

    if (vp.initialized && !is_canceled_or_shutdown()) {
        if (!video_reached_end) {
            if (vp.owns_graph) {
                int flush_rc = av_buffersrc_add_frame_flags(vp.src_ctx, NULL, 0);
                (void)flush_rc;
            }
            int pull_rc = video_pull_and_encode(&vp, job, ofmt, vfilt_frame, venc_pkt,
                                                target_start_us, &rel_origin_set,
                                                &rel_origin_us, &video_reached_end);
            if (pull_rc < 0 && !is_canceled_or_shutdown()) {
                vp.filter_failed = true;
            }
        }
        (void)avcodec_send_frame(vp.enc_ctx, NULL);
        err = video_drain_encoder(&vp, ofmt, venc_pkt);
        if (err < 0 && !is_canceled_or_shutdown()) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "video_flush_failed", false, "video flush failed: %s", errbuf);
            goto cleanup;
        }
    }

    if (header_written && ap.enabled && !is_canceled_or_shutdown()) {
        err = audio_pipe_flush(&ap, ofmt, true, trim_enabled, target_start_us);
        if (err < 0 && !is_canceled_or_shutdown()) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "audio_flush_failed", false, "audio flush failed: %s", errbuf);
            goto cleanup;
        }
    }

    if (header_written && !is_canceled_or_shutdown()) {
        err = av_write_trailer(ofmt);
        if (err < 0 && !is_canceled_or_shutdown()) {
            char errbuf[128];
            format_av_err(err, errbuf, sizeof(errbuf));
            set_job_error(res, "mux_trailer_failed", false, "av_write_trailer failed: %s", errbuf);
            goto cleanup;
        }
        if (ofmt->pb) {
            avio_flush(ofmt->pb);
        }
    }

    res->frames = vp.encoded_frames;
    if (is_canceled_or_shutdown()) {
        res->canceled = true;
    } else if (io_state.write_failed) {
        set_job_error(res, "output_write_failed", false, "stdout pipe write failed");
    } else if (!header_written) {
        set_job_error(res, "no_frames", true, "no video frames produced in requested window");
    } else {
        res->ok = true;
    }

cleanup:
    av_frame_free(&vfilt_frame);
    av_frame_free(&vdec_frame);
    av_packet_free(&venc_pkt);
    av_packet_free(&pkt);
    video_enc_pipe_cleanup(&vp);
    audio_pipe_cleanup(&ap);
    avcodec_free_context(&vdec_ctx);
    if (ofmt) {
        avformat_free_context(ofmt);
    }
    if (out_pb) {
        av_freep(&out_pb->buffer);
        avio_context_free(&out_pb);
    }
    if (ifmt) {
        avformat_close_input(&ifmt);
    }
    if (in_pb) {
        av_freep(&in_pb->buffer);
        avio_context_free(&in_pb);
    }
}

/* -------------------------------------------------------------------------- */
/* Job dispatcher                                                             */
/* -------------------------------------------------------------------------- */

static void execute_job(const uint8_t *payload, uint32_t payload_len) {
    int64_t t0 = monotonic_ms();
    job_start_t job;
    job_result_t res;
    memset(&res, 0, sizeof(res));

    if (parse_job_start_payload(payload, payload_len, &job) != 0) {
        input_queue_discard(&g_input_q);
        (void)emit_job_error("", "invalid_request", "malformed JobStart JSON payload", false);
        return;
    }

    if (is_canceled_or_shutdown()) {
        input_queue_discard(&g_input_q);
        (void)emit_job_done(job.job_id, true, monotonic_ms() - t0, 0);
        return;
    }

    if (strcmp(job.mode, "audio_cmaf") == 0) {
        run_audio_cmaf(&job, &res);
    } else if (strcmp(job.mode, "window_cmaf") == 0) {
        run_window_cmaf(&job, &res);
    } else {
        set_job_error(&res, "unsupported", true, "unsupported mode '%s'", job.mode);
    }

    /* Drop any trailing input chunks before emitting terminal response. */
    input_queue_discard(&g_input_q);

    int64_t elapsed = monotonic_ms() - t0;
    if (res.canceled || atomic_load(&g_cancel) != 0) {
        (void)emit_job_done(job.job_id, true, elapsed, res.frames);
    } else if (res.ok) {
        (void)emit_job_done(job.job_id, false, elapsed, res.frames);
    } else {
        const char *code = res.code[0] ? res.code : "transcode_failed";
        const char *msg = res.message[0] ? res.message : "job failed";
        (void)emit_job_error(job.job_id, code, msg, res.fallback_ok);
    }
}

/* -------------------------------------------------------------------------- */
/* Persistent background stdin reader thread                                  */
/* -------------------------------------------------------------------------- */

typedef struct input_stash_node {
    uint8_t                 *data;
    size_t                   len;
    size_t                   off;
    struct input_stash_node *next;
} input_stash_node_t;

typedef struct {
    input_stash_node_t *head;
    input_stash_node_t *tail;
    size_t              bytes;
    bool                pending_eof;
} input_stash_t;

static void input_stash_clear(input_stash_t *st) {
    input_stash_node_t *cur = st->head;
    while (cur) {
        input_stash_node_t *next = cur->next;
        free(cur->data);
        free(cur);
        cur = next;
    }
    st->head = NULL;
    st->tail = NULL;
    st->bytes = 0;
    st->pending_eof = false;
}

/* Takes ownership of heap-allocated data[0..len), retaining bytes from off. */
static void input_stash_append(input_stash_t *st, uint8_t *data, size_t len, size_t off) {
    if (!data || off >= len) {
        free(data);
        return;
    }
    input_stash_node_t *node = (input_stash_node_t *)malloc(sizeof(*node));
    if (!node) {
        free(data);
        return;
    }
    node->data = data;
    node->len = len;
    node->off = off;
    node->next = NULL;
    if (st->tail) {
        st->tail->next = node;
    } else {
        st->head = node;
    }
    st->tail = node;
    st->bytes += (len - off);
}

/* Drains stashed input chunks into q without blocking. Returns true once the
 * stash is empty or discarded due to job cancellation/shutdown. */
static bool input_stash_flush(input_stash_t *st, input_queue_t *q) {
    while (st->head) {
        input_stash_node_t *node = st->head;
        bool aborted = false;
        size_t rem = node->len - node->off;
        size_t pushed = input_queue_push_nonblock(q, node->data + node->off, rem, &aborted);
        if (aborted) {
            input_stash_clear(st);
            return true;
        }
        node->off += pushed;
        st->bytes -= pushed;
        if (node->off < node->len) {
            return false;
        }
        st->head = node->next;
        if (!st->head) {
            st->tail = NULL;
        }
        free(node->data);
        free(node);
    }
    if (st->pending_eof) {
        st->pending_eof = false;
        input_queue_set_eof(q);
    }
    return true;
}

static void trigger_reader_shutdown(void) {
    atomic_store(&g_shutdown, 1);
    atomic_store(&g_cancel, 1);
    input_queue_discard(&g_input_q);
    pthread_mutex_lock(&g_state_mu);
    pthread_cond_broadcast(&g_job_ready_cond);
    pthread_cond_broadcast(&g_job_done_cond);
    pthread_mutex_unlock(&g_state_mu);
}

static void *stdin_reader_main(void *arg) {
    (void)arg;
    input_stash_t stash;
    memset(&stash, 0, sizeof(stash));

    for (;;) {
        /* Drain any stashed input into g_input_q without blocking stdin
         * control frames (MSG_JOB_CANCEL, MSG_SHUTDOWN, MSG_PING) or EOF. */
        while (!input_stash_flush(&stash, &g_input_q)) {
            struct pollfd pfd;
            pfd.fd = STDIN_FILENO;
            pfd.events = (stash.bytes < INPUT_STASH_CAP) ? POLLIN : 0;
            pfd.revents = 0;

            int prc = poll(&pfd, 1, 0);
            if (prc > 0) {
                if (pfd.revents & POLLIN) {
                    break;
                }
                if (pfd.revents & (POLLHUP | POLLERR | POLLNVAL)) {
                    input_stash_clear(&stash);
                    trigger_reader_shutdown();
                    return NULL;
                }
            }
            (void)input_queue_wait_space_ms(&g_input_q, 10);
        }

        uint8_t msg_type = 0;
        uint8_t *payload = NULL;
        uint32_t payload_len = 0;

        int rc = read_frame(&msg_type, &payload, &payload_len);
        if (rc <= 0) {
            /* Stdin EOF or fatal framing error: trigger clean shutdown. */
            input_stash_clear(&stash);
            trigger_reader_shutdown();
            break;
        }

        switch (msg_type) {
        case MSG_PING:
            (void)write_frame(MSG_PONG, payload, payload_len);
            free(payload);
            break;

        case MSG_INPUT_CHUNK:
            if (payload && payload_len > 0) {
                if (stash.head) {
                    input_stash_append(&stash, payload, payload_len, 0);
                    payload = NULL;
                } else {
                    bool aborted = false;
                    size_t pushed = input_queue_push_nonblock(&g_input_q, payload, payload_len, &aborted);
                    if (!aborted && pushed < payload_len) {
                        input_stash_append(&stash, payload, payload_len, pushed);
                        payload = NULL;
                    }
                }
            }
            free(payload);
            break;

        case MSG_INPUT_EOF:
            if (stash.head) {
                stash.pending_eof = true;
            } else {
                input_queue_set_eof(&g_input_q);
            }
            free(payload);
            break;

        case MSG_JOB_CANCEL:
            input_stash_clear(&stash);
            pthread_mutex_lock(&g_state_mu);
            if (g_job_running || g_has_pending) {
                atomic_store(&g_cancel, 1);
                input_queue_discard(&g_input_q);
            }
            pthread_mutex_unlock(&g_state_mu);
            free(payload);
            break;

        case MSG_JOB_START:
            input_stash_clear(&stash);
            pthread_mutex_lock(&g_state_mu);
            while ((g_job_running || g_has_pending) && atomic_load(&g_shutdown) == 0) {
                pthread_cond_wait(&g_job_done_cond, &g_state_mu);
            }
            if (atomic_load(&g_shutdown) != 0) {
                pthread_mutex_unlock(&g_state_mu);
                free(payload);
                return NULL;
            }
            atomic_store(&g_cancel, 0);
            input_queue_reset(&g_input_q);
            g_pending_buf = payload;
            g_pending_len = payload_len;
            g_has_pending = true;
            pthread_cond_signal(&g_job_ready_cond);
            pthread_mutex_unlock(&g_state_mu);
            break;

        case MSG_SHUTDOWN:
            free(payload);
            input_stash_clear(&stash);
            trigger_reader_shutdown();
            return NULL;

        default:
            fprintf(stderr, "goby-gpu-helper: ignoring unexpected msg type 0x%02x\n", msg_type);
            free(payload);
            break;
        }
    }
    input_stash_clear(&stash);
    return NULL;
}

/* -------------------------------------------------------------------------- */
/* Entry point                                                                */
/* -------------------------------------------------------------------------- */

int main(void) {
    signal(SIGPIPE, SIG_IGN);
    av_log_set_level(AV_LOG_WARNING);

    if (input_queue_init(&g_input_q, INPUT_QUEUE_CAP) != 0) {
        fprintf(stderr, "goby-gpu-helper: failed to initialize input queue\n");
        return 1;
    }

    /* Phase 1: Wait synchronously for MsgHello (answering MsgPing if sent early). */
    bool hello_received = false;
    while (!hello_received) {
        uint8_t msg_type = 0;
        uint8_t *payload = NULL;
        uint32_t payload_len = 0;

        int rc = read_frame(&msg_type, &payload, &payload_len);
        if (rc <= 0) {
            input_queue_destroy(&g_input_q);
            return 0;
        }
        if (msg_type == MSG_PING) {
            (void)write_frame(MSG_PONG, payload, payload_len);
            free(payload);
            continue;
        }
        if (msg_type == MSG_SHUTDOWN) {
            free(payload);
            input_queue_destroy(&g_input_q);
            return 0;
        }
        if (msg_type == MSG_HELLO) {
            hello_payload_t hello;
            if (parse_hello_payload(payload, payload_len, &hello) != 0) {
                fprintf(stderr, "goby-gpu-helper: malformed MsgHello JSON\n");
                free(payload);
                input_queue_destroy(&g_input_q);
                return 1;
            }
            free(payload);
            init_persistent_hw(&hello);
            if (emit_ready() != 0) {
                release_persistent_caches();
                av_buffer_unref(&g_vulkan_ctx);
                av_buffer_unref(&g_hw_device_ctx);
                input_queue_destroy(&g_input_q);
                return 1;
            }
            hello_received = true;
            break;
        }
        fprintf(stderr, "goby-gpu-helper: ignoring pre-hello msg type 0x%02x\n", msg_type);
        free(payload);
    }

    /* Phase 2: Spawn persistent stdin reader thread and run resident job loop. */
    pthread_t reader_tid;
    if (pthread_create(&reader_tid, NULL, stdin_reader_main, NULL) != 0) {
        fprintf(stderr, "goby-gpu-helper: failed to start stdin reader thread\n");
        release_persistent_caches();
        av_buffer_unref(&g_vulkan_ctx);
        av_buffer_unref(&g_hw_device_ctx);
        input_queue_destroy(&g_input_q);
        return 1;
    }

    for (;;) {
        pthread_mutex_lock(&g_state_mu);
        while (!g_has_pending && atomic_load(&g_shutdown) == 0) {
            pthread_cond_wait(&g_job_ready_cond, &g_state_mu);
        }
        if (!g_has_pending && atomic_load(&g_shutdown) != 0) {
            pthread_mutex_unlock(&g_state_mu);
            break;
        }
        uint8_t *job_payload = g_pending_buf;
        uint32_t job_payload_len = g_pending_len;
        g_pending_buf = NULL;
        g_pending_len = 0;
        g_has_pending = false;
        g_job_running = true;
        pthread_mutex_unlock(&g_state_mu);

        execute_job(job_payload, job_payload_len);
        free(job_payload);

        pthread_mutex_lock(&g_state_mu);
        g_job_running = false;
        pthread_cond_broadcast(&g_job_done_cond);
        pthread_mutex_unlock(&g_state_mu);
    }

    pthread_join(reader_tid, NULL);

    release_persistent_caches();
    av_buffer_unref(&g_vulkan_ctx);
    av_buffer_unref(&g_hw_device_ctx);
    input_queue_destroy(&g_input_q);
    return 0;
}
