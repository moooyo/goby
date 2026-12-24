use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde::Serialize;

use goby_helper_wire::{AnalyzeTimelineSpec, CancelState, JobInput, JobOutput, JobResult};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_invaliddata, av_err_string, av_nopts, ffi, rational,
    AvCodecCtx, AvFormatInput, AvFrame, AvPacket, OpenInput,
};

const BUCKETS: usize = 1024;
const MAX_DURATION_MS: i64 = 6 * 60 * 60 * 1000;
const MAX_PACKETS: usize = 15_000_000;
const MAX_AUDIO_TRACKS: usize = 8;
const MAX_BITMAP_TRACKS: usize = 16;
const MAX_INTERVALS: usize = 8000;

#[derive(Serialize)]
struct Timeline {
    duration_ms: i64,
    audio: Vec<Waveform>,
    bitmap: Vec<BitmapTrack>,
}

#[derive(Serialize)]
struct Waveform {
    stream_index: usize,
    // Unmeasured gaps are null, distinct from measured silence.
    buckets: Vec<Option<[u16; 2]>>,
}

#[derive(Serialize)]
struct BitmapTrack {
    stream_index: usize,
    intervals: Vec<[i64; 2]>,
}

#[derive(Clone, Copy, Default)]
struct Bucket {
    peak: f64,
    square_sum: f64,
    count: u64,
}

impl Bucket {
    fn add(&mut self, value: f64) {
        if !value.is_finite() {
            return;
        }
        let level = value.abs().min(1.0);
        self.peak = self.peak.max(level);
        self.square_sum += level * level;
        self.count += 1;
    }

    fn levels(self) -> Option<[u16; 2]> {
        if self.count == 0 {
            return None;
        }
        let quantize = |level: f64| (level * f64::from(u16::MAX)).round() as u16;
        Some([
            quantize(self.peak),
            quantize((self.square_sum / self.count as f64).sqrt()),
        ])
    }
}

struct Audio {
    decoder: AvCodecCtx,
    time_base: ffi::AVRational,
    buckets: Vec<Bucket>,
    next_pts_us: Option<i64>,
    invalid: bool,
}

type SampleReader = unsafe fn(*const u8, usize) -> f64;

fn sample_reader(format: i32) -> Option<(SampleReader, bool)> {
    let (reader, planar): (SampleReader, bool) = match format {
        x if x == ffi::AV_SAMPLE_FMT_U8 as i32 || x == ffi::AV_SAMPLE_FMT_U8P as i32 => (
            |data, idx| (f64::from(unsafe { *data.add(idx) }) - 128.0) / 128.0,
            x == ffi::AV_SAMPLE_FMT_U8P as i32,
        ),
        x if x == ffi::AV_SAMPLE_FMT_S16 as i32 || x == ffi::AV_SAMPLE_FMT_S16P as i32 => (
            |data, idx| f64::from(unsafe { *data.cast::<i16>().add(idx) }) / 32768.0,
            x == ffi::AV_SAMPLE_FMT_S16P as i32,
        ),
        x if x == ffi::AV_SAMPLE_FMT_S32 as i32 || x == ffi::AV_SAMPLE_FMT_S32P as i32 => (
            |data, idx| f64::from(unsafe { *data.cast::<i32>().add(idx) }) / 2147483648.0,
            x == ffi::AV_SAMPLE_FMT_S32P as i32,
        ),
        x if x == ffi::AV_SAMPLE_FMT_S64 as i32 || x == ffi::AV_SAMPLE_FMT_S64P as i32 => (
            |data, idx| unsafe { *data.cast::<i64>().add(idx) } as f64 / 9223372036854775808.0,
            x == ffi::AV_SAMPLE_FMT_S64P as i32,
        ),
        x if x == ffi::AV_SAMPLE_FMT_FLT as i32 || x == ffi::AV_SAMPLE_FMT_FLTP as i32 => (
            |data, idx| f64::from(unsafe { *data.cast::<f32>().add(idx) }),
            x == ffi::AV_SAMPLE_FMT_FLTP as i32,
        ),
        x if x == ffi::AV_SAMPLE_FMT_DBL as i32 || x == ffi::AV_SAMPLE_FMT_DBLP as i32 => (
            |data, idx| unsafe { *data.cast::<f64>().add(idx) },
            x == ffi::AV_SAMPLE_FMT_DBLP as i32,
        ),
        _ => return None,
    };
    Some((reader, planar))
}

