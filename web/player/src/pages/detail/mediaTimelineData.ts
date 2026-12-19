import { parseBif, type BifArchive, type BifFrame } from '../../lib/bif.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import { parseWebVttCues, type ParsedVttCue } from '../../lib/subtitles/dualSubtitle.ts';
import { decodeSubtitleBytes } from '../../lib/subtitles/localSubtitle.ts';
import { api, type MediaAsset, type MediaVersion } from '../../lib/api.ts';

const MAX_PREVIEW_BYTES = 16 * 1024 * 1024;
const MAX_SUBTITLE_BYTES = 2 * 1024 * 1024;
const MAX_ANALYSIS_BYTES = 3 * 1024 * 1024;
const WAVEFORM_BUCKETS = 1024;

export type WaveformLevel = [peak: number, rms: number];
export type TimelineInterval = [startMs: number, endMs: number];
export interface TimelineAnalysis {
  duration_ms: number;
  audio: { stream_index: number; buckets: (WaveformLevel | null)[] }[];
  bitmap: { stream_index: number; intervals: TimelineInterval[] }[];
}

const record = (value: unknown): value is Record<string, unknown> => typeof value === 'object' && value !== null;
const integer = (value: unknown, min: number, max: number): value is number =>
  typeof value === 'number' && Number.isSafeInteger(value) && value >= min && value <= max;

export function parseTimelineAnalysis(value: unknown, duration: number): TimelineAnalysis {
  const invalid = () => new Error('Invalid timeline analysis');
  if (!record(value) || value.duration_ms !== duration || !integer(duration, 1, 21_600_000)
    || !Array.isArray(value.audio) || value.audio.length > 8 || !Array.isArray(value.bitmap) || value.bitmap.length > 16) throw invalid();
  const seen = new Set<number>();
  const streamIndex = (track: unknown) => {
    if (!record(track) || !integer(track.stream_index, 0, 255) || seen.has(track.stream_index)) throw invalid();
    seen.add(track.stream_index);
    return track.stream_index;
  };
  const audio = value.audio.map((track) => {
    const stream_index = streamIndex(track);
    if (!Array.isArray(track.buckets) || track.buckets.length !== WAVEFORM_BUCKETS) throw invalid();
    const buckets = track.buckets.map((pair: unknown): WaveformLevel | null => {
      if (pair === null) return null;
      if (!Array.isArray(pair) || pair.length !== 2 || !integer(pair[0], 0, 65535) || !integer(pair[1], 0, pair[0])) throw invalid();
      return [pair[0], pair[1]];
    });
    return { stream_index, buckets };
  });
  const bitmap = value.bitmap.map((track) => {
    const stream_index = streamIndex(track);
    if (!Array.isArray(track.intervals) || track.intervals.length > 8000) throw invalid();
    let last = -1;
    const intervals = track.intervals.map((pair: unknown): TimelineInterval => {
      if (!Array.isArray(pair) || pair.length !== 2 || !integer(pair[0], last + 1, duration - 1) || !integer(pair[1], pair[0] + 1, duration)) throw invalid();
      last = pair[1];
      return [pair[0], pair[1]];
    });
    return { stream_index, intervals };
  });
  return { duration_ms: duration, audio, bitmap };
}

export async function fetchTimelineAnalysis(url: string, duration: number, signal: AbortSignal): Promise<TimelineAnalysis> {
  const bytes = await previewBytes(url, MAX_ANALYSIS_BYTES, signal);
  return parseTimelineAnalysis(JSON.parse(new TextDecoder().decode(bytes)), duration);
}

export function waveformPaths(buckets: readonly (WaveformLevel | null)[], sourceDuration: number, sourceOffset: number, duration: number) {
  const step = sourceDuration / buckets.length;
  const first = Math.max(0, Math.floor(sourceOffset / step));
  const end = Math.min(buckets.length, Math.ceil((sourceOffset + duration) / step));
  const groupSize = Math.max(1, Math.ceil((end - first) / 170));
  let peaks = '', gaps = '';
  for (let index = first; index < end;) {
    const hasSamples = buckets[index] !== null;
    let peak = 0;
    let stop = index;
    while (stop < Math.min(end, index + groupSize) && (buckets[stop] !== null) === hasSamples) {
      peak = Math.max(peak, buckets[stop]?.[0] ?? 0);
      stop++;
    }
    const start = Math.max(0, index * step - sourceOffset) / duration * 1000;
    const finish = Math.min(duration, stop * step - sourceOffset) / duration * 1000;
    const middle = (start + finish) / 2;
    const amplitude = peak / 65535 * 20;
    if (!hasSamples) gaps += `M${start.toFixed(2)},23H${finish.toFixed(2)}`;
    else if (!peak) peaks += `M${start.toFixed(2)},23H${finish.toFixed(2)}`;
    else peaks += `M${middle.toFixed(2)},${(23 - amplitude).toFixed(2)}V${(23 + amplitude).toFixed(2)}`;
    index = stop;
  }
  return { peaks, gaps };
}

