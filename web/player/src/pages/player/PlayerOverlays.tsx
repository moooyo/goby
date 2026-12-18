import { memo } from 'react';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { usePlayerHud, usePlayerUI } from './playerUIContext.tsx';
import { MarkerSkipOverlay } from './overlays/MarkerSkipOverlay.tsx';
import { MobileActionSheet } from './overlays/MobileActionSheet.tsx';
import { ShortcutsModal } from './overlays/ShortcutsModal.tsx';
import { UpNextOverlay } from './overlays/UpNextOverlay.tsx';

const HudFeedbackBanner = memo(function HudFeedbackBanner() {
  const { hudFeedback } = usePlayerHud();
  return (
    <div
      className={`player-hud-feedback ${hudFeedback ? '' : 'is-hidden'}`}
      role="status"
      aria-live="polite"
      aria-atomic="true"
    >
      {hudFeedback?.icon && <Icon name={hudFeedback.icon} size={20} />}
      <span>{hudFeedback?.label ?? ''}</span>
    </div>
  );
});

export const PlayerOverlays = memo(function PlayerOverlays() {
  const controller = usePlayerController();
  const { onExit, onTogglePlayPause } = usePlayerUI();
  const { phase, loading, buffering, error, paused, ended } = usePlayerSelector(
    (s) => ({
      phase: s.phase,
      loading: s.loading,
      buffering: s.buffering,
      error: s.error,
      paused: s.paused,
      ended: s.ended,
    }),
    shallowEqual,
  );

  return (
    <>
      {/* Keep the live region mounted so screen readers announce sequential HUD updates reliably. */}
      <HudFeedbackBanner />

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
        <div className="player-overlay player-overlay--loading" role="status" aria-live="polite">
          <div className="spinner" aria-hidden="true" />
          <p>正在准备播放…</p>
        </div>
      )}

      {phase === 'ready' && paused && !ended && !buffering && !error && (
        <button
          className="player-icon player-big-play"
          type="button"
          aria-label="Resume playback"
          title="继续播放"
          onClick={onTogglePlayPause}
        >
          <Icon name="play" size={40} />
        </button>
      )}

      {error && (
        <div className="player-overlay">
          <p className="alert alert--error" role="alert">
            {error}
          </p>
          <div className="player-overlay__actions">
            <button type="button" className="btn btn--primary" onClick={controller.retry}>
              Retry
            </button>
            <button type="button" className="btn btn--ghost" onClick={onExit}>
              Back
            </button>
          </div>
        </div>
      )}

      <MarkerSkipOverlay />
      <UpNextOverlay />
      <ShortcutsModal />
      <MobileActionSheet />
    </>
  );
});
