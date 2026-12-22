import { memo } from 'react';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { usePlayerHud, usePlayerUI } from './playerUIContext.tsx';
import { MarkerSkipOverlay } from './overlays/MarkerSkipOverlay.tsx';
import { ShortcutsModal } from './overlays/ShortcutsModal.tsx';
import { UpNextOverlay } from './overlays/UpNextOverlay.tsx';
import { blurOnPointerClick } from './types.ts';

const HudFeedbackBanner = memo(function HudFeedbackBanner() {
  const { hudFeedback } = usePlayerHud();
  const pos = hudFeedback?.position ?? 'center';
  const posClass =
    pos === 'left'
      ? 'player-hud-feedback--left'
      : pos === 'right'
        ? 'player-hud-feedback--right'
        : '';

  return (
    <div
      className={`player-hud-feedback ${posClass} ${hudFeedback ? '' : 'is-hidden'}`}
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
  const {
    layoutMode,
    showResumePill,
    upNextVisible,
    qualityOptions,
    onExit,
    onTogglePlayPause,
    onRestartFromBeginning,
    onSetActivePanel,
  } = usePlayerUI();
  const { phase, loading, buffering, error, paused, autoplayBlocked, ended } = usePlayerSelector(
    (s) => ({
      phase: s.phase,
      loading: s.loading,
      buffering: s.buffering,
      error: s.error,
      paused: s.paused,
      autoplayBlocked: s.autoplayBlocked,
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
          aria-label="正在缓冲"
        >
          <span aria-hidden="true" />
        </div>
      )}

      {loading && (
        <div className="player-overlay player-overlay--loading" role="status" aria-live="polite">
          <div className="player-loading-ring" aria-hidden="true" />
          <p>正在准备播放…</p>
        </div>
      )}

      {phase === 'ready' && paused && !ended && !buffering && !error && (
        autoplayBlocked ? (
          <div className="player-autoplay-overlay" data-testid="player-autoplay-overlay">
            <button
              className="player-icon player-big-play"
              type="button"
              aria-label="播放"
              title="播放"
              onClick={(e) => {
                blurOnPointerClick(e);
                onTogglePlayPause();
              }}
            >
              <Icon name="play" size={40} />
            </button>
            <p className="player-autoplay-overlay__hint">点按播放继续</p>
          </div>
        ) : (
          <button
            className="player-icon player-big-play"
            type="button"
            aria-label="继续播放"
            title="继续播放"
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePlayPause();
            }}
          >
            <Icon name="play" size={40} />
          </button>
        )
      )}

      {showResumePill && layoutMode === 'portrait' && (
        <div className="player-resume player-float" data-testid="player-resume-pill">
          <button
            type="button"
            onClick={(e) => {
              blurOnPointerClick(e);
              onRestartFromBeginning();
            }}
          >
            <Icon name="replay" size={15} />
            <span>从头播放</span>
          </button>
        </div>
      )}

      {phase === 'ready' && ended && !upNextVisible && !error && !loading && (
        <div className="player-ended" data-testid="player-ended-overlay">
          <h2>播放结束</h2>
          <div className="player-ended__actions">
            <button
              type="button"
              className="player-ended__primary"
              onClick={(e) => {
                blurOnPointerClick(e);
                onRestartFromBeginning();
              }}
            >
              重新播放
            </button>
            <button
              type="button"
              className="player-ended__secondary"
              onClick={(e) => {
                blurOnPointerClick(e);
                onExit();
              }}
            >
              返回详情
            </button>
          </div>
        </div>
      )}

      {error && (
        <div className="player-error" role="alert" data-testid="player-error-overlay">
          <h1>暂时无法播放</h1>
          <p>{error}</p>
          <div className="player-error__actions">
            <button
              type="button"
              className="player-error__primary"
              onClick={(e) => {
                blurOnPointerClick(e);
                controller.retry();
              }}
            >
              重试
            </button>
            {qualityOptions.length > 1 && (
              <button
                type="button"
                className="player-error__secondary"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onSetActivePanel('quality');
                }}
              >
                选择画质
              </button>
            )}
            <button
              type="button"
              className="player-error__secondary"
              onClick={(e) => {
                blurOnPointerClick(e);
                onExit();
              }}
            >
              返回详情
            </button>
          </div>
        </div>
      )}

      <MarkerSkipOverlay />
      <UpNextOverlay />
      <ShortcutsModal />
    </>
  );
});
