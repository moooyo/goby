import { memo, useEffect, useState, type ReactNode, type RefObject } from 'react';
import type { PlaybackMarker } from '../../lib/api.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { computeBufferAheadSec } from '../../lib/playerStats.ts';
import type { PlaybackClock } from './playbackClock.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import {
  formatAudioShortLabel,
  formatEndClockTime,
  formatPlayerTitleParts,
  formatSubtitleOptionParts,
} from './playerLabels.ts';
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

const DockEndTime = memo(function DockEndTime({
  playbackClock,
  totalMs,
  playbackRate,
  ended,
}: {
  playbackClock: PlaybackClock;
  totalMs: number;
  playbackRate: number;
  ended: boolean;
}) {
  const { isChromeHidden } = usePlayerHud();
  const [endLabel, setEndLabel] = useState(() =>
    totalMs > 0 && !ended
      ? formatEndClockTime(Math.max(0, totalMs - playbackClock.getPositionMs()), playbackRate)
      : '',
  );

  useEffect(() => {
    if (isChromeHidden || totalMs <= 0 || ended) {
      if (totalMs <= 0 || ended) setEndLabel('');
      return undefined;
    }
    const update = () => {
      const rem = Math.max(0, totalMs - playbackClock.getPositionMs());
      setEndLabel(rem > 0 ? formatEndClockTime(rem, playbackRate) : '');
    };
    update();
    const timer = window.setInterval(update, 30_000);
    return () => window.clearInterval(timer);
  }, [playbackClock, isChromeHidden, totalMs, playbackRate, ended]);

  if (!endLabel) return null;
  return <span className="player-dock-end">{endLabel} 结束</span>;
});

export interface PlayerControlsBarProps {
  itemId: number;
  seriesTitle?: string;
  danmakuControl?: ReactNode;
}

