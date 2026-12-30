import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { api, type PlaybackSessionResponse } from '../../lib/api.ts';
import type { SubtitleVideoFitMode } from '../../lib/subtitles/bitmap/renderer.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';
import {
  createSubtitleAdapter,
  getSubtitleSourceIdentityKey,
  resolveSubtitleSource,
  type ResolvedSubtitleSource,
  type SubtitleAdapter,
} from '../../lib/subtitles/adapters/index.ts';

export interface UseSubtitleRendererOptions {
  videoRef: RefObject<HTMLVideoElement | null>;
  assContainerRef: RefObject<HTMLDivElement | null>;
  pgsCanvasRef: RefObject<HTMLCanvasElement | null>;
  session: PlaybackSessionResponse | null;
  selectedSubIdx: number;
  localSubtitle: LocalSubtitleTrack | null;
  initialTimeSec?: number;
  subtitleOffsetMs: number;
  subBottomOffset: number;
  videoFit?: SubtitleVideoFitMode;
  onNotify: (message: string) => void;
  onFallbackRenegotiate: () => void;
}

const resolveMediaUrl = (rawUrl: string): string => api.resolveMediaUrl(rawUrl);

const EMPTY_VTT_LINES: readonly string[] = [];

export function useSubtitleRenderer({
  videoRef,
  assContainerRef,
  pgsCanvasRef,
  session,
  selectedSubIdx,
  localSubtitle,
  initialTimeSec,
  subtitleOffsetMs,
  subBottomOffset,
  videoFit,
  onNotify,
  onFallbackRenegotiate,
}: UseSubtitleRendererOptions): {
  vttBlobUrl: string;
  primaryVttLines: readonly string[];
  resolvedSubtitleKind: ResolvedSubtitleSource['kind'] | null;
  setVideoFit: (fit: SubtitleVideoFitMode) => void;
} {
  const [vttBlobUrl, setVttBlobUrl] = useState<string>('');
  const [primaryVttLines, setPrimaryVttLines] = useState<readonly string[]>(EMPTY_VTT_LINES);

  const initialTimeSecRef = useRef<number>(initialTimeSec ?? 0);
  initialTimeSecRef.current = initialTimeSec ?? 0;
  const subtitleOffsetMsRef = useRef<number>(subtitleOffsetMs);
  subtitleOffsetMsRef.current = subtitleOffsetMs;
  const subBottomOffsetRef = useRef<number>(subBottomOffset);
  subBottomOffsetRef.current = subBottomOffset;
  const videoFitRef = useRef<SubtitleVideoFitMode>(videoFit ?? 'contain');
  if (videoFit !== undefined) {
    videoFitRef.current = videoFit;
  }
  const onNotifyRef = useRef(onNotify);
  onNotifyRef.current = onNotify;
  const onFallbackRenegotiateRef = useRef(onFallbackRenegotiate);
  onFallbackRenegotiateRef.current = onFallbackRenegotiate;
  const adapterRef = useRef<SubtitleAdapter | null>(null);

  const resolvedSource = resolveSubtitleSource({
    session,
    selectedSubIdx,
    localSubtitle,
    resolveMediaUrl,
  });
  const sourceIdentityKey = getSubtitleSourceIdentityKey(resolvedSource);
  const resolvedSourceRef = useRef<ResolvedSubtitleSource | null>(resolvedSource);
  resolvedSourceRef.current = resolvedSource;
  const sourceRawKey =
    resolvedSource && resolvedSource.kind === 'pgs' && resolvedSource.origin === 'server'
      ? `${resolvedSource.url}\0${resolvedSource.manifestUrl ?? ''}`
      : '';

  // Select and mount the active SubtitleAdapter (local file or server VTT/ASS/PGS/VobSub).
  // Keyed strictly on the stable resolved subtitle source identity so audio or quality
  // renegotiations do not tear down and recompile the 2.1 MB JASSUB WASM runtime.
  useEffect(() => {
    const video = videoRef.current;
    const assHost = assContainerRef.current;
    const bitmapCanvas = pgsCanvasRef.current;
    if (!video) return;

    const source = resolvedSourceRef.current;
    if (!source) {
      assHost?.replaceChildren();
      setVttBlobUrl('');
      setPrimaryVttLines(EMPTY_VTT_LINES);
      return;
    }

    let cancelled = false;
    let mountedAdapter: SubtitleAdapter | null = null;

    void createSubtitleAdapter(source, { resolveMediaUrl })
      .then((adapter) => {
        if (cancelled) {
          adapter.destroy();
          return;
        }
        mountedAdapter = adapter;
        adapterRef.current = adapter;

        const latestSource = resolvedSourceRef.current;
        if (latestSource && latestSource !== source) {
          adapter.update({ source: latestSource });
        }

        adapter.mount({
          video,
          assHost,
          bitmapCanvas,
          initialTimeSec: initialTimeSecRef.current,
          offsetMs: subtitleOffsetMsRef.current,
          bottomOffset: subBottomOffsetRef.current,
          videoFit: videoFitRef.current,
          onVttBlobUrlChange: setVttBlobUrl,
          onVttLinesChange: setPrimaryVttLines,
          onNotify: (msg) => onNotifyRef.current(msg),
          onFallbackRenegotiate: () => onFallbackRenegotiateRef.current(),
        });
      })
      .catch((err) => {
        if (cancelled) return;
        onNotifyRef.current(
          err instanceof Error
            ? `字幕渲染器加载失败：${err.message}`
            : '字幕渲染器加载失败。',
        );
      });

    return () => {
      cancelled = true;
      if (mountedAdapter) {
        if (adapterRef.current === mountedAdapter) {
          adapterRef.current = null;
        }
        mountedAdapter.destroy();
        mountedAdapter = null;
      }
    };
  }, [videoRef, assContainerRef, pgsCanvasRef, sourceIdentityKey]);

  // Propagate refreshed signed media tickets to mounted windowed PGS sources
  // when the playback session renegotiates without changing the subtitle identity.
  useEffect(() => {
    if (!sourceRawKey || !resolvedSourceRef.current) return;
    adapterRef.current?.update({ source: resolvedSourceRef.current });
  }, [sourceIdentityKey, sourceRawKey]);

  // Keep overlay geometry aligned when cycling Contain / Cover / Fill zoom modes.
  useEffect(() => {
    if (videoFit !== undefined) {
      adapterRef.current?.update({ videoFit });
    }
  }, [videoFit]);

  // Apply live subtitle timing offset and vertical bottom offset without network re-fetch.
  useEffect(() => {
    adapterRef.current?.setOffset(subtitleOffsetMs, subBottomOffset);
  }, [subtitleOffsetMs, subBottomOffset]);

  // Synchronize HTMLMediaElement.textTracks mode so dynamically mounted/removed WebVTT
  // <track> elements immediately display cues or turn completely off in Chromium/WebKit.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;

    const syncTracks = () => {
      const tracks = video.textTracks;
      if (!tracks) return;
      if (!vttBlobUrl) {
        for (let i = 0; i < tracks.length; i += 1) {
          tracks[i]!.mode = 'disabled';
        }
        return;
      }
      for (let i = 0; i < tracks.length; i += 1) {
        tracks[i]!.mode = i === tracks.length - 1 ? 'showing' : 'disabled';
      }
    };

    syncTracks();
    const list = video.textTracks;
    list?.addEventListener?.('addtrack', syncTracks);
    return () => {
      list?.removeEventListener?.('addtrack', syncTracks);
    };
  }, [videoRef, vttBlobUrl, selectedSubIdx, sourceIdentityKey]);

  const setVideoFit = useCallback((fit: SubtitleVideoFitMode) => {
    videoFitRef.current = fit;
    adapterRef.current?.update({ videoFit: fit });
  }, []);

  return {
    vttBlobUrl,
    primaryVttLines,
    resolvedSubtitleKind: resolvedSource?.kind ?? null,
    setVideoFit,
  };
}
