import { useEffect, useState } from 'react';
import { api, type PlaybackSessionResponse } from '../../lib/api.ts';
import {
  findActiveVttCues,
  parseWebVttCues,
  type ParsedVttCue,
} from '../../lib/subtitles/dualSubtitle.ts';
import type { PlaybackClock } from './playbackClock.ts';

const EMPTY_LINES: readonly string[] = [];

function sameLines(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export interface UseSecondarySubtitleOptions {
  readonly session: PlaybackSessionResponse | null;
  readonly secondarySubIdx: number;
  readonly playbackClock: PlaybackClock;
  readonly subtitleOffsetMs: number;
}

/**
 * Fetches and parses an optional secondary VTT/SRT subtitle track for dual
 * subtitle viewing (compatible alongside ASS, PGS, VobSub, or primary VTT).
 */
export function useSecondarySubtitle({
  session,
  secondarySubIdx,
  playbackClock,
  subtitleOffsetMs,
}: UseSecondarySubtitleOptions): readonly string[] {
  const [cues, setCues] = useState<ParsedVttCue[]>([]);
  const [lines, setLines] = useState<readonly string[]>(EMPTY_LINES);

  useEffect(() => {
    if (!session || secondarySubIdx < 0) {
      setCues([]);
      return;
    }
    const track = session.subtitle_tracks.find((t) => t.index === secondarySubIdx);
    if (!track?.url) {
      setCues([]);
      return;
    }
    let resolvedUrl = '';
    try {
      resolvedUrl = api.resolveMediaUrl(track.url);
    } catch {
      setCues([]);
      return;
    }

    const controller = new AbortController();
    fetch(resolvedUrl, { signal: controller.signal, credentials: 'omit' })
      .then((resp) => {
        if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
        return resp.text();
      })
      .then((raw) => {
        if (!controller.signal.aborted) {
          setCues(parseWebVttCues(raw));
        }
      })
      .catch(() => {
        if (!controller.signal.aborted) {
          setCues([]);
        }
      });

    return () => controller.abort();
  }, [session, secondarySubIdx]);

  useEffect(() => {
    if (cues.length === 0) {
      setLines((prev) => (prev.length === 0 ? prev : EMPTY_LINES));
      return;
    }
    const update = (posMs: number) => {
      const next = findActiveVttCues(cues, posMs, subtitleOffsetMs);
      setLines((prev) => (sameLines(prev, next) ? prev : next.length === 0 ? EMPTY_LINES : next));
    };
    update(playbackClock.getPositionMs());
    return playbackClock.subscribe(update);
  }, [cues, playbackClock, subtitleOffsetMs]);

  return lines;
}
