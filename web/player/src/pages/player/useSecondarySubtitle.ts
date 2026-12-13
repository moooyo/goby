import { useEffect, useMemo, useState } from 'react';
import { api, type PlaybackSessionResponse } from '../../lib/api.ts';
import {
  findActiveVttCues,
  parseWebVttCues,
  type ParsedVttCue,
} from '../../lib/subtitles/dualSubtitle.ts';

export interface UseSecondarySubtitleOptions {
  readonly session: PlaybackSessionResponse | null;
  readonly secondarySubIdx: number;
  readonly positionMs: number;
  readonly subtitleOffsetMs: number;
}

/**
 * Fetches and parses an optional secondary VTT/SRT subtitle track for dual
 * subtitle viewing (compatible alongside ASS, PGS, VobSub, or primary VTT).
 */
export function useSecondarySubtitle({
  session,
  secondarySubIdx,
  positionMs,
  subtitleOffsetMs,
}: UseSecondarySubtitleOptions): readonly string[] {
  const [cues, setCues] = useState<ParsedVttCue[]>([]);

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

  return useMemo(
    () => findActiveVttCues(cues, positionMs, subtitleOffsetMs),
    [cues, positionMs, subtitleOffsetMs],
  );
}
