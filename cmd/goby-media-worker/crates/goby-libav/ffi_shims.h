#ifndef GOBY_FFI_SHIMS_H
#define GOBY_FFI_SHIMS_H

#include <stddef.h>
#include <stdint.h>

#include <libavcodec/avcodec.h>
#include <libavformat/avio.h>
#include <libavutil/frame.h>
#include <libavutil/pixfmt.h>
#include <libavutil/samplefmt.h>

int goby_averror_eagain(void);
int goby_averror_enomem(void);
int goby_averror_eio(void);
int goby_averror_invaliddata(void);
int goby_averror_eof(void);
int goby_averror_exit(void);
int goby_averror_unknown(void);
int64_t goby_av_nopts_value(void);

enum AVSampleFormat goby_pick_audio_sample_fmt(const AVCodecContext *ctx, const AVCodec *enc);
int goby_pick_audio_sample_rate(const AVCodecContext *ctx, const AVCodec *enc, int desired);

void goby_frame_set_key(AVFrame *frame, int is_key);

void goby_libav_version_string(char *buf, size_t cap);

#endif
