import { memo, useEffect, useRef, type RefObject } from 'react';
import type { PlaybackMarker, PlaybackSubtitleTrack } from '../../lib/api.ts';
import { formatEpisodeCode, formatSubtitleLabel, formatTimestampMs } from '../../lib/format.ts';
import type { QualityOption } from '../../lib/quality.ts';
import { formatPlaybackSpeedLabel, PLAYBACK_SPEED_OPTIONS } from '../../lib/upNext.ts';
import { formatSubtitleOffsetMs } from '../../lib/preferences.ts';
import { PLAYER_SHORTCUT_LEGEND } from '../../lib/playerShortcuts.ts';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick, type HudFeedback } from './types.ts';
import type { AutoSkipUndoState } from './useUpNextAndMarkers.ts';

const FOCUSABLE_SELECTOR =
  'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

function useModalFocusTrap(active: boolean, containerRef: RefObject<HTMLElement | null>) {
  useEffect(() => {
    if (!active) return;
    const container = containerRef.current;
    if (!container) return;

    const previouslyFocused = document.activeElement as HTMLElement | null;
    const getFocusable = () =>
      Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter(
        (el) => el.offsetParent !== null || el.getClientRects().length > 0,
      );

    const initialFocusables = getFocusable();
    if (initialFocusables.length > 0) {
      initialFocusables[0]!.focus();
    } else {
      container.focus();
    }

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Tab') return;
      const focusables = getFocusable();
      if (focusables.length === 0) {
        event.preventDefault();
        container.focus();
        return;
      }
      const first = focusables[0]!;
      const last = focusables[focusables.length - 1]!;
      const current = document.activeElement as HTMLElement | null;
      if (event.shiftKey) {
        if (!current || current === first || !container.contains(current)) {
          event.preventDefault();
          last.focus();
        }
      } else if (!current || current === last || !container.contains(current)) {
        event.preventDefault();
        first.focus();
      }
    };

    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      if (previouslyFocused && previouslyFocused.isConnected && typeof previouslyFocused.focus === 'function') {
        previouslyFocused.focus();
      }
    };
  }, [active, containerRef]);
}

export interface PlayerOverlaysProps {
  hudFeedback: HudFeedback | null;
  onExit: () => void;
  activeMarker: PlaybackMarker | undefined;
  onSkipActiveMarker: () => void;
  undoAutoSkip?: AutoSkipUndoState | null;
  onUndoAutoSkip?: () => void;
  upNextVisible: boolean;
  nextEpisodeThumbUrl: string;
  autoPlayNext: boolean;
  upNextCountdown: number;
  upNextProgressPct: number;
  onPlayNextEpisode: () => void;
  onDismissUpNext: () => void;
  onToggleAutoPlayNext: (next: boolean) => void;
  showShortcuts: boolean;
  onCloseShortcuts: () => void;
  showMobileSheet: boolean;
  onCloseMobileSheet: () => void;
  qualityOptions: readonly QualityOption[];
  activeQualityOptionId: string;
  onQualityChange: (nextId: string) => void;
  onAudioChange: (nextIdx: number) => void;
  onSubtitleChange: (nextIdx: number) => void;
  secondarySubCandidates?: readonly PlaybackSubtitleTrack[];
  hasLocalSubtitle?: boolean;
  onPickLocalSubtitle?: () => void;
  nightAudioActive?: boolean;
  onToggleNightAudio?: () => void;
  videoFitLabel?: string;
  onCycleVideoFit?: () => void;
  canUpdatePrefs: boolean;
  subFontScale: number;
  subBgOpacity: number;
  subBottomOffset: number;
  subBrightness: number;
  onSubFontScaleChange: (next: number) => void;
  onSubBgOpacityChange: (next: number) => void;
  onSubBottomOffsetChange: (next: number) => void;
  onSubBrightnessChange: (next: number) => void;
  onPlaybackRateChange: (nextRate: number) => void;
  chapters: readonly PlaybackMarker[];
  activeChapter: PlaybackMarker | null;
  onSelectChapter: (startMs: number) => void;
  pipSupported: boolean;
  onTogglePip: () => void;
}

