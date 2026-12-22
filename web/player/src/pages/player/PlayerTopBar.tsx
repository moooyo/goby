import { memo } from 'react';
import { Icon } from '../../components/Icons';
import { usePlayerSelector } from './playerContext.tsx';
import { formatPlayerTitleParts } from './playerLabels.ts';
import { usePlayerUI } from './playerUIContext.tsx';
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
  const { layoutMode } = usePlayerUI();
  const isPortrait = layoutMode === 'portrait';
  const item = usePlayerSelector((s) => (s.item?.id === itemId ? s.item : null));

  const { headingTitle, subtitleText } = formatPlayerTitleParts(item, seriesTitle);

  return (
    <header
      className={`player-topbar ${isPortrait ? 'player-topbar--portrait' : 'player-topbar--minimal'}`}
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
        className="player-bar-btn player-back"
        aria-label="返回（Esc）"
        title="返回（Esc）"
        onClick={(e) => {
          blurOnPointerClick(e);
          onExit();
        }}
      >
        <Icon name="back" size={22} />
      </button>

      {isPortrait && (
        <>
          <div className="player-title player-title--portrait">
            <h1>{headingTitle}</h1>
            {subtitleText && <p>{subtitleText}</p>}
          </div>

          <div className="player-topbar__tools">
            <button
              type="button"
              className={`player-bar-btn ${settingsOpen ? 'is-open' : ''}`}
              data-panel-trigger="more"
              data-testid="player-more-settings-btn"
              aria-label="更多设置"
              aria-expanded={settingsOpen}
              title="更多设置"
              onClick={(e) => {
                blurOnPointerClick(e);
                onToggleSettings();
              }}
            >
              <Icon name="moreHorizontal" size={22} />
            </button>
          </div>
        </>
      )}
    </header>
  );
});
