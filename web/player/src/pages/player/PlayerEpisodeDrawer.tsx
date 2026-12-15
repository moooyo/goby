import { memo, useEffect, useMemo, useRef, useState } from 'react';
import { computeEpisodeProgressPct, groupEpisodesBySeason } from '../../lib/episodes.ts';
import { formatEpisodeCode, formatTimestampMs } from '../../lib/format.ts';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick } from './types.ts';

export interface PlayerEpisodeDrawerProps {
  readonly open: boolean;
  readonly currentItemId: number;
  readonly onSelectEpisode: (episodeId: number) => void;
  readonly onClose: () => void;
}

const FOCUSABLE_SELECTOR =
  'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

export const PlayerEpisodeDrawer = memo(function PlayerEpisodeDrawer({
  open,
  currentItemId,
  onSelectEpisode,
  onClose,
}: PlayerEpisodeDrawerProps) {
  const { episodes, currentSeasonNum } = usePlayerSelector(
    (s) => ({ episodes: s.seriesEpisodes, currentSeasonNum: s.item?.group_num }),
    shallowEqual,
  );
  const seasons = useMemo(() => groupEpisodesBySeason(episodes), [episodes]);
  const [selectedSeason, setSelectedSeason] = useState<number>(
    currentSeasonNum ?? seasons[0]?.seasonNumber ?? 1,
  );
  const drawerRef = useRef<HTMLElement>(null);
  const activeRowRef = useRef<HTMLButtonElement | null>(null);

  // Trap keyboard focus inside the modal drawer and restore prior focus on close.
  useEffect(() => {
    if (!open) return;
    const container = drawerRef.current;
    if (!container) return;
    const previouslyFocused = document.activeElement as HTMLElement | null;
    const getFocusable = () =>
      Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter(
        (el) => el.offsetParent !== null,
      );
    const focusables = getFocusable();
    (activeRowRef.current ?? focusables[0])?.focus();

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Tab') return;
      const items = getFocusable();
      if (items.length === 0) return;
      const first = items[0]!;
      const last = items[items.length - 1]!;
      const current = document.activeElement as HTMLElement | null;
      if (event.shiftKey) {
        if (!current || current === first || !container.contains(current)) {
          event.preventDefault();
          last.focus();
        }
      } else if (!current || current === last || !container.contains(current)) {
        event.preventDefault();
        first.focus();
      }
    };

    container.addEventListener('keydown', onKeyDown);
    return () => {
      container.removeEventListener('keydown', onKeyDown);
      if (previouslyFocused && document.contains(previouslyFocused)) {
        previouslyFocused.focus();
      }
    };
  }, [open]);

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
        ref={drawerRef}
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
            {seasons.map((s, idx) => (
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
                onKeyDown={(e) => {
                  if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
                    e.preventDefault();
                    const dir = e.key === 'ArrowRight' ? 1 : -1;
                    const nextIdx = (idx + dir + seasons.length) % seasons.length;
                    setSelectedSeason(seasons[nextIdx]!.seasonNumber);
                  }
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
