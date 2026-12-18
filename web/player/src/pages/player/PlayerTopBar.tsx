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
  onFocusChange: (focused: boolean) => void;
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
  onFocusChange,
  onWakeChrome,
}: PlayerTopBarProps) {
  const { item, session } = usePlayerSelector(
    (s) => ({
      item: s.item?.id === itemId ? s.item : null,
      session: s.session?.item_id === itemId ? s.session : null,
    }),
    shallowEqual,
  );
  const metadata = item?.kind === 'episode'
    ? [item.group_num != null && `第 ${item.group_num} 季`, item.item_num != null && `第 ${item.item_num} 集`]
    : [item?.release_year, item?.genres?.join(' / ')];
  const detail = metadata.filter(Boolean).join(' · ');

  return (
    <header
      className="player-topbar"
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
      <div className="player-topbar__left">
        <button
          type="button"
          className="player-icon player-back"
          aria-label="Back"
          title="返回（Esc）"
          onClick={(e) => {
            blurOnPointerClick(e);
            onExit();
          }}
        >
          <Icon name="back" size={20} />
        </button>
        <div className="player-title">
          <h1><strong>{item?.title ?? '正在载入'}</strong></h1>
          <div className="player-title__details">
            {detail && <span className="player-title__meta">{detail}</span>}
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
                title="切换画面比例（Z）"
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
                aria-label={`Local: ${localSubtitleLabel} ×`}
                title="清除本地字幕"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onClearLocalSubtitle();
                }}
              >
                本地：{localSubtitleLabel} ×
              </button>
            )}
            {session?.subtitle_delivery === 'burn_in' && (
              <span className="tier-pill tier-pill--muted">硬字幕</span>
            )}
          </div>
        </div>
      </div>

      <div className="player-topbar__right">
        {hasEpisodes && (
          <button
            type="button"
            className={`player-pill ${showEpisodes ? 'is-active' : ''}`}
            data-testid="toggle-episodes-btn"
            title="选集（E）"
            aria-label="Episodes"
            aria-expanded={showEpisodes}
            onClick={(e) => {
              blurOnPointerClick(e);
              onToggleEpisodes();
            }}
          >
            <Icon name="collections" size={16} />
            <span>选集</span>
          </button>
        )}
        <button
          type="button"
          className={`player-pill player-desktop-action ${nightAudioActive ? 'is-active' : ''}`}
          data-testid="toggle-night-audio-btn"
          title="夜间音效：增强对白并压低响声（A）"
          aria-label="Toggle Night Audio"
          aria-pressed={nightAudioActive}
          onClick={(e) => {
            blurOnPointerClick(e);
            onToggleNightAudio();
          }}
        >
          <Icon name="audio" size={16} />
          <span>夜间音效</span>
        </button>
        <button
          type="button"
          className="player-icon player-desktop-action"
          data-testid="load-local-subtitle-btn"
          title="载入本地字幕"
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
          className={`player-icon ${showStats ? 'is-active' : ''}`}
          title="播放信息（I）"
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
          className={`player-icon player-shortcuts-btn ${
            showShortcuts ? 'is-active' : ''
          }`}
          title="键盘快捷键（?）"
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
              className={`player-icon ${item.user_state.watched ? 'is-active' : ''}`}
              title={item.user_state.watched ? '标记为未看' : '标记为已看'}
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
              className={`player-icon ${item.user_state.favorite ? 'is-active' : ''}`}
              title={item.user_state.favorite ? '取消收藏' : '收藏'}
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
