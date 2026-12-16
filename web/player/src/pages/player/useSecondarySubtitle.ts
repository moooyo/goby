import { useEffect, useRef, useState, type RefObject } from 'react';
import { api, type PlaybackSessionResponse } from '../../lib/api.ts';
import {
  findActiveVttCues,
  parseWebVttCues,
  type ParsedVttCue,
} from '../../lib/subtitles/dualSubtitle.ts';
import { VideoFrameSync, type VideoFrameSyncEvent } from '../../lib/subtitles/frameSync.ts';
import { normalizeStableSubtitleUrl } from '../../lib/subtitles/adapters/index.ts';
import type { PlaybackClock } from './playbackClock.ts';

const EMPTY_LINES: readonly string[] = [];

function sameLines(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export interface ResolvedSecondarySubtitleSource {
  readonly url: string;
  readonly identityKey: string;
}

/**
 * Resolves the secondary VTT/SRT subtitle track URL alongside a ticket-stripped
 * stable identity key so audio/quality renegotiations never re-fetch the file.
 */
export function resolveSecondarySubtitleSource(
  session: Pick<PlaybackSessionResponse, 'subtitle_tracks'> | null,
  secondarySubIdx: number,
  resolveMediaUrl: (rawUrl: string) => string = (raw) => api.resolveMediaUrl(raw),
): ResolvedSecondarySubtitleSource | null {
  if (!session || secondarySubIdx < 0) {
    return null;
  }
  const track = session.subtitle_tracks.find((t) => t.index === secondarySubIdx);
  if (!track?.url) {
    return null;
  }
  let resolvedUrl = '';
  try {
    resolvedUrl = resolveMediaUrl(track.url);
  } catch {
    return null;
  }
  if (!resolvedUrl) {
    return null;
  }
  return {
    url: resolvedUrl,
    identityKey: `vtt:server:${normalizeStableSubtitleUrl(resolvedUrl)}`,
  };
}

export interface UseSecondarySubtitleOptions {
  readonly session: PlaybackSessionResponse | null;
  readonly secondarySubIdx: number;
  readonly videoRef?: RefObject<HTMLVideoElement | null>;
  readonly playbackClock?: PlaybackClock;
  readonly subtitleOffsetMs: number;
}

/**
 * Fetches and parses an optional secondary VTT/SRT subtitle track for dual
 * subtitle viewing (compatible alongside ASS, PGS, VobSub, or primary VTT).
 *
 * Uses a ticket-stripped identity key so session renegotiations do not re-fetch
 * the secondary VTT, and synchronizes cues via `VideoFrameSync` whenever a
 * `<video>` element is available (matching primary `VttSubtitleAdapter`).
 */
export function useSecondarySubtitle({
  session,
  secondarySubIdx,
  videoRef,
  playbackClock,
  subtitleOffsetMs,
}: UseSecondarySubtitleOptions): readonly string[] {
  const [cues, setCues] = useState<ParsedVttCue[]>([]);
  const [lines, setLines] = useState<readonly string[]>(EMPTY_LINES);

  const resolvedSource = resolveSecondarySubtitleSource(session, secondarySubIdx);
  const sourceIdentityKey = resolvedSource?.identityKey ?? 'none';
  const resolvedUrlRef = useRef<string>(resolvedSource?.url ?? '');
  resolvedUrlRef.current = resolvedSource?.url ?? '';

  const prerollMs = session?.native_stream?.preroll_ms ?? 0;

  useEffect(() => {
    const resolvedUrl = resolvedUrlRef.current;
    if (sourceIdentityKey === 'none' || !resolvedUrl) {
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
  }, [sourceIdentityKey]);

  useEffect(() => {
    if (cues.length === 0) {
      setLines((prev) => (prev.length === 0 ? prev : EMPTY_LINES));
      return;
    }

    const applyPosition = (posMs: number, offsetMs: number) => {
      const next = findActiveVttCues(cues, posMs, offsetMs);
      setLines((prev) => (sameLines(prev, next) ? prev : next.length === 0 ? EMPTY_LINES : next));
    };

    const video = videoRef?.current ?? null;
    if (video) {
      const handleFrame = (event: VideoFrameSyncEvent) => {
        applyPosition(event.mediaTimeSec * 1000, subtitleOffsetMs);
      };
      const frameSync = new VideoFrameSync({
        video,
        onFrame: handleFrame,
        listenWindowResize: false,
      });
      frameSync.start();
      applyPosition((Number.isFinite(video.currentTime) ? video.currentTime : 0) * 1000, subtitleOffsetMs);
      return () => {
        frameSync.stop();
      };
    }

    if (!playbackClock) {
      setLines((prev) => (prev.length === 0 ? prev : EMPTY_LINES));
      return;
    }

    // Presentation-clock fallback (already preroll-adjusted).
    const clockOffsetMs = subtitleOffsetMs - prerollMs;
    const updateFromClock = (posMs: number) => applyPosition(posMs, clockOffsetMs);
    updateFromClock(playbackClock.getPositionMs());
    return playbackClock.subscribe(updateFromClock);
  }, [cues, videoRef, playbackClock, subtitleOffsetMs, prerollMs]);

  return lines;
}
