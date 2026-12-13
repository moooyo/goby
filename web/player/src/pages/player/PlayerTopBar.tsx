import type { ItemDetail, PlaybackSessionResponse } from '../../lib/api.ts';
import { formatTierLabel } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { blurOnPointerClick } from './types.ts';

export interface PlayerTopBarProps {
  itemId: number;
  item: ItemDetail | null;
  session: PlaybackSessionResponse | null;
  activeHeightBadge: string;
  wasmAudioActive: boolean;
  videoFitBadge: string;
  showStats: boolean;
  showShortcuts: boolean;
  onExit: () => void;
  onCycleVideoFit: () => void;
  onToggleStats: () => void;
  onToggleShortcuts: () => void;
  onToggleWatched: () => void;
  onToggleFavorite: () => void;
  onHoverChange: (hovering: boolean) => void;
  onWakeChrome: () => void;
}

export function PlayerTopBar({
  itemId,
  item,
  session,
  activeHeightBadge,
  wasmAudioActive,
  videoFitBadge,
  showStats,
  showShortcuts,
  onExit,
  onCycleVideoFit,
  onToggleStats,
  onToggleShortcuts,
  onToggleWatched,
  onToggleFavorite,
  onHoverChange,
  onWakeChrome,
}: PlayerTopBarProps) {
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
          {session?.subtitle_delivery === 'burn_in' && (
            <span className="tier-pill tier-pill--muted">Sub Burn-in</span>
          )}
        </div>
      </div>

      <div className="player-topbar__right">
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
}
