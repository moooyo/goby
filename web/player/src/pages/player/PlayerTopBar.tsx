import { memo } from 'react';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick } from './types.ts';

export interface PlayerTopBarProps {
  itemId: number;
  seriesTitle?: string;
  settingsOpen: boolean;
  onExit: () => void;
  onToggleSettings: () => void;
  onHoverChange: (hovering: boolean) => void;
  onFocusChange: (focused: boolean) => void;
  onWakeChrome: () => void;
}

export const PlayerTopBar = memo(function PlayerTopBar({
  itemId,
  seriesTitle,
  settingsOpen,
  onExit,
  onToggleSettings,
  onHoverChange,
  onFocusChange,
  onWakeChrome,
}: PlayerTopBarProps) {
  const { item } = usePlayerSelector(
    (s) => ({
      item: s.item?.id === itemId ? s.item : null,
    }),
    shallowEqual,
  );

  const isEpisode = item?.kind === 'episode';
  const seasonEpisode = isEpisode
    ? [
        item.group_num != null ? `第 ${item.group_num} 季` : '',
        item.item_num != null ? `第 ${item.item_num} 集` : '',
      ]
        .filter(Boolean)
        .join(' ')
    : '';

  const headingTitle = isEpisode
    ? seriesTitle || item.title
    : (item?.title ?? '正在载入');

  const subtitleText = isEpisode
    ? [seasonEpisode, seriesTitle ? item.title : ''].filter(Boolean).join(' · ')
    : [item?.release_year, item?.genres?.slice(0, 3).join(' / ')].filter(Boolean).join(' · ');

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
      <button
        type="button"
        className="player-icon player-back"
        aria-label="返回（Esc）"
        title="返回（Esc）"
        onClick={(e) => {
          blurOnPointerClick(e);
          onExit();
        }}
      >
        <Icon name="back" size={20} />
      </button>

      <div className="player-title">
        <h1>{headingTitle}</h1>
        {subtitleText && <p>{subtitleText}</p>}
      </div>

      <button
        type="button"
        className={`player-icon player-mobile-settings ${settingsOpen ? 'is-open' : ''}`}
        data-testid="player-more-settings-btn"
        aria-label="更多播放设置"
        aria-expanded={settingsOpen}
        title="更多播放设置"
        onClick={(e) => {
          blurOnPointerClick(e);
          onToggleSettings();
        }}
      >
        <Icon name="moreHorizontal" size={20} />
      </button>
    </header>
  );
});
