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

export interface UsePlayerTransportOptions {
  stageRef: RefObject<HTMLDivElement | null>;
  videoRef: RefObject<HTMLVideoElement | null>;
  latestPosMsRef: MutableRefObject<number>;
  latestDurMsRef: MutableRefObject<number>;
  mutedRef: MutableRefObject<boolean>;
  playbackRateRef: MutableRefObject<number>;
  onPositionMs: (ms: number) => void;
  setVolume: Dispatch<SetStateAction<number>>;
  setMuted: Dispatch<SetStateAction<boolean>>;
  setPlaybackRate: Dispatch<SetStateAction<number>>;
  vttBlobUrl: string;
  selectedSubIdx: number;
  localSubtitle: LocalSubtitleTrack | null;
  flashHud: (label: string, icon?: IconName) => void;
  onNotify: (message: string) => void;
}

export function usePlayerTransport({
  stageRef,
  videoRef,
  latestPosMsRef,
  latestDurMsRef,
  mutedRef,
  playbackRateRef,
  onPositionMs,
  setVolume,
  setMuted,
  setPlaybackRate,
  vttBlobUrl,
  selectedSubIdx,
  localSubtitle,
  flashHud,
  onNotify,
}: UsePlayerTransportOptions) {
  const [videoFit, setVideoFit] = useState<VideoFitMode>('contain');
  const [longPressBoostRate, setLongPressBoostRate] = useState<number | null>(null);
  const [nightAudioMode, setNightAudioMode] = useState<AudioEnhanceMode>('off');
  const videoFitRef = useRef<VideoFitMode>(videoFit);
  videoFitRef.current = videoFit;
  const nightAudioModeRef = useRef<AudioEnhanceMode>(nightAudioMode);
  nightAudioModeRef.current = nightAudioMode;
  const audioEnhancerRef = useRef<VideoAudioEnhancer | null>(null);

  useEffect(() => {
    return () => {
      audioEnhancerRef.current?.destroy();
      audioEnhancerRef.current = null;
    };
  }, []);

  // Keep native WebVTT tracks visible when iOS Safari enters native video fullscreen.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const onWebkitBeginFullscreen = () => {
      if (video.textTracks && video.textTracks.length > 0 && vttBlobUrl) {
        for (let i = 0; i < video.textTracks.length; i += 1) {
          const tt = video.textTracks[i];
          if (tt) {
            tt.mode = 'showing';
          }
        }
      }
    };
    video.addEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    return () => {
      video.removeEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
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
    const video = videoRef.current;
    if (!video || !document.pictureInPictureEnabled) return;
    if (document.pictureInPictureElement) {
      void document.exitPictureInPicture().catch(() => undefined);
    } else if (typeof video.requestPictureInPicture === 'function') {
      void video.requestPictureInPicture().catch(() => undefined);
    }
  }, [videoRef]);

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
