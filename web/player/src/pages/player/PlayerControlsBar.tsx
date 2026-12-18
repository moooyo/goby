import { memo, useEffect, useState, type CSSProperties, type ReactNode, type RefObject } from 'react';
import type { PlaybackMarker } from '../../lib/api.ts';
import { formatSubtitleLabel, formatTimestampMs } from '../../lib/format.ts';
import { formatPlaybackSpeedLabel, PLAYBACK_SPEED_OPTIONS } from '../../lib/upNext.ts';
import { formatSubtitleOffsetMs } from '../../lib/preferences.ts';
import { Icon, type IconName } from '../../components/Icons';
import type { DownloadMeter } from '../../lib/downloadMeter.ts';
import { computeBufferAheadSec } from '../../lib/playerStats.ts';
import type { PlaybackClock } from './playbackClock.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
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
  seekToMs: (targetMs: number) => void;
  onScrubbingChange: (scrubbing: boolean) => void;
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
  seekToMs,
  onScrubbingChange,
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
  const [showRemaining, setShowRemaining] = useState<boolean>(false);

  // Subscribe to PlaybackClock only while chrome is visible or actively scrubbing.
  // When controls are hidden during normal playback, this component stays completely idle.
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
      const pct = Math.max(0, Math.min(100, Math.round(((endSec * 1000 - prerollMs) / effectiveDurationMs) * 1000) / 10));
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

  // Clamp hover preview dynamically against cached track width (zero synchronous layout reads).
  let previewLeftPct = scrubPreview ? scrubPreview.ratio * 100 : 50;
  if (scrubPreview) {
    const trackW = scrubPreview.trackWidth;
    const halfPreviewPct = trackW > 0 ? Math.min(45, (96 / trackW) * 100) : 10;
    previewLeftPct = Math.max(halfPreviewPct, Math.min(100 - halfPreviewPct, previewLeftPct));
  }

  return (
    <>
      <div
        className={`player-scrubber__track ${scrubbingMs === null ? '' : 'is-scrubbing'}`}
        ref={scrubberTrackRef}
        onPointerEnter={(e) => handleTrackPointerMove(e.clientX)}
        onPointerMove={(e) => handleTrackPointerMove(e.clientX)}
        onPointerLeave={handleTrackPointerLeave}
      >
        <div className="player-scrubber__rail" aria-hidden="true">
          <div className="player-scrubber__buffered" style={{ width: `${bufferedPct}%` }} />
          <div
            className="player-scrubber__played"
            style={{ width: `${Math.min(1, displayedPositionMs / effectiveDurationMs) * 100}%` }}
          />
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
              <div className="scrub-preview__meta">
                <span className="scrub-preview__time">
                  {formatTimestampMs(scrubPreview.ms)}
                </span>
                {scrubPreview.chapterTitle && (
                  <span className="scrub-preview__chapter">{scrubPreview.chapterTitle}</span>
                )}
              </div>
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
                  title={ch.title || `Chapter ${idx + 1}`}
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
          aria-label="Seek position"
          aria-valuetext={`${elapsed} of ${formatTimestampMs(totalMs)}`}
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
      <div className="player-clock">
        <span>{elapsed}</span>
        <span aria-hidden="true"> / </span>
        <button
          type="button"
          className="player-time--toggle"
          title={showRemaining ? '显示总时长' : '显示剩余时间'}
          aria-label={showRemaining ? 'Remaining time' : 'Total duration'}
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
    </>
  );
});

// Keep periodic sampling local to this label. Neither time updates nor network
// chunks should trigger full-page renders while the controls are hidden.
function BufferStatus({
  videoRef,
  meter,
  buffering,
}: {
  videoRef?: RefObject<HTMLVideoElement | null>;
  meter: DownloadMeter;
  buffering: boolean;
}) {
  const [text, setText] = useState('');
  useEffect(() => {
    const update = () => {
      const video = videoRef?.current;
      if (!video) return;
      const ahead = computeBufferAheadSec(video.buffered, video.currentTime);
      const label = meter.label();
      setText(`${label === '—' ? '' : `↓ ${label} · `}${ahead.toFixed(1)} s buffered`);
    };
    update();
    const timer = window.setInterval(update, 500);
    return () => window.clearInterval(timer);
  }, [videoRef, meter]);
  return <span className="player-buffer-status" data-testid="buffer-status">
    {buffering && 'Buffering · '}{text}
  </span>;
}

