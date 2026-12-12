#define _GNU_SOURCE

#include "ffi_shims.h"

#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <unistd.h>

#include <libavfilter/avfilter.h>
#include <libavformat/avformat.h>
#include <libavutil/avutil.h>
#include <libavutil/error.h>
#include <libavutil/version.h>

void goby_ignore_sigpipe(void) {
    signal(SIGPIPE, SIG_IGN);
}

int goby_averror_eagain(void)  { return AVERROR(EAGAIN); }
int goby_averror_enomem(void)  { return AVERROR(ENOMEM); }
int goby_averror_epipe(void)   { return AVERROR(EPIPE); }
int goby_averror_eof(void)     { return AVERROR_EOF; }
int goby_averror_exit(void)    { return AVERROR_EXIT; }
int goby_averror_unknown(void) { return AVERROR_UNKNOWN; }
int64_t goby_av_nopts_value(void) { return AV_NOPTS_VALUE; }
uint32_t goby_mktag_hvc1(void) { return MKTAG('h', 'v', 'c', '1'); }

AVIOContext *goby_avio_alloc_write_ctx(uint8_t *buf, int buf_size, void *opaque,
                                       int (*write_cb)(void *, const uint8_t *, int)) {
#if LIBAVFORMAT_VERSION_MAJOR >= 61
    return avio_alloc_context(buf, buf_size, 1, opaque, NULL, write_cb, NULL);
#else
    return avio_alloc_context(buf, buf_size, 1, opaque, NULL,
                              (int (*)(void *, uint8_t *, int))write_cb, NULL);
#endif
}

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

void goby_buffersrc_set_color(AVBufferSrcParameters *par,
                              enum AVColorSpace cs,
                              enum AVColorRange cr) {
#if LIBAVFILTER_VERSION_MAJOR >= 9
    par->color_space = cs;
    par->color_range = cr;
#else
    (void)par;
    (void)cs;
    (void)cr;
#endif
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

int goby_recv_ctrl_header(int sock, uint8_t hdr[4], int *out_fds, int max_fds, int *out_nfds) {
    if (!hdr || !out_nfds) {
        errno = EINVAL;
        return -1;
    }
    *out_nfds = 0;
    if (max_fds < 0 || (max_fds > 0 && !out_fds)) {
        errno = EINVAL;
        return -1;
    }

    int received_fds[2];
    int nfds = 0;

    union {
        struct cmsghdr hdr;
        unsigned char buf[CMSG_SPACE(sizeof(int) * 2)];
    } cmsg_buf;
    memset(&cmsg_buf, 0, sizeof(cmsg_buf));

    struct iovec iov;
    iov.iov_base = hdr;
    iov.iov_len = 4;

    struct msghdr msg;
    memset(&msg, 0, sizeof(msg));
    msg.msg_iov = &iov;
    msg.msg_iovlen = 1;
    msg.msg_control = cmsg_buf.buf;
    msg.msg_controllen = sizeof(cmsg_buf.buf);

    int flags = 0;
#ifdef MSG_CMSG_CLOEXEC
    flags |= MSG_CMSG_CLOEXEC;
#endif

    ssize_t n;
    for (;;) {
        n = recvmsg(sock, &msg, flags);
        if (n < 0 && errno == EINTR) {
            continue;
        }
        break;
    }

    if (n == 0) {
        /* Clean EOF before any header bytes; close any stray fds if delivered. */
        if (msg.msg_controllen > 0) {
            for (struct cmsghdr *cm = CMSG_FIRSTHDR(&msg); cm != NULL; cm = CMSG_NXTHDR(&msg, cm)) {
                if (cm->cmsg_level == SOL_SOCKET && cm->cmsg_type == SCM_RIGHTS) {
                    size_t data_len = (size_t)cm->cmsg_len > (size_t)CMSG_LEN(0)
                        ? (size_t)cm->cmsg_len - (size_t)CMSG_LEN(0)
                        : 0;
                    size_t count = data_len / sizeof(int);
                    for (size_t i = 0; i < count; i++) {
                        int fd = -1;
                        memcpy(&fd, CMSG_DATA(cm) + i * sizeof(int), sizeof(int));
                        if (fd >= 0) {
                            close(fd);
                        }
                    }
                }
            }
        }
        return 0;
    }
    if (n < 0) {
        return -1;
    }

    int fd_err = 0;
    for (struct cmsghdr *cm = CMSG_FIRSTHDR(&msg); cm != NULL; cm = CMSG_NXTHDR(&msg, cm)) {
        if (cm->cmsg_level == SOL_SOCKET && cm->cmsg_type == SCM_RIGHTS) {
            size_t data_len = (size_t)cm->cmsg_len > (size_t)CMSG_LEN(0)
                ? (size_t)cm->cmsg_len - (size_t)CMSG_LEN(0)
                : 0;
            size_t count = data_len / sizeof(int);
            for (size_t i = 0; i < count; i++) {
                int fd = -1;
                memcpy(&fd, CMSG_DATA(cm) + i * sizeof(int), sizeof(int));
                if (fd < 0) {
                    continue;
                }
                (void)fcntl(fd, F_SETFD, FD_CLOEXEC);
                if (nfds < max_fds && nfds < 2) {
                    received_fds[nfds++] = fd;
                } else {
                    close(fd);
                    fd_err = 1;
                }
            }
        }
    }

    if ((msg.msg_flags & (MSG_CTRUNC | MSG_TRUNC)) != 0 || fd_err) {
        for (int i = 0; i < nfds; i++) {
            close(received_fds[i]);
        }
        errno = EMSGSIZE;
        return -1;
    }

    size_t got = (size_t)n;
    while (got < 4) {
        ssize_t r = read(sock, hdr + got, 4 - got);
        if (r < 0) {
            if (errno == EINTR) {
                continue;
            }
            for (int i = 0; i < nfds; i++) {
                close(received_fds[i]);
            }
            return -1;
        }
        if (r == 0) {
            for (int i = 0; i < nfds; i++) {
                close(received_fds[i]);
            }
            errno = EPIPE;
            return -1;
        }
        got += (size_t)r;
    }

    for (int i = 0; i < nfds; i++) {
        out_fds[i] = received_fds[i];
    }
    *out_nfds = nfds;
    return 1;
}
