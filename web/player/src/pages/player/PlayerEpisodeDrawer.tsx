import { memo, useEffect, useMemo, useRef, useState } from 'react';
import type { ItemSummary } from '../../lib/api.ts';
import { computeEpisodeProgressPct, groupEpisodesBySeason } from '../../lib/episodes.ts';
import { formatEpisodeCode, formatTimestampMs } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { blurOnPointerClick } from './types.ts';

export interface PlayerEpisodeDrawerProps {
  readonly open: boolean;
  readonly currentItemId: number;
  readonly currentSeasonNum?: number;
  readonly episodes: readonly ItemSummary[];
  readonly onSelectEpisode: (episodeId: number) => void;
  readonly onClose: () => void;
}

export const PlayerEpisodeDrawer = memo(function PlayerEpisodeDrawer({
  open,
  currentItemId,
  currentSeasonNum,
  episodes,
  onSelectEpisode,
  onClose,
}: PlayerEpisodeDrawerProps) {
  const seasons = useMemo(() => groupEpisodesBySeason(episodes), [episodes]);
  const [selectedSeason, setSelectedSeason] = useState<number>(
    currentSeasonNum ?? seasons[0]?.seasonNumber ?? 1,
  );
  const activeRowRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    if (!open) return;
    if (currentSeasonNum !== undefined && seasons.some((s) => s.seasonNumber === currentSeasonNum)) {
      setSelectedSeason(currentSeasonNum);
    } else if (seasons[0]) {
      setSelectedSeason(seasons[0].seasonNumber);
    }
  }, [open, currentSeasonNum, seasons]);

  useEffect(() => {
    if (!open) return;
    const raf = window.requestAnimationFrame(() => {
      activeRowRef.current?.scrollIntoView({ block: 'nearest' });
    });
    return () => window.cancelAnimationFrame(raf);
  }, [open, selectedSeason]);

  if (!open || seasons.length === 0) {
    return null;
  }

  const activeGroup =
    seasons.find((s) => s.seasonNumber === selectedSeason) ?? seasons[0]!;

  return (
    <div
      className="player-drawer-backdrop"
      role="presentation"
      onClick={(e) => {
        e.stopPropagation();
        onClose();
      }}
      onPointerDown={(e) => e.stopPropagation()}
    >
      <aside
        className="player-episode-drawer"
        role="dialog"
        aria-modal="true"
        aria-label="Episode selector"
        data-testid="player-episode-drawer"
        onClick={(e) => e.stopPropagation()}
        onPointerDown={(e) => e.stopPropagation()}
      >
        <div className="player-episode-drawer__header">
          <div>
            <strong>Episodes</strong>
            <span className="player-episode-drawer__count">
              {activeGroup.episodes.length} in{' '}
              {activeGroup.seasonNumber === 0 ? 'Specials' : `Season ${activeGroup.seasonNumber}`}
            </span>
          </div>
          <button
            type="button"
            className="btn btn--ghost btn--icon"
            aria-label="Close episodes"
            title="Close (E / Esc)"
            onClick={(e) => {
              blurOnPointerClick(e);
              onClose();
            }}
          >
            <Icon name="close" size={16} />
          </button>
        </div>

        {seasons.length > 1 && (
          <div className="player-episode-drawer__seasons" role="tablist" aria-label="Seasons">
            {seasons.map((s) => (
              <button
                key={s.seasonNumber}
                type="button"
                role="tab"
                aria-selected={s.seasonNumber === activeGroup.seasonNumber}
                className={`player-season-pill ${
                  s.seasonNumber === activeGroup.seasonNumber ? 'is-active' : ''
                }`}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  setSelectedSeason(s.seasonNumber);
                }}
              >
                {s.seasonNumber === 0 ? 'Specials' : `S${s.seasonNumber}`}
              </button>
            ))}
          </div>
        )}

        <div className="player-episode-drawer__list">
          {activeGroup.episodes.map((ep) => {
            const isCurrent = ep.id === currentItemId;
            const code = formatEpisodeCode(ep.group_num, ep.item_num);
            const pct = computeEpisodeProgressPct(ep);
            return (
              <button
                key={ep.id}
                ref={isCurrent ? activeRowRef : undefined}
                type="button"
                className={`player-episode-row ${isCurrent ? 'is-current' : ''}`}
                aria-current={isCurrent ? 'true' : undefined}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  if (isCurrent) {
                    onClose();
                  } else {
                    onSelectEpisode(ep.id);
                  }
                }}
              >
                <div className="player-episode-row__top">
                  <span className="player-episode-row__code">
                    {code || `#${ep.item_num ?? ep.id}`}
                  </span>
                  <span className="player-episode-row__meta">
                    {isCurrent && <span className="player-episode-row__now">Playing</span>}
                    {ep.user_state?.watched && !isCurrent && (
                      <Icon name="check" size={13} />
                    )}
                    {ep.duration_ms ? formatTimestampMs(ep.duration_ms) : ''}
                  </span>
                </div>
                <div className="player-episode-row__title">{ep.title}</div>
                {pct > 0 && pct < 100 && (
                  <div className="player-episode-row__progress">
                    <div style={{ width: `${pct}%` }} />
                  </div>
                )}
              </button>
            );
          })}
        </div>
      </aside>
    </div>
  );
});