impl Audio {
    fn send(&mut self, pkt: *const ffi::AVPacket, frame: &mut AvFrame, origin: i64, duration: i64) {
        if self.invalid {
            return;
        }
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let invaliddata = av_err_invaliddata();
        loop {
            let sent = unsafe { ffi::avcodec_send_packet(self.decoder.as_mut_ptr(), pkt) };
            let resend = sent == eagain;
            if sent == invaliddata {
                return;
            }
            if sent == eof && pkt.is_null() {
                return;
            }
            if sent < 0 && !resend {
                self.invalid = true;
                return;
            }
            let mut got_frame = false;
            loop {
                let rc = unsafe {
                    ffi::avcodec_receive_frame(self.decoder.as_mut_ptr(), frame.as_mut_ptr())
                };
                if rc == eagain || rc == eof {
                    break;
                }
                if rc == invaliddata {
                    frame.unref();
                    continue;
                }
                if rc < 0 {
                    self.invalid = true;
                    return;
                }
                got_frame = true;
                // SAFETY: libav owns aligned, per-format PCM buffers for this decoded frame.
                self.measure(unsafe { &*frame.as_ptr() }, origin, duration);
                frame.unref();
                if self.invalid {
                    return;
                }
            }
            if !resend || !got_frame {
                return;
            }
        }
    }

    fn measure(&mut self, frame: &ffi::AVFrame, origin_us: i64, duration_us: i64) {
        let channels = frame.ch_layout.nb_channels;
        let rate = i64::from(frame.sample_rate);
        if !(1..=16).contains(&channels) || !(1..=384_000).contains(&rate) || frame.nb_samples <= 0
        {
            self.invalid = true;
            return;
        }
        let Some((read_sample, planar)) = sample_reader(frame.format) else {
            self.invalid = true;
            return;
        };
        let start = timestamp_us(frame.best_effort_timestamp, self.time_base)
            .or_else(|| timestamp_us(frame.pts, self.time_base))
            .map(|pts| pts.saturating_sub(origin_us))
            .or(self.next_pts_us);
        let Some(start) = start else { return };
        let end = start.saturating_add(i64::from(frame.nb_samples) * 1_000_000 / rate);
        self.next_pts_us = Some(end);
        if end <= 0 || start >= duration_us || frame.extended_data.is_null() {
            return;
        }
        let count = frame.nb_samples as usize;
        let channels = channels as usize;
        let time_limit = duration_us * rate;
        // Accumulate samples in runs belonging to one bucket so the inner PCM
        // loop never divides or rescales timestamps per channel.
        let mut sample = 0;
        let start_scaled = start * rate;
        let mut position = start_scaled;
        while sample < count && position < time_limit {
            if position < 0 {
                let skip = ((-position + 999_999) / 1_000_000) as usize;
                sample = sample.saturating_add(skip);
                position = start_scaled + sample as i64 * 1_000_000;
                continue;
            }
            let bucket = (position * BUCKETS as i64 / time_limit) as usize;
            let next_position =
                (time_limit * (bucket as i64 + 1) + BUCKETS as i64 - 1) / BUCKETS as i64;
            let stop =
                count.min(sample + ((next_position - position + 999_999) / 1_000_000) as usize);
            // SAFETY: channel planes and packed counts are derived from this frame only.
            if planar {
                for channel in 0..channels {
                    let plane = unsafe { *frame.extended_data.add(channel) };
                    if !plane.is_null() {
                        for index in sample..stop {
                            self.buckets[bucket].add(unsafe { read_sample(plane, index) });
                        }
                    }
                }
            } else {
                let plane = unsafe { *frame.extended_data };
                if !plane.is_null() {
                    for index in sample * channels..stop * channels {
                        self.buckets[bucket].add(unsafe { read_sample(plane, index) });
                    }
                }
            }
            sample = stop;
            position = start_scaled + sample as i64 * 1_000_000;
        }
    }
}

