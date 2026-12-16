import { memo } from 'react';
import { formatEpisodeCode } from '../../../lib/format.ts';
import { Icon } from '../../../components/Icons';
import { shallowEqual, usePlayerSelector } from '../playerContext.tsx';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';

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

  const epCode = formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num);

  return (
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
          {epCode ? <span className="up-next-card__code">{epCode}</span> : null}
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
  );
});
