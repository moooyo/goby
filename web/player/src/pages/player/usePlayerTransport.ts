import { useCallback, useEffect, useRef, useState, type CSSProperties, type RefObject } from 'react';
import type { IconName } from '../../components/Icons';
import { togglePlayerFullscreen, type FullscreenVideoLike } from '../../lib/fullscreen.ts';
import type { SubtitleStyle } from '../../lib/preferences.ts';
import { formatPlaybackSpeedLabel } from '../../lib/upNext.ts';
import { nextVideoFitMode, type VideoFitMode } from '../../lib/videoFit.ts';
import { formatVideoFitLabelZh } from './playerLabels.ts';
import type { PlayerController } from './playerStore.ts';

interface DocumentPipApi {
  window?: Window | null;
  requestWindow(options?: { width?: number; height?: number }): Promise<Window>;
}

type SafariPipVideo = HTMLVideoElement & {
  webkitSupportsPresentationMode?: (mode: string) => boolean;
  webkitPresentationMode?: string;
  webkitSetPresentationMode?: (mode: string) => void;
};

const DOC_PIP_CSS_VARS = [
  '--goby-sub-scale',
  '--goby-sub-bg-alpha',
  '--goby-sub-bottom',
  '--goby-sub-brightness',
  '--player-art-accent',
] as const;

function syncDocPipHostStyling(
  pipBody: HTMLElement,
  stageEl: HTMLElement | null,
  subStyle?: SubtitleStyle,
  stageStyle?: CSSProperties,
): void {
  pipBody.classList.add('player-shell', 'player-shell--pip', 'player-pip-host');
  const resolvedStyle = subStyle ?? stageEl?.getAttribute('data-sub-style') ?? '';
  if (resolvedStyle) {
    pipBody.setAttribute('data-sub-style', resolvedStyle);
  } else {
    pipBody.removeAttribute('data-sub-style');
  }
  const styleMap = stageStyle as Record<string, string | number | undefined> | undefined;
  for (const prop of DOC_PIP_CSS_VARS) {
    const raw = styleMap?.[prop] ?? stageEl?.style.getPropertyValue(prop);
    if (raw !== undefined && String(raw).trim() !== '') {
      pipBody.style.setProperty(prop, String(raw));
    } else {
      pipBody.style.removeProperty(prop);
    }
  }
}

export interface UsePlayerTransportOptions {
  controller: PlayerController;
  stageRef: RefObject<HTMLDivElement | null>;
  viewportRef?: RefObject<HTMLDivElement | null>;
  videoRef: RefObject<HTMLVideoElement | null>;
  videoFit: VideoFitMode;
  onVideoFitChange: (next: VideoFitMode) => void;
  hasCustomSubtitleOverlay?: boolean;
  subStyle?: SubtitleStyle;
  playerStageStyle?: CSSProperties;
  onUserSeek?: () => void;
  flashHud: (label: string, icon?: IconName, position?: 'center' | 'left' | 'right') => void;
  onNotify: (message: string) => void;
}

