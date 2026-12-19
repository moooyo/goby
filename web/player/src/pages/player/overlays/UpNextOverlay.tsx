import { memo } from 'react';
import { shallowEqual, usePlayerSelector } from '../playerContext.tsx';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';
import { blurOnPointerClick } from '../types.ts';

export const UpNextOverlay = memo(function UpNextOverlay() {
  const { upNextCountdown, upNextProgressPct } = usePlayerHud();
  const {
    upNextVisible,
    nextEpisodeThumbUrl,
    autoPlayNext,
    onPlayNextEpisode,
    onDismissUpNext,
    onToggleAutoPlayNext,
  } = usePlayerUI();
  const { nextEpisode, paused, ended } = usePlayerSelector(
    (s) => ({ nextEpisode: s.nextEpisode, paused: s.paused, ended: s.ended }),
    shallowEqual,
  );

  if (!upNextVisible || !nextEpisode) return null;

  const epTitle =
    nextEpisode.item_num != null
      ? `第 ${nextEpisode.item_num} 集 · ${nextEpisode.title}`
      : nextEpisode.title;

  const kicker = autoPlayNext
    ? paused && !ended
      ? `下一集 · 已暂停（${upNextCountdown} 秒）`
      : `下一集 · ${upNextCountdown} 秒后自动播放`
    : '下一集';

  return (
    <aside className="player-next player-float" aria-label="下一集" data-testid="up-next-card">
      {nextEpisodeThumbUrl && (
        <div className="player-next-image">
          <img src={nextEpisodeThumbUrl} alt="" />
          {autoPlayNext && (
            <span
              className="player-next-progress"
              aria-hidden="true"
              style={{ width: `${100 - upNextProgressPct}%` }}
            />
          )}
        </div>
      )}
      <div className="player-next-body">
        <small>{kicker}</small>
        <h2>{epTitle}</h2>
        <div className="player-next-actions">
          <button
            type="button"
            className="player-next-primary"
            onClick={(e) => {
              blurOnPointerClick(e);
              onPlayNextEpisode();
            }}
          >
            立即播放
          </button>
          <button
            type="button"
            className="player-next-cancel"
            onClick={(e) => {
              blurOnPointerClick(e);
              onDismissUpNext();
            }}
          >
            取消
          </button>
        </div>
        <label className="player-next-toggle">
          <input
            type="checkbox"
            checked={autoPlayNext}
            onChange={(e) => onToggleAutoPlayNext(e.target.checked)}
          />
          <span>自动播放下一集</span>
        </label>
      </div>
    </aside>
  );
});
