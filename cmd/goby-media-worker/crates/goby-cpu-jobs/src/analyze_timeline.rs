use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde::Serialize;

use goby_helper_wire::{AnalyzeTimelineSpec, CancelState, JobInput, JobOutput, JobResult};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_invaliddata, av_err_string, av_nopts, ffi, rational,
    AvCodecCtx, AvFormatInput, AvFrame, AvPacket, OpenInput,
};

pub(crate) const BUCKETS: usize = 1024;
pub(crate) const MAX_DURATION_MS: i64 = 6 * 60 * 60 * 1000;
const BASE_MAX_PACKETS: usize = 15_000_000;
const HARD_MAX_PACKETS: usize = 60_000_000;
const PACKETS_PER_AUDIO_TRACK_SEC: usize = 1_500;
const MAX_AUDIO_TRACKS: usize = 8;
const MAX_BITMAP_TRACKS: usize = 16;
const MAX_INTERVALS: usize = 8000;

/// Scales the demux packet budget with `duration_ms` and active audio track count
/// (TrueHD carries ~1,200 packets/sec per track) while enforcing a hard safety cap.
fn compute_packet_budget(duration_ms: i64, active_audio_tracks: usize) -> usize {
    let duration_secs = (duration_ms.max(0) as u64).div_ceil(1000) as usize;
    let scaled = active_audio_tracks
        .max(1)
        .saturating_mul(duration_secs)
        .saturating_mul(PACKETS_PER_AUDIO_TRACK_SEC);
    scaled.clamp(BASE_MAX_PACKETS, HARD_MAX_PACKETS)
}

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
pub(crate) struct Bucket {
    pub(crate) peak: f64,
    pub(crate) square_sum: f64,
    pub(crate) count: u64,
}

impl Bucket {
    #[cfg(test)]
    fn add(&mut self, value: f64) {
        if !value.is_finite() {
            return;
        }
        let level = value.abs().min(1.0);
        self.peak = self.peak.max(level);
        self.square_sum += level * level;
        self.count += 1;
    }