struct Bitmap {
    decoder: AvCodecCtx,
    time_base: ffi::AVRational,
    intervals: Vec<[i64; 2]>,
    active: Option<(i64, Option<i64>)>,
    invalid: bool,
}

extern "C" {
    fn avsubtitle_free(sub: *mut ffi::AVSubtitle);
}

struct DecodedSubtitle(ffi::AVSubtitle);

impl Drop for DecodedSubtitle {
    fn drop(&mut self) {
        unsafe { avsubtitle_free(&mut self.0) };
    }
}

impl Bitmap {
    fn send(&mut self, packet: &ffi::AVPacket, origin_us: i64) {
        if self.invalid {
            return;
        }
        let mut decoded = DecodedSubtitle(unsafe { std::mem::zeroed() });
        let mut got = 0;
        let rc = unsafe {
            ffi::avcodec_decode_subtitle2(
                self.decoder.as_mut_ptr(),
                &mut decoded.0,
                &mut got,
                packet,
            )
        };
        if rc == av_err_invaliddata() || rc == av_err_eagain() {
            return;
        }
        if rc < 0 {
            self.invalid = true;
            return;
        }
        if got == 0 {
            return;
        }
        let sub = &decoded.0;
        let pts = if sub.pts == av_nopts() {
            timestamp_us(packet.pts, self.time_base)
                .or_else(|| timestamp_us(packet.dts, self.time_base))
        } else {
            Some(sub.pts)
        };
        let Some(pts) = pts else {
            self.invalid = true;
            return;
        };
        let base = pts.saturating_sub(origin_us) / 1000;
        let start = base.saturating_add(i64::from(sub.start_display_time));
        self.close(start);
        if !has_visible_bitmap(sub) {
            return;
        }
        let end =
            if sub.end_display_time > sub.start_display_time && sub.end_display_time != u32::MAX {
                Some(base.saturating_add(i64::from(sub.end_display_time)))
            } else if packet.duration > 0 {
                timestamp_us(packet.duration, self.time_base)
                    .map(|duration| base.saturating_add(duration / 1000))
            } else {
                None
            };
        self.active = Some((start, end));
    }

    fn close(&mut self, until: i64) {
        if let Some((start, timed_end)) = self.active.take() {
            let end = timed_end.unwrap_or(until).min(until);
            if end > start {
                if self.intervals.len() >= MAX_INTERVALS {
                    self.invalid = true;
                    return;
                }
                self.intervals.push([start, end]);
            }
        }
    }
}

fn has_visible_bitmap(sub: &ffi::AVSubtitle) -> bool {
    if sub.rects.is_null() || sub.num_rects == 0 {
        return false;
    }
    // SAFETY: libav owns each decoded rectangle and its aligned native ARGB palette
    // until the AVSubtitle guard is dropped. Decode no raster and allocate nothing.
    unsafe {
        for index in 0..sub.num_rects as usize {
            let Some(rect) = (*sub.rects.add(index)).as_ref() else {
                continue;
            };
            if rect.type_ != ffi::SUBTITLE_BITMAP
                || rect.w <= 0
                || rect.h <= 0
                || rect.linesize[0] < rect.w
                || rect.data[0].is_null()
                || rect.data[1].is_null()
                || !(1..=256).contains(&rect.nb_colors)
            {
                continue;
            }
            let palette = rect.data[1].cast::<u32>();
            for y in 0..rect.h as usize {
                let pixels = std::slice::from_raw_parts(
                    rect.data[0].add(y * rect.linesize[0] as usize),
                    rect.w as usize,
                );
                if pixels.iter().any(|&pixel| {
                    i32::from(pixel) < rect.nb_colors && *palette.add(usize::from(pixel)) >> 24 != 0
                }) {
                    return true;
                }
            }
        }
    }
    false
}

fn timestamp_us(pts: i64, tb: ffi::AVRational) -> Option<i64> {
    (pts != av_nopts()).then(|| unsafe { ffi::av_rescale_q(pts, tb, rational(1, 1_000_000)) })
}