const HudBufferStatus = memo(function HudBufferStatus({
  hasSession,
  videoRef,
  meter,
  buffering,
}: {
  hasSession: boolean;
  videoRef?: RefObject<HTMLVideoElement | null>;
  meter: DownloadMeter;
  buffering: boolean;
}) {
  const { isChromeHidden } = usePlayerHud();
  if (isChromeHidden || !hasSession) return null;
  return <BufferStatus videoRef={videoRef} meter={meter} buffering={buffering} />;
});

const HudScrubber = memo(function HudScrubber(
  props: Omit<PlayerScrubberProps, 'isChromeHidden'>,
) {
  const { isChromeHidden } = usePlayerHud();
  return <PlayerScrubber {...props} isChromeHidden={isChromeHidden} />;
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

function PlayerPicker({
  icon,
  label,
  className = '',
  testId,
  children,
}: {
  icon?: IconName;
  label: string;
  className?: string;
  testId?: string;
  children: ReactNode;
}) {
  return (
    <label className={`player-pill player-picker ${className}`} data-testid={testId}>
      {icon && <Icon name={icon} size={20} />}
      <span aria-hidden="true">{label}</span>
      {children}
    </label>
  );
}

const HudChapterPicker = memo(function HudChapterPicker({
  chapters,
  onSelectChapter,
}: {
  chapters: readonly PlaybackMarker[];
  onSelectChapter: (startMs: number) => void;
}) {
  const { activeChapter } = usePlayerHud();
  if (chapters.length === 0) return null;
  return (
    <PlayerPicker icon="collections" label="章节" testId="chapter-picker">
      <select
        aria-label="Chapters"
        value={activeChapter ? activeChapter.start_ms : chapters[0]!.start_ms}
        onChange={(e) => onSelectChapter(Number(e.target.value))}
      >
        {chapters.map((ch, idx) => (
          <option key={`${ch.start_ms}-${idx}`} value={ch.start_ms}>
            {`${formatTimestampMs(ch.start_ms)} · ${ch.title || `Chapter ${idx + 1}`}`}
          </option>
        ))}
      </select>
    </PlayerPicker>
  );
});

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
    subTuneAnchorRef,
    videoRef,
    isFullscreen,
    effectiveDurationMs,
    chapters,
    qualityOptions,
    activeQualityOptionId,
    secondarySubCandidates,
    hasLocalSubtitle,
    showSubTune,
    canUpdatePrefs,
    subFontScale,
    subBgOpacity,
    subBottomOffset,
    subBrightness,
    showMobileSheet,
    pipSupported,
    onHoverChange,
    onFocusChange,
    onWakeChrome,
    onScrubbingChange,
    onTogglePlayPause,
    onSeekByMs,
    onToggleMute,
    onVolumeChange,
    onSelectChapter,
    onQualityChange,
    onAudioChange,
    onSubtitleChange,
    onToggleSubTune,
    onCloseSubTune,
    onSubFontScaleChange,
    onSubBgOpacityChange,
    onSubBottomOffsetChange,
    onSubBrightnessChange,
    onPlaybackRateChange,
    onToggleMobileSheet,
    onTogglePip,
    onToggleFullscreen,
  } = usePlayerUI();
  const meter = controller.getDownloadMeter();
  const playbackClock = controller.playbackClock;
  const onSecondarySubtitleChange = controller.setSecondarySubtitleTrack;
  const onAdjustSubtitleOffsetMs = controller.adjustSubtitleOffsetMs;
  const onResetSubtitleOffsetMs = controller.resetSubtitleOffsetMs;
  const {
    buffering,
    durationMs,
    phase,
    paused,
    muted,
    volume,
    session,
    selectedAudioIdx,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    playbackRate,
    isPip,
  } = usePlayerSelector(
    (s) => ({
      buffering: s.buffering,
      durationMs: s.durationMs,
      phase: s.phase,
      paused: s.paused,
      muted: s.muted,
      volume: s.volume,
      session: s.session?.item_id === itemId ? s.session : null,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      playbackRate: s.playbackRate,
      isPip: s.isPip,
    }),
    shallowEqual,
  );
  // Session metadata is authoritative once accepted, not while the next source is negotiating.
  const noSubtitles = (phase === 'attaching' || phase === 'ready') && session?.subtitle_tracks.length === 0;
  const subtitleTrack = session?.subtitle_tracks.find((track) => track.index === selectedSubIdx);
  const quality = qualityOptions.find((option) => option.id === activeQualityOptionId);
  const qualityLabel = quality?.height
    ? `${quality.height}p`
    : session?.tier === 'window_transcode' ? '自动' : '原画';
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
      <HudBufferStatus
        hasSession={Boolean(session)}
        videoRef={videoRef}
        meter={meter}
        buffering={buffering}
      />
      <HudScrubber
        resetScrubRef={resetScrubRef}
        videoRef={videoRef}
        playbackClock={playbackClock}
        durationMs={durationMs}
        sessionDurationMs={session?.duration_ms}
        prerollMs={(session?.native_stream?.preroll_ms ?? 0) - (session?.part_offset_ms ?? 0)}
        effectiveDurationMs={effectiveDurationMs}
        chapters={chapters}
        seekToMs={onSelectChapter}
        onScrubbingChange={onScrubbingChange}
      />

      <div className="player-bar">
        <div className="player-bar__group player-transport">
          <button
            type="button"
            className="player-icon player-toggle"
            aria-label={paused ? 'Play' : 'Pause'}
            title={paused ? '播放（空格）' : '暂停（空格）'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePlayPause();
            }}
          >
            <Icon name={paused ? 'play' : 'pause'} size={28} />
          </button>

          <button
            type="button"
            className="player-icon player-seek-btn"
            aria-label="-10s"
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
            className="player-icon player-seek-btn"
            aria-label="+10s"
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
              aria-label="Next episode"
              title="下一集"
              onClick={(e) => {
                blurOnPointerClick(e);
                onNextEpisode();
              }}
            >
              <Icon name="skipForward" size={20} />
            </button>
          )}

          <button
            type="button"
            className="player-icon"
            aria-label={muted ? 'Unmute' : 'Mute'}
            title={muted ? '取消静音（M）' : '静音（M）'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleMute();
            }}
          >
            <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={18} />
          </button>

          <input
            type="range"
            className="volume-slider"
            min={0}
            max={1}
            step={0.05}
            value={muted ? 0 : volume}
            aria-label="Volume"
            style={{ '--range-fill': `${(muted ? 0 : volume) * 100}%` } as CSSProperties}
            aria-valuetext={muted ? 'Muted' : `${Math.round(volume * 100)}%`}
            onPointerUp={(e) => e.currentTarget.blur()}
            onChange={(e) => onVolumeChange(Number(e.target.value))}
          />
        </div>

        <div className="player-bar__group player-tools">
          <div className="player-bar__secondary">
            <HudChapterPicker chapters={chapters} onSelectChapter={onSelectChapter} />

            {session && qualityOptions.length > 1 && (
              <PlayerPicker className="player-quality" label={qualityLabel}>
                <select
                  aria-label="Video quality"
                  value={activeQualityOptionId}
                  onChange={(e) => onQualityChange(e.target.value)}
                >
                  {qualityOptions.map((opt) => (
                    <option key={opt.id} value={opt.id}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </PlayerPicker>
            )}

            {session && session.audio_tracks.length > 0 && (
              <PlayerPicker icon="audio" label="音轨">
                <select
                  aria-label="Audio track"
                  value={selectedAudioIdx ?? session.selected_audio_idx}
                  onChange={(e) => onAudioChange(Number(e.target.value))}
                >
                  {session.audio_tracks.map((track) => (
                    <option key={track.index} value={track.index}>
                      {[
                        track.title || track.language?.toUpperCase() || `音轨 ${track.index}`,
                        track.codec.toUpperCase(),
                        track.channels ? `${track.channels}ch` : '',
                      ]
                        .filter(Boolean)
                        .join(' · ')}
                    </option>
                  ))}
                </select>
              </PlayerPicker>
            )}

            {session && session.subtitle_tracks.length > 0 && (
              <PlayerPicker
                icon="subtitles"
                label={hasLocalSubtitle ? '本地字幕' : subtitleTrack ? '字幕' : '字幕已关'}
                className={subtitleTrack || hasLocalSubtitle ? 'is-selected' : ''}
              >
                <select
                  aria-label="Subtitle track"
                  value={selectedSubIdx}
                  onChange={(e) => onSubtitleChange(Number(e.target.value))}
                >
                  <option value={-1}>关闭字幕</option>
                  {session.subtitle_tracks.map((track) => (
                    <option key={track.index} value={track.index}>
                      {formatSubtitleLabel(track)}
                    </option>
                  ))}
                </select>
              </PlayerPicker>
            )}

            {session && (selectedSubIdx >= 0 || hasLocalSubtitle) && session.subtitle_delivery !== 'burn_in' && (
              <div className="subtitle-tune-anchor" ref={subTuneAnchorRef}>
                <button
                  type="button"
                  className={`btn btn--ghost subtitle-tune-trigger ${
                    showSubTune || subtitleOffsetMs !== 0 ? 'is-active' : ''
                  }`}
                  aria-label="Subtitle timing and style"
                  aria-haspopup="dialog"
                  aria-expanded={showSubTune}
                  title="字幕同步与样式（[ / ]）"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    onToggleSubTune();
                  }}
                >
                  <span>
                    {subtitleOffsetMs === 0
                      ? '同步'
                      : formatSubtitleOffsetMs(subtitleOffsetMs)}
                  </span>
                </button>

                {showSubTune && (
                  <div
                    className="subtitle-tune-popover"
                    role="dialog"
                    aria-label="Subtitle timing and style controls"
                  >
                    <div className="subtitle-tune-popover__header">
                      <strong>字幕同步</strong>
                      <div className="subtitle-tune-popover__header-right">
                        <span className="subtitle-tune-popover__value">
                          {formatSubtitleOffsetMs(subtitleOffsetMs)}
                        </span>
                        <button
                          type="button"
                          className="btn btn--ghost subtitle-tune-popover__close"
                          aria-label="Close subtitle controls"
                          onClick={onCloseSubTune}
                        >
                          <Icon name="close" size={14} />
                        </button>
                      </div>
                    </div>
                    <div className="subtitle-tune-popover__offsets">
                      <button
                        type="button"
                        className="btn btn--ghost"
                        onClick={() => onAdjustSubtitleOffsetMs(-500)}
                      >
                        -500ms
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost"
                        onClick={() => onAdjustSubtitleOffsetMs(-100)}
                      >
                        -100ms
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost"
                        onClick={onResetSubtitleOffsetMs}
                      >
                        0ms
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost"
                        onClick={() => onAdjustSubtitleOffsetMs(100)}
                      >
                        +100ms
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost"
                        onClick={() => onAdjustSubtitleOffsetMs(500)}
                      >
                        +500ms
                      </button>
                    </div>

                    {canUpdatePrefs && (
                      <div className="subtitle-tune-popover__styles">
                        <label className="subtitle-tune-popover__slider">
                          <span>Size ({Math.round(subFontScale * 100)}%)</span>
                          <input
                            type="range"
                            aria-label="Inline subtitle font size"
                            min={0.75}
                            max={1.75}
                            step={0.05}
                            value={subFontScale}
                            onChange={(e) => onSubFontScaleChange(Number(e.target.value))}
                          />
                        </label>
                        <label className="subtitle-tune-popover__slider">
                          <span>Background ({Math.round(subBgOpacity * 100)}%)</span>
                          <input
                            type="range"
                            aria-label="Inline subtitle background opacity"
                            min={0}
                            max={1}
                            step={0.05}
                            value={subBgOpacity}
                            onChange={(e) => onSubBgOpacityChange(Number(e.target.value))}
                          />
                        </label>
                        <label className="subtitle-tune-popover__slider">
                          <span>Bottom Offset ({subBottomOffset}%)</span>
                          <input
                            type="range"
                            aria-label="Inline subtitle bottom offset"
                            min={0}
                            max={16}
                            step={1}
                            value={subBottomOffset}
                            onChange={(e) => onSubBottomOffsetChange(Number(e.target.value))}
                          />
                        </label>
                        <label className="subtitle-tune-popover__slider">
                          <span>HDR Brightness ({Math.round(subBrightness * 100)}%)</span>
                          <input
                            type="range"
                            aria-label="Inline subtitle brightness"
                            min={0.5}
                            max={1}
                            step={0.05}
                            value={subBrightness}
                            onChange={(e) => onSubBrightnessChange(Number(e.target.value))}
                          />
                        </label>
                      </div>
                    )}

                    {secondarySubCandidates.length > 0 && (
                      <div className="subtitle-tune-popover__dual">
                        <label className="subtitle-tune-popover__slider">
                          <span>第二字幕</span>
                          <select
                            aria-label="Secondary subtitle track"
                            data-testid="secondary-subtitle-select"
                            value={secondarySubIdx}
                            onChange={(e) => onSecondarySubtitleChange(Number(e.target.value))}
                          >
                            <option value={-1}>关闭</option>
                            {secondarySubCandidates.map((track) => (
                              <option key={track.index} value={track.index}>
                                {formatSubtitleLabel(track)}
                              </option>
                            ))}
                          </select>
                        </label>
                      </div>
                    )}
                  </div>
                )}
              </div>
            )}

            <PlayerPicker label={`${playbackRate}×`}>
              <select
                aria-label="Playback speed"
                value={playbackRate}
                onChange={(e) => onPlaybackRateChange(Number(e.target.value))}
              >
                {PLAYBACK_SPEED_OPTIONS.map((rate) => (
                  <option key={rate} value={rate}>
                    {formatPlaybackSpeedLabel(rate)}
                  </option>
                ))}
              </select>
            </PlayerPicker>
          </div>

          {noSubtitles && !hasLocalSubtitle && (
            <button
              type="button"
              className="player-pill is-unavailable"
              disabled
              aria-label="Subtitles unavailable"
              title="此片源没有字幕"
            >
              <Icon name="subtitles" size={20} />
              <span>无字幕</span>
            </button>
          )}

          <button
            type="button"
            className={`player-icon player-mobile-sheet-btn ${
              showMobileSheet ? 'is-active' : ''
            }`}
            aria-label="Playback settings and tracks"
            aria-expanded={showMobileSheet}
            title="更多播放设置"
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleMobileSheet();
            }}
          >
            <Icon name="settings" size={18} />
          </button>

          {danmakuControl}

          {pipSupported && (
            <button
              type="button"
              className={`player-icon player-pip-btn ${isPip ? 'is-active' : ''}`}
              aria-label={isPip ? 'Exit picture-in-picture' : 'Picture-in-picture'}
              aria-pressed={isPip}
              title={isPip ? '退出画中画（P）' : '画中画（P）'}
              onClick={(e) => {
                blurOnPointerClick(e);
                onTogglePip();
              }}
            >
              <Icon name="pip" size={18} />
            </button>
          )}

          <button
            type="button"
            className={`player-icon ${isFullscreen ? 'is-active' : ''}`}
            aria-label={isFullscreen ? 'Exit fullscreen' : 'Toggle fullscreen'}
            aria-pressed={isFullscreen}
            title={isFullscreen ? '退出全屏（F）' : '全屏（F）'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleFullscreen();
            }}
          >
            <Icon name="fullscreen" size={18} />
          </button>
        </div>
      </div>
    </footer>
  );
});