    pub(crate) fn levels(self) -> Option<[u16; 2]> {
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

pub(crate) struct Audio {
    decoder: AvCodecCtx,
    time_base: ffi::AVRational,
    buckets: Vec<Bucket>,
    next_pts_us: Option<i64>,
    invalid: bool,
}

impl Audio {
    pub(crate) fn open_for_stream(stream: &ffi::AVStream) -> Option<Self> {
        let decoder = open_decoder(stream)?;
        Some(Self {
            decoder,
            time_base: stream.time_base,
            buckets: vec![Bucket::default(); BUCKETS],
            next_pts_us: None,
            invalid: false,
        })
    }

    pub(crate) fn open_from_params(
        codec_id: ffi::AVCodecID,
        extradata: &[u8],
        sample_rate: i32,
        channels: i32,
        time_base: ffi::AVRational,
    ) -> Option<Self> {
        let decoder = open_decoder_from_params(codec_id, extradata, sample_rate, channels, time_base)?;
        Some(Self {
            decoder,
            time_base,
            buckets: vec![Bucket::default(); BUCKETS],
            next_pts_us: None,
            invalid: false,
        })
    }

    pub(crate) fn flush_on_seek(&mut self) {
        unsafe {
            ffi::avcodec_flush_buffers(self.decoder.as_mut_ptr());
        }
        self.next_pts_us = None;
    }

    pub(crate) fn send_packet(
        &mut self,
        pkt: *const ffi::AVPacket,
        frame: &mut AvFrame,
        origin_us: i64,
        duration_us: i64,
    ) -> i64 {
        self.send(pkt, frame, origin_us, duration_us)
    }

    pub(crate) fn send_bytes(
        &mut self,
        pts: i64,
        data: &[u8],
        pkt: &mut AvPacket,
        frame: &mut AvFrame,
        origin_us: i64,
        duration_us: i64,
    ) -> i64 {
        if self.invalid || data.is_empty() || data.len() > (i32::MAX as usize) {
            return 0;
        }
        pkt.unref();
        let rc = unsafe { ffi::av_new_packet(pkt.as_mut_ptr(), data.len() as std::ffi::c_int) };
        if rc < 0 {
            return 0;
        }
        unsafe {
            let p = pkt.as_mut_ptr();
            ptr::copy_nonoverlapping(data.as_ptr(), (*p).data, data.len());
            (*p).pts = pts;
            (*p).dts = pts;
        }
        let measured = self.send(pkt.as_ptr(), frame, origin_us, duration_us);
        pkt.unref();
        measured
    }

    pub(crate) fn is_invalid(&self) -> bool {
        self.invalid
    }

    pub(crate) fn into_buckets(mut self, frame: &mut AvFrame, origin_us: i64, duration_us: i64) -> Option<Vec<Bucket>> {
        let _ = self.send(ptr::null(), frame, origin_us, duration_us);
        if self.invalid || !self.buckets.iter().any(|b| b.count > 0) {
            return None;
        }
        Some(self.buckets)
    }
}

/// Nearest-neighbor fills unmeasured stride gaps between seek-sampled waveform
/// buckets up to `max_gap` buckets wide so sparse seek-stride sampling renders
/// smoothly without artificial dashed unmeasured-gap segments.
pub(crate) fn fill_sampled_buckets(
    raw: &[Option<[u16; 2]>],
    max_gap: usize,
) -> Vec<Option<[u16; 2]>> {
    let mut out = raw.to_vec();
    if max_gap == 0 || out.is_empty() {
        return out;
    }
    let measured: Vec<usize> = raw
        .iter()
        .enumerate()
        .filter_map(|(i, b)| b.map(|_| i))
        .collect();
    if measured.is_empty() {
        return out;
    }
    let edge_span = (max_gap / 2).max(1);
    let first = measured[0];
    if first > 0 && first <= edge_span {
        for slot in &mut out[0..first] {
            *slot = raw[first];
        }
    }
    for pair in measured.windows(2) {
        let (left, right) = (pair[0], pair[1]);
        let gap = right - left - 1;
        if gap == 0 || gap > max_gap {
            continue;
        }
        let mid = left + (right - left) / 2;
        for i in (left + 1)..right {
            out[i] = if i <= mid { raw[left] } else { raw[right] };
        }
    }
    let last = *measured.last().unwrap();
    let tail = out.len() - 1 - last;
    if tail > 0 && tail <= edge_span {
        for slot in &mut out[(last + 1)..] {
            *slot = raw[last];
        }
    }
    out
}

pub(crate) fn serialize_sampled_timeline(
    duration_ms: i64,
    stream_index: usize,
    buckets: &[Bucket],
    max_fill_span: usize,
) -> Option<String> {
    if !(1..=MAX_DURATION_MS).contains(&duration_ms) || buckets.len() != BUCKETS {
        return None;
    }
    if !buckets.iter().any(|b| b.count > 0) {
        return None;
    }
    let raw: Vec<Option<[u16; 2]>> = buckets.iter().copied().map(Bucket::levels).collect();
    let filled = fill_sampled_buckets(&raw, max_fill_span);
    let timeline = Timeline {
        duration_ms,
        audio: vec![Waveform {
            stream_index,
            buckets: filled,
        }],
        bitmap: Vec::new(),
    };
    serde_json::to_string(&timeline).ok()
}

fn is_supported_sample_format(format: i32) -> bool {
    format == ffi::AV_SAMPLE_FMT_U8 as i32
        || format == ffi::AV_SAMPLE_FMT_U8P as i32
        || format == ffi::AV_SAMPLE_FMT_S16 as i32
        || format == ffi::AV_SAMPLE_FMT_S16P as i32
        || format == ffi::AV_SAMPLE_FMT_S32 as i32
        || format == ffi::AV_SAMPLE_FMT_S32P as i32
        || format == ffi::AV_SAMPLE_FMT_S64 as i32
        || format == ffi::AV_SAMPLE_FMT_S64P as i32
        || format == ffi::AV_SAMPLE_FMT_FLT as i32
        || format == ffi::AV_SAMPLE_FMT_FLTP as i32
        || format == ffi::AV_SAMPLE_FMT_DBL as i32
        || format == ffi::AV_SAMPLE_FMT_DBLP as i32
}

/// Branchless SIMD-friendly accumulator for finite normalized integer PCM slices
/// (every integer PCM sample normalizes cleanly into `[-1.0, 1.0]`).
#[inline(always)]
fn accumulate_int_slice<T: Copy>(
    bucket: &mut Bucket,
    samples: &[T],
    normalize: impl Fn(T) -> f64,
) {
    let mut peak = bucket.peak;
    let mut sq_sum = bucket.square_sum;
    for &s in samples {
        let level = normalize(s).abs();
        peak = peak.max(level);
        sq_sum += level * level;
    }
    bucket.peak = peak;
    bucket.square_sum = sq_sum;
    bucket.count += samples.len() as u64;
}

#[inline(always)]
fn accumulate_float_slice<T: Copy>(
    bucket: &mut Bucket,
    samples: &[T],
    to_f64: impl Fn(T) -> f64,
) {
    let mut peak = bucket.peak;
    let mut sq_sum = bucket.square_sum;
    let mut count = bucket.count;
    for &s in samples {
        let v = to_f64(s);
        if v.is_finite() {
            let level = v.abs().min(1.0);
            peak = peak.max(level);
            sq_sum += level * level;
            count += 1;
        }
    }
    bucket.peak = peak;
    bucket.square_sum = sq_sum;
    bucket.count = count;
}

fn measure_runs<T: Copy, const PLANAR: bool>(
    buckets: &mut [Bucket],
    extended_data: *mut *mut u8,
    channels: usize,
    count: usize,
    start_scaled: i64,
    time_limit: i64,
    accumulate: impl Fn(&mut Bucket, &[T]),
) {
    // Accumulate samples in runs belonging to one bucket so the inner PCM
    // loop never divides, rescales timestamps, or dispatches indirectly per sample.
    let mut sample = 0;
    let mut position = start_scaled;
    while sample < count && position < time_limit {
        if position < 0 {
            let skip = ((-position + 999_999) / 1_000_000) as usize;
            sample = sample.saturating_add(skip);
            position = start_scaled + sample as i64 * 1_000_000;
            continue;
        }
        let bucket_idx = (position * BUCKETS as i64 / time_limit) as usize;
        let next_position =
            (time_limit * (bucket_idx as i64 + 1) + BUCKETS as i64 - 1) / BUCKETS as i64;
        let stop =
            count.min(sample + ((next_position - position + 999_999) / 1_000_000) as usize);
        let bucket = &mut buckets[bucket_idx];
        // SAFETY: channel planes and packed counts are derived from this frame only,
        // and libav allocates sample planes aligned for native element access.
        if PLANAR {
            for channel in 0..channels {
                let plane = unsafe { *extended_data.add(channel) };
                if !plane.is_null() {
                    let slice = unsafe {
                        std::slice::from_raw_parts(plane.cast::<T>().add(sample), stop - sample)
                    };
                    accumulate(bucket, slice);
                }
            }
        } else {
            let plane = unsafe { *extended_data };
            if !plane.is_null() {
                let slice = unsafe {
                    std::slice::from_raw_parts(
                        plane.cast::<T>().add(sample * channels),
                        (stop - sample) * channels,
                    )
                };
                accumulate(bucket, slice);
            }
        }
        sample = stop;
        position = start_scaled + sample as i64 * 1_000_000;
    }
}

/// Hoists `AVSampleFormat` dispatch once per frame so LLVM monomorphizes and
/// auto-vectorizes the inner PCM peak/RMS reduction loop.
fn measure_format_runs(
    format: i32,
    buckets: &mut [Bucket],
    extended_data: *mut *mut u8,
    channels: usize,
    count: usize,
    start_scaled: i64,
    time_limit: i64,
) {
    match format {
        x if x == ffi::AV_SAMPLE_FMT_U8 as i32 => measure_runs::<u8, false>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| (f64::from(v) - 128.0) * (1.0 / 128.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_U8P as i32 => measure_runs::<u8, true>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| (f64::from(v) - 128.0) * (1.0 / 128.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_S16 as i32 => measure_runs::<i16, false>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| f64::from(v) * (1.0 / 32768.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_S16P as i32 => measure_runs::<i16, true>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| f64::from(v) * (1.0 / 32768.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_S32 as i32 => measure_runs::<i32, false>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| f64::from(v) * (1.0 / 2147483648.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_S32P as i32 => measure_runs::<i32, true>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| f64::from(v) * (1.0 / 2147483648.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_S64 as i32 => measure_runs::<i64, false>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| (v as f64) * (1.0 / 9223372036854775808.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_S64P as i32 => measure_runs::<i64, true>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_int_slice(b, s, |v| (v as f64) * (1.0 / 9223372036854775808.0)),
        ),
        x if x == ffi::AV_SAMPLE_FMT_FLT as i32 => measure_runs::<f32, false>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_float_slice(b, s, f64::from),
        ),
        x if x == ffi::AV_SAMPLE_FMT_FLTP as i32 => measure_runs::<f32, true>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_float_slice(b, s, f64::from),
        ),
        x if x == ffi::AV_SAMPLE_FMT_DBL as i32 => measure_runs::<f64, false>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_float_slice(b, s, |v| v),
        ),
        x if x == ffi::AV_SAMPLE_FMT_DBLP as i32 => measure_runs::<f64, true>(
            buckets,
            extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
            |b, s| accumulate_float_slice(b, s, |v| v),
        ),
        _ => {}
    }
}

impl Audio {
    fn send(&mut self, pkt: *const ffi::AVPacket, frame: &mut AvFrame, origin: i64, duration: i64) -> i64 {
        if self.invalid {
            return 0;
        }
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let invaliddata = av_err_invaliddata();
        let mut measured_us = 0i64;
        loop {
            let sent = unsafe { ffi::avcodec_send_packet(self.decoder.as_mut_ptr(), pkt) };
            let resend = sent == eagain;
            if sent == invaliddata {
                return measured_us;
            }
            if sent == eof && pkt.is_null() {
                return measured_us;
            }
            if sent < 0 && !resend {
                self.invalid = true;
                return measured_us;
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
                    return measured_us;
                }
                got_frame = true;
                // SAFETY: libav owns aligned, per-format PCM buffers for this decoded frame.
                let f = unsafe { &*frame.as_ptr() };
                if f.nb_samples > 0 && f.sample_rate > 0 {
                    measured_us = measured_us.saturating_add(
                        (i64::from(f.nb_samples).saturating_mul(1_000_000))
                            / i64::from(f.sample_rate),
                    );
                }
                self.measure(f, origin, duration);
                frame.unref();
                if self.invalid {
                    return measured_us;
                }
            }
            if !resend || !got_frame {
                return measured_us;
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
        if !is_supported_sample_format(frame.format) {
            self.invalid = true;
            return;
        }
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
        let start_scaled = start * rate;
        measure_format_runs(
            frame.format,
            &mut self.buckets,
            frame.extended_data,
            channels,
            count,
            start_scaled,
            time_limit,
        );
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
    let max_packets = compute_packet_budget(spec.duration_ms, audio.len());
    let mut reached_end = false;
    for _ in 0..max_packets {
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

fn open_decoder_from_params(
    codec_id: ffi::AVCodecID,
    extradata: &[u8],
    sample_rate: i32,
    channels: i32,
    time_base: ffi::AVRational,
) -> Option<AvCodecCtx> {
    unsafe {
        let decoder = ffi::avcodec_find_decoder(codec_id);
        if decoder.is_null() {
            return None;
        }
        let mut context = AvCodecCtx::alloc(decoder)?;
        let ctx = context.as_mut_ptr();
        if !extradata.is_empty() {
            let alloc_len = extradata
                .len()
                .checked_add(ffi::AV_INPUT_BUFFER_PADDING_SIZE as usize)?;
            let buf = ffi::av_mallocz(alloc_len) as *mut u8;
            if buf.is_null() {
                return None;
            }
            ptr::copy_nonoverlapping(extradata.as_ptr(), buf, extradata.len());
            (*ctx).extradata = buf;
            (*ctx).extradata_size = extradata.len() as std::ffi::c_int;
        }
        if sample_rate > 0 {
            (*ctx).sample_rate = sample_rate;
        }
        if channels > 0 {
            ffi::av_channel_layout_default(&mut (*ctx).ch_layout, channels.clamp(1, 16));
        }
        (*ctx).pkt_timebase = time_base;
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

    #[test]
    fn hoisted_sample_format_accumulators_handle_all_pcm_formats_and_non_finite_floats() {
        let rate = 1_000i64;
        // 4_096_000 us across 1024 buckets => 4_000 us (4 samples at 1 kHz) per bucket,
        // keeping all 2..4 test samples inside bucket 0.
        let duration_us = 4_096_000i64;
        let time_limit = duration_us * rate;

        // S16 interleaved stereo: ch0 = 0, ch1 = -32768 (-1.0) -> peak=65535, rms=46340
        let mut s16_buf: [i16; 4] = [0, i16::MIN, 0, i16::MIN];
        let mut s16_planes = [s16_buf.as_mut_ptr().cast::<u8>()];
        let mut buckets = vec![Bucket::default(); BUCKETS];
        measure_format_runs(
            ffi::AV_SAMPLE_FMT_S16 as i32,
            &mut buckets,
            s16_planes.as_mut_ptr(),
            2,
            2,
            0,
            time_limit,
        );
        assert_eq!(buckets[0].levels(), Some([65535, 46340]));

        // FLTP planar stereo with NaN, +Inf, and out-of-range clamping (> 1.0).
        let mut ch0: [f32; 4] = [0.0, f32::NAN, f32::INFINITY, -2.5];
        let mut ch1: [f32; 4] = [0.5, -0.5, f32::NEG_INFINITY, 0.0];
        let mut fltp_planes = [
            ch0.as_mut_ptr().cast::<u8>(),
            ch1.as_mut_ptr().cast::<u8>(),
        ];
        let mut flt_buckets = vec![Bucket::default(); BUCKETS];
        measure_format_runs(
            ffi::AV_SAMPLE_FMT_FLTP as i32,
            &mut flt_buckets,
            fltp_planes.as_mut_ptr(),
            2,
            4,
            0,
            time_limit,
        );
        let mut expected = Bucket::default();
        for &v in ch0.iter().chain(ch1.iter()) {
            expected.add(f64::from(v));
        }
        assert_eq!(flt_buckets[0].levels(), expected.levels());
        assert_eq!(flt_buckets[0].count, 5, "3 non-finite samples must be skipped");

        // U8P planar mono: 0 -> -1.0, 128 -> 0.0
        let mut u8_ch0: [u8; 2] = [0, 128];
        let mut u8_planes = [u8_ch0.as_mut_ptr()];
        let mut u8_buckets = vec![Bucket::default(); BUCKETS];
        measure_format_runs(
            ffi::AV_SAMPLE_FMT_U8P as i32,
            &mut u8_buckets,
            u8_planes.as_mut_ptr(),
            1,
            2,
            0,
            time_limit,
        );
        assert_eq!(u8_buckets[0].levels(), Some([65535, 46340]));
    }

    #[test]
    fn packet_budget_scales_for_long_multi_truehd_blurays_and_clamps() {
        // Short clip keeps the 15M base ceiling.
        assert_eq!(compute_packet_budget(600_000, 2), BASE_MAX_PACKETS);
        // 3.5h (12,600s) dual-TrueHD UHD Blu-ray: 2 * 12_600 * 1_500 = 37,800,000 (> 30.24M).
        let dual_truehd = compute_packet_budget(12_600_000, 2);
        assert_eq!(dual_truehd, 37_800_000);
        assert!(dual_truehd > 2 * 12_600 * 1_200);
        // Extreme 6h * 8 tracks clamps at 60M safety ceiling.
        assert_eq!(compute_packet_budget(MAX_DURATION_MS, 8), HARD_MAX_PACKETS);
    }
}