fn normalized_intervals(mut intervals: Vec<[i64; 2]>, duration: i64) -> Vec<[i64; 2]> {
    intervals.sort_unstable();
    let mut merged: Vec<[i64; 2]> = Vec::new();
    for [start, end] in intervals {
        let start = start.max(0);
        let end = end.min(duration);
        if start >= end {
            continue;
        }
        if let Some(last) = merged.last_mut() {
            if start <= last[1] {
                last[1] = last[1].max(end);
                continue;
            }
        }
        merged.push([start, end]);
    }
    merged
}

pub fn run(
    spec: &AnalyzeTimelineSpec,
    input: Option<JobInput>,
    output: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let timeline = match analyze(spec, input, cancel) {
        Ok(result) => result,
        Err(err) => return err,
    };
    match serde_json::to_writer(&mut *output, &timeline)
        .and_then(|_| output.flush().map_err(serde_json::Error::io))
    {
        Ok(()) => JobResult::success(0),
        Err(err) => JobResult::error("io_error", false, format!("write timeline: {err}")),
    }
}

fn analyze(
    spec: &AnalyzeTimelineSpec,
    input: Option<JobInput>,
    cancel: &Arc<CancelState>,
) -> Result<Timeline, JobResult> {
    if !(1..=MAX_DURATION_MS).contains(&spec.duration_ms)
        || (input.is_none() && spec.input_url.is_empty())
    {
        return Err(JobResult::error(
            "invalid_request",
            false,
            "invalid timeline source clock or input",
        ));
    }
    let mut demux = AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, "", input),
        cancel,
    )?;
    let fmt = demux.as_mut_ptr();
    if unsafe { (*fmt).nb_streams } > 256 {
        return Err(JobResult::error(
            "unsupported",
            false,
            "timeline stream limit",
        ));
    }
    let origin = unsafe { (*fmt).start_time };
    let origin = if origin == av_nopts() { 0 } else { origin };
    let duration = spec.duration_ms * 1000;
    let mut audio = Vec::new();
    let mut bitmap = Vec::new();
    let mut lookup = vec![None; unsafe { (*fmt).nb_streams } as usize];
    for (index, slot) in lookup.iter_mut().enumerate() {
        let stream = unsafe { &mut **(*fmt).streams.add(index) };
        let params = unsafe { &*stream.codecpar };
        let is_audio =
            params.codec_type == ffi::AVMEDIA_TYPE_AUDIO && audio.len() < MAX_AUDIO_TRACKS;
        let is_bitmap = matches!(
            params.codec_id,
            ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE | ffi::AV_CODEC_ID_DVD_SUBTITLE
        ) && bitmap.len() < MAX_BITMAP_TRACKS;
        let decoder =
            if (is_audio || is_bitmap) && stream.time_base.num > 0 && stream.time_base.den > 0 {
                open_decoder(stream)
            } else {
                None
            };
        if let Some(decoder) = decoder {
            if is_audio {
                *slot = Some((true, audio.len()));
                audio.push((
                    index,
                    Audio {
                        decoder,
                        time_base: stream.time_base,
                        buckets: vec![Bucket::default(); BUCKETS],
                        next_pts_us: None,
                        invalid: false,
                    },
                ));
            } else {
                *slot = Some((false, bitmap.len()));
                bitmap.push((
                    index,
                    Bitmap {
                        decoder,
                        time_base: stream.time_base,
                        intervals: Vec::new(),
                        active: None,
                        invalid: false,
                    },
                ));
            }
        } else {
            stream.discard = ffi::AVDISCARD_ALL;
        }
    }
    let mut packet = AvPacket::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "allocate timeline packet"))?;
    let mut frame = AvFrame::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "allocate timeline frame"))?;
    let mut reached_end = false;
    for _ in 0..MAX_PACKETS {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(0));
        }
        let rc = unsafe { ffi::av_read_frame(fmt, packet.as_mut_ptr()) };
        if rc == av_err_eof() {
            reached_end = true;
            break;
        }
        if rc < 0 {
            return Err(JobResult::error("demux_failed", false, av_err_string(rc)));
        }
        let pkt = unsafe { &*packet.as_ptr() };
        if let Some((is_audio, ordinal)) = lookup.get(pkt.stream_index as usize).copied().flatten()
        {
            if is_audio {
                audio[ordinal].1.send(pkt, &mut frame, origin, duration);
            } else {
                bitmap[ordinal].1.send(pkt, origin);
            }
        }
        packet.unref();
    }
    if !reached_end {
        return Err(JobResult::error(
            "unsupported",
            false,
            "timeline packet budget exhausted",
        ));
    }
    let audio = audio
        .into_iter()
        .filter_map(|(stream_index, mut audio)| {
            audio.send(ptr::null(), &mut frame, origin, duration);
            if audio.invalid || !audio.buckets.iter().any(|bucket| bucket.count > 0) {
                return None;
            }
            Some(Waveform {
                stream_index,
                buckets: audio.buckets.into_iter().map(Bucket::levels).collect(),
            })
        })
        .collect();
    let bitmap = bitmap
        .into_iter()
        .filter_map(|(stream_index, mut bitmap)| {
            bitmap.close(spec.duration_ms);
            if bitmap.invalid {
                return None;
            }
            Some(BitmapTrack {
                stream_index,
                intervals: normalized_intervals(bitmap.intervals, spec.duration_ms),
            })
        })
        .collect();
    Ok(Timeline {
        duration_ms: spec.duration_ms,
        audio,
        bitmap,
    })
}

