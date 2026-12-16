import { memo, useEffect, useState, type RefObject } from 'react';
import type { PlaybackMarker, PlaybackSubtitleTrack } from '../../lib/api.ts';
import { formatSubtitleLabel, formatTimestampMs } from '../../lib/format.ts';
import type { QualityOption } from '../../lib/quality.ts';
import { formatPlaybackSpeedLabel, PLAYBACK_SPEED_OPTIONS } from '../../lib/upNext.ts';
import { formatSubtitleOffsetMs } from '../../lib/preferences.ts';
import { Icon } from '../../components/Icons';
import type { DownloadMeter } from '../../lib/downloadMeter.ts';
import { computeBufferAheadSec } from '../../lib/playerStats.ts';
import type { PlaybackClock } from './playbackClock.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick, type ScrubPreviewState } from './types.ts';

interface PlayerScrubberProps {
  scrubberTrackRef: RefObject<HTMLDivElement | null>;
  videoRef?: RefObject<HTMLVideoElement | null>;
  playbackClock: PlaybackClock;
  scrubbingMs: number | null;
  isChromeHidden: boolean;
  durationMs: number;
  sessionDurationMs?: number;
  prerollMs: number;
  effectiveDurationMs: number;
  scrubPreview: ScrubPreviewState | null;
  chapters: readonly PlaybackMarker[];
  onScrubTrackPointerMove: (clientX: number) => void;
  onScrubTrackPointerLeave: () => void;
  onScrubPointerDown: (currentMs: number) => void;
  onScrubPointerEnd: () => void;
  onScrubBlur: () => void;
  onScrubChange: (nextMs: number) => void;
}

