#ifndef GOBY_FFI_SHIMS_H
#define GOBY_FFI_SHIMS_H

#include <stddef.h>
#include <stdint.h>

#include <libavcodec/avcodec.h>
#include <libavfilter/buffersrc.h>
#include <libavformat/avio.h>
#include <libavutil/frame.h>
#include <libavutil/pixfmt.h>
#include <libavutil/samplefmt.h>

void goby_ignore_sigpipe(void);

int goby_averror_eagain(void);
int goby_averror_enomem(void);
int goby_averror_epipe(void);
int goby_averror_eof(void);
int goby_averror_exit(void);
int goby_averror_unknown(void);
int64_t goby_av_nopts_value(void);
uint32_t goby_mktag_hvc1(void);

AVIOContext *goby_avio_alloc_write_ctx(uint8_t *buf, int buf_size, void *opaque,
                                       int (*write_cb)(void *, const uint8_t *, int));

enum AVSampleFormat goby_pick_audio_sample_fmt(const AVCodecContext *ctx, const AVCodec *enc);
int goby_pick_audio_sample_rate(const AVCodecContext *ctx, const AVCodec *enc, int desired);

void goby_frame_set_key(AVFrame *frame, int is_key);
void goby_buffersrc_set_color(AVBufferSrcParameters *par,
                              enum AVColorSpace cs,
                              enum AVColorRange cr);

void goby_libav_version_string(char *buf, size_t cap);

int goby_recv_ctrl_header(int sock, uint8_t hdr[4], int *out_fds, int max_fds, int *out_nfds);

#endif
