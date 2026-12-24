import { memo, useEffect, useState } from 'react';
import {
  DEFAULT_UP_NEXT_COUNTDOWN_SEC,
  shouldTickUpNextCountdown,
} from '../../../lib/upNext.ts';
import { shallowEqual, usePlayerSelector } from '../playerContext.tsx';
import { usePlayerUI } from '../playerUIContext.tsx';
import { blurOnPointerClick } from '../types.ts';

export const UpNextOverlay = memo(function UpNextOverlay() {
  const {
    itemId,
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

  // Isolate the 1Hz Up Next countdown inside this leaf component so PlayerPageBody
  // and sibling overlays do not re-render every second.
  const [countdown, setCountdown] = useState<number>(DEFAULT_UP_NEXT_COUNTDOWN_SEC);

  useEffect(() => {
    setCountdown(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
  }, [itemId]);

  useEffect(() => {
    if (!upNextVisible || !autoPlayNext) {
      setCountdown(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
    }
  }, [upNextVisible, autoPlayNext]);

  const shouldTick = shouldTickUpNextCountdown({
    visible: upNextVisible,
    autoPlayNext,
    paused,
    ended,
  });

  useEffect(() => {
    if (!shouldTick) return undefined;
    const timer = window.setInterval(() => {
      setCountdown((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [shouldTick]);

  useEffect(() => {
    if (shouldTick && countdown === 0) {
      onPlayNextEpisode();
    }
  }, [shouldTick, countdown, onPlayNextEpisode]);

  if (!upNextVisible || !nextEpisode) return null;

  const progressPct = Math.max(
    0,
    Math.min(100, (countdown / DEFAULT_UP_NEXT_COUNTDOWN_SEC) * 100),
  );

  const epTitle =
    nextEpisode.item_num != null
      ? `第 ${nextEpisode.item_num} 集 · ${nextEpisode.title}`
      : nextEpisode.title;

  const kicker = autoPlayNext
    ? paused && !ended
      ? `下一集 · 已暂停（${countdown} 秒）`
      : `下一集 · ${countdown} 秒后自动播放`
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
              style={{ width: `${100 - progressPct}%` }}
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