export const PlayerControlsBar = memo(function PlayerControlsBar({
  itemId,
  seriesTitle,
  danmakuControl,
}: PlayerControlsBarProps) {
  const controller = usePlayerController();
  const {
    resetScrubRef,
    videoRef,
    layoutMode,
    isFullscreen,
    effectiveDurationMs,
    chapters,
    qualityOptions,
    activeQualityOptionId,
    hasEpisodes,
    showEpisodes,
    showResumePill,
    hasLocalSubtitle,
    localSubtitleLabel,
    activePanel,
    onHoverChange,
    onFocusChange,
    onWakeChrome,
    onScrubbingChange,
    onTogglePanel,
    onToggleEpisodes,
    onTogglePlayPause,
    onSeekByMs,
    onRestartFromBeginning,
    onToggleMute,
    onVolumeChange,
    onPlayNextEpisode,
    onSelectChapter,
    onToggleFullscreen,
  } = usePlayerUI();
  const playbackClock = controller.playbackClock;

  const {
    item,
    phase,
    durationMs,
    paused,
    ended,
    muted,
    volume,
    session,
    nextEpisode,
    selectedAudioIdx,
    selectedSubIdx,
    playbackRate,
  } = usePlayerSelector(
    (s) => ({
      item: s.item?.id === itemId ? s.item : null,
      phase: s.phase,
      durationMs: s.durationMs,
      paused: s.paused,
      ended: s.ended,
      muted: s.muted,
      volume: s.volume,
      session: s.session?.item_id === itemId ? s.session : null,
      nextEpisode: s.nextEpisode,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      playbackRate: s.playbackRate,
    }),
    shallowEqual,
  );

  const isDesktop = layoutMode === 'desktop';
  const isLandscape = layoutMode === 'landscape';
  const isPortrait = layoutMode === 'portrait';

  const { headingTitle, subtitleText } = formatPlayerTitleParts(item, seriesTitle);

  const quality = qualityOptions.find((option) => option.id === activeQualityOptionId);
  const qualityLabel = quality?.height
    ? quality.height >= 2160
      ? '4K'
      : `${quality.height}P`
    : session?.tier === 'window_transcode'
      ? '自动'
      : '原画';

  const speedLabel = Math.abs(playbackRate - 1) < 0.01 ? '倍速' : `${playbackRate}×`;

  const noSubtitles =
    (phase === 'attaching' || phase === 'ready') &&
    session !== null &&
    session.subtitle_tracks.length === 0;
  const hasSubtitleMenu =
    session !== null && (session.subtitle_tracks.length > 0 || hasLocalSubtitle);
  const subtitleTrack = session?.subtitle_tracks.find((track) => track.index === selectedSubIdx);
  const subTitleDetail = hasLocalSubtitle
    ? (localSubtitleLabel ?? '本地字幕')
    : subtitleTrack
      ? formatSubtitleOptionParts(subtitleTrack).title
      : '关闭';
  const subActive = Boolean(subtitleTrack || hasLocalSubtitle);
  const subPanelOpen = activePanel === 'subtitles' || activePanel === 'subtitle-tune';

  const activeAudioTrack = session?.audio_tracks.find(
    (track) => track.index === (selectedAudioIdx ?? session.selected_audio_idx),
  );
  const audioShortLabel = formatAudioShortLabel(activeAudioTrack);
  const moreOpen = activePanel === 'more' || activePanel === 'chapters';

  const totalMs = durationMs || session?.duration_ms || 0;
  const volumePct = muted ? 0 : Math.round(volume * 100);

  function handleLandscapeButtonClick() {
    onToggleFullscreen();
    try {
      const orientation = screen.orientation as ScreenOrientation & {
        lock?: (mode: string) => Promise<void>;
      };
      void orientation?.lock?.('landscape')?.catch(() => undefined);
    } catch {
      // Orientation lock is optional and browser-dependent.
    }
  }

  return (
    <footer
      className={`player-controls ${paused ? 'is-paused' : ''}`}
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
      {!isPortrait && (
        <div className="player-dock-head">
          <div className="player-title">
            <h1>{headingTitle}</h1>
            {subtitleText && <p>{subtitleText}</p>}
          </div>
          <div className="player-dock-aside">
            {showResumePill && (
              <button
                type="button"
                className="player-dock-restart"
                data-testid="player-resume-pill"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onRestartFromBeginning();
                }}
              >
                <Icon name="replay" size={14} />
                <span>从头播放</span>
              </button>
            )}
            <DockEndTime
              playbackClock={playbackClock}
              totalMs={totalMs}
              playbackRate={playbackRate}
              ended={ended}
            />
          </div>
        </div>
      )}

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
        <div className="player-control-left">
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
            <Icon name={paused ? 'play' : 'pause'} size={isPortrait ? 28 : 26} />
          </button>

          {!isLandscape && (
            <>
              <button
                type="button"
                className="player-bar-btn"
                aria-label="后退 10 秒"
                title="后退 10 秒（←）"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onSeekByMs(-10_000);
                }}
              >
                <Icon name="seekBack10" size={22} />
              </button>
              <button
                type="button"
                className="player-bar-btn"
                aria-label="快进 10 秒"
                title="快进 10 秒（→）"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onSeekByMs(10_000);
                }}
              >
                <Icon name="seekFwd10" size={22} />
              </button>
            </>
          )}

          {!isPortrait && hasEpisodes && nextEpisode && (
            <button
              type="button"
              className="player-bar-btn"
              aria-label="下一集"
              title={`下一集 · ${nextEpisode.title}（N）`}
              onClick={(e) => {
                blurOnPointerClick(e);
                onPlayNextEpisode();
              }}
            >
              <Icon name="skipForward" size={20} />
            </button>
          )}

          {isDesktop && (
            <div className="player-volume-inline player-desktop-only">
              <button
                type="button"
                className="player-bar-btn"
                data-testid="volume-mute-btn"
                aria-label={muted || volume === 0 ? '取消静音（M）' : '静音（M）'}
                title={muted || volume === 0 ? '取消静音（M）' : `静音 · ${volumePct}%（M）`}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onToggleMute();
                }}
              >
                <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={21} />
              </button>
              <div className="player-volume-slider">
                <span
                  className="player-volume-slider__fill"
                  style={{ width: `${volumePct}%` }}
                  aria-hidden="true"
                />
                <input
                  type="range"
                  min={0}
                  max={1}
                  step={0.05}
                  value={muted ? 0 : volume}
                  aria-label="音量"
                  aria-valuetext={muted || volume === 0 ? '已静音' : `${volumePct}%`}
                  onChange={(e) => onVolumeChange(Number(e.target.value))}
                />
              </div>
            </div>
          )}
        </div>

        <div className="player-control-spacer" />

        <div className="player-control-right">
          {danmakuControl}

          {hasSubtitleMenu ? (
            <button
              type="button"
              className={`player-bar-btn ${subActive ? 'is-active' : 'is-off'} ${subPanelOpen ? 'is-open' : ''}`}
              data-panel-trigger="subtitles"
              data-testid="subtitles-panel-btn"
              title={`字幕（C） · ${subTitleDetail}`}
              aria-label="字幕"
              aria-expanded={subPanelOpen}
              onClick={(e) => {
                blurOnPointerClick(e);
                onTogglePanel('subtitles');
              }}
            >
              <Icon name={subActive ? 'subtitlesFilled' : 'subtitles'} size={21} />
            </button>
          ) : noSubtitles && !hasLocalSubtitle ? (
            <button
              type="button"
              className="player-bar-btn is-unavailable"
              data-panel-trigger="subtitles"
              data-testid="subtitles-unavailable-btn"
              aria-disabled="true"
              title="此片源没有字幕"
              aria-label="字幕：此片源没有字幕"
              onClick={(e) => {
                e.preventDefault();
                blurOnPointerClick(e);
              }}
            >
              <Icon name="subtitles" size={21} />
            </button>
          ) : null}

          {!isPortrait && session && session.audio_tracks.length > 0 && (
            <button
              type="button"
              className={`player-bar-btn ${activePanel === 'audio' ? 'is-open' : ''}`}
              data-panel-trigger="audio"
              data-testid="audio-panel-btn"
              title={`音轨 · ${audioShortLabel}`}
              aria-label="音轨"
              aria-expanded={activePanel === 'audio'}
              onClick={(e) => {
                blurOnPointerClick(e);
                onTogglePanel('audio');
              }}
            >
              <Icon name="audio" size={21} />
            </button>
          )}

          {!isPortrait &&
            (Boolean(danmakuControl) ||
              hasSubtitleMenu ||
              (noSubtitles && !hasLocalSubtitle) ||
              Boolean(session && session.audio_tracks.length > 0)) && (
              <span className="player-control-sep" aria-hidden="true" />
            )}

          {hasEpisodes && (
            <button
              type="button"
              className={`player-bar-btn ${isPortrait ? '' : 'player-bar-btn--label'} ${showEpisodes ? 'is-open' : ''}`}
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
              {!isPortrait && <span>选集</span>}
            </button>
          )}

          {!isPortrait && (
            <button
              type="button"
              className={`player-bar-btn player-bar-btn--text player-rate ${activePanel === 'speed' ? 'is-open' : ''}`}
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
          )}

          {isDesktop && session && qualityOptions.length > 0 && (
            <button
              type="button"
              className={`player-bar-btn player-bar-btn--text player-bar-btn--quality ${activePanel === 'quality' ? 'is-open' : ''}`}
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

          {!isPortrait && (
            <button
              type="button"
              className={`player-bar-btn ${moreOpen ? 'is-open' : ''}`}
              data-panel-trigger="more"
              data-testid="player-more-settings-btn"
              aria-label="更多设置"
              aria-expanded={moreOpen}
              title="更多设置"
              onClick={(e) => {
                blurOnPointerClick(e);
                onTogglePanel('more');
              }}
            >
              <Icon name="moreHorizontal" size={21} />
            </button>
          )}

          {isPortrait ? (
            <button
              type="button"
              className="player-bar-btn"
              aria-label="横屏播放"
              title="横屏播放"
              onClick={(e) => {
                blurOnPointerClick(e);
                handleLandscapeButtonClick();
              }}
            >
              <Icon name="rotateLandscape" size={21} />
            </button>
          ) : (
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
              <Icon name={isFullscreen ? 'exitFullscreen' : 'fullscreen'} size={21} />
            </button>
          )}
        </div>
      </div>
    </footer>
  );
});
