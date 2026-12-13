// Pure WebVTT / SRT cue parser and active-cue lookup for secondary (dual) subtitles.

import type { SubtitleTrackDTO } from '../api.ts';
import { isVttOrSrtCodec, srtToWebVtt } from './vtt.ts';

export interface ParsedVttCue {
  readonly startMs: number;
  readonly endMs: number;
  readonly text: string;
}

function parseTimestampToMs(raw: string): number | null {
  const m = raw.trim().match(/^(?:(\d{1,2}):)?(\d{2}):(\d{2})[.,](\d{3})$/);
  if (!m) return null;
  const h = m[1] ? Number.parseInt(m[1], 10) : 0;
  const min = Number.parseInt(m[2]!, 10);
  const sec = Number.parseInt(m[3]!, 10);
  const ms = Number.parseInt(m[4]!, 10);
  return ((h * 60 + min) * 60 + sec) * 1000 + ms;
}

function stripVttMarkup(raw: string): string {
  return raw
    .replace(/<[^>]+>/g, '')
    .replace(/\{\\[^}]+\}/g, '')
    .replace(/&amp;/g, '&')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&nbsp;/g, ' ')
    .trim();
}

export function parseWebVttCues(rawInput: string): ParsedVttCue[] {
  const vtt = srtToWebVtt(rawInput.replace(/^﻿/, '').replace(/\r\n?/g, '\n'));
  const blocks = vtt.split(/\n{2,}/);
  const cues: ParsedVttCue[] = [];

  for (const block of blocks) {
    const lines = block
      .split('\n')
      .map((l) => l.trim())
      .filter((l) => l.length > 0);
    if (lines.length < 2) continue;

    let timeIdx = 0;
    if (!lines[0]!.includes('-->') && lines[1]!.includes('-->')) {
      timeIdx = 1;
    }
    const timeLine = lines[timeIdx];
    if (!timeLine || !timeLine.includes('-->')) continue;

    const parts = timeLine.split('-->');
    if (parts.length < 2) continue;
    const startMs = parseTimestampToMs(parts[0]!);
    const endToken = parts[1]!.trim().split(/\s+/)[0] ?? '';
    const endMs = parseTimestampToMs(endToken);
    if (startMs === null || endMs === null || endMs <= startMs) continue;

    const text = lines
      .slice(timeIdx + 1)
      .map(stripVttMarkup)
      .filter((l) => l.length > 0)
      .join('\n');
    if (!text) continue;

    cues.push({ startMs, endMs, text });
  }

  cues.sort((a, b) => a.startMs - b.startMs || a.endMs - b.endMs);
  return cues;
}

export function findActiveVttCues(
  cues: readonly ParsedVttCue[],
  positionMs: number,
  offsetMs = 0,
): string[] {
  if (cues.length === 0 || !Number.isFinite(positionMs)) return [];
  const target = positionMs - offsetMs;
  const active: string[] = [];
  for (const cue of cues) {
    if (cue.startMs > target) break;
    if (target >= cue.startMs && target < cue.endMs) {
      active.push(cue.text);
    }
  }
  return active;
}

export function listSecondarySubtitleCandidates(
  tracks: readonly SubtitleTrackDTO[] | undefined,
  primarySubIdx: number,
): SubtitleTrackDTO[] {
  if (!tracks || tracks.length === 0) return [];
  return tracks.filter(
    (t) => t.index !== primarySubIdx && Boolean(t.url) && isVttOrSrtCodec(t.codec),
  );
}
