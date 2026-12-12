import { useEffect, useState, type FormEvent } from 'react';
import {
  api,
  type CollectionKind,
  type CollectionSummary,
  type ItemDetail,
  type ItemSummary,
  type MediaAsset,
  type MediaVersion,
} from '../lib/api.ts';
import {
  formatBitrateBps,
  formatDurationMs,
  formatEpisodeCode,
  formatKindLabel,
  formatRemainingMs,
  progressPercent,
} from '../lib/format.ts';
import { formatVersionOptionLabel } from '../lib/upNext.ts';
import { formatFileSize } from '../lib/preferences.ts';
import { Icon } from '../components/Icons';

interface DetailPageProps {
  itemId: number;
  revision: number;
  allowDownload?: boolean;
  onBack: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

function defaultVersion(detail: ItemDetail): MediaVersion | undefined {
  const versions = detail.versions ?? [];
  return versions.find((v) => v.is_default) ?? versions[0];
}

export function DetailPage({
  itemId,
  revision,
  allowDownload = false,
  onBack,
  onOpenItem,
  onPlayItem,
  onStateChanged,
  onNotify,
}: DetailPageProps) {
  const [detail, setDetail] = useState<ItemDetail | null>(null);
  const [selectedVersionId, setSelectedVersionId] = useState<number | null>(null);
  const [seasons, setSeasons] = useState<ItemSummary[]>([]);
  const [selectedSeasonId, setSelectedSeasonId] = useState<number | null>(null);
  const [episodes, setEpisodes] = useState<ItemSummary[]>([]);
  const [episodesLoading, setEpisodesLoading] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [busyAction, setBusyAction] = useState(false);
  const [failedPosterSrc, setFailedPosterSrc] = useState('');
  const [showListPicker, setShowListPicker] = useState(false);
  const [editableLists, setEditableLists] = useState<CollectionSummary[]>([]);
  const [listsLoading, setListsLoading] = useState(false);
  const [quickListTitle, setQuickListTitle] = useState('');
  const [quickListKind, setQuickListKind] = useState<CollectionKind>('playlist');

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError('');
    setFailedPosterSrc('');
    setSelectedVersionId(null);
    setSeasons([]);
    setEpisodes([]);
    setSelectedSeasonId(null);
    setShowListPicker(false);
    setQuickListTitle('');

    api
      .getItem(itemId, controller.signal)
      .then(async (item) => {
        setDetail(item);
        setSelectedVersionId(defaultVersion(item)?.id ?? null);
        if (item.kind === 'series') {
          const seasonResp = await api.getSeriesSeasons(item.id, controller.signal);
          const seasonList = seasonResp.items ?? [];
          const onlySeasons = seasonList.filter((entry) => entry.kind === 'season');
          if (onlySeasons.length > 0) {
            setSeasons(onlySeasons);
            setSelectedSeasonId(onlySeasons[0].id);
          } else {
            // Flat series without explicit season containers.
            setEpisodes(seasonList.filter((entry) => entry.kind === 'episode'));
          }
        } else if (item.kind === 'season' && item.series_id) {
          const epResp = await api.getSeriesEpisodes(item.series_id, item.id, controller.signal);
          setEpisodes(epResp.items ?? []);
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Failed to load item details.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [itemId, revision]);

  useEffect(() => {
    if (!detail || detail.kind !== 'series' || !selectedSeasonId) return;
    const controller = new AbortController();
    setEpisodesLoading(true);
    api
      .getSeriesEpisodes(detail.id, selectedSeasonId, controller.signal)
      .then((resp) => setEpisodes(resp.items ?? []))
      .catch((err) => {
        if (!controller.signal.aborted) {
          onNotify(err instanceof Error ? err.message : 'Failed to load episodes.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setEpisodesLoading(false);
        }
      });
    return () => controller.abort();
  }, [detail, selectedSeasonId, onNotify]);

  async function toggleWatched() {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const next = !detail.user_state.watched;
      const updated = await api.setWatched(detail.id, next);
      setDetail((prev) =>
        prev
          ? {
              ...prev,
              user_state: {
                ...prev.user_state,
                watched: updated.watched,
                position_ms: updated.position_ms,
                play_count: updated.play_count,
                favorite: updated.favorite,
                last_played_unix: updated.last_played_unix,
                played_percent: updated.watched ? 100 : 0,
              },
            }
          : prev,
      );
      onStateChanged();
      onNotify(updated.watched ? 'Marked as watched.' : 'Marked as unwatched.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to update watched status.');
    } finally {
      setBusyAction(false);
    }
  }

  async function toggleFavorite() {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const next = !detail.user_state.favorite;
      const updated = await api.setFavorite(detail.id, next);
      setDetail((prev) =>
        prev
          ? {
              ...prev,
              user_state: {
                ...prev.user_state,
                favorite: updated.favorite,
              },
            }
          : prev,
      );
      onStateChanged();
      onNotify(updated.favorite ? 'Added to favorites.' : 'Removed from favorites.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to update favorite status.');
    } finally {
      setBusyAction(false);
    }
  }

  async function toggleListPicker() {
    const next = !showListPicker;
    setShowListPicker(next);
    if (!next) return;
    setListsLoading(true);
    try {
      const res = await api.listCollections({ limit: 100 });
      setEditableLists((res.collections ?? []).filter((c) => c.can_edit));
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to load collections.');
    } finally {
      setListsLoading(false);
    }
  }

  async function addToExistingList(col: CollectionSummary) {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      await api.addCollectionItems(col.id, [detail.id]);
      setShowListPicker(false);
      onNotify(`Added to "${col.title}".`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to add item to list.');
    } finally {
      setBusyAction(false);
    }
  }

  async function handleQuickCreateList(event: FormEvent) {
    event.preventDefault();
    const title = quickListTitle.trim();
    if (!detail || !title || busyAction) return;
    setBusyAction(true);
    try {
      const created = await api.createCollection({
        kind: quickListKind,
        title,
        item_ids: [detail.id],
      });
      setQuickListTitle('');
      setShowListPicker(false);
      onNotify(`Added to new ${quickListKind === 'boxset' ? 'collection' : 'playlist'} "${created.title}".`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to create list.');
    } finally {
      setBusyAction(false);
    }
  }

  async function handleDownloadAsset(targetAssetId?: number) {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const res = await api.getItemDownloadUrl(
        detail.id,
        targetAssetId ? { asset_id: targetAssetId } : undefined,
      );
      const url = api.resolveMediaUrl(res.download_url);
      const link = document.createElement('a');
      link.href = url;
      link.download = res.filename || detail.title;
      link.rel = 'noopener';
      document.body.appendChild(link);
      link.click();
      link.remove();
      onNotify(`Downloading "${res.filename}"…`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to start download.');
    } finally {
      setBusyAction(false);
    }
  }

  if (loading && !detail) {
    return (
      <section className="page-state">
        <div className="spinner" aria-label="Loading" />
        <p>Loading details…</p>
      </section>
    );
  }

  if (error || !detail) {
    return (
      <section className="page-state">
        <p className="alert alert--error" role="alert">
          {error || 'Item not found.'}
        </p>
        <button type="button" className="btn btn--ghost" onClick={onBack}>
          Back
        </button>
      </section>
    );
  }

  const isPlayable = detail.kind === 'movie' || detail.kind === 'episode' || detail.kind === 'track' || detail.kind === 'other';
  const nextEpisodeToPlay =
    detail.kind === 'series'
      ? episodes.find((ep) => !ep.user_state?.watched) ?? episodes[0]
      : undefined;
  const rawPosterUrl = detail.artwork_urls?.poster || detail.poster_url || '';
  const rawPosterSrc = rawPosterUrl ? api.resolveMediaUrl(rawPosterUrl) : '';
  const posterSrc = rawPosterSrc && failedPosterSrc !== rawPosterSrc ? rawPosterSrc : '';
  const rawBackdropUrl = detail.artwork_urls?.backdrop || detail.backdrop_url || '';
  const backdropSrc = rawBackdropUrl ? api.resolveMediaUrl(rawBackdropUrl) : '';
  const versions = detail.versions ?? [];
  const selectedVersion =
    versions.find((v) => v.id === selectedVersionId) ?? defaultVersion(detail);
  const asset: MediaAsset | undefined = selectedVersion?.assets?.[0];
  const selectedAssetId = versions.length > 1 ? asset?.id : undefined;
  const resumeMs = detail.user_state?.position_ms ?? 0;
  const pct = progressPercent(detail);
  const videoStream = asset?.streams?.find((s) => s.kind === 'video');
  const audioStreams = asset?.streams?.filter((s) => s.kind === 'audio') ?? [];
  const subStreams = asset?.streams?.filter((s) => s.kind === 'subtitle') ?? [];
  const people = (detail.entities ?? []).filter((e) => e.kind === 'person').slice(0, 12);

  return (
    <div className="page page--detail">
      {backdropSrc && (
        <div
          className="detail-backdrop"
          style={{ backgroundImage: `url("${backdropSrc}")` }}
          aria-hidden="true"
        />
      )}

      <div className="detail-nav">
        <button type="button" className="btn btn--ghost" onClick={onBack}>
          <Icon name="back" size={16} />
          <span>Back</span>
        </button>
      </div>

      <section className="detail-hero">
        <div className="detail-poster">
          {posterSrc ? (
            <img src={posterSrc} alt={detail.title} onError={() => setFailedPosterSrc(rawPosterSrc)} />
          ) : (
            <div className="media-card__placeholder detail-poster__placeholder" aria-hidden="true">
              <span className="media-card__kind-tag">{formatKindLabel(detail.kind)}</span>
              <span className="media-card__monogram">{detail.title.slice(0, 2).toUpperCase()}</span>
            </div>
          )}
        </div>

        <div className="detail-copy">
          <div className="detail-kicker">
            <span>{formatKindLabel(detail.kind)}</span>
            {detail.kind === 'episode' && (
              <span>{formatEpisodeCode(detail.group_num, detail.item_num)}</span>
            )}
            {detail.release_year ? <span>{detail.release_year}</span> : null}
            {detail.duration_ms ? <span>{formatDurationMs(detail.duration_ms)}</span> : null}
            {detail.community_rating ? <span>★ {detail.community_rating.toFixed(1)}</span> : null}
          </div>

          <h1>{detail.title}</h1>
          {detail.tagline && <p className="detail-tagline">{detail.tagline}</p>}

          {isPlayable && versions.length > 1 && (
            <div className="version-picker">
              <label htmlFor="detail-version-select" className="version-picker__label">
                Version
              </label>
              <select
                id="detail-version-select"
                aria-label="Media version"
                className="version-picker__select"
                value={selectedVersion?.id ?? ''}
                onChange={(e) => setSelectedVersionId(Number(e.target.value))}
              >
                {versions.map((ver) => (
                  <option key={ver.id} value={ver.id}>
                    {formatVersionOptionLabel(ver)}
                  </option>
                ))}
              </select>
            </div>
          )}

          <div className="detail-actions">
            {isPlayable && (
              <>
                <button
                  type="button"
                  className="btn btn--primary"
                  onClick={() => onPlayItem(detail.id, false, selectedAssetId)}
                >
                  <Icon name="play" size={16} />
                  <span>{resumeMs > 0 ? `Resume (${formatRemainingMs(resumeMs, detail.duration_ms) || `${Math.round(pct)}%`})` : 'Play'}</span>
                </button>
                {resumeMs > 0 && (
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => onPlayItem(detail.id, true, selectedAssetId)}
                  >
                    <Icon name="restart" size={16} />
                    <span>Start Over</span>
                  </button>
                )}
              </>
            )}

            {detail.kind === 'series' && nextEpisodeToPlay && (
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => onPlayItem(nextEpisodeToPlay.id, false)}
              >
                <Icon name="play" size={16} />
                <span>
                  Play {formatEpisodeCode(nextEpisodeToPlay.group_num, nextEpisodeToPlay.item_num) || nextEpisodeToPlay.title}
                </span>
              </button>
            )}

            <button
              type="button"
              className={`btn btn--ghost ${detail.user_state.watched ? 'is-active' : ''}`}
              disabled={busyAction}
              onClick={toggleWatched}
            >
              <Icon name="check" size={16} />
              <span>{detail.user_state.watched ? 'Watched' : 'Mark Watched'}</span>
            </button>

            <button
              type="button"
              className={`btn btn--ghost ${detail.user_state.favorite ? 'is-active' : ''}`}
              disabled={busyAction}
              onClick={toggleFavorite}
            >
              <Icon name={detail.user_state.favorite ? 'heartFilled' : 'heart'} size={16} />
              <span>{detail.user_state.favorite ? 'Favorited' : 'Favorite'}</span>
            </button>

            <button
              type="button"
              className={`btn btn--ghost ${showListPicker ? 'is-active' : ''}`}
              disabled={busyAction}
              onClick={toggleListPicker}
            >
              <Icon name="plus" size={16} />
              <span>Add to List</span>
            </button>

            {allowDownload && isPlayable && asset && (
              <button
                type="button"
                className="btn btn--ghost"
                disabled={busyAction}
                onClick={() => handleDownloadAsset(asset.id)}
              >
                <Icon name="download" size={16} />
                <span>
                  Download
                  {asset.file_size ? ` (${formatFileSize(asset.file_size)})` : ''}
                </span>
              </button>
            )}
          </div>

          {showListPicker && (
            <div className="list-picker-panel" role="region" aria-label="Add to collection or playlist">
              <div className="list-picker-panel__title">Add to Collection or Playlist</div>
              {listsLoading ? (
                <p className="muted">Loading lists…</p>
              ) : editableLists.length > 0 ? (
                <div className="list-picker-panel__items">
                  {editableLists.map((col) => (
                    <button
                      key={col.id}
                      type="button"
                      className="btn btn--ghost list-picker-panel__item"
                      disabled={busyAction}
                      onClick={() => addToExistingList(col)}
                    >
                      <span>{col.title}</span>
                      <small>{col.kind === 'boxset' ? 'Collection' : 'Playlist'}</small>
                    </button>
                  ))}
                </div>
              ) : (
                <p className="muted">No editable lists yet.</p>
              )}
              <form className="list-picker-panel__create" onSubmit={handleQuickCreateList}>
                <input
                  type="text"
                  placeholder="New list title…"
                  value={quickListTitle}
                  onChange={(e) => setQuickListTitle(e.target.value)}
                />
                <select
                  aria-label="New list kind"
                  value={quickListKind}
                  onChange={(e) => setQuickListKind(e.target.value as CollectionKind)}
                >
                  <option value="playlist">Playlist</option>
                  <option value="boxset">Collection</option>
                </select>
                <button
                  type="submit"
                  className="btn btn--primary"
                  disabled={busyAction || !quickListTitle.trim()}
                >
                  Create &amp; Add
                </button>
              </form>
            </div>
          )}

          {detail.overview && <p className="detail-overview">{detail.overview}</p>}

          {detail.genres && detail.genres.length > 0 && (
            <div className="chip-row">
              {detail.genres.map((genre) => (
                <span key={genre} className="chip">
                  {genre}
                </span>
              ))}
            </div>
          )}

          {asset && (
            <dl className="tech-specs">
              {asset.container && (
                <div>
                  <dt>Container</dt>
                  <dd>{asset.container.toUpperCase()}</dd>
                </div>
              )}
              {videoStream && (
                <div>
                  <dt>Video</dt>
                  <dd>
                    {[
                      videoStream.codec.toUpperCase(),
                      videoStream.width && videoStream.height ? `${videoStream.width}×${videoStream.height}` : '',
                      videoStream.bit_depth ? `${videoStream.bit_depth}-bit` : '',
                    ]
                      .filter(Boolean)
                      .join(' · ')}
                  </dd>
                </div>
              )}
              {asset.bitrate_bps > 0 && (
                <div>
                  <dt>Bitrate</dt>
                  <dd>{formatBitrateBps(asset.bitrate_bps)}</dd>
                </div>
              )}
              {audioStreams.length > 0 && (
                <div>
                  <dt>Audio</dt>
                  <dd>
                    {audioStreams
                      .map((a) =>
                        [a.language?.toUpperCase(), a.codec.toUpperCase(), a.channels ? `${a.channels}ch` : '']
                          .filter(Boolean)
                          .join(' '),
                      )
                      .join(', ')}
                  </dd>
                </div>
              )}
              {subStreams.length > 0 && (
                <div>
                  <dt>Subtitles</dt>
                  <dd>
                    {subStreams
                      .map((s) => [s.language?.toUpperCase() || s.title, s.codec.toUpperCase()].filter(Boolean).join(' '))
                      .join(', ')}
                  </dd>
                </div>
              )}
            </dl>
          )}
        </div>
      </section>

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
                onClick={() => setSelectedSeasonId(season.id)}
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

      {people.length > 0 && (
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
      )}
    </div>
  );
}
