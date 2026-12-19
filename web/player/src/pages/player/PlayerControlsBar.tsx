import { memo, useEffect, useState, type CSSProperties, type ReactNode, type RefObject } from 'react';
import type { PlaybackMarker } from '../../lib/api.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { computeBufferAheadSec } from '../../lib/playerStats.ts';
import type { PlaybackClock } from './playbackClock.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { formatAudioShortLabel, formatSubtitleOptionParts, formatSubtitleShortLabel } from './playerLabels.ts';
import { usePlayerHud, usePlayerUI } from './playerUIContext.tsx';
import { blurOnPointerClick } from './types.ts';
import { useScrubPreview } from './useScrubPreview.ts';

interface PlayerScrubberProps {
  resetScrubRef: RefObject<() => void>;
  videoRef?: RefObject<HTMLVideoElement | null>;
  playbackClock: PlaybackClock;
  isChromeHidden: boolean;
  durationMs: number;
  sessionDurationMs?: number;
  prerollMs: number;
  effectiveDurationMs: number;
  chapters: readonly PlaybackMarker[];
  markers: readonly PlaybackMarker[];
  seekToMs: (targetMs: number) => void;
  onScrubbingChange: (scrubbing: boolean) => void;
  onScrubPositionChange: (ms: number | null) => void;
}

