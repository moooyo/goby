import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  type ItemDetail,
  type ItemSummary,
  type MediaAsset,
} from '../lib/api.ts';
import { Icon } from '../components/Icons';
import { DetailAdminToolsSection } from './detail/DetailAdminToolsSection.tsx';
import { DetailHeroSection } from './detail/DetailHeroSection.tsx';
import { DetailCreditsShelf, DetailShelvesSection } from './detail/DetailShelvesSection.tsx';
import { defaultVersion, isPlayableDetailKind } from './detail/detailHelpers.ts';

interface DetailBundle {
  readonly item: ItemDetail;
  readonly seasons: ItemSummary[];
  readonly fallbackEpisodes: ItemSummary[];
  readonly albumTracks: ItemSummary[];
}

interface DetailPageProps {
  itemId: number;
  initialSeasonId?: number;
  allowDownload?: boolean;
  isAdmin?: boolean;
  onBack: () => void;
  onSeasonChange?: (itemId: number, seasonId: number | null) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number, versionId?: number) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

export function DetailPage({
  itemId,
  initialSeasonId,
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
  const queryCache = useQueryCache();
  const [selectedVersionId, setSelectedVersionId] = useState<number | null>(null);
  const [selectedSeasonId, setSelectedSeasonId] = useState<number | null>(null);
  const [busyAction, setBusyAction] = useState(false);
  const [failedPosterSrc, setFailedPosterSrc] = useState('');
  const [showListPicker, setShowListPicker] = useState(false);

  const initialSeasonIdRef = useRef<number | undefined>(initialSeasonId);
  initialSeasonIdRef.current = initialSeasonId;

  useEffect(() => {
    setFailedPosterSrc('');
    setSelectedVersionId(null);
    setSelectedSeasonId(null);
    setShowListPicker(false);
  }, [itemId]);

  const itemQueryKey = ['item', itemId] as const;
  const itemQuery = useQuery<DetailBundle>(
    itemQueryKey,
    async (signal) => {
      const item = await api.getItem(itemId, signal);
      let seasons: ItemSummary[] = [];
      let fallbackEpisodes: ItemSummary[] = [];
      let albumTracks: ItemSummary[] = [];
      if (item.kind === 'series') {
        const seasonResp = await api.getSeriesSeasons(item.id, signal);
        const seasonList = seasonResp.items ?? [];
        const onlySeasons = seasonList.filter((entry) => entry.kind === 'season');
        if (onlySeasons.length > 0) {
          seasons = onlySeasons;
        } else {
          fallbackEpisodes = seasonList.filter((entry) => entry.kind === 'episode');
        }
      } else if (item.kind === 'season' && item.series_id) {
        const epResp = await api.getSeriesEpisodes(item.series_id, item.id, signal);
        fallbackEpisodes = epResp.items ?? [];
      } else if (item.kind === 'album') {
        const trackResp = await api.getSeriesSeasons(item.id, signal);
        albumTracks = (trackResp.items ?? []).filter((entry) => entry.kind === 'track');
      }
      return { item, seasons, fallbackEpisodes, albumTracks };
    },
    { staleTimeMs: 30_000 },
  );

  const detail = itemQuery.data?.item ?? null;
  const seasons = itemQuery.data?.seasons ?? [];
  const albumTracks = itemQuery.data?.albumTracks ?? [];

  useEffect(() => {
    if (!detail) return;
    setSelectedVersionId((prev) =>
      prev && (detail.versions ?? []).some((v) => v.id === prev) ? prev : null,
    );
    if (detail.kind === 'series' && seasons.length > 0) {
      const desiredSeason = initialSeasonIdRef.current;
      setSelectedSeasonId((prev) => {
        if (prev && seasons.some((s) => s.id === prev)) return prev;
        if (desiredSeason && seasons.some((s) => s.id === desiredSeason)) return desiredSeason;
        return seasons[0]!.id;
      });
    } else if (detail.kind !== 'series') {
      setSelectedSeasonId(null);
    }
  }, [detail, seasons]);

  const detailId = detail?.id;
  const detailKind = detail?.kind;

  const episodesQuery = useQuery(
    detailId && detailKind === 'series' && selectedSeasonId
      ? (['item', detailId, 'episodes', selectedSeasonId] as const)
      : null,
    (signal) => api.getSeriesEpisodes(detailId!, selectedSeasonId!, signal),
    {
      staleTimeMs: 30_000,
      onError: (err) => onNotify(err.message || 'Failed to load episodes.'),
    },
  );

  const episodes =
    detailKind === 'series' && selectedSeasonId
      ? (episodesQuery.data?.items ?? [])
      : (itemQuery.data?.fallbackEpisodes ?? []);
  const episodesLoading = episodesQuery.isLoading;
  const loading = itemQuery.isLoading;
  const error = itemQuery.error?.message ?? '';

  function patchCachedDetail(updater: (prev: ItemDetail) => ItemDetail) {
    queryCache.setQueryData<DetailBundle | undefined>(itemQueryKey, (prev) =>
      prev ? { ...prev, item: updater(prev.item) } : prev,
    );
  }

  async function toggleWatched() {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const next = !detail.user_state.watched;
      const updated = await api.setWatched(detail.id, next);
      patchCachedDetail((prev) => ({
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
      }));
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
      patchCachedDetail((prev) => ({
        ...prev,
        user_state: {
          ...prev.user_state,
          favorite: updated.favorite,
        },
      }));
      onStateChanged();
      onNotify(updated.favorite ? 'Added to favorites.' : 'Removed from favorites.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to update favorite status.');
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
            onClick={() => void itemQuery.refetch()}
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

  const isPlayable = isPlayableDetailKind(detail.kind);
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
  const selectedAssetId = selectedVersionId === selectedVersion?.id ? asset?.id : undefined;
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

      <DetailHeroSection
        detail={detail}
        isPlayable={isPlayable}
        posterSrc={posterSrc}
        rawPosterSrc={rawPosterSrc}
        onPosterError={setFailedPosterSrc}
        versions={versions}
        selectedVersion={selectedVersionId ? selectedVersion : undefined}
        onSelectVersionId={setSelectedVersionId}
        asset={asset}
        selectedAssetId={selectedAssetId}
        albumTracks={albumTracks}
        nextEpisodeToPlay={nextEpisodeToPlay}
        allowDownload={allowDownload}
        busyAction={busyAction}
        onBusyChange={setBusyAction}
        showListPicker={showListPicker}
        onToggleListPicker={() => setShowListPicker((v) => !v)}
        onCloseListPicker={() => setShowListPicker(false)}
        onPlayItem={(id, restart, pinnedAsset) => {
          if (id === detail.id && selectedVersionId) onPlayItem(id, restart, undefined, selectedVersionId);
          else onPlayItem(id, restart, pinnedAsset);
        }}
        onPlayTracks={onPlayTracks}
        onEnqueueTrack={onEnqueueTrack}
        onToggleWatched={() => void toggleWatched()}
        onToggleFavorite={() => void toggleFavorite()}
        onDownloadAsset={(id) => void handleDownloadAsset(id)}
        onNotify={onNotify}
      />

      <DetailShelvesSection
        seasons={seasons}
        selectedSeasonId={selectedSeasonId}
        onSelectSeason={(seasonId) => {
          setSelectedSeasonId(seasonId);
          onSeasonChange?.(itemId, seasonId);
        }}
        episodes={episodes}
        episodesLoading={episodesLoading}
        albumTracks={albumTracks}
        onOpenItem={onOpenItem}
        onPlayItem={onPlayItem}
        onPlayTracks={onPlayTracks}
        onEnqueueTrack={onEnqueueTrack}
      />

      {isAdmin && isPlayable && asset && (
        <DetailAdminToolsSection
          key={`admin-tools-${detail.id}-${asset.id}`}
          detail={detail}
          asset={asset}
          onDetailRefreshed={(next) => patchCachedDetail(() => next)}
          onStateChanged={onStateChanged}
          onNotify={onNotify}
        />
      )}

      <DetailCreditsShelf people={people} />
    </div>
  );
}
