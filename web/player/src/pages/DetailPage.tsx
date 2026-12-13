import { useEffect, useRef, useState, type FormEvent } from 'react';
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
import { parseMarkerTimeInputMs } from '../lib/audioQueue.ts';
import { formatTimestampMs } from '../lib/format.ts';
import { Icon } from '../components/Icons';

interface DetailPageProps {
  itemId: number;
  initialSeasonId?: number;
  revision: number;
  allowDownload?: boolean;
  isAdmin?: boolean;
  onBack: () => void;
  onSeasonChange?: (itemId: number, seasonId: number | null) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

function defaultVersion(detail: ItemDetail): MediaVersion | undefined {
  const versions = detail.versions ?? [];
  return versions.find((v) => v.is_default) ?? versions[0];
}

function arrayBufferToBase64(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer);
  let binary = '';
  const chunkSize = 0x8000;
  for (let i = 0; i < bytes.length; i += chunkSize) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunkSize));
  }
  return btoa(binary);
}

export function DetailPage({
  itemId,
  initialSeasonId,
  revision,
  allowDownload = false,
  isAdmin = false,
  onBack,
  onSeasonChange,
  onOpenItem,
  onPlayItem,
  onPlayTracks,
  onEnqueueTrack,
  onStateChanged,
  onNotify,
}: DetailPageProps) {
  const [detail, setDetail] = useState<ItemDetail | null>(null);
  const [selectedVersionId, setSelectedVersionId] = useState<number | null>(null);
  const [seasons, setSeasons] = useState<ItemSummary[]>([]);
  const [selectedSeasonId, setSelectedSeasonId] = useState<number | null>(null);
  const [episodes, setEpisodes] = useState<ItemSummary[]>([]);
  const [albumTracks, setAlbumTracks] = useState<ItemSummary[]>([]);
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

  // Admin-only marker calibration & external subtitle upload form state.
  const [markerKind, setMarkerKind] = useState<'intro' | 'credits' | 'recap'>('intro');
  const [markerStartInput, setMarkerStartInput] = useState('');
  const [markerEndInput, setMarkerEndInput] = useState('');
  const [markerTitleInput, setMarkerTitleInput] = useState('');
  const [subFile, setSubFile] = useState<File | null>(null);
  const [subLangInput, setSubLangInput] = useState('');
  const [subTitleInput, setSubTitleInput] = useState('');
  const [subIsDefault, setSubIsDefault] = useState(false);
  const [subIsForced, setSubIsForced] = useState(false);
  const [adminBusy, setAdminBusy] = useState(false);
  const [retryNonce, setRetryNonce] = useState(0);

  const loadedItemIdRef = useRef<number | null>(null);
  const loadedEpisodesKeyRef = useRef<string>('');
  const initialSeasonIdRef = useRef<number | undefined>(initialSeasonId);
  initialSeasonIdRef.current = initialSeasonId;

  useEffect(() => {
    const controller = new AbortController();
    const isItemChange = loadedItemIdRef.current !== itemId;
    if (isItemChange) {
      loadedItemIdRef.current = null;
      loadedEpisodesKeyRef.current = '';
      setDetail(null);
      setLoading(true);
      setError('');
      setFailedPosterSrc('');
      setSelectedVersionId(null);
      setSeasons([]);
      setEpisodes([]);
      setAlbumTracks([]);
      setSelectedSeasonId(null);
      setShowListPicker(false);
      setQuickListTitle('');
    } else if (error) {
      setLoading(true);
      setError('');
    }

    api
      .getItem(itemId, controller.signal)
      .then(async (item) => {
        if (controller.signal.aborted) return;
        loadedItemIdRef.current = item.id;
        setDetail(item);
        setSelectedVersionId((prev) =>
          prev && (item.versions ?? []).some((v) => v.id === prev)
            ? prev
            : defaultVersion(item)?.id ?? null,
        );
        if (item.kind === 'series') {
          const seasonResp = await api.getSeriesSeasons(item.id, controller.signal);
          if (controller.signal.aborted) return;
          const seasonList = seasonResp.items ?? [];
          const onlySeasons = seasonList.filter((entry) => entry.kind === 'season');
          if (onlySeasons.length > 0) {
            setSeasons(onlySeasons);
            const desiredSeason = initialSeasonIdRef.current;
            setSelectedSeasonId((prev) => {
              if (prev && onlySeasons.some((s) => s.id === prev)) return prev;
              if (desiredSeason && onlySeasons.some((s) => s.id === desiredSeason)) {
                return desiredSeason;
              }
              return onlySeasons[0]!.id;
            });
          } else {
            // Flat series without explicit season containers.
            setSeasons([]);
            setSelectedSeasonId(null);
            setEpisodes(seasonList.filter((entry) => entry.kind === 'episode'));
          }
        } else if (item.kind === 'season' && item.series_id) {
          const epResp = await api.getSeriesEpisodes(item.series_id, item.id, controller.signal);
          if (!controller.signal.aborted) {
            setEpisodes(epResp.items ?? []);
          }
        } else if (item.kind === 'album') {
          const trackResp = await api.getSeriesSeasons(item.id, controller.signal);
          if (!controller.signal.aborted) {
            setAlbumTracks((trackResp.items ?? []).filter((entry) => entry.kind === 'track'));
          }
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted && isItemChange) {
          setError(err instanceof Error ? err.message : 'Failed to load item details.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [itemId, revision, retryNonce]);

  const detailId = detail?.id;
  const detailKind = detail?.kind;

  useEffect(() => {
    if (!detailId || detailKind !== 'series' || !selectedSeasonId) return;
    const controller = new AbortController();
    const epKey = `${detailId}:${selectedSeasonId}`;
    const isSeasonChange = loadedEpisodesKeyRef.current !== epKey;
    if (isSeasonChange) {
      setEpisodesLoading(true);
    }
    api
      .getSeriesEpisodes(detailId, selectedSeasonId, controller.signal)
      .then((resp) => {
        if (!controller.signal.aborted) {
          loadedEpisodesKeyRef.current = epKey;
          setEpisodes(resp.items ?? []);
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted && isSeasonChange) {
          onNotify(err instanceof Error ? err.message : 'Failed to load episodes.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setEpisodesLoading(false);
        }
      });
    return () => controller.abort();
  }, [detailId, detailKind, selectedSeasonId, revision, retryNonce, onNotify]);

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

  async function handleSaveManualMarker(event: FormEvent) {
    event.preventDefault();
    if (!detail || !isAdmin || adminBusy) return;
    const startMs = parseMarkerTimeInputMs(markerStartInput);
    const endMs = parseMarkerTimeInputMs(markerEndInput);
    if (startMs === null || endMs === null || endMs <= startMs) {
      onNotify('Enter valid start and end times (e.g. 00:32 and 01:34).');
      return;
    }
    setAdminBusy(true);
    try {
      const targetAsset =
        (detail.versions ?? []).find((v) => v.id === selectedVersionId)?.assets?.[0] ??
        defaultVersion(detail)?.assets?.[0];
      await api.upsertManualMarker(detail.id, {
        asset_id: targetAsset?.id,
        kind: markerKind,
        start_ms: startMs,
        end_ms: endMs,
        title: markerTitleInput.trim() || undefined,
      });
      setMarkerStartInput('');
      setMarkerEndInput('');
      setMarkerTitleInput('');
      const refreshed = await api.getItem(detail.id);
      setDetail(refreshed);
      onStateChanged();
      onNotify(`Saved manual ${markerKind} marker.`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to save manual marker.');
    } finally {
      setAdminBusy(false);
    }
  }

  async function handleDeleteManualMarker(kind: 'intro' | 'credits' | 'recap', targetAssetId?: number) {
    if (!detail || !isAdmin || adminBusy) return;
    setAdminBusy(true);
    try {
      await api.deleteManualMarker(detail.id, kind, targetAssetId);
      const refreshed = await api.getItem(detail.id);
      setDetail(refreshed);
      onStateChanged();
      onNotify(`Removed ${kind} marker.`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to remove marker.');
    } finally {
      setAdminBusy(false);
    }
  }

  async function handleUploadSubtitle(event: FormEvent) {
    event.preventDefault();
    if (!detail || !isAdmin || adminBusy || !subFile) return;
    const ext = subFile.name.split('.').pop()?.toLowerCase() ?? '';
    if (!['srt', 'vtt', 'ass', 'ssa', 'sup', 'pgs'].includes(ext)) {
      onNotify('Unsupported file extension. Choose .srt, .vtt, .ass, .ssa, or .sup.');
      return;
    }
    setAdminBusy(true);
    try {
      const buf = await subFile.arrayBuffer();
      const targetAsset =
        (detail.versions ?? []).find((v) => v.id === selectedVersionId)?.assets?.[0] ??
        defaultVersion(detail)?.assets?.[0];
      await api.uploadExternalSubtitle(detail.id, {
        asset_id: targetAsset?.id,
        codec: ext,
        language: subLangInput.trim().toLowerCase() || undefined,
        title: subTitleInput.trim() || subFile.name.replace(/\.[^.]+$/, ''),
        is_default: subIsDefault,
        is_forced: subIsForced,
        content_base64: arrayBufferToBase64(buf),
      });
      setSubFile(null);
      setSubLangInput('');
      setSubTitleInput('');
      setSubIsDefault(false);
      setSubIsForced(false);
      const refreshed = await api.getItem(detail.id);
      setDetail(refreshed);
      onStateChanged();
      onNotify('External subtitle uploaded.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to upload subtitle.');
    } finally {
      setAdminBusy(false);
    }
  }

  if (loading && !detail) {
    return (
      <div className="page page--detail" aria-busy="true" aria-label="Loading details">
        <div className="detail-nav">
          <button type="button" className="btn btn--ghost" onClick={onBack}>
            <Icon name="back" size={16} />
            <span>Back</span>
          </button>
        </div>
        <section className="detail-hero">
          <div className="skeleton-block skeleton-detail-poster" />
          <div className="detail-copy skeleton-detail-copy">
            <div className="skeleton-block skeleton-line skeleton-line--short" />
            <div className="skeleton-block skeleton-title" />
            <div className="skeleton-actions">
              <div className="skeleton-block skeleton-btn" />
              <div className="skeleton-block skeleton-btn" />
              <div className="skeleton-block skeleton-btn" />
            </div>
            <div className="skeleton-block skeleton-line" />
            <div className="skeleton-block skeleton-line" />
            <div className="skeleton-block skeleton-line skeleton-line--short" />
          </div>
        </section>
      </div>
    );
  }

  if (error || !detail) {
    return (
      <section className="page-state">
        <p className="alert alert--error" role="alert">
          {error || 'Item not found.'}
        </p>
        <div className="page-state__actions">
          <button
            type="button"
            className="btn btn--primary"
            onClick={() => setRetryNonce((n) => n + 1)}
          >
            Retry
          </button>
          <button type="button" className="btn btn--ghost" onClick={onBack}>
            Back
          </button>
        </div>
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
            {isPlayable && detail.kind !== 'track' && (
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

            {detail.kind === 'track' && (
              <>
                <button
                  type="button"
                  className="btn btn--primary"
                  onClick={() =>
                    onPlayTracks ? onPlayTracks([detail], 0) : onPlayItem(detail.id, false, selectedAssetId)
                  }
                >
                  <Icon name="play" size={16} />
                  <span>Play Track</span>
                </button>
                {onEnqueueTrack && (
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => onEnqueueTrack(detail)}
                  >
                    <Icon name="plus" size={16} />
                    <span>Add to Queue</span>
                  </button>
                )}
              </>
            )}

            {detail.kind === 'album' && albumTracks.length > 0 && onPlayTracks && (
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => onPlayTracks(albumTracks, 0)}
              >
                <Icon name="play" size={16} />
                <span>Play Album ({albumTracks.length})</span>
              </button>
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
                onClick={() => {
                  setSelectedSeasonId(season.id);
                  onSeasonChange?.(itemId, season.id);
                }}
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

      {isAdmin && isPlayable && asset && (
        <section className="shelf admin-tools-card" data-testid="admin-media-tools" aria-label="Administrator media tools">
          <div className="shelf__header">
            <h2>Admin Tools · Markers &amp; External Subtitles</h2>
          </div>

          <div className="admin-tools-grid">
            <div className="admin-tools-panel">
              <h3>Manual Intro / Credits Calibration</h3>
              <p className="muted">
                Saved markers use source <code>manual</code> and are never overwritten by automatic detection.
              </p>

              {(detail.markers ?? []).filter(
                (m) =>
                  (!asset || m.asset_id === asset.id) &&
                  (m.kind === 'intro' || m.kind === 'credits' || m.kind === 'recap'),
              ).length > 0 && (
                <ul className="admin-marker-list">
                  {(detail.markers ?? [])
                    .filter(
                      (m) =>
                        (!asset || m.asset_id === asset.id) &&
                        (m.kind === 'intro' || m.kind === 'credits' || m.kind === 'recap'),
                    )
                    .map((m) => (
                      <li key={`${m.kind}-${m.start_ms}`} className="admin-marker-item">
                        <span>
                          <strong>{m.kind.toUpperCase()}</strong> {formatTimestampMs(m.start_ms)} –{' '}
                          {formatTimestampMs(m.end_ms)}
                          {m.source ? <small> ({m.source})</small> : null}
                        </span>
                        <button
                          type="button"
                          className="btn btn--ghost"
                          disabled={adminBusy}
                          onClick={() =>
                            handleDeleteManualMarker(
                              m.kind as 'intro' | 'credits' | 'recap',
                              asset.id,
                            )
                          }
                        >
                          Remove
                        </button>
                      </li>
                    ))}
                </ul>
              )}

              <form className="admin-tools-form" onSubmit={handleSaveManualMarker}>
                <div className="settings-row">
                  <label className="settings-field">
                    <span>Marker Kind</span>
                    <select
                      aria-label="Marker kind"
                      value={markerKind}
                      onChange={(e) =>
                        setMarkerKind(e.target.value as 'intro' | 'credits' | 'recap')
                      }
                    >
                      <option value="intro">Intro</option>
                      <option value="credits">Credits</option>
                      <option value="recap">Recap</option>
                    </select>
                  </label>
                  <label className="settings-field">
                    <span>Start (sec or MM:SS)</span>
                    <input
                      type="text"
                      aria-label="Marker start time"
                      placeholder="e.g. 00:32"
                      value={markerStartInput}
                      onChange={(e) => setMarkerStartInput(e.target.value)}
                      required
                    />
                  </label>
                  <label className="settings-field">
                    <span>End (sec or MM:SS)</span>
                    <input
                      type="text"
                      aria-label="Marker end time"
                      placeholder="e.g. 01:34"
                      value={markerEndInput}
                      onChange={(e) => setMarkerEndInput(e.target.value)}
                      required
                    />
                  </label>
                </div>
                <label className="settings-field">
                  <span>Label (optional)</span>
                  <input
                    type="text"
                    aria-label="Marker label"
                    placeholder="e.g. Opening"
                    value={markerTitleInput}
                    onChange={(e) => setMarkerTitleInput(e.target.value)}
                  />
                </label>
                <div className="settings-actions">
                  <button type="submit" className="btn btn--primary" disabled={adminBusy}>
                    {adminBusy ? 'Saving…' : 'Save Manual Marker'}
                  </button>
                </div>
              </form>
            </div>

            <div className="admin-tools-panel">
              <h3>Upload External Subtitle</h3>
              <p className="muted">
                Supports <code>.srt</code>, <code>.vtt</code>, <code>.ass</code>, <code>.ssa</code>, and Blu-ray{' '}
                <code>.sup</code> (PGS).
              </p>
              <form className="admin-tools-form" onSubmit={handleUploadSubtitle}>
                <label className="settings-field">
                  <span>Subtitle File</span>
                  <input
                    type="file"
                    aria-label="Subtitle file"
                    accept=".srt,.vtt,.ass,.ssa,.sup"
                    onChange={(e) => setSubFile(e.target.files?.[0] ?? null)}
                    required
                  />
                </label>
                <div className="settings-row">
                  <label className="settings-field">
                    <span>Language Code</span>
                    <input
                      type="text"
                      aria-label="Subtitle language"
                      placeholder="e.g. zho, eng"
                      value={subLangInput}
                      onChange={(e) => setSubLangInput(e.target.value)}
                    />
                  </label>
                  <label className="settings-field">
                    <span>Display Title</span>
                    <input
                      type="text"
                      aria-label="Subtitle title"
                      placeholder="e.g. Chinese (Uploaded)"
                      value={subTitleInput}
                      onChange={(e) => setSubTitleInput(e.target.value)}
                    />
                  </label>
                </div>
                <div className="settings-toggles">
                  <label className="settings-checkbox">
                    <input
                      type="checkbox"
                      checked={subIsDefault}
                      onChange={(e) => setSubIsDefault(e.target.checked)}
                    />
                    <span>Set as default subtitle track</span>
                  </label>
                  <label className="settings-checkbox">
                    <input
                      type="checkbox"
                      checked={subIsForced}
                      onChange={(e) => setSubIsForced(e.target.checked)}
                    />
                    <span>Forced subtitle track</span>
                  </label>
                </div>
                <div className="settings-actions">
                  <button
                    type="submit"
                    className="btn btn--primary"
                    disabled={adminBusy || !subFile}
                  >
                    {adminBusy ? 'Uploading…' : 'Upload Subtitle'}
                  </button>
                </div>
              </form>
            </div>
          </div>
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