fn open_decoder(stream: &ffi::AVStream) -> Option<AvCodecCtx> {
    unsafe {
        let decoder = ffi::avcodec_find_decoder((*stream.codecpar).codec_id);
        if decoder.is_null() {
            return None;
        }
        let mut context = AvCodecCtx::alloc(decoder)?;
        let ctx = context.as_mut_ptr();
        if ffi::avcodec_parameters_to_context(ctx, stream.codecpar) < 0 {
            return None;
        }
        (*ctx).pkt_timebase = stream.time_base;
        (*ctx).thread_count = 1;
        (ffi::avcodec_open2(ctx, decoder, ptr::null_mut()) >= 0).then_some(context)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn measured_silence_differs_from_unmeasured_gap_and_rms_is_bounded() {
        let mut bucket = Bucket::default();
        assert_eq!(bucket.levels(), None);
        bucket.add(0.0);
        assert_eq!(bucket.levels(), Some([0, 0]));
        bucket.add(-1.0);
        assert_eq!(bucket.levels(), Some([65535, 46340]));
    }

    #[test]
    fn decodes_measured_audio_and_bitmap_fixture_when_supplied() {
        let Some(path) = std::env::var_os("GOBY_TEST_TIMELINE_FIXTURE") else {
            return;
        };
        let input = JobInput::File(std::fs::File::open(path).unwrap());
        let spec = AnalyzeTimelineSpec {
            job_id: "test-timeline".to_owned(),
            input_url: String::new(),
            duration_ms: 10_000,
        };
        let result = analyze(&spec, Some(input), &Arc::new(CancelState::new()))
            .unwrap_or_else(|err| panic!("{err:?}"));
        assert_eq!(result.audio.len(), 1);
        assert_eq!(result.audio[0].stream_index, 1);
        let buckets = &result.audio[0].buckets;
        assert_eq!(buckets[120], Some([0, 0]));
        let [peak, rms] = buckets[325].unwrap();
        assert!((32_700..=32_800).contains(&peak), "peak {peak}");
        assert!((22_500..=24_000).contains(&rms), "RMS {rms}");
        assert_eq!(buckets[800], Some([0, 0]));
        assert_eq!(result.bitmap.len(), 1);
        assert_eq!(result.bitmap[0].stream_index, 2);
        assert_eq!(result.bitmap[0].intervals, vec![[1024, 5632]]);
    }

    #[test]
    fn bitmap_coverage_clips_source_bounds_and_preserves_real_gaps() {
        assert_eq!(
            normalized_intervals(vec![[60, 110], [-5, 5], [4, 8], [15, 20], [90, 105]], 100),
            vec![[0, 8], [15, 20], [60, 100]]
        );
    }
}
