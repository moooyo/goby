import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type Dispatch,
  type MutableRefObject,
  type RefObject,
  type SetStateAction,
} from 'react';
import type { IconName } from '../../components/Icons';
import { VideoAudioEnhancer, type AudioEnhanceMode } from '../../lib/audioEnhancer.ts';
import { msToSeconds, secondsToMs } from '../../lib/format.ts';
import { togglePlayerFullscreen, type FullscreenVideoLike } from '../../lib/fullscreen.ts';
import { saveLocalPlaybackPrefs } from '../../lib/preferences.ts';
import { formatPlaybackSpeedLabel } from '../../lib/upNext.ts';
import { formatVideoFitLabel, nextVideoFitMode, type VideoFitMode } from '../../lib/videoFit.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';

interface DocumentPipApi {
  window?: Window | null;
  requestWindow(options?: { width?: number; height?: number }): Promise<Window>;
}

type SafariPipVideo = HTMLVideoElement & {
  webkitSupportsPresentationMode?: (mode: string) => boolean;
  webkitPresentationMode?: string;
  webkitSetPresentationMode?: (mode: string) => void;
};

export interface UsePlayerTransportOptions {
  stageRef: RefObject<HTMLDivElement | null>;
  viewportRef?: RefObject<HTMLDivElement | null>;
  videoRef: RefObject<HTMLVideoElement | null>;
  latestPosMsRef: MutableRefObject<number>;
  latestDurMsRef: MutableRefObject<number>;
  mutedRef: MutableRefObject<boolean>;
  playbackRateRef: MutableRefObject<number>;
  onPositionMs: (ms: number) => void;
  setVolume: Dispatch<SetStateAction<number>>;
  setMuted: Dispatch<SetStateAction<boolean>>;
  setPlaybackRate: Dispatch<SetStateAction<number>>;
  setIsPip?: Dispatch<SetStateAction<boolean>>;
  hasCustomSubtitleOverlay?: boolean;
  vttBlobUrl: string;
  selectedSubIdx: number;
  localSubtitle: LocalSubtitleTrack | null;
  flashHud: (label: string, icon?: IconName) => void;
  onNotify: (message: string) => void;
}