const PlayerScrubber = memo(function PlayerScrubber({
  resetScrubRef,
  videoRef,
  playbackClock,
  isChromeHidden,
  durationMs,
  sessionDurationMs,
  prerollMs,
  effectiveDurationMs,
  chapters,
  markers,
  seekToMs,
  onScrubbingChange,
  onScrubPositionChange,
}: PlayerScrubberProps) {
  const controller = usePlayerController();
  const bifReadyNonce = usePlayerSelector((s) => s.bifReadyNonce);
  const {
    scrubberTrackRef,
    scrubPreview,
    scrubbingMs,
    handleTrackPointerMove,
    handleTrackPointerLeave,
    handlePointerDown,
    handlePointerEnd,
    commitActiveScrub,
    handleScrubChange,
  } = useScrubPreview({
    controller,
    chapters,
    effectiveDurationMs,
    bifReadyNonce,
    resetScrubRef,
    seekToMs,
    onScrubbingChange,
  });

  const [clockPositionMs, setClockPositionMs] = useState<number>(() => playbackClock.getPositionMs());
  const [bufferedPct, setBufferedPct] = useState<number>(0);

  useEffect(() => {
    onScrubPositionChange(scrubbingMs);
  }, [scrubbingMs, onScrubPositionChange]);

  // Subscribe to PlaybackClock only while chrome is visible or actively scrubbing.
  useEffect(() => {
    if (isChromeHidden && scrubbingMs === null) return undefined;
    setClockPositionMs(playbackClock.getPositionMs());
    return playbackClock.subscribe(setClockPositionMs);
  }, [playbackClock, isChromeHidden, scrubbingMs]);

  // Track active buffered end percentage only while scrubber is visible.
  useEffect(() => {
    const video = videoRef?.current;
    if (!video || (isChromeHidden && scrubbingMs === null)) return undefined;
    const syncBuffered = () => {
      const br = video.buffered;
      if (!br || br.length === 0 || effectiveDurationMs <= 1) {
        setBufferedPct((prev) => (prev === 0 ? prev : 0));
        return;
      }
      const nowSec = video.currentTime;
      const endSec = nowSec + computeBufferAheadSec(br, nowSec);
      const pct = Math.max(
        0,
        Math.min(100, Math.round(((endSec * 1000 - prerollMs) / effectiveDurationMs) * 1000) / 10),
      );
      setBufferedPct((prev) => (Math.abs(prev - pct) < 0.2 ? prev : pct));
    };
    syncBuffered();
    video.addEventListener('progress', syncBuffered);
    video.addEventListener('timeupdate', syncBuffered);
    video.addEventListener('seeked', syncBuffered);
    return () => {
      video.removeEventListener('progress', syncBuffered);
      video.removeEventListener('timeupdate', syncBuffered);
      video.removeEventListener('seeked', syncBuffered);
    };
  }, [videoRef, isChromeHidden, scrubbingMs, effectiveDurationMs, prerollMs]);

  const displayedPositionMs = scrubbingMs ?? clockPositionMs;
  const elapsed = formatTimestampMs(displayedPositionMs);
  const totalMs = durationMs || sessionDurationMs || 0;
  const playedPct = Math.min(1, displayedPositionMs / effectiveDurationMs) * 100;

  // Clamp hover preview dynamically against cached track width.
  let previewLeftPct = scrubPreview ? scrubPreview.ratio * 100 : 50;
  if (scrubPreview) {
    const trackW = scrubPreview.trackWidth;
    const halfPreviewPct = trackW > 0 ? Math.min(45, (96 / trackW) * 100) : 10;
    previewLeftPct = Math.max(halfPreviewPct, Math.min(100 - halfPreviewPct, previewLeftPct));
  }

  const rangeMarkers = markers.filter(
    (m) =>
      (m.kind === 'intro' || m.kind === 'recap' || m.kind === 'credits') &&
      m.end_ms > m.start_ms &&
      m.start_ms < effectiveDurationMs,
  );

  return (
    <div
      className={`player-scrubber__track ${scrubbingMs === null ? '' : 'is-scrubbing'}`}
      ref={scrubberTrackRef}
      onPointerEnter={(e) => handleTrackPointerMove(e.clientX)}
      onPointerMove={(e) => handleTrackPointerMove(e.clientX)}
      onPointerLeave={handleTrackPointerLeave}
    >
      <div className="player-scrubber__rail" aria-hidden="true">
        <div className="player-scrubber__buffered" style={{ width: `${bufferedPct}%` }} />
        {rangeMarkers.map((marker, idx) => {
          const leftPct = Math.max(0, (marker.start_ms / effectiveDurationMs) * 100);
          const rightPct = Math.min(100, (marker.end_ms / effectiveDurationMs) * 100);
          const widthPct = Math.max(0, rightPct - leftPct);
          if (widthPct <= 0) return null;
          return (
            <span
              key={`${marker.kind}-${marker.start_ms}-${idx}`}
              className="player-intro-marker"
              style={{ left: `${leftPct}%`, width: `${widthPct}%` }}
            />
          );
        })}
        <div className="player-scrubber__played" style={{ width: `${playedPct}%` }} />
        <span className="player-progress-thumb" style={{ left: `${playedPct}%` }} />
      </div>

      {scrubPreview && (
        <>
          <span
            className="player-scrubber__hover-line"
            style={{ left: `${scrubPreview.ratio * 100}%` }}
            aria-hidden="true"
          />
          <div
            className="scrub-preview"
            data-testid="scrub-preview"
            style={{ left: `${previewLeftPct}%` }}
          >
            {scrubPreview.thumbUrl && (
              <img
                src={scrubPreview.thumbUrl}
                alt=""
                className="scrub-preview__img"
                draggable={false}
              />
            )}
            <span className="scrub-preview__time">{formatTimestampMs(scrubPreview.ms)}</span>
            {scrubPreview.chapterTitle && (
              <span className="scrub-preview__chapter">{scrubPreview.chapterTitle}</span>
            )}
          </div>
        </>
      )}

      {chapters.length > 0 && (
        <div className="player-scrubber__ticks" aria-hidden="true">
          {chapters.map((ch, idx) => {
            if (ch.start_ms <= 0 || ch.start_ms >= effectiveDurationMs) return null;
            const pct = (ch.start_ms / effectiveDurationMs) * 100;
            return (
              <span
                key={`${ch.start_ms}-${idx}`}
                className="player-scrubber__tick"
                style={{ left: `${pct}%` }}
                title={ch.title || `第 ${idx + 1} 章`}
              />
            );
          })}
        </div>
      )}

      <input
        type="range"
        min={0}
        max={effectiveDurationMs}
        step={1000}
        value={Math.min(displayedPositionMs, effectiveDurationMs)}
        aria-label="播放进度"
        aria-valuetext={`${elapsed} / ${formatTimestampMs(totalMs)}`}
        onPointerDown={(e) => {
          try {
            e.currentTarget.setPointerCapture?.(e.pointerId);
          } catch {
            // Ignore synthetic pointer events without active pointerId.
          }
          handlePointerDown(displayedPositionMs);
        }}
        onPointerUp={(e) => {
          try {
            if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
              e.currentTarget.releasePointerCapture?.(e.pointerId);
            }
          } catch {
            // Ignore release errors.
          }
          handlePointerEnd();
          e.currentTarget.blur();
        }}
        onPointerCancel={handlePointerEnd}
        onBlur={commitActiveScrub}
        onChange={(e) => handleScrubChange(Number(e.target.value))}
      />
    </div>
  );
});

