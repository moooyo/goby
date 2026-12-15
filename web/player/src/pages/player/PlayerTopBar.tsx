import { memo } from 'react';
import { formatTierLabel } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick } from './types.ts';

export interface PlayerTopBarProps {
  itemId: number;
  activeHeightBadge: string;
  wasmAudioActive: boolean;
  nightAudioActive: boolean;
  videoFitBadge: string;
  localSubtitleLabel?: string;
  hasEpisodes: boolean;
  showEpisodes: boolean;
  showStats: boolean;
  showShortcuts: boolean;
  onExit: () => void;
  onToggleNightAudio: () => void;
  onCycleVideoFit: () => void;
  onPickLocalSubtitle: () => void;
  onClearLocalSubtitle: () => void;
  onToggleEpisodes: () => void;
  onToggleStats: () => void;
  onToggleShortcuts: () => void;
  onToggleWatched: () => void;
  onToggleFavorite: () => void;
  onHoverChange: (hovering: boolean) => void;
  onWakeChrome: () => void;
}

export const PlayerTopBar = memo(function PlayerTopBar({
  itemId,
  activeHeightBadge,
  wasmAudioActive,
  nightAudioActive,
  videoFitBadge,
  localSubtitleLabel,
  hasEpisodes,
  showEpisodes,
  showStats,
  showShortcuts,
  onExit,
  onToggleNightAudio,
  onCycleVideoFit,
  onPickLocalSubtitle,
  onClearLocalSubtitle,
  onToggleEpisodes,
  onToggleStats,
  onToggleShortcuts,
  onToggleWatched,
  onToggleFavorite,
  onHoverChange,
  onWakeChrome,
}: PlayerTopBarProps) {
  const { item, session } = usePlayerSelector(
    (s) => ({ item: s.item, session: s.session }),
    shallowEqual,
  );
  return (
    <header
      className="player-topbar"
      onPointerEnter={() => onHoverChange(true)}
      onPointerLeave={() => onHoverChange(false)}
      onFocus={onWakeChrome}
    >
      <div className="player-topbar__left">
        <button
          type="button"
          className="btn btn--ghost"
          onClick={(e) => {
            blurOnPointerClick(e);
            onExit();
          }}
        >
          <Icon name="back" size={18} />
          <span>Back</span>
        </button>
        <div className="player-title">
          <strong>{item?.title ?? `Item #${itemId}`}</strong>
          {session && <span className="tier-pill">{formatTierLabel(session.tier)}</span>}
          {session && activeHeightBadge && (
            <span className="tier-pill tier-pill--muted" data-testid="active-quality-badge">
              {activeHeightBadge}
            </span>
          )}
          {wasmAudioActive && (
            <span className="tier-pill tier-pill--muted" data-testid="wasm-audio-badge">
              WASM FLAC
            </span>
          )}
          {videoFitBadge && (
            <button
              type="button"
              className="tier-pill tier-pill--muted tier-pill--interactive"
              data-testid="video-fit-badge"
              title="Cycle video zoom (Z)"
              onClick={(e) => {
                blurOnPointerClick(e);
                onCycleVideoFit();
              }}
            >
              {videoFitBadge}
            </button>
          )}
          {localSubtitleLabel && (
            <button
              type="button"
              className="tier-pill tier-pill--muted tier-pill--interactive"
              data-testid="local-subtitle-badge"
              title="Click to clear temporary local subtitle"
              onClick={(e) => {
                blurOnPointerClick(e);
                onClearLocalSubtitle();
              }}
            >
              Local: {localSubtitleLabel} ×
            </button>
          )}
          {session?.subtitle_delivery === 'burn_in' && (
            <span className="tier-pill tier-pill--muted">Sub Burn-in</span>
          )}
        </div>
      </div>

      <div className="player-topbar__right">
        {hasEpisodes && (
          <button
            type="button"
            className={`btn btn--ghost ${showEpisodes ? 'is-active' : ''}`}
            data-testid="toggle-episodes-btn"
            title="Episodes (E)"
            aria-label="Episodes"
            aria-expanded={showEpisodes}
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleEpisodes();
            }}
          >
            <Icon name="collections" size={16} />
            <span>Episodes</span>
          </button>
        )}
        <button
          type="button"
          className={`btn btn--ghost ${nightAudioActive ? 'is-active' : ''}`}
          data-testid="toggle-night-audio-btn"
          title="Night Audio — dialogue boost & dynamic range compression (A)"
          aria-label="Toggle Night Audio"
          aria-pressed={nightAudioActive}
          onClick={(e) => {
            blurOnPointerClick(e);
            onToggleNightAudio();
          }}
        >
          <Icon name="audio" size={16} />
          <span>{nightAudioActive ? 'Night On' : 'Night'}</span>
        </button>
        <button
          type="button"
          className="btn btn--ghost btn--icon"
          data-testid="load-local-subtitle-btn"
          title="Load local subtitle (.srt, .vtt, .ass)"
          aria-label="Load local subtitle"
          onClick={(e) => {
            blurOnPointerClick(e);
            onPickLocalSubtitle();
          }}
        >
          <Icon name="subtitles" size={18} />
        </button>
        <button
          type="button"
          className={`btn btn--ghost btn--icon ${showStats ? 'is-active' : ''}`}
          title="Playback technical info (I)"
          aria-label="Playback technical info"
          aria-expanded={showStats}
          onClick={(e) => {
            blurOnPointerClick(e);
            onToggleStats();
          }}
        >
          <Icon name="info" size={18} />
        </button>
        <button
          type="button"
          className={`btn btn--ghost btn--icon player-shortcuts-btn ${
            showShortcuts ? 'is-active' : ''
          }`}
          title="Keyboard shortcuts (?)"
          aria-label="Keyboard shortcuts"
          aria-expanded={showShortcuts}
          onClick={(e) => {
            blurOnPointerClick(e);
            onToggleShortcuts();
          }}
        >
          <Icon name="keyboard" size={18} />
        </button>
        {item && (
          <>
            <button
              type="button"
              className={`btn btn--ghost btn--icon ${item.user_state.watched ? 'is-active' : ''}`}
              title={item.user_state.watched ? 'Watched' : 'Mark watched'}
              aria-label="Toggle watched"
              aria-pressed={item.user_state.watched}
              onClick={(e) => {
                blurOnPointerClick(e);
                onToggleWatched();
              }}
            >
              <Icon name="check" size={18} />
            </button>
            <button
              type="button"
              className={`btn btn--ghost btn--icon ${item.user_state.favorite ? 'is-active' : ''}`}
              title={item.user_state.favorite ? 'Favorited' : 'Favorite'}
              aria-label="Toggle favorite"
              aria-pressed={item.user_state.favorite}
              onClick={(e) => {
                blurOnPointerClick(e);
                onToggleFavorite();
              }}
            >
              <Icon name={item.user_state.favorite ? 'heartFilled' : 'heart'} size={18} />
            </button>
          </>
        )}
      </div>
    </header>
  );
});
