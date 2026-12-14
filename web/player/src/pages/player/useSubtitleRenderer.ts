import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { api, type PlaybackSessionResponse } from '../../lib/api.ts';
import { loadJassubRuntime } from '../../lib/subtitles/ass/jassubRuntime.ts';
import type { SubtitleVideoFitMode } from '../../lib/subtitles/pgs/renderer.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';
import {
  createSubtitleAdapter,
  resolveSubtitleSource,
  type SubtitleAdapter,
} from '../../lib/subtitles/adapters/index.ts';

export interface UseSubtitleRendererOptions {
  videoRef: RefObject<HTMLVideoElement | null>;
  assContainerRef: RefObject<HTMLDivElement | null>;
  pgsCanvasRef: RefObject<HTMLCanvasElement | null>;
  session: PlaybackSessionResponse | null;
  selectedSubIdx: number;
  localSubtitle: LocalSubtitleTrack | null;
  subtitleOffsetMs: number;
  subBottomOffset: number;
  videoFit?: SubtitleVideoFitMode;
  onNotify: (message: string) => void;
  onFallbackRenegotiate: () => void;
}

const resolveMediaUrl = (rawUrl: string): string => api.resolveMediaUrl(rawUrl);

export function useSubtitleRenderer({
  videoRef,
  assContainerRef,
  pgsCanvasRef,
  session,
  selectedSubIdx,
  localSubtitle,
  subtitleOffsetMs,
  subBottomOffset,
  videoFit = 'contain',
  onNotify,
  onFallbackRenegotiate,
}: UseSubtitleRendererOptions): { vttBlobUrl: string; setVideoFit: (fit: SubtitleVideoFitMode) => void } {
  const [vttBlobUrl, setVttBlobUrl] = useState<string>('');

  const subtitleOffsetMsRef = useRef<number>(subtitleOffsetMs);
  subtitleOffsetMsRef.current = subtitleOffsetMs;
  const subBottomOffsetRef = useRef<number>(subBottomOffset);
  subBottomOffsetRef.current = subBottomOffset;
  const videoFitRef = useRef<SubtitleVideoFitMode>(videoFit);
  videoFitRef.current = videoFit;
  const adapterRef = useRef<SubtitleAdapter | null>(null);

  // Select and mount the active SubtitleAdapter (local file or server VTT/ASS/PGS/VobSub).
  useEffect(() => {
    const video = videoRef.current;
    const assHost = assContainerRef.current;
    const bitmapCanvas = pgsCanvasRef.current;
    if (!video) return;

    const source = resolveSubtitleSource({
      session,
      selectedSubIdx,
      localSubtitle,
      resolveMediaUrl,
    });

    if (!source) {
      assHost?.replaceChildren();
      setVttBlobUrl('');
      return;
    }

    const adapter = createSubtitleAdapter(source, {
      loadAssRuntime: loadJassubRuntime,
      resolveMediaUrl,
    });
    adapterRef.current = adapter;

    adapter.mount({
      video,
      assHost,
      bitmapCanvas,
      offsetMs: subtitleOffsetMsRef.current,
      bottomOffset: subBottomOffsetRef.current,
      videoFit: videoFitRef.current,
      onVttBlobUrlChange: setVttBlobUrl,
      onNotify,
      onFallbackRenegotiate,
    });

    return () => {
      if (adapterRef.current === adapter) {
        adapterRef.current = null;
      }
      adapter.destroy();
    };
  }, [
    videoRef,
    assContainerRef,
    pgsCanvasRef,
    session,
    selectedSubIdx,
    localSubtitle,
    onNotify,
    onFallbackRenegotiate,
  ]);

  // Keep overlay geometry aligned when cycling Contain / Cover / Fill zoom modes.
  useEffect(() => {
    adapterRef.current?.update({ videoFit });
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
  }, [videoRef, vttBlobUrl, selectedSubIdx, session]);

  const setVideoFit = useCallback((fit: SubtitleVideoFitMode) => {
    videoFitRef.current = fit;
    adapterRef.current?.update({ videoFit: fit });
  }, []);

  return { vttBlobUrl, setVideoFit };
}