export interface TimelineSource {
  asset: MediaAsset;
  partIndex?: number;
}

export function timelineSources(version: MediaVersion | undefined): TimelineSource[] {
  if (!version) return [];
  const assets = (version.assets ?? []).filter(({ id, status }) => id > 0 && (!status || status === 'active'));
  if (!version.segments?.length) return assets.map((asset) => ({ asset }));
  return [...version.segments].sort((a, b) => a.part_index - b.part_index).flatMap((segment) => {
    const asset = assets.find(({ id }) => id === segment.asset_id);
    return asset ? [{ asset, partIndex: segment.part_index }] : [];
  });
}

async function previewBytes(url: string, limit: number, signal: AbortSignal): Promise<Uint8Array> {
  const response = await fetch(api.resolveMediaUrl(url), { signal, redirect: 'error' });
  if (!response.ok || !response.body || Number(response.headers.get('Content-Length')) > limit) {
    await response.body?.cancel();
    throw new Error('Media preview unavailable');
  }
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let length = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      length += value.byteLength;
      if (length > limit) {
        await reader.cancel();
        throw new Error('Media preview exceeds its size limit');
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const bytes = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return bytes;
}

export async function fetchTimelineFrames(url: string, signal: AbortSignal): Promise<BifArchive> {
  return parseBif(await previewBytes(url, MAX_PREVIEW_BYTES, signal));
}

function assTimeMs(value: string): number {
  const parts = /^(\d+):(\d{2}):(\d{2})\.(\d{1,2})$/.exec(value.trim());
  return parts ? ((Number(parts[1]) * 60 + Number(parts[2])) * 60 + Number(parts[3])) * 1000 + Number(parts[4]!.padEnd(2, '0')) * 10 : NaN;
}

// Parse only event timing and plain text; the playback ASS renderer is not needed here.
function parseAssEvents(text: string): ParsedVttCue[] {
  const cues: ParsedVttCue[] = [];
  let columns = ['layer', 'start', 'end', 'style', 'name', 'marginl', 'marginr', 'marginv', 'effect', 'text'];
  let events = false;
  for (const line of text.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (trimmed.startsWith('[')) events = trimmed.toLowerCase() === '[events]';
    if (!events) continue;
    if (/^format:/i.test(trimmed)) {
      columns = trimmed.slice(7).split(',').map((field) => field.trim().toLowerCase());
    } else if (/^dialogue:/i.test(trimmed) && columns.at(-1) === 'text') {
      const fields = trimmed.slice(9).split(',');
      const startMs = assTimeMs(fields[columns.indexOf('start')] ?? '');
      const endMs = assTimeMs(fields[columns.indexOf('end')] ?? '');
      const plain = fields.slice(columns.length - 1).join(',').replace(/\{[^}]*\}/g, '').replace(/\\[Nn]/g, '\n').trim();
      if (plain && Number.isFinite(startMs) && Number.isFinite(endMs) && endMs > startMs) {
        cues.push({ startMs, endMs, text: plain });
      }
    }
  }
  return cues;
}

export async function fetchTimelineCues(url: string, codec: string, signal: AbortSignal): Promise<ParsedVttCue[]> {
  const { text } = decodeSubtitleBytes(await previewBytes(url, MAX_SUBTITLE_BYTES, signal));
  return codec === 'ass' || codec === 'ssa' ? parseAssEvents(text) : parseWebVttCues(text);
}

export function clipTimelineCues(cues: readonly ParsedVttCue[], sourceOffset: number, duration: number): ParsedVttCue[] {
  return cues.flatMap(({ startMs, endMs, text }) => {
    const start = Math.max(0, startMs - sourceOffset);
    const end = Math.min(duration, endMs - sourceOffset);
    return end > start ? [{ startMs: start, endMs: end, text }] : [];
  }).sort((a, b) => a.startMs - b.startMs || a.endMs - b.endMs);
}

// Each sampled filmstrip frame is a real instant within the requested source window.
export function sampleTimelineFrames(archive: BifArchive, sourceOffset: number, duration: number, maxFrames = 12): BifFrame[] {
  const frames = archive.frames.filter(({ timestampMs }) => timestampMs >= sourceOffset && timestampMs < sourceOffset + duration);
  if (frames.length <= maxFrames) return frames;
  return Array.from({ length: maxFrames }, (_, index) => frames[Math.floor(index * (frames.length - 1) / (maxFrames - 1))]!);
}

export function timelineTime(ms: number, duration: number): string {
  const time = formatTimestampMs(ms, { padHours: true });
  return duration >= 3_600_000 && ms < 3_600_000 ? `00:${time}` : time;
}