const HudScrubber = memo(function HudScrubber(
  props: Omit<PlayerScrubberProps, 'isChromeHidden'>,
) {
  const { isChromeHidden } = usePlayerHud();
  return <PlayerScrubber {...props} isChromeHidden={isChromeHidden} />;
});

const HudClock = memo(function HudClock({
  playbackClock,
  scrubbingMs,
  totalMs,
}: {
  playbackClock: PlaybackClock;
  scrubbingMs: number | null;
  totalMs: number;
}) {
  const { isChromeHidden } = usePlayerHud();
  const [clockPositionMs, setClockPositionMs] = useState<number>(() => playbackClock.getPositionMs());
  const [showRemaining, setShowRemaining] = useState(false);

  useEffect(() => {
    if (isChromeHidden && scrubbingMs === null) return undefined;
    setClockPositionMs(playbackClock.getPositionMs());
    return playbackClock.subscribe(setClockPositionMs);
  }, [playbackClock, isChromeHidden, scrubbingMs]);

  const displayedPositionMs = scrubbingMs ?? clockPositionMs;
  const elapsed = formatTimestampMs(displayedPositionMs);
  const remainingMs = Math.max(0, totalMs - displayedPositionMs);

  return (
    <div className="player-time">
      {elapsed}
      <span aria-hidden="true"> / </span>
      <button
        type="button"
        className="player-time--toggle"
        title={showRemaining ? '显示总时长' : '显示剩余时间'}
        aria-label={showRemaining ? '剩余时间' : '总时长'}
        onClick={(e) => {
          blurOnPointerClick(e);
          setShowRemaining((v) => !v);
        }}
      >
        {showRemaining && totalMs > 0
          ? `-${formatTimestampMs(remainingMs)}`
          : formatTimestampMs(totalMs)}
      </button>
    </div>
  );
});

function SeekJumpIcon({ backward = false }: { backward?: boolean }) {
  return (
    <svg aria-hidden="true" width="24" height="24" viewBox="0 0 24 24">
      <path
        d="M4.5 12a7.5 7.5 0 1 0 2.2-5.3M4.5 4.5v3.6h3.6"
        transform={backward ? undefined : 'translate(24 0) scale(-1 1)'}
        fill="none"
        stroke="currentColor"
        strokeWidth="1.7"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
      <text x="12" y="15.4" fill="currentColor" textAnchor="middle" fontSize="7.5" fontWeight="700">
        10
      </text>
    </svg>
  );
}

