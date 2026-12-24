import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import type { IconName } from '../../components/Icons';
import { VideoAudioEnhancer, type AudioEnhanceMode } from '../../lib/audioEnhancer.ts';
import { togglePlayerFullscreen, type FullscreenVideoLike } from '../../lib/fullscreen.ts';
import { formatPlaybackSpeedLabel } from '../../lib/upNext.ts';
import { nextVideoFitMode, type VideoFitMode } from '../../lib/videoFit.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';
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

export interface UsePlayerTransportOptions {
  controller: PlayerController;
  stageRef: RefObject<HTMLDivElement | null>;
  viewportRef?: RefObject<HTMLDivElement | null>;
  videoRef: RefObject<HTMLVideoElement | null>;
  videoFit: VideoFitMode;
  onVideoFitChange: (next: VideoFitMode) => void;
  hasCustomSubtitleOverlay?: boolean;
  vttBlobUrl: string;
  selectedSubIdx: number;
  localSubtitle: LocalSubtitleTrack | null;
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
  vttBlobUrl,
  selectedSubIdx,
  localSubtitle,
  onUserSeek,
  flashHud,
  onNotify,
}: UsePlayerTransportOptions) {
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
    controller.setPip(false);
  }, [viewportRef, controller]);

  useEffect(() => {
    return () => {
      restoreDocPip();
      controller.setNightMode(false);
      audioEnhancerRef.current?.destroy();
      audioEnhancerRef.current = null;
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

  // Synchronize fullscreen state when iOS Safari enters/exits native video fullscreen.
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
    video.addEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    video.addEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    return () => {
      video.removeEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
      video.removeEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    };
  }, [videoRef]);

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
    if (outcome === 'entered_ios_video' && !vttBlobUrl && (selectedSubIdx >= 0 || localSubtitle)) {
      onNotify('iOS 原生全屏无法显示 ASS 或图形字幕，如需全屏显示请切换至 VTT/SRT 字幕');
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
            width: Math.min(
              640,
              Math.max(360, video.videoWidth ? Math.round(video.videoWidth / 3) : 520),
            ),
            height: Math.min(
              360,
              Math.max(202, video.videoHeight ? Math.round(video.videoHeight / 3) : 292),
            ),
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
          controller.setPip(true);

          pipWin.addEventListener(
            'pagehide',
            () => {
              restoreDocPip();
            },
            { once: true },
          );
        } catch {
          // Fallback to standard video PiP if Document PiP is blocked.
          if (
            document.pictureInPictureEnabled &&
            typeof video.requestPictureInPicture === 'function'
          ) {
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
  }, [videoRef, viewportRef, hasCustomSubtitleOverlay, restoreDocPip, controller, onNotify]);

  const toggleNightAudio = useCallback(() => {
    const next: AudioEnhanceMode = nightAudioModeRef.current === 'night' ? 'off' : 'night';
    let ok: boolean;
    if (controller.isDirectPcmActive()) {
      // Direct-PCM (PcmAudioEngine) owns audio output; avoid constructing an idle
      // AudioContext + createMediaElementSource on the video-only <video> element.
      if (audioEnhancerRef.current) {
        audioEnhancerRef.current.apply(videoRef.current, 'off');
      }
      ok = controller.setNightMode(next === 'night');
    } else {
      if (!audioEnhancerRef.current) {
        audioEnhancerRef.current = new VideoAudioEnhancer();
      }
      ok = audioEnhancerRef.current.apply(videoRef.current, next);
      controller.setNightMode(ok && next === 'night');
    }
    if (!ok && next === 'night') {
      controller.setNightMode(false);
      nightAudioModeRef.current = 'off';
      setNightAudioMode('off');
      onNotify('当前浏览器暂不支持夜间音效');
      return;
    }
    nightAudioModeRef.current = next;
    setNightAudioMode(next);
    flashHud(next === 'night' ? '夜间音效：开' : '夜间音效：关', 'audio');
  }, [videoRef, controller, flashHud, onNotify]);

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
    setVideoFitMode,
    cycleVideoFit,
    handleTemporarySpeedChange,
    isVideoPaused,
  };
}
