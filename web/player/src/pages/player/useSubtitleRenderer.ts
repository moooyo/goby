import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { api, type PlaybackSessionResponse, type SubtitleTrackDTO } from '../../lib/api.ts';
import {
  loadJassubRuntime,
  type JassubInstanceLike,
} from '../../lib/subtitles/ass/jassubRuntime.ts';
import { PgsCanvasRenderer, type SubtitleVideoFitMode } from '../../lib/subtitles/pgs/renderer.ts';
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

function isTransientSubtitleFetchError(err: unknown): boolean {
  if (!(err instanceof Error)) return false;
  if (err.name === 'TypeError') return true; // Network offline / connection reset
  const m = /^HTTP (\d{3})\b/.exec(err.message);
  if (m) {
    const code = Number(m[1]);
    return code === 429 || (code >= 500 && code <= 599);
  }
  return false;
}

interface VttCueBaseline {
  readonly cue: VTTCue;
  readonly origStart: number;
  readonly origEnd: number;
  readonly origLine: number | 'auto';
  readonly hadExplicitLine: boolean;
}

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
  const rawVttRef = useRef<string>('');
  const vttBlobUrlRef = useRef<string>('');
  const vttAppliedOffsetMsRef = useRef<number>(0);
  const vttAppliedBottomOffsetRef = useRef<number>(0);
  const vttBaselineRef = useRef<{ url: string; entries: VttCueBaseline[] } | null>(null);
  const vttBlobSyncTimerRef = useRef<number | null>(null);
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
      let localPgsRenderer: PgsCanvasRenderer | null = null;

      if (localSubtitle.codec === 'pgs' && localSubtitle.objectUrl) {
        assHost?.replaceChildren();
        rawVttRef.current = '';
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
          vttBlobUrlRef.current = '';
        }
        vttBaselineRef.current = null;
        setVttBlobUrl('');
        if (pgsCanvas) {
          const renderer = new PgsCanvasRenderer({
            video,
            canvas: pgsCanvas,
            url: localSubtitle.objectUrl,
            timeOffsetMs: subtitleOffsetMsRef.current,
            videoFit: videoFitRef.current,
          });
          localPgsRenderer = renderer;
          pgsRendererRef.current = renderer;
          void renderer.load().catch((err) => {
            if (!controller.signal.aborted) {
              onNotify(
                err instanceof Error
                  ? `Local PGS render error: ${err.message}`
                  : 'Unable to render local PGS subtitle.',
              );
            }
          });
        }
      } else if (localSubtitle.codec === 'ass') {
        rawVttRef.current = '';
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
          vttBlobUrlRef.current = '';
        }
        vttBaselineRef.current = null;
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
        const appliedOffset = subtitleOffsetMsRef.current;
        const appliedBottom = subBottomOffsetRef.current;
        const processed = buildProcessedVtt(localSubtitle.content, appliedOffset, appliedBottom);
        const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
        }
        vttBlobUrlRef.current = nextUrl;
        vttAppliedOffsetMsRef.current = appliedOffset;
        vttAppliedBottomOffsetRef.current = appliedBottom;
        vttBaselineRef.current = null;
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
        if (localPgsRenderer) {
          if (pgsRendererRef.current === localPgsRenderer) {
            pgsRendererRef.current = null;
          }
          localPgsRenderer.dispose();
        }
        mountedAssCanvas?.remove();
        if (vttBlobUrlRef.current) {
          URL.revokeObjectURL(vttBlobUrlRef.current);
          vttBlobUrlRef.current = '';
        }
        vttBaselineRef.current = null;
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
          if (isTransientSubtitleFetchError(err)) {
            onNotify(
              err instanceof Error
                ? `Temporary subtitle network error (${err.message}); please retry.`
                : 'Temporary subtitle network error; please retry.',
            );
            return;
          }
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
          videoFit: videoFitRef.current,
        });
        pgsRenderer = renderer;
        pgsRendererRef.current = renderer;
        void renderer.load().catch((err) => {
          if (controller.signal.aborted) return;
          if (isTransientSubtitleFetchError(err)) {
            onNotify(
              err instanceof Error
                ? `Temporary PGS subtitle network error (${err.message}).`
                : 'Temporary PGS subtitle network error.',
            );
            return;
          }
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
          videoFit: videoFitRef.current,
        });
        vobsubRenderer = renderer;
        vobsubRendererRef.current = renderer;
        void renderer.load().catch((err) => {
          if (controller.signal.aborted) return;
          if (isTransientSubtitleFetchError(err)) {
            onNotify(
              err instanceof Error
                ? `Temporary VobSub network error (${err.message}).`
                : 'Temporary VobSub network error.',
            );
            return;
          }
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
          const appliedOffset = subtitleOffsetMsRef.current;
          const appliedBottom = subBottomOffsetRef.current;
          const processed = buildProcessedVtt(vtt, appliedOffset, appliedBottom);
          const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
          if (vttBlobUrlRef.current) {
            URL.revokeObjectURL(vttBlobUrlRef.current);
          }
          vttBlobUrlRef.current = nextUrl;
          vttAppliedOffsetMsRef.current = appliedOffset;
          vttAppliedBottomOffsetRef.current = appliedBottom;
          vttBaselineRef.current = null;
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

  // Keep PGS/VobSub overlay geometry aligned when cycling Contain / Cover / Fill zoom modes.
  useEffect(() => {
    pgsRendererRef.current?.setVideoFit(videoFit);
    vobsubRendererRef.current?.setVideoFit(videoFit);
  }, [videoFit]);

  // Apply live subtitle timing offset and vertical bottom offset without network re-fetch.
  useEffect(() => {
    if (jassubRef.current) {
      jassubRef.current.timeOffset = -(subtitleOffsetMs / 1000);
      void jassubRef.current.ready
        .then(() => jassubRef.current?.resize(true))
        .catch(() => undefined);
    }
    if (pgsRendererRef.current) {
      pgsRendererRef.current.setTimeOffsetMs(subtitleOffsetMs);
    }
    if (vobsubRendererRef.current) {
      vobsubRendererRef.current.setTimeOffsetMs(subtitleOffsetMs);
    }
    if (rawVttRef.current && vttBlobUrlRef.current) {
      // Skip redundant rebuild if the Blob was just created with these exact values.
      if (
        subtitleOffsetMs === vttAppliedOffsetMsRef.current &&
        subBottomOffset === vttAppliedBottomOffsetRef.current
      ) {
        return;
      }

      // Fast path: mutate loaded VTTCue instances in-place to avoid remounting
      // <track> and flickering on every slider tick.
      const video = videoRef.current;
      const activeTrack =
        video?.textTracks && video.textTracks.length > 0
          ? video.textTracks[video.textTracks.length - 1]
          : null;
      const cueList = activeTrack?.cues;
      if (cueList && cueList.length > 0) {
        if (!vttBaselineRef.current || vttBaselineRef.current.url !== vttBlobUrlRef.current) {
          const baseOffsetSec = vttAppliedOffsetMsRef.current / 1000;
          const baseBottom = vttAppliedBottomOffsetRef.current;
          const entries: VttCueBaseline[] = [];
          for (let i = 0; i < cueList.length; i += 1) {
            const cue = cueList[i] as VTTCue;
            const origLine = cue.line;
            const hadExplicitLine =
              baseBottom > 0
                ? origLine !== 'auto' && origLine !== Math.max(50, Math.min(96, 96 - Math.round(baseBottom)))
                : origLine !== 'auto';
            entries.push({
              cue,
              origStart: Math.max(0, cue.startTime - baseOffsetSec),
              origEnd: Math.max(0.001, cue.endTime - baseOffsetSec),
              origLine: hadExplicitLine ? origLine : 'auto',
              hadExplicitLine,
            });
          }
          vttBaselineRef.current = { url: vttBlobUrlRef.current, entries };
        }
        const deltaSec = subtitleOffsetMs / 1000;
        const clampedBottom = Math.round(Math.min(16, Math.max(0, subBottomOffset)));
        const nextLine: number | 'auto' =
          clampedBottom > 0 ? Math.max(50, Math.min(96, 96 - clampedBottom)) : 'auto';
        for (const entry of vttBaselineRef.current.entries) {
          const nextStart = Math.max(0, entry.origStart + deltaSec);
          const nextEnd = Math.max(nextStart + 0.001, entry.origEnd + deltaSec);
          entry.cue.startTime = nextStart;
          entry.cue.endTime = nextEnd;
          if (!entry.hadExplicitLine) {
            entry.cue.line = nextLine;
          }
        }
        vttAppliedOffsetMsRef.current = subtitleOffsetMs;
        vttAppliedBottomOffsetRef.current = subBottomOffset;

        // Debounce syncing the underlying Blob URL once slider movement settles so
        // native fullscreen / PiP re-reads also observe the finalized VTT payload.
        if (vttBlobSyncTimerRef.current !== null) {
          window.clearTimeout(vttBlobSyncTimerRef.current);
        }
        const capturedRaw = rawVttRef.current;
        const capturedOffset = subtitleOffsetMs;
        const capturedBottom = subBottomOffset;
        vttBlobSyncTimerRef.current = window.setTimeout(() => {
          vttBlobSyncTimerRef.current = null;
          if (rawVttRef.current !== capturedRaw || !rawVttRef.current) return;
          const processed = buildProcessedVtt(capturedRaw, capturedOffset, capturedBottom);
          const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
          if (vttBlobUrlRef.current) {
            URL.revokeObjectURL(vttBlobUrlRef.current);
          }
          vttBlobUrlRef.current = nextUrl;
          vttBaselineRef.current = null;
          setVttBlobUrl(nextUrl);
        }, 250);
        return () => {
          if (vttBlobSyncTimerRef.current !== null) {
            window.clearTimeout(vttBlobSyncTimerRef.current);
            vttBlobSyncTimerRef.current = null;
          }
        };
      }

      // Fallback when browser has not yet parsed VTTCue objects: regenerate Blob URL.
      const processed = buildProcessedVtt(rawVttRef.current, subtitleOffsetMs, subBottomOffset);
      const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
      URL.revokeObjectURL(vttBlobUrlRef.current);
      vttBlobUrlRef.current = nextUrl;
      vttAppliedOffsetMsRef.current = subtitleOffsetMs;
      vttAppliedBottomOffsetRef.current = subBottomOffset;
      vttBaselineRef.current = null;
      setVttBlobUrl(nextUrl);
    }
    return undefined;
  }, [videoRef, subtitleOffsetMs, subBottomOffset, buildProcessedVtt]);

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
    pgsRendererRef.current?.setVideoFit(fit);
    vobsubRendererRef.current?.setVideoFit(fit);
  }, []);

  return { vttBlobUrl, setVideoFit };
}
