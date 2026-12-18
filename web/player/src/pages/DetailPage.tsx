import { useEffect, useRef, useState, type KeyboardEvent } from 'react';
import type { DetailPlaybackSelection } from '../lib/detailPlaybackSelection.ts';
import { stageDeckCanScroll, useStageDeckGestures, type DeckDirection } from '../lib/stageDeckGestures.ts';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import { api, type ItemDetail, type ItemSummary } from '../lib/api.ts';
import { Icon } from '../components/Icons';
import { StageMediaPreview } from '../components/StageMediaPreview';
import { DetailAdminToolsSection } from './detail/DetailAdminToolsSection.tsx';
import { DetailHeroSection } from './detail/DetailHeroSection.tsx';
import { DetailRecommendationsShelf } from './detail/DetailRecommendationsShelf.tsx';
import { DetailCreditsShelf, DetailEpisodesSection, DetailMediaSection, DetailTracksShelf } from './detail/DetailShelvesSection.tsx';
import { automaticPlaybackAsset, availableSeasons, defaultVersion, isPlayableDetailKind, playbackAsset } from './detail/detailHelpers.ts';
import './detail/detail-stage.css';

interface DetailPageProps {
  itemId: number;
  initialSeasonId?: number;
  allowDownload?: boolean;
  allowTranscode?: boolean;
  isAdmin?: boolean;
  onBack: () => void;
  onSeasonChange?: (itemId: number, seasonId: number | null) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number, versionId?: number, initialPlayback?: DetailPlaybackSelection) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

const EPISODE_DETAILS_DELAY_MS = 260;

function timelineVersion(detail: ItemDetail) {
  const preferred = defaultVersion(detail);
  return playbackAsset(preferred) ? preferred : detail.versions?.find((version) => playbackAsset(version));
}

const panelLabels = {
  overview: '概览', episodes: '剧集', tracks: '曲目', people: '演职员', media: '媒体信息', admin: '管理工具',
} as const;
type Panel = keyof typeof panelLabels;

export function DetailPage(props: DetailPageProps) {
  return <ItemDetailPage key={props.itemId} {...props} />;
}

