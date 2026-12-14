import { memo, useEffect, useState, type RefObject } from 'react';
import type { MarkerDTO, PlaybackSessionResponse } from '../../lib/api.ts';
import { formatSubtitleLabel, formatTimestampMs } from '../../lib/format.ts';
import type { QualityOption } from '../../lib/quality.ts';
import { formatPlaybackSpeedLabel, PLAYBACK_SPEED_OPTIONS } from '../../lib/upNext.ts';
import { formatSubtitleOffsetMs } from '../../lib/preferences.ts';
import { Icon } from '../../components/Icons';
import type { PlaybackClock } from './playbackClock.ts';
import { blurOnPointerClick, type ScrubPreviewState } from './types.ts';

interface PlayerScrubberProps {
  scrubberTrackRef: RefObject<HTMLDivElement | null>;
  playbackClock: PlaybackClock;
  scrubbingMs: number | null;
  isChromeHidden: boolean;
  durationMs: number;
  sessionDurationMs?: number;
  effectiveDurationMs: number;
  scrubPreview: ScrubPreviewState | null;
  chapters: readonly MarkerDTO[];
  onScrubTrackPointerMove: (clientX: number) => void;
  onScrubTrackPointerLeave: () => void;
  onScrubPointerDown: (currentMs: number) => void;
  onScrubPointerEnd: () => void;
  onScrubBlur: () => void;
  onScrubChange: (nextMs: number) => void;
}

const PlayerScrubber = memo(function PlayerScrubber({
  scrubberTrackRef,
  playbackClock,
  scrubbingMs,
  isChromeHidden,
  durationMs,
  sessionDurationMs,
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

  // Subscribe to PlaybackClock only while chrome is visible or actively scrubbing.
  // When controls are hidden during normal playback, this component stays completely idle.
  useEffect(() => {
    if (isChromeHidden && scrubbingMs === null) return undefined;
    setClockPositionMs(playbackClock.getPositionMs());
    return playbackClock.subscribe(setClockPositionMs);
  }, [playbackClock, isChromeHidden, scrubbingMs]);

  const displayedPositionMs = scrubbingMs ?? clockPositionMs;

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
        {scrubPreview && (
          <div
            className="scrub-preview"
            data-testid="scrub-preview"
            style={{ left: `${Math.max(8, Math.min(92, scrubPreview.ratio * 100))}%` }}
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
          onPointerDown={() => onScrubPointerDown(displayedPositionMs)}
          onPointerUp={onScrubPointerEnd}
          onPointerCancel={onScrubPointerEnd}
          onBlur={onScrubBlur}
          onChange={(e) => onScrubChange(Number(e.target.value))}
        />
      </div>
      <span className="player-time">
        {formatTimestampMs(durationMs || sessionDurationMs)}
      </span>
    </div>
  );
});

export interface PlayerControlsBarProps {
  scrubberTrackRef: RefObject<HTMLDivElement | null>;
  subTuneAnchorRef: RefObject<HTMLDivElement | null>;
  playbackClock: PlaybackClock;
  scrubbingMs: number | null;
  isChromeHidden: boolean;
  durationMs: number;
  effectiveDurationMs: number;
  scrubPreview: ScrubPreviewState | null;
  chapters: readonly MarkerDTO[];
  activeChapter: MarkerDTO | null;
  paused: boolean;
  muted: boolean;
  volume: number;
  session: PlaybackSessionResponse | null;
  qualityOptions: readonly QualityOption[];
  activeQualityOptionId: string;
  selectedAudioIdx: number | undefined;
  selectedSubIdx: number;
  secondarySubIdx: number;
  secondarySubCandidates: readonly import('../../lib/api.ts').SubtitleTrackDTO[];
  hasLocalSubtitle: boolean;
  showSubTune: boolean;
  subtitleOffsetMs: number;
  canUpdatePrefs: boolean;
  subFontScale: number;
  subBgOpacity: number;
  subBottomOffset: number;
  subBrightness: number;
  playbackRate: number;
  showMobileSheet: boolean;
  pipSupported: boolean;
  isPip: boolean;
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
  onSecondarySubtitleChange: (nextIdx: number) => void;
  onToggleSubTune: () => void;
  onCloseSubTune: () => void;
  onAdjustSubtitleOffsetMs: (delta: number) => void;
  onResetSubtitleOffsetMs: () => void;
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
  playbackClock,
  scrubbingMs,
  isChromeHidden,
  durationMs,
  effectiveDurationMs,
  scrubPreview,
  chapters,
  activeChapter,
  paused,
  muted,
  volume,
  session,
  qualityOptions,
  activeQualityOptionId,
  selectedAudioIdx,
  selectedSubIdx,
  secondarySubIdx,
  secondarySubCandidates,
  hasLocalSubtitle,
  showSubTune,
  subtitleOffsetMs,
  canUpdatePrefs,
  subFontScale,
  subBgOpacity,
  subBottomOffset,
  subBrightness,
  playbackRate,
  showMobileSheet,
  pipSupported,
  isPip,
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
  onSecondarySubtitleChange,
  onToggleSubTune,
  onCloseSubTune,
  onAdjustSubtitleOffsetMs,
  onResetSubtitleOffsetMs,
  onSubFontScaleChange,
  onSubBgOpacityChange,
  onSubBottomOffsetChange,
  onSubBrightnessChange,
  onPlaybackRateChange,
  onToggleMobileSheet,
  onTogglePip,
  onToggleFullscreen,
}: PlayerControlsBarProps) {
  return (
    <footer
      className="player-controls"
      onPointerEnter={() => onHoverChange(true)}
      onPointerLeave={() => onHoverChange(false)}
      onFocus={onWakeChrome}
    >
      <PlayerScrubber
        scrubberTrackRef={scrubberTrackRef}
        playbackClock={playbackClock}
        scrubbingMs={scrubbingMs}
        isChromeHidden={isChromeHidden}
        durationMs={durationMs}
        sessionDurationMs={session?.duration_ms}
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
            className="btn btn--ghost btn--icon"
            aria-label="Toggle fullscreen"
            title="Fullscreen (F)"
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