export const PlayerControlsBar = memo(function PlayerControlsBar({
  danmakuControl,
  itemId,
  onNextEpisode,
}: {
  danmakuControl?: ReactNode;
  itemId: number;
  onNextEpisode?: () => void;
}) {
  const controller = usePlayerController();
  const {
    resetScrubRef,
    videoRef,
    isFullscreen,
    effectiveDurationMs,
    chapters,
    qualityOptions,
    activeQualityOptionId,
    hasLocalSubtitle,
    localSubtitleLabel,
    hasEpisodes,
    showEpisodes,
    activePanel,
    pipSupported,
    onHoverChange,
    onFocusChange,
    onWakeChrome,
    onScrubbingChange,
    onTogglePanel,
    onToggleEpisodes,
    onTogglePlayPause,
    onSeekByMs,
    onToggleMute,
    onVolumeChange,
    onSelectChapter,
    onTogglePip,
    onToggleFullscreen,
  } = usePlayerUI();
  const playbackClock = controller.playbackClock;
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);

  const {
    durationMs,
    phase,
    paused,
    muted,
    volume,
    session,
    selectedAudioIdx,
    selectedSubIdx,
    playbackRate,
    isPip,
  } = usePlayerSelector(
    (s) => ({
      durationMs: s.durationMs,
      phase: s.phase,
      paused: s.paused,
      muted: s.muted,
      volume: s.volume,
      session: s.session?.item_id === itemId ? s.session : null,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      playbackRate: s.playbackRate,
      isPip: s.isPip,
    }),
    shallowEqual,
  );

  const noSubtitles =
    (phase === 'attaching' || phase === 'ready') &&
    session !== null &&
    session.subtitle_tracks.length === 0;
  const hasSubtitleMenu =
    session !== null && (session.subtitle_tracks.length > 0 || hasLocalSubtitle);
  const subtitleTrack = session?.subtitle_tracks.find((track) => track.index === selectedSubIdx);
  const subShortLabel = formatSubtitleShortLabel(subtitleTrack, hasLocalSubtitle);
  const subTitleDetail = hasLocalSubtitle
    ? localSubtitleLabel ?? '本地字幕'
    : subtitleTrack
      ? formatSubtitleOptionParts(subtitleTrack).title
      : '关闭';
  const subActive = Boolean(subtitleTrack || hasLocalSubtitle);
  const subPanelOpen = activePanel === 'subtitles' || activePanel === 'subtitle-tune';

  const activeAudioTrack = session?.audio_tracks.find(
    (track) => track.index === (selectedAudioIdx ?? session.selected_audio_idx),
  );
  const audioShortLabel = formatAudioShortLabel(activeAudioTrack);

  const quality = qualityOptions.find((option) => option.id === activeQualityOptionId);
  const qualityLabel = quality?.height
    ? `${quality.height}p`
    : session?.tier === 'window_transcode'
      ? '自动'
      : '原画';

  const totalMs = durationMs || session?.duration_ms || 0;

  return (
    <footer
      className="player-controls"
      onPointerEnter={() => onHoverChange(true)}
      onPointerLeave={() => onHoverChange(false)}
      onFocus={() => {
        onWakeChrome();
        onFocusChange(true);
      }}
      onBlur={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget)) onFocusChange(false);
      }}
    >
      <HudScrubber
        resetScrubRef={resetScrubRef}
        videoRef={videoRef}
        playbackClock={playbackClock}
        durationMs={durationMs}
        sessionDurationMs={session?.duration_ms}
        prerollMs={(session?.native_stream?.preroll_ms ?? 0) - (session?.part_offset_ms ?? 0)}
        effectiveDurationMs={effectiveDurationMs}
        chapters={chapters}
        markers={session?.markers ?? []}
        seekToMs={onSelectChapter}
        onScrubbingChange={onScrubbingChange}
        onScrubPositionChange={setScrubbingMs}
      />

      <div className="player-control-row">
        <button
          type="button"
          className="player-icon player-toggle"
          aria-label={paused ? '播放' : '暂停'}
          title="播放 / 暂停（空格）"
          onClick={(e) => {
            blurOnPointerClick(e);
            onTogglePlayPause();
          }}
        >
          <Icon name={paused ? 'play' : 'pause'} size={28} />
        </button>

        <button
          type="button"
          className="player-icon player-desktop"
          aria-label="后退 10 秒（←）"
          title="后退 10 秒（←）"
          onClick={(e) => {
            blurOnPointerClick(e);
            onSeekByMs(-10_000);
          }}
        >
          <SeekJumpIcon backward />
        </button>

        <button
          type="button"
          className="player-icon player-desktop"
          aria-label="快进 10 秒（→）"
          title="快进 10 秒（→）"
          onClick={(e) => {
            blurOnPointerClick(e);
            onSeekByMs(10_000);
          }}
        >
          <SeekJumpIcon />
        </button>

        {onNextEpisode && (
          <button
            type="button"
            className="player-icon player-next-control"
            aria-label="下一集"
            title="下一集（N）"
            onClick={(e) => {
              blurOnPointerClick(e);
              onNextEpisode();
            }}
          >
            <Icon name="skipForward" size={20} />
          </button>
        )}

        <div className="player-volume player-desktop">
          <button
            type="button"
            className="player-icon"
            aria-label={muted ? '取消静音（M）' : '静音（M）'}
            title="静音 / 取消静音（M）"
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleMute();
            }}
          >
            <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={20} />
          </button>

          <input
            type="range"
            className="volume-slider"
            min={0}
            max={1}
            step={0.05}
            value={muted ? 0 : volume}
            aria-label="音量"
            style={{ '--range-fill': `${(muted ? 0 : volume) * 100}%` } as CSSProperties}
            aria-valuetext={muted ? '已静音' : `${Math.round(volume * 100)}%`}
            onPointerUp={(e) => e.currentTarget.blur()}
            onChange={(e) => onVolumeChange(Number(e.target.value))}
          />
        </div>

        <HudClock playbackClock={playbackClock} scrubbingMs={scrubbingMs} totalMs={totalMs} />

        <div className="player-control-spacer" />

        {hasEpisodes && (
          <button
            type="button"
            className={`player-pill ${showEpisodes ? 'is-open' : ''}`}
            data-testid="toggle-episodes-btn"
            title="选集（E）"
            aria-label="选集"
            aria-expanded={showEpisodes}
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleEpisodes();
            }}
          >
            <Icon name="collections" size={20} />
            <span className="player-control-label">选集</span>
          </button>
        )}

        {hasSubtitleMenu ? (
          <button
            type="button"
            className={`player-pill ${subActive ? 'is-selected' : ''} ${subPanelOpen ? 'is-open' : ''}`}
            data-testid="subtitles-panel-btn"
            title={`字幕（C） · ${subTitleDetail}`}
            aria-label="字幕"
            aria-expanded={subPanelOpen}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('subtitles');
            }}
          >
            <Icon name="subtitles" size={22} />
            <span className="player-control-label">{subShortLabel}</span>
          </button>
        ) : noSubtitles && !hasLocalSubtitle ? (
          <button
            type="button"
            className="player-pill is-unavailable"
            data-testid="subtitles-unavailable-btn"
            aria-disabled="true"
            title="此片源没有字幕"
            aria-label="字幕：此片源没有字幕"
            onClick={(e) => {
              e.preventDefault();
              blurOnPointerClick(e);
            }}
          >
            <Icon name="subtitles" size={22} />
            <span className="player-control-label">无字幕</span>
          </button>
        ) : null}

        {danmakuControl}

        {session && session.audio_tracks.length > 0 && (
          <button
            type="button"
            className={`player-pill player-desktop ${activePanel === 'audio' ? 'is-open' : ''}`}
            data-testid="audio-panel-btn"
            title={`音轨 · ${audioShortLabel}`}
            aria-label="音轨"
            aria-expanded={activePanel === 'audio'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('audio');
            }}
          >
            <Icon name="audio" size={20} />
            <span className="player-control-label">{audioShortLabel}</span>
          </button>
        )}

        <button
          type="button"
          className={`player-pill player-rate player-desktop ${activePanel === 'speed' ? 'is-open' : ''}`}
          data-testid="speed-panel-btn"
          title="播放速度"
          aria-label="播放速度"
          aria-expanded={activePanel === 'speed'}
          onClick={(e) => {
            blurOnPointerClick(e);
            onTogglePanel('speed');
          }}
        >
          {playbackRate}×
        </button>

        {session && qualityOptions.length > 0 && (
          <button
            type="button"
            className={`player-quality ${activePanel === 'quality' ? 'is-open' : ''}`}
            data-testid="quality-panel-btn"
            title="画质"
            aria-label="画质"
            aria-expanded={activePanel === 'quality'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('quality');
            }}
          >
            {qualityLabel}
          </button>
        )}

        {pipSupported && (
          <button
            type="button"
            className={`player-icon player-desktop player-pip-btn ${isPip ? 'is-active' : ''}`}
            aria-label={isPip ? '退出画中画' : '画中画'}
            aria-pressed={isPip}
            title={isPip ? '退出画中画（P）' : '画中画（P）'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePip();
            }}
          >
            <Icon name="pip" size={20} />
          </button>
        )}

        <button
          type="button"
          className={`player-icon ${isFullscreen ? 'is-active' : ''}`}
          aria-label={isFullscreen ? '退出全屏' : '全屏'}
          aria-pressed={isFullscreen}
          title={isFullscreen ? '退出全屏（F）' : '全屏（F）'}
          onClick={(e) => {
            blurOnPointerClick(e);
            onToggleFullscreen();
          }}
        >
          <Icon name={isFullscreen ? 'exitFullscreen' : 'fullscreen'} size={20} />
        </button>
      </div>
    </footer>
  );
});
