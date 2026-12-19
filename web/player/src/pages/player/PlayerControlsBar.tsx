import { memo, useEffect, useState, type RefObject } from 'react';
import type { PlaybackMarker } from '../../lib/api.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { computeBufferAheadSec } from '../../lib/playerStats.ts';
import type { PlaybackClock } from './playbackClock.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { usePlayerHud, usePlayerUI } from './playerUIContext.tsx';
import { blurOnPointerClick } from './types.ts';
import { useScrubPreview } from './useScrubPreview.ts';

interface PlayerScrubberRowProps {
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
}

const PlayerScrubberRow = memo(function PlayerScrubberRow({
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
}: PlayerScrubberRowProps) {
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
  const [showRemaining, setShowRemaining] = useState(false);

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
  const remainingMs = Math.max(0, totalMs - displayedPositionMs);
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
    <div className="player-scrub-row">
      <span className="player-scrub-time" aria-hidden="true">
        {elapsed}
      </span>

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

      <button
        type="button"
        className="player-scrub-time player-scrub-time--end player-time--toggle"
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

const HudScrubberRow = memo(function HudScrubberRow(
  props: Omit<PlayerScrubberRowProps, 'isChromeHidden'>,
) {
  const { isChromeHidden } = usePlayerHud();
  return <PlayerScrubberRow {...props} isChromeHidden={isChromeHidden} />;
});

export const PlayerControlsBar = memo(function PlayerControlsBar({
  itemId,
}: {
  itemId: number;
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
    hasEpisodes,
    showEpisodes,
    activePanel,
    onHoverChange,
    onFocusChange,
    onWakeChrome,
    onScrubbingChange,
    onTogglePanel,
    onToggleEpisodes,
    onTogglePlayPause,
    onSelectChapter,
    onToggleFullscreen,
  } = usePlayerUI();
  const playbackClock = controller.playbackClock;

  const {
    durationMs,
    paused,
    muted,
    volume,
    session,
    playbackRate,
  } = usePlayerSelector(
    (s) => ({
      durationMs: s.durationMs,
      paused: s.paused,
      muted: s.muted,
      volume: s.volume,
      session: s.session?.item_id === itemId ? s.session : null,
      playbackRate: s.playbackRate,
    }),
    shallowEqual,
  );

  const quality = qualityOptions.find((option) => option.id === activeQualityOptionId);
  const qualityLabel = quality?.height
    ? quality.height >= 2160
      ? '4K'
      : `${quality.height}P`
    : session?.tier === 'window_transcode'
      ? '自动'
      : '原画';

  const speedLabel = Math.abs(playbackRate - 1) < 0.01 ? '倍速' : `${playbackRate}×`;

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
      <HudScrubberRow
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
      />

      <div className="player-control-row">
        <button
          type="button"
          className="player-bar-btn player-toggle"
          aria-label={paused ? '播放' : '暂停'}
          title="播放 / 暂停（空格）"
          onClick={(e) => {
            blurOnPointerClick(e);
            onTogglePlayPause();
          }}
        >
          <Icon name={paused ? 'play' : 'pause'} size={22} />
        </button>

        <div className="player-control-spacer" />

        <div className="player-control-right">
          {session && qualityOptions.length > 0 && (
            <button
              type="button"
              className={`player-bar-btn player-bar-btn--quality ${activePanel === 'quality' ? 'is-open' : ''}`}
              data-panel-trigger="quality"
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

          <button
            type="button"
            className={`player-bar-btn player-desktop-only ${activePanel === 'volume' ? 'is-open' : ''}`}
            data-panel-trigger="volume"
            data-testid="volume-panel-btn"
            aria-label={muted || volume === 0 ? '音量（已静音）' : `音量 ${Math.round(volume * 100)}%`}
            aria-expanded={activePanel === 'volume'}
            title="音量（M 静音）"
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('volume');
            }}
          >
            <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={18} />
          </button>

          {hasEpisodes && (
            <button
              type="button"
              className={`player-bar-btn ${showEpisodes ? 'is-open' : ''}`}
              data-testid="toggle-episodes-btn"
              title="选集（E）"
              aria-label="选集"
              aria-expanded={showEpisodes}
              onClick={(e) => {
                blurOnPointerClick(e);
                onToggleEpisodes();
              }}
            >
              选集
            </button>
          )}

          <button
            type="button"
            className={`player-bar-btn player-rate ${activePanel === 'speed' ? 'is-open' : ''}`}
            data-panel-trigger="speed"
            data-testid="speed-panel-btn"
            title="播放速度"
            aria-label="播放速度"
            aria-expanded={activePanel === 'speed'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('speed');
            }}
          >
            {speedLabel}
          </button>

          <button
            type="button"
            className={`player-bar-btn ${isFullscreen ? 'is-active' : ''}`}
            aria-label={isFullscreen ? '退出全屏' : '全屏'}
            aria-pressed={isFullscreen}
            title={isFullscreen ? '退出全屏（F）' : '全屏（F）'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleFullscreen();
            }}
          >
            <Icon name={isFullscreen ? 'exitFullscreen' : 'fullscreen'} size={18} />
          </button>
        </div>
      </div>
    </footer>
  );
});