export const PlayerOverlays = memo(function PlayerOverlays({
  hudFeedback,
  onExit,
  activeMarker,
  onSkipActiveMarker,
  undoAutoSkip = null,
  onUndoAutoSkip,
  upNextVisible,
  nextEpisodeThumbUrl,
  autoPlayNext,
  upNextCountdown,
  upNextProgressPct,
  onPlayNextEpisode,
  onDismissUpNext,
  onToggleAutoPlayNext,
  showShortcuts,
  onCloseShortcuts,
  showMobileSheet,
  onCloseMobileSheet,
  qualityOptions,
  activeQualityOptionId,
  onQualityChange,
  onAudioChange,
  onSubtitleChange,
  secondarySubCandidates = [],
  hasLocalSubtitle = false,
  onPickLocalSubtitle,
  nightAudioActive = false,
  onToggleNightAudio,
  videoFitLabel = 'Fit',
  onCycleVideoFit,
  canUpdatePrefs,
  subFontScale,
  subBgOpacity,
  subBottomOffset,
  subBrightness,
  onSubFontScaleChange,
  onSubBgOpacityChange,
  onSubBottomOffsetChange,
  onSubBrightnessChange,
  onPlaybackRateChange,
  chapters,
  activeChapter,
  onSelectChapter,
  pipSupported,
  onTogglePip,
}: PlayerOverlaysProps) {
  const controller = usePlayerController();
  const onRetry = controller.retry;
  const onSecondarySubtitleChange = controller.setSecondarySubtitleTrack;
  const onAdjustSubtitleOffsetMs = controller.adjustSubtitleOffsetMs;
  const onResetSubtitleOffsetMs = controller.resetSubtitleOffsetMs;
  const {
    loading,
    buffering,
    error,
    nextEpisode,
    paused,
    ended,
    session,
    selectedAudioIdx,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    playbackRate,
    isPip,
  } = usePlayerSelector(
    (s) => ({
      loading: s.loading,
      buffering: s.buffering,
      error: s.error,
      nextEpisode: s.nextEpisode,
      paused: s.paused,
      ended: s.ended,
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
  const shortcutsDialogRef = useRef<HTMLDivElement>(null);
  const mobileSheetRef = useRef<HTMLDivElement>(null);

  useModalFocusTrap(showShortcuts, shortcutsDialogRef);
  useModalFocusTrap(showMobileSheet, mobileSheetRef);

  return (
    <>
      {/* Keep the live region mounted so screen readers announce sequential HUD updates reliably. */}
      <div
        className={`player-hud-feedback ${hudFeedback ? '' : 'is-hidden'}`}
        role="status"
        aria-live="polite"
        aria-atomic="true"
      >
        {hudFeedback?.icon && <Icon name={hudFeedback.icon} size={20} />}
        <span>{hudFeedback?.label ?? ''}</span>
      </div>

      {buffering && !loading && !error && (
        <div
          className="player-buffering"
          data-testid="player-buffering"
          role="status"
          aria-live="polite"
          aria-label="Buffering"
        >
          <div className="spinner" />
        </div>
      )}

      {loading && (
        <div className="player-overlay" role="status" aria-live="polite">
          <div className="spinner" aria-hidden="true" />
          <p>Preparing stream…</p>
        </div>
      )}

      {error && (
        <div className="player-overlay">
          <p className="alert alert--error" role="alert">
            {error}
          </p>
          <div className="player-overlay__actions">
            <button type="button" className="btn btn--primary" onClick={onRetry}>
              Retry
            </button>
            <button type="button" className="btn btn--ghost" onClick={onExit}>
              Back
            </button>
          </div>
        </div>
      )}

      {activeMarker && !(upNextVisible && activeMarker.kind === 'credits') && (
        <button
          type="button"
          className="skip-marker-btn"
          onClick={(e) => {
            blurOnPointerClick(e);
            onSkipActiveMarker();
          }}
        >
          <Icon name="skipForward" size={16} />
          <span>
            Skip{' '}
            {activeMarker.title ||
              (activeMarker.kind === 'credits'
                ? 'Credits'
                : activeMarker.kind === 'recap'
                  ? 'Recap'
                  : 'Intro')}
          </span>
        </button>
      )}

      {undoAutoSkip && onUndoAutoSkip && !activeMarker && !upNextVisible && (
        <button
          type="button"
          className="skip-marker-btn skip-marker-btn--undo"
          data-testid="undo-autoskip-btn"
          onClick={(e) => {
            blurOnPointerClick(e);
            onUndoAutoSkip();
          }}
        >
          <Icon name="restart" size={16} />
          <span>Undo Skip {undoAutoSkip.label}</span>
        </button>
      )}

      {upNextVisible && nextEpisode && (
        <aside className="up-next-card" aria-label="Up Next">
          {nextEpisodeThumbUrl && (
            <div className="up-next-card__thumb">
              <img src={nextEpisodeThumbUrl} alt="" />
            </div>
          )}
          <div className="up-next-card__body">
            <div className="up-next-card__kicker">
              {autoPlayNext
                ? paused && !ended
                  ? `Up Next · Paused (${upNextCountdown}s)`
                  : `Up Next · Playing in ${upNextCountdown}s`
                : 'Up Next'}
            </div>
            <div className="up-next-card__title">
              {formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num) ? (
                <span className="up-next-card__code">
                  {formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num)}
                </span>
              ) : null}
              <strong>{nextEpisode.title}</strong>
            </div>
            {autoPlayNext && (
              <div className="up-next-card__bar" aria-hidden="true">
                <span style={{ width: `${upNextProgressPct}%` }} />
              </div>
            )}
            <div className="up-next-card__actions">
              <button type="button" className="btn btn--primary" onClick={onPlayNextEpisode}>
                <Icon name="play" size={16} />
                <span>Play Next</span>
              </button>
              <button type="button" className="btn btn--ghost" onClick={onDismissUpNext}>
                Cancel
              </button>
            </div>
            <label className="up-next-card__toggle">
              <input
                type="checkbox"
                checked={autoPlayNext}
                onChange={(e) => onToggleAutoPlayNext(e.target.checked)}
              />
              <span>Auto-play next</span>
            </label>
          </div>
        </aside>
      )}

      {showShortcuts && (
        <div
          className="player-modal-backdrop"
          role="presentation"
          onClick={(e) => {
            if (e.target === e.currentTarget) {
              onCloseShortcuts();
            }
          }}
        >
          <div
            ref={shortcutsDialogRef}
            tabIndex={-1}
            className="shortcuts-modal"
            role="dialog"
            aria-modal="true"
            aria-label="Keyboard shortcuts"
          >
            <div className="shortcuts-modal__header">
              <strong>Keyboard Shortcuts</strong>
              <button
                type="button"
                className="btn btn--ghost btn--icon"
                aria-label="Close keyboard shortcuts"
                onClick={onCloseShortcuts}
              >
                <Icon name="close" size={16} />
              </button>
            </div>
            <ul className="shortcuts-modal__list">
              {PLAYER_SHORTCUT_LEGEND.map((entry) => (
                <li key={entry.description} className="shortcuts-modal__row">
                  <span>{entry.description}</span>
                  <span className="shortcuts-modal__keys">
                    {entry.keys.map((k) => (
                      <kbd key={k}>{k}</kbd>
                    ))}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        </div>
      )}

      {showMobileSheet && (
        <div
          className="player-modal-backdrop player-modal-backdrop--sheet"
          role="presentation"
          onClick={(e) => {
            if (e.target === e.currentTarget) {
              onCloseMobileSheet();
            }
          }}
        >
          <div
            ref={mobileSheetRef}
            tabIndex={-1}
            className="player-mobile-sheet"
            role="dialog"
            aria-modal="true"
            aria-label="Playback settings and tracks"
          >
            <div className="player-mobile-sheet__header">
              <strong>Tracks &amp; Settings</strong>
              <button
                type="button"
                className="btn btn--ghost btn--icon"
                aria-label="Close playback settings"
                onClick={onCloseMobileSheet}
              >
                <Icon name="close" size={16} />
              </button>
            </div>

            <div className="player-mobile-sheet__body">
              {session && qualityOptions.length > 1 && (
                <label className="player-mobile-sheet__field">
                  <span>Quality</span>
                  <select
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
                <label className="player-mobile-sheet__field">
                  <span>Audio</span>
                  <select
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
                <label className="player-mobile-sheet__field">
                  <span>Subtitles</span>
                  <select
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
              )}

              {session &&
                (selectedSubIdx >= 0 || hasLocalSubtitle) &&
                session.subtitle_delivery !== 'burn_in' && (
                <div className="player-mobile-sheet__subtune">
                  <div className="subtitle-tune-popover__header">
                    <span>Subtitle Sync</span>
                    <span className="subtitle-tune-popover__value">
                      {formatSubtitleOffsetMs(subtitleOffsetMs)}
                    </span>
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
                          min={0.5}
                          max={1}
                          step={0.05}
                          value={subBrightness}
                          onChange={(e) => onSubBrightnessChange(Number(e.target.value))}
                        />
                      </label>
                    </div>
                  )}
                </div>
              )}

              {secondarySubCandidates.length > 0 && onSecondarySubtitleChange && (
                <label className="player-mobile-sheet__field">
                  <span>Secondary Subtitle (Dual)</span>
                  <select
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
              )}

              <label className="player-mobile-sheet__field">
                <span>Playback Speed</span>
                <select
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

              {chapters.length > 0 && (
                <label className="player-mobile-sheet__field">
                  <span>Chapters</span>
                  <select
                    value={activeChapter ? activeChapter.start_ms : chapters[0]!.start_ms}
                    onChange={(e) => {
                      onSelectChapter(Number(e.target.value));
                      onCloseMobileSheet();
                    }}
                  >
                    {chapters.map((ch, idx) => (
                      <option key={`${ch.start_ms}-${idx}`} value={ch.start_ms}>
                        {`${formatTimestampMs(ch.start_ms)} · ${ch.title || `Chapter ${idx + 1}`}`}
                      </option>
                    ))}
                  </select>
                </label>
              )}

              {onToggleNightAudio && (
                <button
                  type="button"
                  className={`btn btn--ghost btn--block player-mobile-sheet__action ${
                    nightAudioActive ? 'is-active' : ''
                  }`}
                  aria-pressed={nightAudioActive}
                  onClick={() => onToggleNightAudio()}
                >
                  <Icon name="audio" size={16} />
                  <span>{nightAudioActive ? 'Night Audio: On' : 'Night Audio (Dialogue Boost)'}</span>
                </button>
              )}

              {onCycleVideoFit && (
                <button
                  type="button"
                  className="btn btn--ghost btn--block player-mobile-sheet__action"
                  onClick={() => onCycleVideoFit()}
                >
                  <Icon name="fullscreen" size={16} />
                  <span>{`Video Zoom: ${videoFitLabel}`}</span>
                </button>
              )}

              {onPickLocalSubtitle && (
                <button
                  type="button"
                  className="btn btn--ghost btn--block player-mobile-sheet__action"
                  onClick={() => {
                    onCloseMobileSheet();
                    onPickLocalSubtitle();
                  }}
                >
                  <Icon name="subtitles" size={16} />
                  <span>Load Local Subtitle (.srt / .vtt / .ass / .sup)</span>
                </button>
              )}

              {pipSupported && (
                <button
                  type="button"
                  className={`btn btn--ghost btn--block player-mobile-sheet__action ${
                    isPip ? 'is-active' : ''
                  }`}
                  onClick={() => {
                    onTogglePip();
                    onCloseMobileSheet();
                  }}
                >
                  <Icon name="pip" size={16} />
                  <span>{isPip ? 'Exit Picture-in-Picture' : 'Picture-in-Picture'}</span>
                </button>
              )}
            </div>
          </div>
        </div>
      )}
    </>
  );
});