export function usePlayerTransport({
  controller,
  stageRef,
  viewportRef,
  videoRef,
  videoFit,
  onVideoFitChange,
  hasCustomSubtitleOverlay = false,
  subStyle,
  playerStageStyle,
  onUserSeek,
  flashHud,
  onNotify,
}: UsePlayerTransportOptions) {
  const [longPressBoostRate, setLongPressBoostRate] = useState<number | null>(null);
  const [isFullscreen, setIsFullscreen] = useState(false);
  const videoFitRef = useRef<VideoFitMode>(videoFit);
  videoFitRef.current = videoFit;
  const subStyleRef = useRef<SubtitleStyle | undefined>(subStyle);
  subStyleRef.current = subStyle;
  const playerStageStyleRef = useRef<CSSProperties | undefined>(playerStageStyle);
  playerStageStyleRef.current = playerStageStyle;
  const docPipWindowRef = useRef<Window | null>(null);
  const docPipPlaceholderRef = useRef<Comment | null>(null);
  const docPipOpeningRef = useRef<boolean>(false);
  const docPipAttemptSeqRef = useRef<number>(0);
  const mountedRef = useRef<boolean>(true);

  const restoreDocPip = useCallback(() => {
    docPipAttemptSeqRef.current += 1;
    docPipOpeningRef.current = false;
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
    controller.setPip(false);
  }, [viewportRef, controller]);

  useEffect(() => {
    const pipWin = docPipWindowRef.current;
    if (pipWin && !pipWin.closed && pipWin.document?.body) {
      syncDocPipHostStyling(pipWin.document.body, stageRef.current, subStyle, playerStageStyle);
    }
  }, [stageRef, subStyle, playerStageStyle]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      restoreDocPip();
      controller.setNightMode(false);
    };
  }, [restoreDocPip, controller]);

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

  // Synchronize fullscreen and Safari presentation-mode PiP state.
  // Native WebVTT <track> visibility is managed by VttSubtitleAdapter.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const onWebkitBeginFullscreen = () => {
      setIsFullscreen(true);
    };
    const onWebkitEndFullscreen = () => {
      setIsFullscreen(false);
    };
    const onWebkitPresentationModeChanged = () => {
      const mode = (video as SafariPipVideo).webkitPresentationMode;
      if (typeof mode === 'string') {
        controller.setPip(mode === 'picture-in-picture');
      }
    };
    video.addEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    video.addEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    video.addEventListener('webkitpresentationmodechanged', onWebkitPresentationModeChanged);
    return () => {
      video.removeEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
      video.removeEventListener('webkitendfullscreen', onWebkitEndFullscreen);
      video.removeEventListener('webkitpresentationmodechanged', onWebkitPresentationModeChanged);
    };
  }, [videoRef, controller]);

  const togglePlayPause = useCallback(
    (showHud = false) => {
      const video = videoRef.current;
      if (!video) return;
      if (video.paused) {
        if (showHud) flashHud('播放', 'play');
        void video.play().catch(() => undefined);
      } else {
        if (showHud) flashHud('暂停', 'pause');
        video.pause();
      }
    },
    [videoRef, flashHud],
  );

  const seekByMs = useCallback(
    (deltaMs: number, showHud = false) => {
      const video = videoRef.current;
      if (!video) return;
      onUserSeek?.();
      controller.seekPresentation(video, controller.toPresentationMs(video.currentTime) + deltaMs);
      if (showHud) {
        const sec = Math.round(deltaMs / 1000);
        if (sec > 0) {
          flashHud(`快进 ${sec} 秒 ›`, undefined, 'right');
        } else {
          flashHud(`‹ 后退 ${Math.abs(sec)} 秒`, undefined, 'left');
        }
      }
    },
    [videoRef, controller, flashHud, onUserSeek],
  );

  const updateVolume = useCallback(
    (nextVol: number, showHud = false) => {
      const { volume: clamped, muted: nextMuted } = controller.setVolume(nextVol);
      if (videoRef.current) {
        videoRef.current.volume = clamped;
        videoRef.current.muted = nextMuted;
      }
      if (showHud) {
        flashHud(
          nextMuted ? '已静音' : `音量 ${Math.round(clamped * 100)}%`,
          nextMuted ? 'mute' : 'volume',
        );
      }
    },
    [videoRef, controller, flashHud],
  );

  const toggleMute = useCallback(
    (showHud = false) => {
      const video = videoRef.current;
      const snap = controller.getSnapshot();
      const { muted: nextMuted, volume: nextVolume } = controller.toggleMute(
        video ? video.muted : snap.muted,
        video ? video.volume : snap.volume,
      );
      if (video) {
        video.muted = nextMuted;
        video.volume = nextVolume;
      }
      if (showHud) {
        flashHud(nextMuted ? '已静音' : '已取消静音', nextMuted ? 'mute' : 'volume');
      }
    },
    [videoRef, controller, flashHud],
  );

  const updatePlaybackRate = useCallback(
    (nextRate: number, showHud = false) => {
      controller.updatePlaybackRate(nextRate);
      if (videoRef.current) {
        videoRef.current.playbackRate = nextRate;
      }
      if (showHud) {
        flashHud(`${formatPlaybackSpeedLabel(nextRate)} 倍速`);
      }
    },
    [videoRef, controller, flashHud],
  );

  const toggleFullscreen = useCallback(() => {
    const outcome = togglePlayerFullscreen(
      typeof document !== 'undefined' ? document : null,
      stageRef.current,
      videoRef.current as (HTMLVideoElement & FullscreenVideoLike) | null,
    );
    if (outcome === 'entered_ios_video' && hasCustomSubtitleOverlay) {
      onNotify('iOS 原生全屏无法显示 ASS 或图形字幕，如需全屏显示请切换至 VTT/SRT 字幕');
    }
  }, [stageRef, videoRef, hasCustomSubtitleOverlay, onNotify]);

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
      if (docPipOpeningRef.current) {
        return;
      }
      docPipOpeningRef.current = true;
      const attemptSeq = ++docPipAttemptSeqRef.current;
      void (async () => {
        try {
          const pipWin = await docPip.requestWindow({
            width: Math.min(
              640,
              Math.max(360, video.videoWidth ? Math.round(video.videoWidth / 3) : 520),
            ),
            height: Math.min(
              360,
              Math.max(202, video.videoHeight ? Math.round(video.videoHeight / 3) : 292),
            ),
          });
          if (
            !mountedRef.current ||
            attemptSeq !== docPipAttemptSeqRef.current ||
            !viewport.isConnected ||
            !viewport.parentNode
          ) {
            try {
              pipWin.close();
            } catch {
              // Ignore close race on unmounted/superseded Document PiP window.
            }
            return;
          }
          // Mirror stylesheets: prefer <link rel="stylesheet"> for linked sheets so
          // relative url(...) references resolve against the stylesheet URL, not about:blank.
          for (const sheet of Array.from(document.styleSheets)) {
            if (sheet.href) {
              const link = pipWin.document.createElement('link');
              link.rel = 'stylesheet';
              link.href = sheet.href;
              pipWin.document.head.appendChild(link);
              continue;
            }
            try {
              const cssText = Array.from(sheet.cssRules)
                .map((r) => r.cssText)
                .join('\n');
              if (cssText) {
                const style = pipWin.document.createElement('style');
                style.textContent = cssText;
                pipWin.document.head.appendChild(style);
              }
            } catch {
              // Ignore inaccessible inline stylesheets without href.
            }
          }
          pipWin.document.body.style.margin = '0';
          pipWin.document.body.style.background = '#000';
          pipWin.document.body.style.overflow = 'hidden';
          pipWin.document.body.style.width = '100vw';
          pipWin.document.body.style.height = '100vh';
          syncDocPipHostStyling(
            pipWin.document.body,
            stageRef.current,
            subStyleRef.current,
            playerStageStyleRef.current,
          );

          const placeholder = document.createComment('goby-doc-pip-placeholder');
          viewport.parentNode.insertBefore(placeholder, viewport);
          docPipPlaceholderRef.current = placeholder;
          docPipWindowRef.current = pipWin;
          pipWin.document.body.appendChild(viewport);
          controller.setPip(true);

          pipWin.addEventListener(
            'pagehide',
            () => {
              restoreDocPip();
            },
            { once: true },
          );
        } catch {
          if (!mountedRef.current || attemptSeq !== docPipAttemptSeqRef.current) {
            return;
          }
          // Fallback to standard video PiP if Document PiP is blocked.
          if (
            document.pictureInPictureEnabled &&
            typeof video.requestPictureInPicture === 'function'
          ) {
            void video.requestPictureInPicture().catch(() => undefined);
          }
        } finally {
          if (attemptSeq === docPipAttemptSeqRef.current) {
            docPipOpeningRef.current = false;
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
          onNotify('当前浏览器的标准画中画不支持显示 ASS、图形或双语字幕');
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
      controller.setPip(nextMode === 'picture-in-picture');
    }
  }, [videoRef, stageRef, viewportRef, hasCustomSubtitleOverlay, restoreDocPip, controller, onNotify]);

  const toggleNightAudio = useCallback(() => {
    const nextEnabled = !controller.getNightMode();
    const ok = controller.setNightMode(nextEnabled);
    if (!ok && nextEnabled) {
      onNotify('当前浏览器暂不支持夜间音效');
      return;
    }
    flashHud(nextEnabled ? '夜间音效：开' : '夜间音效：关', 'audio');
  }, [controller, flashHud, onNotify]);

  const setVideoFitMode = useCallback(
    (next: VideoFitMode) => {
      videoFitRef.current = next;
      onVideoFitChange(next);
      flashHud(`画面比例：${formatVideoFitLabelZh(next)}`, 'fullscreen');
    },
    [onVideoFitChange, flashHud],
  );

  const cycleVideoFit = useCallback(() => {
    setVideoFitMode(nextVideoFitMode(videoFitRef.current));
  }, [setVideoFitMode]);

  const handleTemporarySpeedChange = useCallback(
    (boostRate: number | null) => {
      setLongPressBoostRate(boostRate);
      const v = videoRef.current;
      if (!v) return;
      v.playbackRate = boostRate ?? controller.getSnapshot().playbackRate;
    },
    [videoRef, controller],
  );

  const isVideoPaused = useCallback(() => {
    const v = videoRef.current;
    return !v || v.paused;
  }, [videoRef]);

  return {
    videoFit,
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
    setVideoFitMode,
    cycleVideoFit,
    handleTemporarySpeedChange,
    isVideoPaused,
  };
}
