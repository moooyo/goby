import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { api, type PlaybackSessionResponse, type SubtitleTrackDTO } from '../../lib/api.ts';
import {
  loadJassubRuntime,
  type JassubInstanceLike,
} from '../../lib/subtitles/ass/jassubRuntime.ts';
import { PgsCanvasRenderer } from '../../lib/subtitles/pgs/renderer.ts';
import { VobSubCanvasRenderer } from '../../lib/subtitles/vobsub/renderer.ts';
import {
  canRenderClientPGS,
  canRenderClientVobSub,
  disableClientASS,
  disableClientPGS,
  disableClientVobSub,
} from '../../lib/subtitles/subtitleCapabilities.ts';
import {
  applyVttBottomOffset,
  isAssCodec,
  isPgsCodec,
  isVobSubCodec,
  isVttOrSrtCodec,
  resolveAssFontUrls,
  shiftVttTimestamps,
  srtToWebVtt,
} from '../../lib/subtitles/vtt.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';

export interface UseSubtitleRendererOptions {
  videoRef: RefObject<HTMLVideoElement | null>;
  assContainerRef: RefObject<HTMLDivElement | null>;
  pgsCanvasRef: RefObject<HTMLCanvasElement | null>;
  session: PlaybackSessionResponse | null;
  selectedSubIdx: number;
  localSubtitle: LocalSubtitleTrack | null;
  subtitleOffsetMs: number;
  subBottomOffset: number;
  onNotify: (message: string) => void;
  onFallbackRenegotiate: () => void;
}

/**
 * Mounts a fresh <canvas> inside the ASS host container for each JASSUB instance.
 * JASSUB calls transferControlToOffscreen() in its constructor and removes its
 * canvas in destroy(), so reusing a single React-managed <canvas> across track or
 * episode switches throws InvalidStateError on the second instance.
 */
function mountFreshAssCanvas(host: HTMLDivElement | null): HTMLCanvasElement | undefined {
  if (!host) return undefined;
  host.replaceChildren();
  const canvas = document.createElement('canvas');
  canvas.className = 'player-ass-canvas';
  canvas.dataset.subtitleLayer = 'ass';
  canvas.setAttribute('aria-hidden', 'true');
  host.appendChild(canvas);
  return canvas;
}

