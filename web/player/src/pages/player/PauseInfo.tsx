import { memo } from 'react';
import type { ItemDetail } from '../../lib/api.ts';
import { formatEndClockTime } from './playerLabels.ts';
import type { PlayerLayoutMode } from './types.ts';

function formatHumanMinutes(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return '';
  const totalMin = Math.max(1, Math.round(ms / 60_000));
  const hours = Math.floor(totalMin / 60);
  const mins = totalMin % 60;
  if (hours > 0) {
    return mins > 0 ? `${hours} 小时 ${mins} 分钟` : `${hours} 小时`;
  }
  return `${totalMin} 分钟`;
}

export interface PauseInfoProps {
  visible: boolean;
  item: ItemDetail | null;
  seriesTitle?: string;
  positionMs: number;
  durationMs: number;
  playbackRate: number;
  layoutMode: PlayerLayoutMode;
}

export const PauseInfo = memo(function PauseInfo({
  visible,
  item,
  seriesTitle,
  positionMs,
  durationMs,
  playbackRate,
  layoutMode,
}: PauseInfoProps) {
  if (!item) return null;

  const isEpisode = item.kind === 'episode';
  const showName = isEpisode && seriesTitle ? seriesTitle : '';
  const mainTitle = item.title;
  const seasonEp = isEpisode
    ? [
        item.group_num != null ? `第 ${item.group_num} 季` : '',
        item.item_num != null ? `第 ${item.item_num} 集` : '',
      ]
        .filter(Boolean)
        .join(' · ')
    : '';
  const totalText = formatHumanMinutes(durationMs);
  const remainingMs = Math.max(0, durationMs - positionMs);
  const remainText = remainingMs > 0 ? formatHumanMinutes(remainingMs) : '';
  const endText = remainingMs > 0 ? formatEndClockTime(remainingMs, playbackRate) : '';
  const overview = item.overview?.trim() || '';

  return (
    <>
      <div className="player-pause-dim" aria-hidden="true" />
      <aside
        className={`player-pause-info player-pause-info--${layoutMode} ${visible ? 'is-visible' : ''}`}
        data-testid="player-pause-info"
        aria-hidden={!visible}
      >
        <div className="player-pause-info__kicker">
          <i aria-hidden="true" />
          <span>已暂停</span>
        </div>
        {showName && <div className="player-pause-info__show">{showName}</div>}
        <h2 className="player-pause-info__title">{mainTitle}</h2>
        <div className="player-pause-info__meta">
          {seasonEp && (
            <span>
              <b>{seasonEp}</b>
            </span>
          )}
          {!isEpisode && item.release_year && <span>{item.release_year}</span>}
          {totalText && <span>{totalText}</span>}
          {remainText && <span>剩余 {remainText}</span>}
          {endText && <span>{endText} 结束</span>}
        </div>
        {overview && <p className="player-pause-info__overview">{overview}</p>}
        {layoutMode === 'desktop' && (
          <div className="player-pause-info__hint">
            <kbd>空格</kbd>
            <span>继续播放　·　移动鼠标显示控件</span>
          </div>
        )}
      </aside>
    </>
  );
});
