import { Icon } from '../../components/Icons';
import type { EntityCredit, ItemSummary } from '../../lib/api.ts';
import {
  formatDurationMs,
  formatEpisodeCode,
  formatRemainingMs,
  progressPercent,
} from '../../lib/format.ts';

export interface DetailShelvesSectionProps {
  seasons: ItemSummary[];
  selectedSeasonId: number | null;
  onSelectSeason: (seasonId: number) => void;
  episodes: ItemSummary[];
  episodesLoading: boolean;
  albumTracks: ItemSummary[];
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
}

export function DetailShelvesSection({
  seasons,
  selectedSeasonId,
  onSelectSeason,
  episodes,
  episodesLoading,
  albumTracks,
  onOpenItem,
  onPlayItem,
  onPlayTracks,
  onEnqueueTrack,
}: DetailShelvesSectionProps) {
  return (
    <>
      {seasons.length > 0 && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Seasons</h2>
          </div>
          <div className="season-tabs" role="tablist">
            {seasons.map((season) => (
              <button
                key={season.id}
                type="button"
                role="tab"
                aria-selected={selectedSeasonId === season.id}
                className={`season-tab ${selectedSeasonId === season.id ? 'is-active' : ''}`}
                onClick={() => onSelectSeason(season.id)}
              >
                <span>{season.title || `Season ${season.group_num ?? ''}`}</span>
                {(season.user_state?.unplayed_count ?? 0) > 0 && (
                  <small>{season.user_state.unplayed_count}</small>
                )}
              </button>
            ))}
          </div>
        </section>
      )}

      {(episodes.length > 0 || episodesLoading) && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Episodes</h2>
          </div>
          {episodesLoading ? (
            <p className="muted">Loading episodes…</p>
          ) : (
            <div className="episode-list">
              {episodes.map((ep) => {
                const epPct = progressPercent(ep);
                const code = formatEpisodeCode(ep.group_num, ep.item_num);
                return (
                  <div key={ep.id} className="episode-row">
                    <button
                      type="button"
                      className="episode-row__play"
                      aria-label={`Play ${ep.title}`}
                      onClick={() => onPlayItem(ep.id, false)}
                    >
                      <Icon name="play" size={16} />
                    </button>
                    <button
                      type="button"
                      className="episode-row__main"
                      onClick={() => onOpenItem(ep)}
                    >
                      <div className="episode-row__top">
                        {code && <span className="episode-row__code">{code}</span>}
                        <strong>{ep.title}</strong>
                        {ep.user_state?.watched && (
                          <span className="badge badge--watched" title="Watched">
                            <Icon name="check" size={12} />
                          </span>
                        )}
                      </div>
                      <div className="episode-row__bottom">
                        {ep.duration_ms ? <span>{formatDurationMs(ep.duration_ms)}</span> : null}
                        {epPct > 0 && epPct < 100 && (
                          <span>{formatRemainingMs(ep.user_state.position_ms, ep.duration_ms)}</span>
                        )}
                      </div>
                      {epPct > 0 && (
                        <div className="episode-row__bar">
                          <span style={{ width: `${epPct}%` }} />
                        </div>
                      )}
                    </button>
                  </div>
                );
              })}
            </div>
          )}
        </section>
      )}

      {albumTracks.length > 0 && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Tracks</h2>
          </div>
          <div className="episode-list">
            {albumTracks.map((track, idx) => (
              <div key={track.id} className="episode-row">
                <button
                  type="button"
                  className="episode-row__play"
                  aria-label={`Play ${track.title}`}
                  onClick={() =>
                    onPlayTracks ? onPlayTracks(albumTracks, idx) : onPlayItem(track.id, false)
                  }
                >
                  <Icon name="play" size={16} />
                </button>
                <button
                  type="button"
                  className="episode-row__main"
                  onClick={() => onOpenItem(track)}
                >
                  <div className="episode-row__top">
                    <span className="episode-row__code">
                      {String(track.item_num ?? idx + 1).padStart(2, '0')}
                    </span>
                    <strong>{track.title}</strong>
                  </div>
                  <div className="episode-row__bottom">
                    {track.duration_ms ? <span>{formatDurationMs(track.duration_ms)}</span> : null}
                  </div>
                </button>
                {onEnqueueTrack && (
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => onEnqueueTrack(track)}
                  >
                    + Queue
                  </button>
                )}
              </div>
            ))}
          </div>
        </section>
      )}
    </>
  );
}

export function DetailCreditsShelf({ people }: { people: EntityCredit[] }) {
  if (people.length === 0) return null;
  return (
    <section className="shelf">
      <div className="shelf__header">
        <h2>Cast &amp; Crew</h2>
      </div>
      <div className="credits-grid">
        {people.map((person) => (
          <div key={`${person.entity_id}-${person.sort_order}`} className="credit-card">
            <strong>{person.name}</strong>
            <span>{person.character_name || person.role || 'Contributor'}</span>
          </div>
        ))}
      </div>
    </section>
  );
}