export function useSubtitleRenderer({
  videoRef,
  assContainerRef,
  pgsCanvasRef,
  session,
  selectedSubIdx,
  localSubtitle,
  subtitleOffsetMs,
  subBottomOffset,
  onNotify,
  onFallbackRenegotiate,
}: UseSubtitleRendererOptions): { vttBlobUrl: string } {
  const [vttBlobUrl, setVttBlobUrl] = useState<string>('');

  const subtitleOffsetMsRef = useRef<number>(subtitleOffsetMs);
  subtitleOffsetMsRef.current = subtitleOffsetMs;
  const subBottomOffsetRef = useRef<number>(subBottomOffset);
  subBottomOffsetRef.current = subBottomOffset;
  const rawVttRef = useRef<string>('');
  const vttBlobUrlRef = useRef<string>('');
  const jassubRef = useRef<JassubInstanceLike | null>(null);
  const pgsRendererRef = useRef<PgsCanvasRenderer | null>(null);
  const vobsubRendererRef = useRef<VobSubCanvasRenderer | null>(null);

  const buildProcessedVtt = useCallback((rawVtt: string, offsetMs: number, bottomOffset: number) => {
    const shifted = shiftVttTimestamps(rawVtt, offsetMs);
    return applyVttBottomOffset(shifted, bottomOffset);
  }, []);

  // External subtitles: local temporary subtitle OR server ASS/PGS/VobSub/VTT track.
  useEffect(() => {
    const video = videoRef.current;
    const assHost = assContainerRef.current;
    const pgsCanvas = pgsCanvasRef.current;
    if (!video) return;

    if (localSubtitle) {
      const controller = new AbortController();
      let jassubInstance: JassubInstanceLike | null = null;
      let mountedAssCanvas: HTMLCanvasElement | undefined;

      if (localSubtitle.codec === 'ass') {
        rawVttRef.current = '';
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
          vttBlobUrlRef.current = '';
        }
        setVttBlobUrl('');
        void (async () => {
          try {
            const bundle = await loadJassubRuntime();
            if (controller.signal.aborted) return;
            const embeddedFontUrls = resolveAssFontUrls(session?.font_urls, (rawUrl) =>
              api.resolveMediaUrl(rawUrl),
            );
            mountedAssCanvas = mountFreshAssCanvas(assHost);
            jassubInstance = bundle.createInstance({
              video,
              canvas: mountedAssCanvas,
              subContent: localSubtitle.content,
              timeOffset: -(subtitleOffsetMsRef.current / 1000),
              workerUrl: bundle.assets.workerUrl,
              wasmUrl: bundle.assets.wasmUrl,
              modernWasmUrl: bundle.assets.modernWasmUrl,
              wasmWorkerUrl: bundle.assets.wasmWorkerUrl,
              modernWasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
              ...(embeddedFontUrls.length > 0 ? { fonts: embeddedFontUrls } : {}),
              availableFonts: { 'liberation sans': bundle.assets.defaultFontUrl },
              defaultFont: 'liberation sans',
              queryFonts: false,
              libassMemoryLimit: 64,
              libassGlyphLimit: 2048,
            });
            jassubRef.current = jassubInstance;
            await jassubInstance.ready;
          } catch (err) {
            if (!controller.signal.aborted) {
              onNotify(
                err instanceof Error
                  ? `Local ASS render error: ${err.message}`
                  : 'Unable to render local ASS subtitle.',
              );
            }
          }
        })();
      } else {
        assHost?.replaceChildren();
        rawVttRef.current = localSubtitle.content;
        const processed = buildProcessedVtt(
          localSubtitle.content,
          subtitleOffsetMsRef.current,
          subBottomOffsetRef.current,
        );
        const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
        }
        vttBlobUrlRef.current = nextUrl;
        setVttBlobUrl(nextUrl);
      }

      return () => {
        controller.abort();
        if (jassubInstance) {
          if (jassubRef.current === jassubInstance) {
            jassubRef.current = null;
          }
          void jassubInstance.destroy().catch(() => undefined);
        }
        mountedAssCanvas?.remove();
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
          vttBlobUrlRef.current = '';
        }
        rawVttRef.current = '';
      };
    }

    if (!session) {
      assHost?.replaceChildren();
      rawVttRef.current = '';
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
        vttBlobUrlRef.current = '';
      }
      setVttBlobUrl('');
      return;
    }

    const track: SubtitleTrackDTO | undefined =
      selectedSubIdx >= 0
        ? session.subtitle_tracks.find((t) => t.index === selectedSubIdx)
        : undefined;

    if (!track || (!track.url && !track.manifest_url) || session.subtitle_delivery === 'burn_in') {
      rawVttRef.current = '';
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
        vttBlobUrlRef.current = '';
      }
      setVttBlobUrl('');
      return;
    }

    let resolvedSubUrl = '';
    if (track.url) {
      try {
        resolvedSubUrl = api.resolveMediaUrl(track.url);
      } catch {
        resolvedSubUrl = '';
      }
    }
    let resolvedManifestUrl: string | undefined;
    if (track.manifest_url) {
      try {
        resolvedManifestUrl = api.resolveMediaUrl(track.manifest_url);
      } catch {
        resolvedManifestUrl = undefined;
      }
    }
    if (!resolvedSubUrl && !resolvedManifestUrl) {
      rawVttRef.current = '';
      setVttBlobUrl('');
      return;
    }

    const controller = new AbortController();
    let jassubInstance: JassubInstanceLike | null = null;
    let mountedAssCanvas: HTMLCanvasElement | undefined;
    let pgsRenderer: PgsCanvasRenderer | null = null;
    let vobsubRenderer: VobSubCanvasRenderer | null = null;

    if (isAssCodec(track.codec)) {
      rawVttRef.current = '';
      setVttBlobUrl('');
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, {
            signal: controller.signal,
            credentials: 'omit',
          });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const scriptText = await resp.text();
          if (controller.signal.aborted) return;

          const bundle = await loadJassubRuntime();
          if (controller.signal.aborted) return;

          const rawFontUrls =
            track.font_urls && track.font_urls.length > 0
              ? track.font_urls
              : session.font_urls;
          const embeddedFontUrls = resolveAssFontUrls(rawFontUrls, (rawUrl) =>
            api.resolveMediaUrl(rawUrl),
          );

          mountedAssCanvas = mountFreshAssCanvas(assHost);
          jassubInstance = bundle.createInstance({
            video,
            canvas: mountedAssCanvas,
            subContent: scriptText,
            timeOffset: -(subtitleOffsetMsRef.current / 1000),
            workerUrl: bundle.assets.workerUrl,
            wasmUrl: bundle.assets.wasmUrl,
            modernWasmUrl: bundle.assets.modernWasmUrl,
            wasmWorkerUrl: bundle.assets.wasmWorkerUrl,
            modernWasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
            ...(embeddedFontUrls.length > 0 ? { fonts: embeddedFontUrls } : {}),
            availableFonts: { 'liberation sans': bundle.assets.defaultFontUrl },
            defaultFont: 'liberation sans',
            queryFonts: false,
            libassMemoryLimit: 64,
            libassGlyphLimit: 2048,
          });
          jassubRef.current = jassubInstance;
          await jassubInstance.ready;
        } catch (err) {
          if (controller.signal.aborted) return;
          disableClientASS();
          onNotify(
            err instanceof Error
              ? `Client ASS subtitle fallback: ${err.message}`
              : 'Client ASS subtitle failed; switching to server fallback.',
          );
          onFallbackRenegotiate();
        }
      })();
    } else if (isPgsCodec(track.codec)) {
      rawVttRef.current = '';
      setVttBlobUrl('');
      if (pgsCanvas && canRenderClientPGS()) {
        const renderer = new PgsCanvasRenderer({
          video,
          canvas: pgsCanvas,
          url: resolvedSubUrl,
          manifestUrl: resolvedManifestUrl,
          resolveWindowUrl: (raw) => api.resolveMediaUrl(raw),
          timeOffsetMs: subtitleOffsetMsRef.current,
        });
        pgsRenderer = renderer;
        pgsRendererRef.current = renderer;
        void renderer.load().catch((err) => {
          if (controller.signal.aborted) return;
          disableClientPGS();
          onNotify(
            err instanceof Error
              ? `Client PGS subtitle fallback: ${err.message}`
              : 'Client PGS subtitle failed; switching to server fallback.',
          );
          onFallbackRenegotiate();
        });
      }
    } else if (isVobSubCodec(track.codec)) {
      rawVttRef.current = '';
      setVttBlobUrl('');
      if (pgsCanvas && resolvedSubUrl && canRenderClientVobSub()) {
        const renderer = new VobSubCanvasRenderer({
          video,
          canvas: pgsCanvas,
          url: resolvedSubUrl,
          timeOffsetMs: subtitleOffsetMsRef.current,
        });
        vobsubRenderer = renderer;
        vobsubRendererRef.current = renderer;
        void renderer.load().catch((err) => {
          if (controller.signal.aborted) return;
          disableClientVobSub();
          onNotify(
            err instanceof Error
              ? `Client VobSub subtitle fallback: ${err.message}`
              : 'Client VobSub subtitle failed; switching to server fallback.',
          );
          onFallbackRenegotiate();
        });
      }
    } else if (isVttOrSrtCodec(track.codec)) {
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, {
            signal: controller.signal,
            credentials: 'omit',
          });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const raw = await resp.text();
          if (controller.signal.aborted) return;
          const vtt = srtToWebVtt(raw);
          rawVttRef.current = vtt;
          const processed = buildProcessedVtt(
            vtt,
            subtitleOffsetMsRef.current,
            subBottomOffsetRef.current,
          );
          const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
          if (vttBlobUrlRef.current) {
            URL.revokeObjectURL(vttBlobUrlRef.current);
          }
          vttBlobUrlRef.current = nextUrl;
          setVttBlobUrl(nextUrl);
        } catch {
          if (!controller.signal.aborted) {
            rawVttRef.current = '';
            setVttBlobUrl('');
          }
        }
      })();
    } else {
      rawVttRef.current = '';
      setVttBlobUrl('');
    }

    return () => {
      controller.abort();
      if (jassubInstance) {
        if (jassubRef.current === jassubInstance) {
          jassubRef.current = null;
        }
        void jassubInstance.destroy().catch(() => undefined);
      }
      mountedAssCanvas?.remove();
      if (pgsRenderer) {
        if (pgsRendererRef.current === pgsRenderer) {
          pgsRendererRef.current = null;
        }
        pgsRenderer.dispose();
      }
      if (vobsubRenderer) {
        if (vobsubRendererRef.current === vobsubRenderer) {
          vobsubRendererRef.current = null;
        }
        vobsubRenderer.dispose();
      }
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
        vttBlobUrlRef.current = '';
      }
      rawVttRef.current = '';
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
    buildProcessedVtt,
  ]);

  // Apply live subtitle timing offset and vertical bottom offset without network re-fetch.
  useEffect(() => {
    if (jassubRef.current) {
      jassubRef.current.timeOffset = -(subtitleOffsetMs / 1000);
      void jassubRef.current.resize(true).catch(() => undefined);
    }
    if (pgsRendererRef.current) {
      pgsRendererRef.current.setTimeOffsetMs(subtitleOffsetMs);
    }
    if (vobsubRendererRef.current) {
      vobsubRendererRef.current.setTimeOffsetMs(subtitleOffsetMs);
    }
    if (rawVttRef.current) {
      const processed = buildProcessedVtt(rawVttRef.current, subtitleOffsetMs, subBottomOffset);
      const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
      }
      vttBlobUrlRef.current = nextUrl;
      setVttBlobUrl(nextUrl);
    }
  }, [subtitleOffsetMs, subBottomOffset, buildProcessedVtt]);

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

  return { vttBlobUrl };
}