function ItemDetailPage({
  itemId, initialSeasonId, allowDownload = false, allowTranscode = false, isAdmin = false, onBack, onSeasonChange,
  onOpenItem, onPlayItem, onPlayTracks, onEnqueueTrack, onStateChanged, onNotify,
}: DetailPageProps) {
  const queryCache = useQueryCache();
  const deck = useRef<HTMLDivElement>(null);
  const [selectedVersionId, setSelectedVersionId] = useState<number | null>(null);
  const [chosenSeasonId, setChosenSeasonId] = useState<number>();
  const [focusedEpisodeId, setFocusedEpisodeId] = useState<number>();
  const [settledEpisodeId, setSettledEpisodeId] = useState<number>();
  const [busyAction, setBusyAction] = useState(false);
  const [showListPicker, setShowListPicker] = useState(false);
  const [activePanel, setActivePanel] = useState<Panel>(initialSeasonId ? 'episodes' : 'overview');
  const [failedArtwork, setFailedArtwork] = useState<ReadonlySet<string>>(() => new Set());

  const itemQueryKey = ['item', itemId] as const;
  const itemQuery = useQuery(itemQueryKey, (signal) => api.getItem(itemId, signal), { staleTimeMs: 30_000 });
  const detail = itemQuery.data;
  const kind = detail?.kind;
  const recommendations = useQuery(
    kind === 'movie' || kind === 'series' ? (['item-recommendations', itemId] as const) : null,
    (signal) => api.v1('listItemRecommendations', { path: { itemId }, options: { signal } }),
    { staleTimeMs: 120_000 },
  ).data?.items;
  const seriesId = kind === 'series' ? itemId : kind === 'season' ? detail?.series_id : undefined;
  const childrenQuery = useQuery(
    kind === 'series' || kind === 'season' || kind === 'album' ? (['item', itemId, 'children'] as const) : null,
    async (signal) => {
      if (kind === 'series') {
        const [seasonList, episodeList] = await Promise.all([
          api.getSeriesSeasons(itemId, signal),
          api.getSeriesEpisodes(itemId, undefined, signal),
        ]);
        return {
          seasons: seasonList.items.filter((entry) => entry.kind === 'season'),
          episodes: episodeList.items.filter((entry) => entry.kind === 'episode'),
          tracks: [],
        };
      }
      if (kind === 'season' && seriesId) {
        const result = await api.getSeriesEpisodes(seriesId, itemId, signal);
        return { seasons: [], episodes: result.items.filter((entry) => entry.kind === 'episode'), tracks: [] };
      }
      if (kind === 'album') {
        const result = await api.getSeriesSeasons(itemId, signal);
        return { seasons: [], episodes: [], tracks: result.items.filter((entry) => entry.kind === 'track') };
      }
      return { seasons: [], episodes: [], tracks: [] };
    },
    { staleTimeMs: 30_000 },
  );
  const allEpisodes = childrenQuery.data?.episodes ?? [];
  const seasons = availableSeasons(childrenQuery.data?.seasons ?? [], allEpisodes);
  const requestedSeasonId = chosenSeasonId ?? initialSeasonId;
  const selectedSeasonId = seasons.find((season) => season.id === requestedSeasonId)?.id ?? seasons[0]?.id ?? null;
  const episodes = selectedSeasonId === null ? allEpisodes : allEpisodes.filter((ep) => ep.parent_id === selectedSeasonId);
  const nextEpisode = episodes.find((ep) => !ep.user_state.watched) ?? episodes[0];
  const overviewEpisode = allEpisodes.find((episode) => !episode.user_state.watched && episode.user_state.position_ms > 0)
    ?? allEpisodes.find((episode) => !episode.user_state.watched) ?? allEpisodes[0];
  const focusedEpisode = episodes.find((episode) => episode.id === focusedEpisodeId) ?? nextEpisode;
  const previewEpisodeId = activePanel === 'episodes' ? focusedEpisode?.id : undefined;
  const tracks = childrenQuery.data?.tracks ?? [];

  useEffect(() => {
    if (previewEpisodeId === undefined) return;
    const timer = window.setTimeout(() => setSettledEpisodeId(previewEpisodeId), EPISODE_DETAILS_DELAY_MS);
    return () => window.clearTimeout(timer);
  }, [previewEpisodeId]);

  // Show summary data immediately; only enrich a settled choice, reusing the normal item cache.
  const { data: previewEpisodeDetail } = useQuery(
    previewEpisodeId !== undefined && previewEpisodeId === settledEpisodeId ? (['item', previewEpisodeId] as const) : null,
    (signal) => api.getItem(previewEpisodeId!, signal),
    { staleTimeMs: 30_000 },
  );
  const episodeDetail = previewEpisodeDetail?.id === previewEpisodeId ? previewEpisodeDetail : undefined;

  const episodeMediaId = activePanel === 'media' ? focusedEpisode?.id : undefined;
  const episodeMediaQuery = useQuery(
    episodeMediaId ? (['item', episodeMediaId] as const) : null,
    (signal) => api.getItem(episodeMediaId!, signal),
    { staleTimeMs: 30_000 },
  );

  function patchCachedDetail(updater: (prev: ItemDetail) => ItemDetail) {
    queryCache.setQueryData<ItemDetail | undefined>(itemQueryKey, (prev) => prev ? updater(prev) : prev);
  }

  async function toggleWatched() {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const updated = await api.setWatched(detail.id, !detail.user_state.watched);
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
      onNotify(updated.watched ? '已标记为看过' : '已取消看过标记');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法更新观看状态。');
    } finally {
      setBusyAction(false);
    }
  }

  async function toggleFavorite() {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const updated = await api.setFavorite(detail.id, !detail.user_state.favorite);
      patchCachedDetail((prev) => ({ ...prev, user_state: { ...prev.user_state, favorite: updated.favorite } }));
      onStateChanged();
      onNotify(updated.favorite ? '已收藏' : '已取消收藏');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法更新收藏状态。');
    } finally {
      setBusyAction(false);
    }
  }

  async function handleDownloadAsset(targetAssetId?: number) {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const res = await api.getItemDownloadUrl(detail.id, targetAssetId ? { asset_id: targetAssetId } : undefined);
      const link = document.createElement('a');
      link.href = api.resolveMediaUrl(res.download_url);
      link.download = res.filename || detail.title;
      link.rel = 'noopener';
      document.body.appendChild(link);
      link.click();
      link.remove();
      onNotify(`正在下载「${res.filename}」…`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法开始下载。');
    } finally {
      setBusyAction(false);
    }
  }

  const backButton = (
    <button type="button" className="detail-back" onClick={onBack}>
      <Icon name="back" size={17} /> 返回
    </button>
  );

  const isPlayable = kind !== undefined && isPlayableDetailKind(kind);
  const versions = detail?.versions ?? [];
  const explicitVersion = versions.find((version) => version.id === selectedVersionId);
  const asset = explicitVersion ? playbackAsset(explicitVersion) : detail && automaticPlaybackAsset(detail);
  const adminAsset = asset ?? (explicitVersion ?? (detail && defaultVersion(detail)))?.assets?.[0];
  const isDirector = (entry: { role?: string }) => entry.role?.toLowerCase() === 'director';
  const people = (detail?.entities ?? []).filter((entry) => entry.kind === 'person')
    .sort((a, b) => Number(isDirector(b)) - Number(isDirector(a)) || a.sort_order - b.sort_order).slice(0, 12);
  const showAdmin = Boolean(isAdmin && isPlayable && adminAsset);
  const panels: Panel[] = ['overview'];
  if (episodes.length) panels.push('episodes');
  if (tracks.length) panels.push('tracks');
  if (people.length || recommendations?.length) panels.push('people');
  if (asset || nextEpisode) panels.push('media');
  if (showAdmin) panels.push('admin');
  const panel = panels.includes(activePanel) ? activePanel : 'overview';
  const panelIndex = panels.indexOf(panel);
  function selectPanel(key: Panel) {
    setActivePanel(key);
    setShowListPicker(false);
  }
  function stepPanel(direction: DeckDirection) {
    const next = panels[panelIndex + direction];
    if (!next) return false;
    selectPanel(next);
    return true;
  }
  useStageDeckGestures(deck, stepPanel, (direction) => Boolean(panels[panelIndex + direction]));

  function onDeckKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if ((event.key !== 'PageUp' && event.key !== 'PageDown') || event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
    const target = event.target;
    if (!(target instanceof Element) || target.closest('input,textarea,select,dialog,[role="menu"],[contenteditable]')) return;
    const direction = event.key === 'PageDown' ? 1 : -1;
    if (!stageDeckCanScroll(target, event.currentTarget, direction) && stepPanel(direction)) {
      event.preventDefault();
      event.currentTarget.focus({ preventScroll: true });
    }
  }

  if (!detail) {
    return (
      <div ref={deck} className="detail-stage">
        <div className="detail-nav">{backButton}</div>
        <section className="detail-state" role="status" aria-busy={itemQuery.isLoading}>
          {itemQuery.isLoading ? <p>正在载入详情…</p> : (
            <><h1>无法载入详情</h1><p>{itemQuery.error?.message || '该媒体不可用。'}</p>
              <button type="button" className="btn btn--ghost" onClick={() => void itemQuery.refetch()}>重试</button></>
          )}
        </section>
      </div>
    );
  }

  const labelForPanel = (key: Panel) => key === 'people' && !people.length ? '相似推荐' : panelLabels[key];
  const wideArtwork = detail.artwork_urls?.backdrop || detail.backdrop_url;
  const posterArtwork = detail.artwork_urls?.poster || detail.poster_url;
  const artwork = [
    { url: panel === 'episodes' ? episodeDetail?.artwork_urls?.backdrop || episodeDetail?.backdrop_url : undefined, isPoster: false },
    { url: panel === 'episodes' ? focusedEpisode?.backdrop_url : undefined, isPoster: false },
    { url: panel === 'episodes' ? episodeDetail?.artwork_urls?.poster || episodeDetail?.poster_url : undefined, isPoster: true },
    { url: panel === 'episodes' ? focusedEpisode?.poster_url : undefined, isPoster: true },
    { url: wideArtwork, isPoster: false },
    { url: posterArtwork, isPoster: true },
  ].find((candidate) => candidate.url && !failedArtwork.has(candidate.url));
  const artworkUrl = artwork?.url;

  return (
    <div ref={deck} className="detail-stage" data-panel={panel} tabIndex={-1} onKeyDown={onDeckKeyDown}>
      {artworkUrl && (
        <img key={artworkUrl} className={`detail-stage-art${artwork?.isPoster ? ' is-poster' : ''}`}
          src={api.resolveMediaUrl(artworkUrl)} alt=""
          onError={() => setFailedArtwork((previous) => new Set(previous).add(artworkUrl))} />
      )}
      <StageMediaPreview className="detail-stage-preview" itemId={panel === 'episodes' ? focusedEpisode?.id : detail.id}
        enabled={panel === 'episodes' || (panel === 'overview' && (kind === 'movie' || kind === 'series' || kind === 'episode'))} />
      <div className="detail-nav">{backButton}</div>
      <nav className="detail-page-rail page-rail" aria-label="页面分页">
        {panels.map((key) => (
          <button key={key} type="button" aria-label={labelForPanel(key)} aria-current={key === panel ? 'step' : undefined}
            onClick={() => selectPanel(key)}>
            <span aria-hidden="true" /><em aria-hidden="true">{labelForPanel(key)}</em>
          </button>
        ))}
      </nav>
      <div className="deck-panel" data-active="true" aria-label={labelForPanel(panel)}>
        {panel === 'overview' && (
          <>
            <DetailHeroSection detail={detail} canPlayItem={isPlayable && Boolean(asset)} versions={isPlayable ? versions : []}
              selectedVersion={explicitVersion} onSelectVersionId={setSelectedVersionId} asset={asset} albumTracks={tracks}
              seasonCount={seasons.length} nextEpisodeToPlay={overviewEpisode} allowDownload={allowDownload} allowTranscode={allowTranscode}
              episodesPending={childrenQuery.isLoading || Boolean(childrenQuery.error && !childrenQuery.data)}
              busyAction={busyAction} onBusyChange={setBusyAction} showListPicker={showListPicker}
              onToggleListPicker={() => setShowListPicker((show) => !show)} onCloseListPicker={() => setShowListPicker(false)}
              onPlayItem={(id, restart, initialPlayback) => onPlayItem(
                id, restart, undefined, id === detail.id ? explicitVersion?.id : undefined, initialPlayback,
              )}
              onPlayTracks={onPlayTracks} onEnqueueTrack={onEnqueueTrack}
              onToggleWatched={() => void toggleWatched()} onToggleFavorite={() => void toggleFavorite()}
              onDownloadAsset={(id) => void handleDownloadAsset(id)} onNotify={onNotify} />
            {childrenQuery.isLoading && <p className="detail-child-status" role="status">{kind === 'album' ? '正在载入曲目…' : '正在载入剧集…'}</p>}
            {childrenQuery.error && !childrenQuery.data && (
              <div className="detail-child-status" role="status">
                {kind === 'album' ? '无法载入曲目。' : '无法载入剧集。'}
                <button type="button" className="btn btn--ghost" onClick={() => void childrenQuery.refetch()}>重试</button>
              </div>
            )}
          </>
        )}
        {panel === 'episodes' && (
          <DetailEpisodesSection title={detail.title} seasons={seasons} selectedSeasonId={selectedSeasonId}
            onSelectSeason={(seasonId) => {
              if (seasonId === selectedSeasonId) return;
              setFocusedEpisodeId(undefined);
              setSettledEpisodeId(undefined);
              setChosenSeasonId(seasonId);
              onSeasonChange?.(itemId, seasonId);
            }}
            episodes={episodes} focusedEpisode={focusedEpisode} episodeOverview={episodeDetail?.overview}
            onFocusEpisode={setFocusedEpisodeId} onResetEpisode={() => setFocusedEpisodeId(undefined)}
            onOpenItem={onOpenItem} onPlayItem={onPlayItem} />
        )}
        {panel === 'tracks' && (
          <DetailTracksShelf tracks={tracks} onOpenItem={onOpenItem} onPlayItem={onPlayItem}
            onPlayTracks={onPlayTracks} onEnqueueTrack={onEnqueueTrack} />
        )}
        {panel === 'people' && (
          <div className="detail-secondary-content detail-people-content">
            {people.length > 0 && <DetailCreditsShelf people={people} />}
            {recommendations && recommendations.length > 0 && (
              <DetailRecommendationsShelf items={recommendations} onOpenItem={onOpenItem} onPlayItem={onPlayItem} />
            )}
          </div>
        )}
        {panel === 'media' && (
          <DetailMediaSection key={`${episodeMediaId ?? detail.id}:${selectedVersionId ?? ''}`} itemId={episodeMediaId ?? detail.id}
            version={episodeMediaId
              ? (episodeMediaQuery.data ? timelineVersion(episodeMediaQuery.data) : undefined)
              : explicitVersion ?? timelineVersion(detail)}
            episode={episodeMediaId ? focusedEpisode : undefined} loading={episodeMediaQuery.isLoading}
            error={Boolean(episodeMediaQuery.error && !episodeMediaQuery.data)} onRetry={() => void episodeMediaQuery.refetch()} />
        )}
        {panel === 'admin' && showAdmin && adminAsset && (
          <div className="detail-admin-panel">
            <DetailAdminToolsSection key={`admin-tools-${detail.id}-${adminAsset.id}`} detail={detail} asset={adminAsset}
              onDetailRefreshed={(next) => patchCachedDetail(() => next)} onStateChanged={onStateChanged} onNotify={onNotify} />
          </div>
        )}
      </div>
    </div>
  );
}