const PlayerScrubber = memo(function PlayerScrubber({
  scrubberTrackRef,
  videoRef,
  playbackClock,
  scrubbingMs,
  isChromeHidden,
  durationMs,
  sessionDurationMs,
  prerollMs,
  effectiveDurationMs,
  scrubPreview,
  chapters,
  onScrubTrackPointerMove,
  onScrubTrackPointerLeave,
  onScrubPointerDown,
  onScrubPointerEnd,
  onScrubBlur,
  onScrubChange,
}: PlayerScrubberProps) {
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
  const totalMs = durationMs || sessionDurationMs || 0;
  const remainingMs = Math.max(0, totalMs - displayedPositionMs);

  // Clamp hover preview dynamically against track width so narrow viewports never clip it.
  let previewLeftPct = scrubPreview ? scrubPreview.ratio * 100 : 50;
  if (scrubPreview) {
    const trackW = scrubberTrackRef.current?.clientWidth ?? 0;
    const halfPreviewPct = trackW > 0 ? Math.min(45, (96 / trackW) * 100) : 10;
    previewLeftPct = Math.max(halfPreviewPct, Math.min(100 - halfPreviewPct, previewLeftPct));
  }

  return (
    <div className="player-scrubber">
      <span className="player-time">{formatTimestampMs(displayedPositionMs)}</span>
      <div
        className="player-scrubber__track"
        ref={scrubberTrackRef}
        onPointerEnter={(e) => onScrubTrackPointerMove(e.clientX)}
        onPointerMove={(e) => onScrubTrackPointerMove(e.clientX)}
        onPointerLeave={onScrubTrackPointerLeave}
      >
        {bufferedPct > 0 && (
          <div className="player-scrubber__buffered" aria-hidden="true">
            <div className="player-scrubber__buffered-fill" style={{ width: `${bufferedPct}%` }} />
          </div>
        )}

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
          aria-valuetext={`${formatTimestampMs(displayedPositionMs)} of ${formatTimestampMs(totalMs)}`}
          onPointerDown={(e) => {
            try {
              e.currentTarget.setPointerCapture?.(e.pointerId);
            } catch {
              // Ignore synthetic pointer events without active pointerId.
            }
            onScrubPointerDown(displayedPositionMs);
          }}
          onPointerUp={(e) => {
            try {
              if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
                e.currentTarget.releasePointerCapture?.(e.pointerId);
              }
            } catch {
              // Ignore release errors.
            }
            onScrubPointerEnd();
          }}
          onPointerCancel={onScrubPointerEnd}
          onBlur={onScrubBlur}
          onChange={(e) => onScrubChange(Number(e.target.value))}
        />
      </div>
      <button
        type="button"
        className="player-time player-time--toggle"
        title={showRemaining ? 'Show total duration' : 'Show remaining time'}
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

export interface PlayerControlsBarProps {
  scrubberTrackRef: RefObject<HTMLDivElement | null>;
  subTuneAnchorRef: RefObject<HTMLDivElement | null>;
  videoRef?: RefObject<HTMLVideoElement | null>;
  scrubbingMs: number | null;
  isChromeHidden: boolean;
  isFullscreen?: boolean;
  effectiveDurationMs: number;
  scrubPreview: ScrubPreviewState | null;
  chapters: readonly PlaybackMarker[];
  activeChapter: PlaybackMarker | null;
  qualityOptions: readonly QualityOption[];
  activeQualityOptionId: string;
  secondarySubCandidates: readonly PlaybackSubtitleTrack[];
  hasLocalSubtitle: boolean;
  showSubTune: boolean;
  canUpdatePrefs: boolean;
  subFontScale: number;
  subBgOpacity: number;
  subBottomOffset: number;
  subBrightness: number;
  showMobileSheet: boolean;
  pipSupported: boolean;
  onHoverChange: (hovering: boolean) => void;
  onFocusChange: (focused: boolean) => void;
  onWakeChrome: () => void;
  onScrubTrackPointerMove: (clientX: number) => void;
  onScrubTrackPointerLeave: () => void;
  onScrubPointerDown: (currentMs: number) => void;
  onScrubPointerEnd: () => void;
  onScrubBlur: () => void;
  onScrubChange: (nextMs: number) => void;
  onTogglePlayPause: () => void;
  onSeekByMs: (deltaMs: number) => void;
  onToggleMute: () => void;
  onVolumeChange: (nextVol: number) => void;
  onSelectChapter: (startMs: number) => void;
  onQualityChange: (nextId: string) => void;
  onAudioChange: (nextIdx: number) => void;
  onSubtitleChange: (nextIdx: number) => void;
  onToggleSubTune: () => void;
  onCloseSubTune: () => void;
  onSubFontScaleChange: (next: number) => void;
  onSubBgOpacityChange: (next: number) => void;
  onSubBottomOffsetChange: (next: number) => void;
  onSubBrightnessChange: (next: number) => void;
  onPlaybackRateChange: (nextRate: number) => void;
  onToggleMobileSheet: () => void;
  onTogglePip: () => void;
  onToggleFullscreen: () => void;
}

export const PlayerControlsBar = memo(function PlayerControlsBar({
  scrubberTrackRef,
  subTuneAnchorRef,
  videoRef,
  scrubbingMs,
  isChromeHidden,
  isFullscreen = false,
  effectiveDurationMs,
  scrubPreview,
  chapters,
  activeChapter,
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
  onScrubTrackPointerMove,
  onScrubTrackPointerLeave,
  onScrubPointerDown,
  onScrubPointerEnd,
  onScrubBlur,
  onScrubChange,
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
}: PlayerControlsBarProps) {
  const controller = usePlayerController();
  const meter = controller.getDownloadMeter();
  const playbackClock = controller.playbackClock;
  const onSecondarySubtitleChange = controller.setSecondarySubtitleTrack;
  const onAdjustSubtitleOffsetMs = controller.adjustSubtitleOffsetMs;
  const onResetSubtitleOffsetMs = controller.resetSubtitleOffsetMs;
  const {
    buffering,
    durationMs,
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
      paused: s.paused,
      muted: s.muted,
      volume: s.volume,
      session: s.session,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      playbackRate: s.playbackRate,
      isPip: s.isPip,
    }),
    shallowEqual,
  );
  return (
    <footer
      className="player-controls"
      onPointerEnter={() => onHoverChange(true)}
      onPointerLeave={() => onHoverChange(false)}
      onFocus={onWakeChrome}
    >
      {!isChromeHidden && session && <BufferStatus videoRef={videoRef} meter={meter} buffering={buffering} />}
      <PlayerScrubber
        scrubberTrackRef={scrubberTrackRef}
        videoRef={videoRef}
        playbackClock={playbackClock}
        scrubbingMs={scrubbingMs}
        isChromeHidden={isChromeHidden}
        durationMs={durationMs}
        sessionDurationMs={session?.duration_ms}
        prerollMs={(session?.native_stream?.preroll_ms ?? 0) - (session?.part_offset_ms ?? 0)}
        effectiveDurationMs={effectiveDurationMs}
        scrubPreview={scrubPreview}
        chapters={chapters}
        onScrubTrackPointerMove={onScrubTrackPointerMove}
        onScrubTrackPointerLeave={onScrubTrackPointerLeave}
        onScrubPointerDown={onScrubPointerDown}
        onScrubPointerEnd={onScrubPointerEnd}
        onScrubBlur={onScrubBlur}
        onScrubChange={onScrubChange}
      />

      <div
        className="player-bar"
        onFocus={() => onFocusChange(true)}
        onBlur={(e) => {
          const next = e.relatedTarget as Node | null;
          if (!next || !e.currentTarget.contains(next)) {
            onFocusChange(false);
          }
        }}
      >
        <div className="player-bar__group">
          <button
            type="button"
            className="btn btn--primary btn--icon"
            aria-label={paused ? 'Play' : 'Pause'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePlayPause();
            }}
          >
            <Icon name={paused ? 'play' : 'pause'} size={18} />
          </button>

          <button
            type="button"
            className="btn btn--ghost player-seek-btn"
            onClick={(e) => {
              blurOnPointerClick(e);
              onSeekByMs(-10_000);
            }}
          >
            -10s
          </button>
          <button
            type="button"
            className="btn btn--ghost player-seek-btn"
            onClick={(e) => {
              blurOnPointerClick(e);
              onSeekByMs(10_000);
            }}
          >
            +10s
          </button>

          <button
            type="button"
            className="btn btn--ghost btn--icon"
            aria-label={muted ? 'Unmute' : 'Mute'}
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
            aria-valuetext={muted ? 'Muted' : `${Math.round(volume * 100)}%`}
            onPointerUp={(e) => e.currentTarget.blur()}
            onChange={(e) => onVolumeChange(Number(e.target.value))}
          />
        </div>

        <div className="player-bar__group">
          <div className="player-bar__secondary">
            {chapters.length > 0 && (
              <label className="track-picker" data-testid="chapter-picker">
                <Icon name="collections" size={16} />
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
              </label>
            )}

            {session && qualityOptions.length > 1 && (
              <label className="track-picker">
                <Icon name="quality" size={16} />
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
              </label>
            )}

            {session && session.audio_tracks.length > 0 && (
              <label className="track-picker">
                <Icon name="audio" size={16} />
                <select
                  aria-label="Audio track"
                  value={selectedAudioIdx ?? session.selected_audio_idx}
                  onChange={(e) => onAudioChange(Number(e.target.value))}
                >
                  {session.audio_tracks.map((track) => (
                    <option key={track.index} value={track.index}>
                      {[
                        track.title || track.language?.toUpperCase() || `Track ${track.index}`,
                        track.codec.toUpperCase(),
                        track.channels ? `${track.channels}ch` : '',
                      ]
                        .filter(Boolean)
                        .join(' · ')}
                    </option>
                  ))}
                </select>
              </label>
            )}

            {session && session.subtitle_tracks.length > 0 && (
              <>
                <label className="track-picker">
                  <Icon name="subtitles" size={16} />
                  <select
                    aria-label="Subtitle track"
                    value={selectedSubIdx}
                    onChange={(e) => onSubtitleChange(Number(e.target.value))}
                  >
                    <option value={-1}>Subtitles Off</option>
                    {session.subtitle_tracks.map((track) => (
                      <option key={track.index} value={track.index}>
                        {formatSubtitleLabel(track)}
                      </option>
                    ))}
                  </select>
                </label>

                {(selectedSubIdx >= 0 || hasLocalSubtitle) && session.subtitle_delivery !== 'burn_in' && (
                  <div className="subtitle-tune-anchor" ref={subTuneAnchorRef}>
                    <button
                      type="button"
                      className={`btn btn--ghost subtitle-tune-trigger ${
                        showSubTune || subtitleOffsetMs !== 0 ? 'is-active' : ''
                      }`}
                      aria-label="Subtitle timing and style"
                      aria-haspopup="dialog"
                      aria-expanded={showSubTune}
                      title="Subtitle timing offset ([ / ]) and style"
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        onToggleSubTune();
                      }}
                    >
                      <span>
                        {subtitleOffsetMs === 0
                          ? 'Sync'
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
                          <strong>Subtitle Sync</strong>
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
                              <span>Secondary Subtitle (Dual)</span>
                              <select
                                aria-label="Secondary subtitle track"
                                data-testid="secondary-subtitle-select"
                                value={secondarySubIdx}
                                onChange={(e) => onSecondarySubtitleChange(Number(e.target.value))}
                              >
                                <option value={-1}>Off</option>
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
              </>
            )}

            <label className="track-picker">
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
            </label>
          </div>

          <button
            type="button"
            className={`btn btn--ghost btn--icon player-mobile-sheet-btn ${
              showMobileSheet ? 'is-active' : ''
            }`}
            aria-label="Playback settings and tracks"
            aria-expanded={showMobileSheet}
            title="Tracks & Settings"
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleMobileSheet();
            }}
          >
            <Icon name="settings" size={18} />
          </button>

          {pipSupported && (
            <button
              type="button"
              className={`btn btn--ghost btn--icon player-pip-btn ${isPip ? 'is-active' : ''}`}
              aria-label={isPip ? 'Exit picture-in-picture' : 'Picture-in-picture'}
              aria-pressed={isPip}
              title="Picture-in-Picture (P)"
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
            className={`btn btn--ghost btn--icon ${isFullscreen ? 'is-active' : ''}`}
            aria-label={isFullscreen ? 'Exit fullscreen' : 'Toggle fullscreen'}
            aria-pressed={isFullscreen}
            title={isFullscreen ? 'Exit Fullscreen (F)' : 'Fullscreen (F)'}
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