export function usePlayerTransport({
  stageRef,
  viewportRef,
  videoRef,
  latestPosMsRef,
  latestDurMsRef,
  mutedRef,
  playbackRateRef,
  onPositionMs,
  setVolume,
  setMuted,
  setPlaybackRate,
  setIsPip,
  hasCustomSubtitleOverlay = false,
  vttBlobUrl,
  selectedSubIdx,
  localSubtitle,
  flashHud,
  onNotify,
}: UsePlayerTransportOptions) {
  const [videoFit, setVideoFit] = useState<VideoFitMode>('contain');
  const [longPressBoostRate, setLongPressBoostRate] = useState<number | null>(null);
  const [nightAudioMode, setNightAudioMode] = useState<AudioEnhanceMode>('off');
  const [isFullscreen, setIsFullscreen] = useState(false);
  const videoFitRef = useRef<VideoFitMode>(videoFit);
  videoFitRef.current = videoFit;
  const nightAudioModeRef = useRef<AudioEnhanceMode>(nightAudioMode);
  nightAudioModeRef.current = nightAudioMode;
  const audioEnhancerRef = useRef<VideoAudioEnhancer | null>(null);
  const docPipWindowRef = useRef<Window | null>(null);
  const docPipPlaceholderRef = useRef<Comment | null>(null);

  const restoreDocPip = useCallback(() => {
    const viewport = viewportRef?.current;
    const placeholder = docPipPlaceholderRef.current;
    if (viewport && placeholder && placeholder.parentNode) {
      placeholder.parentNode.insertBefore(viewport, placeholder);
      placeholder.remove();
    }
    docPipPlaceholderRef.current = null;
    if (docPipWindowRef.current && !docPipWindowRef.current.closed) {
      try {
        docPipWindowRef.current.close();
      } catch {
        // Ignore close race.
      }
    }
    docPipWindowRef.current = null;
    setIsPip?.(false);
  }, [viewportRef, setIsPip]);

  useEffect(() => {
    return () => {
      restoreDocPip();
      audioEnhancerRef.current?.destroy();
      audioEnhancerRef.current = null;
    };
  }, [restoreDocPip]);

  // Synchronize fullscreen state across standard Fullscreen API and iOS Safari video fullscreen.
  useEffect(() => {
    const syncFs = () => {
      if (typeof document === 'undefined') return;
      const doc = document as Document & { webkitFullscreenElement?: Element | null };
      setIsFullscreen(Boolean(doc.fullscreenElement || doc.webkitFullscreenElement));
    };
    document.addEventListener('fullscreenchange', syncFs);
    document.addEventListener('webkitfullscreenchange', syncFs);
    return () => {
      document.removeEventListener('fullscreenchange', syncFs);
      document.removeEventListener('webkitfullscreenchange', syncFs);
    };
  }, []);

  // Keep active native WebVTT track visible when iOS Safari enters native video fullscreen.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const onWebkitBeginFullscreen = () => {
      setIsFullscreen(true);
      if (video.textTracks && video.textTracks.length > 0 && vttBlobUrl) {
        const lastIdx = video.textTracks.length - 1;
        for (let i = 0; i < video.textTracks.length; i += 1) {
          const tt = video.textTracks[i];
          if (tt) {
            tt.mode = i === lastIdx ? 'showing' : 'disabled';
          }
        }
      }
    };
    const onWebkitEndFullscreen = () => {
      setIsFullscreen(false);
    };
    video.addEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    video.addEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    return () => {
      video.removeEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
      video.removeEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    };
  }, [videoRef, vttBlobUrl]);

  const togglePlayPause = useCallback(
    (showHud = false) => {
      const video = videoRef.current;
      if (!video) return;
      if (video.paused) {
        if (showHud) flashHud('Play', 'play');
        void video.play().catch(() => undefined);
      } else {
        if (showHud) flashHud('Paused', 'pause');
        video.pause();
      }
    },
    [videoRef, flashHud],
  );

  const seekByMs = useCallback(
    (deltaMs: number, showHud = false) => {
      const video = videoRef.current;
      if (!video) return;
      const maxSec =
        Number.isFinite(video.duration) && video.duration > 0
          ? video.duration
          : msToSeconds(latestDurMsRef.current);
      const nextSec = Math.max(
        0,
        Math.min(maxSec || Number.MAX_SAFE_INTEGER, video.currentTime + deltaMs / 1000),
      );
      video.currentTime = nextSec;
      const nextMs = secondsToMs(nextSec);
      onPositionMs(nextMs);
      latestPosMsRef.current = nextMs;
      if (showHud) {
        const sec = Math.round(deltaMs / 1000);
        flashHud(sec > 0 ? `+${sec}s` : `${sec}s`, sec > 0 ? 'skipForward' : 'restart');
      }
    },
    [videoRef, flashHud, latestDurMsRef, latestPosMsRef, onPositionMs],
  );

  const updateVolume = useCallback(
    (nextVol: number, showHud = false) => {
      const clamped = Math.round(Math.min(1, Math.max(0, nextVol)) * 100) / 100;
      const nextMuted = clamped === 0;
      setVolume(clamped);
      setMuted(nextMuted);
      saveLocalPlaybackPrefs({ volume: clamped, muted: nextMuted });
      if (videoRef.current) {
        videoRef.current.volume = clamped;
        videoRef.current.muted = nextMuted;
      }
      if (showHud) {
        flashHud(
          nextMuted ? 'Muted' : `Volume ${Math.round(clamped * 100)}%`,
          nextMuted ? 'mute' : 'volume',
        );
      }
    },
    [videoRef, flashHud, setVolume, setMuted],
  );

  const toggleMute = useCallback(
    (showHud = false) => {
      const video = videoRef.current;
      const nextMuted = !(video ? video.muted : mutedRef.current);
      if (video) {
        video.muted = nextMuted;
        if (!nextMuted && video.volume === 0) {
          video.volume = 0.5;
          setVolume(0.5);
          saveLocalPlaybackPrefs({ volume: 0.5, muted: false });
        } else {
          saveLocalPlaybackPrefs({ muted: nextMuted });
        }
      } else {
        saveLocalPlaybackPrefs({ muted: nextMuted });
      }
      setMuted(nextMuted);
      if (showHud) {
        flashHud(nextMuted ? 'Muted' : 'Unmuted', nextMuted ? 'mute' : 'volume');
      }
    },
    [videoRef, mutedRef, flashHud, setVolume, setMuted],
  );

  const updatePlaybackRate = useCallback(
    (nextRate: number, showHud = false) => {
      setPlaybackRate(nextRate);
      saveLocalPlaybackPrefs({ playbackRate: nextRate });
      if (videoRef.current) {
        videoRef.current.playbackRate = nextRate;
      }
      if (showHud) {
        flashHud(`Speed ${formatPlaybackSpeedLabel(nextRate)}`);
      }
    },
    [videoRef, flashHud, setPlaybackRate],
  );

  const toggleFullscreen = useCallback(() => {
    const outcome = togglePlayerFullscreen(
      typeof document !== 'undefined' ? document : null,
      stageRef.current,
      videoRef.current as (HTMLVideoElement & FullscreenVideoLike) | null,
    );
    if (outcome === 'entered_ios_video' && !vttBlobUrl && (selectedSubIdx >= 0 || localSubtitle)) {
      onNotify(
        'iOS native fullscreen hides custom ASS/bitmap overlays; use a VTT/SRT track if needed.',
      );
    }
  }, [stageRef, videoRef, vttBlobUrl, selectedSubIdx, localSubtitle, onNotify]);

  const togglePip = useCallback(() => {
    const video = videoRef.current as SafariPipVideo | null;
    if (!video) return;

    // Exit active Document PiP if open.
    if (docPipWindowRef.current && !docPipWindowRef.current.closed) {
      restoreDocPip();
      return;
    }

    // Progressive enhancement: use Document Picture-in-Picture when custom subtitle
    // overlays (ASS/PGS/VobSub or dual subtitles) are active so captions stay visible.
    const docPip = (window as unknown as { documentPictureInPicture?: DocumentPipApi })
      .documentPictureInPicture;
    const viewport = viewportRef?.current;
    if (hasCustomSubtitleOverlay && docPip && viewport && viewport.parentNode) {
      void (async () => {
        try {
          const pipWin = await docPip.requestWindow({
            width: Math.min(640, Math.max(360, video.videoWidth ? Math.round(video.videoWidth / 3) : 520)),
            height: Math.min(360, Math.max(202, video.videoHeight ? Math.round(video.videoHeight / 3) : 292)),
          });
          // Copy stylesheets so subtitle canvas/overlay positioning remains intact in PiP.
          for (const sheet of Array.from(document.styleSheets)) {
            try {
              const cssText = Array.from(sheet.cssRules)
                .map((r) => r.cssText)
                .join('\n');
              const style = pipWin.document.createElement('style');
              style.textContent = cssText;
              pipWin.document.head.appendChild(style);
            } catch {
              if (sheet.href) {
                const link = pipWin.document.createElement('link');
                link.rel = 'stylesheet';
                link.href = sheet.href;
                pipWin.document.head.appendChild(link);
              }
            }
          }
          pipWin.document.body.style.margin = '0';
          pipWin.document.body.style.background = '#000';
          pipWin.document.body.style.overflow = 'hidden';
          pipWin.document.body.style.width = '100vw';
          pipWin.document.body.style.height = '100vh';

          const placeholder = document.createComment('goby-doc-pip-placeholder');
          viewport.parentNode!.insertBefore(placeholder, viewport);
          docPipPlaceholderRef.current = placeholder;
          docPipWindowRef.current = pipWin;
          pipWin.document.body.appendChild(viewport);
          setIsPip?.(true);

          pipWin.addEventListener(
            'pagehide',
            () => {
              restoreDocPip();
            },
            { once: true },
          );
        } catch {
          // Fallback to standard video PiP if Document PiP is blocked.
          if (document.pictureInPictureEnabled && typeof video.requestPictureInPicture === 'function') {
            void video.requestPictureInPicture().catch(() => undefined);
          }
        }
      })();
      return;
    }

    // Standard video PiP
    if (document.pictureInPictureEnabled) {
      if (document.pictureInPictureElement) {
        void document.exitPictureInPicture().catch(() => undefined);
        return;
      }
      if (typeof video.requestPictureInPicture === 'function') {
        if (hasCustomSubtitleOverlay) {
          onNotify('Standard PiP hides custom ASS/bitmap/dual subtitles in this browser.');
        }
        void video.requestPictureInPicture().catch(() => undefined);
        return;
      }
    }

    // Safari presentation mode PiP fallback
    if (
      typeof video.webkitSupportsPresentationMode === 'function' &&
      video.webkitSupportsPresentationMode('picture-in-picture') &&
      typeof video.webkitSetPresentationMode === 'function'
    ) {
      const nextMode =
        video.webkitPresentationMode === 'picture-in-picture' ? 'inline' : 'picture-in-picture';
      video.webkitSetPresentationMode(nextMode);
      setIsPip?.(nextMode === 'picture-in-picture');
    }
  }, [videoRef, viewportRef, hasCustomSubtitleOverlay, restoreDocPip, setIsPip, onNotify]);

  const toggleNightAudio = useCallback(() => {
    const next: AudioEnhanceMode = nightAudioModeRef.current === 'night' ? 'off' : 'night';
    if (!audioEnhancerRef.current) {
      audioEnhancerRef.current = new VideoAudioEnhancer();
    }
    const ok = audioEnhancerRef.current.apply(videoRef.current, next);
    if (!ok && next === 'night') {
      nightAudioModeRef.current = 'off';
      setNightAudioMode('off');
      onNotify('Night Audio is unavailable in this browser.');
      return;
    }
    nightAudioModeRef.current = next;
    setNightAudioMode(next);
    flashHud(next === 'night' ? 'Night Audio: On' : 'Night Audio: Off', 'audio');
  }, [videoRef, flashHud, onNotify]);

  const cycleVideoFit = useCallback(() => {
    const next = nextVideoFitMode(videoFitRef.current);
    videoFitRef.current = next;
    setVideoFit(next);
    flashHud(`Zoom: ${formatVideoFitLabel(next)}`, 'fullscreen');
  }, [flashHud]);

  const handleTemporarySpeedChange = useCallback(
    (boostRate: number | null) => {
      setLongPressBoostRate(boostRate);
      const v = videoRef.current;
      if (!v) return;
      v.playbackRate = boostRate ?? playbackRateRef.current;
    },
    [videoRef, playbackRateRef],
  );

  const isVideoPaused = useCallback(() => {
    const v = videoRef.current;
    return !v || v.paused;
  }, [videoRef]);

  return {
    videoFit,
    nightAudioMode,
    longPressBoostRate,
    isFullscreen,
    togglePlayPause,
    seekByMs,
    updateVolume,
    toggleMute,
    updatePlaybackRate,
    toggleFullscreen,
    togglePip,
    toggleNightAudio,
    cycleVideoFit,
    handleTemporarySpeedChange,
    isVideoPaused,
  };
}
