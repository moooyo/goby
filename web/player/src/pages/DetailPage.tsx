import { useCallback, useEffect, useRef, useState, type CSSProperties, type KeyboardEvent, type PointerEvent } from 'react';
import type { DetailPlaybackSelection } from '../lib/detailPlaybackSelection.ts';
import { readArtworkAccent } from '../lib/artworkAccent.ts';
import { stageDeckCanScroll, useStageDeckGestures, type DeckDirection } from '../lib/stageDeckGestures.ts';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  safeResolveMediaUrl,
  type EntityCredit,
  type ItemDetail,
  type ItemSummary,
  type MediaAsset,
  type MediaVersion,
} from '../lib/api.ts';
import { Icon } from '../components/Icons';
import { StageMediaPreview } from '../components/StageMediaPreview';
import { DetailAdminToolsSection } from './detail/DetailAdminToolsSection.tsx';
import { DetailHeroSection } from './detail/DetailHeroSection.tsx';
import { DetailMobileView } from './detail/DetailMobileView.tsx';
import { DetailRecommendationsShelf } from './detail/DetailRecommendationsShelf.tsx';
import { DetailCreditsShelf, DetailEpisodesSection, DetailMediaSection, DetailTracksShelf } from './detail/DetailShelvesSection.tsx';
import { automaticPlaybackAsset, availableSeasons, defaultVersion, isPlayableDetailKind, playbackAsset } from './detail/detailHelpers.ts';
import '../styles/detail.css';
import './detail/detail-stage.css';

const MOBILE_DETAIL_MEDIA = '(max-width: 719px)';

function useIsMobileDetail(): boolean {
  const [isMobile, setIsMobile] = useState(() =>
    typeof window !== 'undefined' && typeof window.matchMedia === 'function'
      ? window.matchMedia(MOBILE_DETAIL_MEDIA).matches
      : false,
  );
  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
    const mql = window.matchMedia(MOBILE_DETAIL_MEDIA);
    const onChange = (event: MediaQueryListEvent) => setIsMobile(event.matches);
    setIsMobile(mql.matches);
    mql.addEventListener('change', onChange);
    return () => mql.removeEventListener('change', onChange);
  }, []);
  return isMobile;
}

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

interface ChildrenData {
  seasons: ItemSummary[];
  episodes: ItemSummary[];
  tracks: ItemSummary[];
}

const EPISODE_DETAILS_DELAY_MS = 260;
const PLAY_PROXIMITY_RADIUS = 110;
const PLAY_PROPS = ['--play-opacity', '--play-scale', '--play-disc-opacity', '--play-label-opacity', '--play-label-shift'] as const;

function timelineVersion(detail: ItemDetail) {
  const preferred = defaultVersion(detail);
  return playbackAsset(preferred) ? preferred : detail.versions?.find((version) => playbackAsset(version));
}

function resetPlayProximity(root: HTMLElement | null) {
  const play = root?.querySelector<HTMLElement>('.central-play');
  if (!play) return;
  for (const prop of PLAY_PROPS) play.style.removeProperty(prop);
  play.setAttribute('data-labels-interactive', 'false');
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
  const isMobile = useIsMobileDetail();
  const [selectedVersionId, setSelectedVersionId] = useState<number | null>(null);
  const [chosenSeasonId, setChosenSeasonId] = useState<number>();
  const [busyAction, setBusyAction] = useState(false);
  const [showListPicker, setShowListPicker] = useState(false);

  const itemQueryKey = ['item', itemId] as const;
  const childrenQueryKey = ['item', itemId, 'children'] as const;
  const itemQuery = useQuery(itemQueryKey, (signal) => api.getItem(itemId, signal), { staleTimeMs: 30_000 });
  const detail = itemQuery.data;
  const kind = detail?.kind;
  const recommendations = useQuery(
    kind === 'movie' || kind === 'series' ? (['item-recommendations', itemId] as const) : null,
    (signal) => api.v1('listItemRecommendations', { path: { itemId }, options: { signal } }),
    { staleTimeMs: 120_000 },
  ).data?.items;
  const seriesId = kind === 'series' ? itemId : kind === 'season' ? detail?.series_id : undefined;
  const childrenQuery = useQuery<ChildrenData>(
    kind === 'series' || kind === 'season' || kind === 'album' ? childrenQueryKey : null,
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
  const overviewEpisode = allEpisodes.find((episode) => !episode.user_state.watched && episode.user_state.position_ms > 0)
    ?? allEpisodes.find((episode) => !episode.user_state.watched) ?? allEpisodes[0];
  const requestedSeasonId = chosenSeasonId ?? initialSeasonId ?? overviewEpisode?.parent_id ?? null;
  const selectedSeasonId = seasons.find((season) => season.id === requestedSeasonId)?.id ?? seasons[0]?.id ?? null;
  const episodes = selectedSeasonId === null ? allEpisodes : allEpisodes.filter((ep) => ep.parent_id === selectedSeasonId);
  const nextEpisode = (overviewEpisode && episodes.some((ep) => ep.id === overviewEpisode.id) ? overviewEpisode : undefined)
    ?? episodes.find((ep) => !ep.user_state.watched && ep.user_state.position_ms > 0)
    ?? episodes.find((ep) => !ep.user_state.watched)
    ?? episodes[0];
  const tracks = childrenQuery.data?.tracks ?? [];

  function patchCachedDetail(updater: (prev: ItemDetail) => ItemDetail) {
    queryCache.setQueryData<ItemDetail | undefined>(itemQueryKey, (prev) => (prev ? updater(prev) : prev));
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
      onNotify(updated.watched ? '已标记为已看' : '已标记为未看');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法更新观看状态。');
    } finally {
      setBusyAction(false);
    }
  }

  async function toggleEpisodeWatched(episode: ItemSummary) {
    try {
      const updated = await api.setWatched(episode.id, !episode.user_state.watched);
      const nextUserState = {
        ...episode.user_state,
        watched: updated.watched,
        position_ms: updated.position_ms,
        play_count: updated.play_count,
        favorite: updated.favorite,
        last_played_unix: updated.last_played_unix,
        played_percent: updated.watched ? 100 : 0,
      };
      queryCache.setQueryData<ChildrenData | undefined>(childrenQueryKey, (prev) =>
        prev
          ? {
              ...prev,
              episodes: prev.episodes.map((entry) => (entry.id === episode.id ? { ...entry, user_state: nextUserState } : entry)),
            }
          : prev,
      );
      queryCache.setQueryData<ItemDetail | undefined>(['item', episode.id] as const, (prev) =>
        prev ? { ...prev, user_state: nextUserState } : prev,
      );
      onStateChanged();
      onNotify(updated.watched ? '已标记为已看' : '已标记为未看');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法更新观看状态。');
    }
  }

  async function toggleFavorite() {
    if (!detail || busyAction) return;
    setBusyAction(true);
    try {
      const updated = await api.setFavorite(detail.id, !detail.user_state.favorite);
      patchCachedDetail((prev) => ({ ...prev, user_state: { ...prev.user_state, favorite: updated.favorite } }));
      onStateChanged();
      onNotify(updated.favorite ? '已加入收藏' : '已取消收藏');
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

  function handleSelectSeason(seasonId: number) {
    if (seasonId === selectedSeasonId) return;
    setChosenSeasonId(seasonId);
    onSeasonChange?.(itemId, seasonId);
  }

  if (!detail) {
    if (isMobile) {
      return (
        <div className="detail-mobile">
          <button type="button" className="dm-back" aria-label="返回" onClick={onBack}>
            <Icon name="back" size={24} />
          </button>
          <section className="dm-state" role="status" aria-busy={itemQuery.isLoading}>
            {itemQuery.isLoading ? <p>正在载入详情…</p> : (
              <>
                <h1>无法载入详情</h1>
                <p>{itemQuery.error?.message || '该媒体不可用。'}</p>
                <button type="button" className="btn btn--ghost" onClick={() => void itemQuery.refetch()}>重试</button>
              </>
            )}
          </section>
        </div>
      );
    }
    return (
      <div className="detail-stage">
        <button type="button" className="detail-back" aria-label="返回" onClick={onBack}>
          <Icon name="back" size={24} />
        </button>
        <section className="detail-state" role="status" aria-busy={itemQuery.isLoading}>
          {itemQuery.isLoading ? <p>正在载入详情…</p> : (
            <>
              <h1>无法载入详情</h1>
              <p>{itemQuery.error?.message || '该媒体不可用。'}</p>
              <button type="button" className="btn btn--ghost" onClick={() => void itemQuery.refetch()}>重试</button>
            </>
          )}
        </section>
      </div>
    );
  }

  const isPlayable = isPlayableDetailKind(detail.kind);
  const versions = detail.versions ?? [];
  const explicitVersion = versions.find((version) => version.id === selectedVersionId);
  const asset = explicitVersion ? playbackAsset(explicitVersion) : automaticPlaybackAsset(detail);
  const adminAsset = asset ?? (explicitVersion ?? defaultVersion(detail))?.assets?.[0];
  const isDirector = (entry: { role?: string }) => entry.role?.toLowerCase() === 'director';
  const people = (detail.entities ?? [])
    .filter((entry) => entry.kind === 'person')
    .sort((a, b) => Number(isDirector(b)) - Number(isDirector(a)) || a.sort_order - b.sort_order)
    .slice(0, 12);

  if (isMobile) {
    return (
      <DetailMobileView
        detail={detail}
        canPlayItem={isPlayable && Boolean(asset)}
        versions={isPlayable ? versions : []}
        selectedVersion={explicitVersion}
        onSelectVersionId={setSelectedVersionId}
        asset={asset}
        adminAsset={adminAsset}
        seasons={seasons}
        selectedSeasonId={selectedSeasonId}
        onSelectSeason={handleSelectSeason}
        episodes={episodes}
        nextEpisodeToPlay={overviewEpisode}
        tracks={tracks}
        people={people}
        recommendations={recommendations}
        childrenLoading={childrenQuery.isLoading}
        childrenError={Boolean(childrenQuery.error && !childrenQuery.data)}
        onRetryChildren={() => void childrenQuery.refetch()}
        allowDownload={allowDownload}
        allowTranscode={allowTranscode}
        isAdmin={isAdmin}
        busyAction={busyAction}
        onBusyChange={setBusyAction}
        showListPicker={showListPicker}
        onToggleListPicker={() => setShowListPicker((show) => !show)}
        onCloseListPicker={() => setShowListPicker(false)}
        onBack={onBack}
        onOpenItem={onOpenItem}
        onPlayItem={(id, restart, initialPlayback) =>
          onPlayItem(id, restart, undefined, id === detail.id ? explicitVersion?.id : undefined, initialPlayback)
        }
        onPlayEpisode={(episode) => onPlayItem(episode.id, false)}
        onPlayTracks={onPlayTracks}
        onEnqueueTrack={onEnqueueTrack}
        onToggleWatched={() => void toggleWatched()}
        onToggleFavorite={() => void toggleFavorite()}
        onToggleEpisodeWatched={toggleEpisodeWatched}
        onDownloadAsset={(id) => void handleDownloadAsset(id)}
        onDetailRefreshed={(next) => patchCachedDetail(() => next)}
        onStateChanged={onStateChanged}
        onNotify={onNotify}
      />
    );
  }

  return (
    <DetailDesktopStage
      detail={detail}
      initialSeasonId={initialSeasonId}
      isPlayable={isPlayable}
      versions={versions}
      explicitVersion={explicitVersion}
      selectedVersionId={selectedVersionId}
      onSelectVersionId={setSelectedVersionId}
      asset={asset}
      adminAsset={adminAsset}
      seasons={seasons}
      selectedSeasonId={selectedSeasonId}
      onSelectSeason={handleSelectSeason}
      episodes={episodes}
      nextEpisode={nextEpisode}
      overviewEpisode={overviewEpisode}
      tracks={tracks}
      people={people}
      recommendations={recommendations}
      childrenLoading={childrenQuery.isLoading}
      childrenError={Boolean(childrenQuery.error && !childrenQuery.data)}
      onRetryChildren={() => void childrenQuery.refetch()}
      allowDownload={allowDownload}
      allowTranscode={allowTranscode}
      isAdmin={isAdmin}
      busyAction={busyAction}
      onBusyChange={setBusyAction}
      showListPicker={showListPicker}
      onToggleListPicker={() => setShowListPicker((show) => !show)}
      onCloseListPicker={() => setShowListPicker(false)}
      onBack={onBack}
      onOpenItem={onOpenItem}
      onPlayItem={onPlayItem}
      onPlayTracks={onPlayTracks}
      onEnqueueTrack={onEnqueueTrack}
      onToggleWatched={() => void toggleWatched()}
      onToggleFavorite={() => void toggleFavorite()}
      onToggleEpisodeWatched={toggleEpisodeWatched}
      onDownloadAsset={(id) => void handleDownloadAsset(id)}
      onDetailRefreshed={(next) => patchCachedDetail(() => next)}
      onStateChanged={onStateChanged}
      onNotify={onNotify}
    />
  );
}

interface DetailDesktopStageProps {
  detail: ItemDetail;
  initialSeasonId?: number;
  isPlayable: boolean;
  versions: MediaVersion[];
  explicitVersion: MediaVersion | undefined;
  selectedVersionId: number | null;
  onSelectVersionId: (versionId: number | null) => void;
  asset: MediaAsset | undefined;
  adminAsset: MediaAsset | undefined;
  seasons: ItemSummary[];
  selectedSeasonId: number | null;
  onSelectSeason: (seasonId: number) => void;
  episodes: ItemSummary[];
  nextEpisode: ItemSummary | undefined;
  overviewEpisode: ItemSummary | undefined;
  tracks: ItemSummary[];
  people: EntityCredit[];
  recommendations: ItemSummary[] | undefined;
  childrenLoading: boolean;
  childrenError: boolean;
  onRetryChildren: () => void;
  allowDownload: boolean;
  allowTranscode: boolean;
  isAdmin: boolean;
  busyAction: boolean;
  onBusyChange: (busy: boolean) => void;
  showListPicker: boolean;
  onToggleListPicker: () => void;
  onCloseListPicker: () => void;
  onBack: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number, versionId?: number, initialPlayback?: DetailPlaybackSelection) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onToggleWatched: () => void;
  onToggleFavorite: () => void;
  onToggleEpisodeWatched: (episode: ItemSummary) => Promise<void> | void;
  onDownloadAsset: (assetId?: number) => void;
  onDetailRefreshed: (next: ItemDetail) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

function DetailDesktopStage({
  detail, initialSeasonId, isPlayable, versions, explicitVersion, selectedVersionId, onSelectVersionId,
  asset, adminAsset, seasons, selectedSeasonId, onSelectSeason, episodes, nextEpisode, overviewEpisode,
  tracks, people, recommendations, childrenLoading, childrenError, onRetryChildren,
  allowDownload, allowTranscode, isAdmin, busyAction, onBusyChange, showListPicker,
  onToggleListPicker, onCloseListPicker, onBack, onOpenItem, onPlayItem, onPlayTracks,
  onEnqueueTrack, onToggleWatched, onToggleFavorite, onToggleEpisodeWatched, onDownloadAsset,
  onDetailRefreshed, onStateChanged, onNotify,
}: DetailDesktopStageProps) {
  const deck = useRef<HTMLDivElement>(null);
  const [focusedEpisodeId, setFocusedEpisodeId] = useState<number>();
  const [settledEpisodeId, setSettledEpisodeId] = useState<number>();
  const [activePanel, setActivePanel] = useState<Panel>(initialSeasonId ? 'episodes' : 'overview');
  const [failedArtwork, setFailedArtwork] = useState<ReadonlySet<string>>(() => new Set());
  const [accent, setAccent] = useState<{ url: string; color: string }>();
  const [episodeStripExpanded, setEpisodeStripExpanded] = useState(false);

  const kind = detail.kind;
  const focusedEpisode = episodes.find((episode) => episode.id === focusedEpisodeId) ?? nextEpisode;
  const previewEpisodeId = activePanel === 'episodes' ? focusedEpisode?.id : undefined;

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
    { staleTimeMs: 30_000, keepPreviousData: true },
  );
  const resolvedMediaItemId = episodeMediaId
    ? (episodeMediaQuery.data?.id ?? episodeMediaId)
    : detail.id;
  const resolvedMediaEpisode = episodeMediaId
    ? (episodes.find((ep) => ep.id === resolvedMediaItemId) ?? focusedEpisode)
    : undefined;

  const showAdmin = Boolean(isAdmin && isPlayable && adminAsset);
  const panels: Panel[] = ['overview'];
  if (episodes.length) panels.push('episodes');
  if (tracks.length) panels.push('tracks');
  if (people.length || recommendations?.length) panels.push('people');
  if (asset || nextEpisode) panels.push('media');
  if (showAdmin) panels.push('admin');
  const panel = panels.includes(activePanel) ? activePanel : 'overview';
  const panelIndex = panels.indexOf(panel);
  const nextPanel = panels[panelIndex + 1];

  const selectPanel = useCallback((key: Panel) => {
    setActivePanel(key);
    onCloseListPicker();
    setEpisodeStripExpanded(false);
  }, [onCloseListPicker]);

  function stepPanel(direction: DeckDirection) {
    const next = panels[panelIndex + direction];
    if (!next) return false;
    selectPanel(next);
    return true;
  }
  useStageDeckGestures(deck, stepPanel, (direction) => Boolean(panels[panelIndex + direction]));

  function onDeckKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
    const target = event.target;
    if (!(target instanceof Element) || target.closest('input,textarea,select,dialog,[role="menu"],[contenteditable]')) return;
    if (event.key === ' ' && target.closest('button,a')) return;

    if (event.key === 'Home' || event.key === 'End') {
      if (event.shiftKey) return;
      const dest = event.key === 'Home' ? panels[0] : panels[panels.length - 1];
      if (dest && dest !== panel) {
        event.preventDefault();
        selectPanel(dest);
        event.currentTarget.focus({ preventScroll: true });
      }
      return;
    }

    let direction: DeckDirection | 0 = 0;
    if ((event.key === 'ArrowDown' || event.key === 'PageDown') && !event.shiftKey) direction = 1;
    else if ((event.key === 'ArrowUp' || event.key === 'PageUp') && !event.shiftKey) direction = -1;
    else if (event.key === ' ') direction = event.shiftKey ? -1 : 1;

    if (direction !== 0 && !stageDeckCanScroll(target, event.currentTarget, direction) && stepPanel(direction)) {
      event.preventDefault();
      event.currentTarget.focus({ preventScroll: true });
    }
  }

  const proximityRafRef = useRef<number | null>(null);
  const pendingPointerRef = useRef<{
    root: HTMLDivElement;
    clientX: number;
    clientY: number;
    target: Element | null;
  } | null>(null);

  useEffect(() => {
    return () => {
      if (proximityRafRef.current !== null) {
        cancelAnimationFrame(proximityRafRef.current);
        proximityRafRef.current = null;
      }
      pendingPointerRef.current = null;
    };
  }, []);

  function onStagePointerMove(event: PointerEvent<HTMLDivElement>) {
    if (event.pointerType === 'touch') return;
    if (!window.matchMedia('(hover: hover) and (pointer: fine)').matches) return;
    pendingPointerRef.current = {
      root: event.currentTarget,
      clientX: event.clientX,
      clientY: event.clientY,
      target: event.target instanceof Element ? event.target : null,
    };
    if (proximityRafRef.current !== null) return;
    proximityRafRef.current = requestAnimationFrame(() => {
      proximityRafRef.current = null;
      const sample = pendingPointerRef.current;
      pendingPointerRef.current = null;
      if (!sample) return;
      const { root, clientX, clientY, target } = sample;
      const play = root.querySelector<HTMLElement>('.central-play');
      if (!play) return;
      if (
        target?.closest('.detail-episode-strip,.detail-playback-menu,.detail-page-rail,.detail-setting.is-open,.list-picker-panel') ||
        root.querySelector('.detail-setting.is-open, .list-picker-panel')
      ) {
        resetPlayProximity(root);
        return;
      }
      const disc = play.querySelector<HTMLElement>('.play-disc');
      if (!disc) return;
      const discRect = disc.getBoundingClientRect();
      const playRect = play.getBoundingClientRect();
      const radius = discRect.width / 2;
      const dx = clientX - (discRect.left + radius);
      const dy = clientY - (discRect.top + discRect.height / 2);
      const out = (v: number, a: number, c: number) => (v < a ? a - v : v > c ? v - c : 0);
      const dBox = Math.hypot(
        out(clientX, playRect.left, playRect.right),
        out(clientY, playRect.top, playRect.bottom),
      );
      const shown = play.getAttribute('data-labels-interactive') === 'true';
      const dist = Math.min(Math.max(0, Math.hypot(dx, dy) - radius), shown ? dBox : Infinity);
      const prox = Math.max(0, 1 - dist / PLAY_PROXIMITY_RADIUS);
      const smooth = prox * prox * (3 - 2 * prox);
      const label = Math.min(1, Math.max(0, (prox - 0.55) / 0.4));
      play.style.setProperty('--play-opacity', String(smooth));
      play.style.setProperty('--play-scale', String(0.9 + 0.1 * smooth));
      play.style.setProperty('--play-disc-opacity', String(0.06 + 0.16 * smooth));
      play.style.setProperty('--play-label-opacity', String(label));
      play.style.setProperty('--play-label-shift', `${(1 - label) * 6}px`);
      play.setAttribute('data-labels-interactive', String(label > 0.6));
    });
  }

  function onStagePointerLeave(event: PointerEvent<HTMLDivElement>) {
    if (proximityRafRef.current !== null) {
      cancelAnimationFrame(proximityRafRef.current);
      proximityRafRef.current = null;
    }
    pendingPointerRef.current = null;
    resetPlayProximity(event.currentTarget);
  }

  const labelForPanel = (key: Panel) => (key === 'people' && !people.length ? '相似推荐' : panelLabels[key]);
  const isSecondaryPanel = panel === 'people' || panel === 'media' || panel === 'admin' || panel === 'tracks';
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
  const resolvedArtworkSrc = safeResolveMediaUrl(api, artworkUrl);
  const detailAccent = artworkUrl && accent?.url === artworkUrl ? accent.color : undefined;
  const stageStyle: CSSProperties | undefined = detailAccent
    ? ({
        '--detail-accent': detailAccent,
        '--accent': detailAccent,
        '--detail-accent-soft': `color-mix(in srgb, ${detailAccent} 16%, transparent)`,
        '--detail-accent-line': `color-mix(in srgb, ${detailAccent} 55%, transparent)`,
        '--detail-accent-glow': `color-mix(in srgb, ${detailAccent} 42%, transparent)`,
      } as CSSProperties)
    : undefined;

  const mediaFallbackArtwork = episodeMediaId
    ? (episodeMediaQuery.data?.artwork_urls?.backdrop || episodeMediaQuery.data?.backdrop_url || focusedEpisode?.backdrop_url || wideArtwork || posterArtwork)
    : (wideArtwork || posterArtwork);

  return (
    <div
      ref={deck}
      className="detail-stage"
      data-panel={panel}
      style={stageStyle}
      tabIndex={-1}
      onKeyDown={onDeckKeyDown}
      onPointerMove={onStagePointerMove}
      onPointerLeave={onStagePointerLeave}
    >
      <div className="detail-stage-backdrop-wrap" aria-hidden="true">
        {artworkUrl && resolvedArtworkSrc && (
          <img
            key={artworkUrl}
            className={`detail-stage-art${artwork?.isPoster ? ' is-poster' : ''}${isSecondaryPanel ? ' is-blurred' : ''}`}
            src={resolvedArtworkSrc}
            alt=""
            onLoad={(event) => {
              const color = readArtworkAccent(event.currentTarget);
              if (color) setAccent({ url: artworkUrl, color });
            }}
            onError={() => setFailedArtwork((previous) => new Set(previous).add(artworkUrl))}
          />
        )}
      </div>
      <StageMediaPreview
        className="detail-stage-preview"
        itemId={panel === 'episodes' ? focusedEpisode?.id : detail.id}
        enabled={panel === 'episodes' || (panel === 'overview' && (kind === 'movie' || kind === 'series' || kind === 'episode' || kind === 'other'))}
      />
      <div className="detail-stage-scrims" aria-hidden="true">
        <div className="background-scrim" />
        <div className={`background-ambient${isSecondaryPanel ? ' is-active' : ''}`} />
        <div className={`background-rail-gradient${panel === 'episodes' ? ' is-active' : ''}`} />
        <div className={`background-rail-dim${panel === 'episodes' && episodeStripExpanded ? ' is-active' : ''}`} />
      </div>

      <button type="button" className="detail-back" aria-label="返回" onClick={onBack}>
        <Icon name="back" size={24} />
      </button>

      {panels.length > 1 && (
        <nav className="detail-page-rail page-rail" aria-label="页面分页">
          {panels.map((key) => (
            <button
              key={key}
              type="button"
              aria-label={labelForPanel(key)}
              aria-current={key === panel ? 'step' : undefined}
              onClick={() => selectPanel(key)}
            >
              <span aria-hidden="true" />
              <em aria-hidden="true">{labelForPanel(key)}</em>
            </button>
          ))}
          {nextPanel && (
            <button
              type="button"
              className="detail-page-next"
              aria-label={`下一页：${labelForPanel(nextPanel)}`}
              onClick={() => selectPanel(nextPanel)}
            >
              <Icon name="chevronDown" size={14} strokeWidth={2.2} />
              <em aria-hidden="true">{labelForPanel(nextPanel)}</em>
            </button>
          )}
        </nav>
      )}

      <div key={panel} className="deck-panel" data-active="true" aria-label={labelForPanel(panel)}>
        {panel === 'overview' && (
          <>
            <DetailHeroSection
              detail={detail}
              canPlayItem={isPlayable && Boolean(asset)}
              versions={isPlayable ? versions : []}
              selectedVersion={explicitVersion}
              onSelectVersionId={onSelectVersionId}
              asset={asset}
              albumTracks={tracks}
              seasonCount={seasons.filter((s) => (s.group_num ?? 0) > 0).length}
              nextEpisodeToPlay={overviewEpisode}
              allowDownload={allowDownload}
              allowTranscode={allowTranscode}
              episodesPending={childrenLoading || childrenError}
              busyAction={busyAction}
              onBusyChange={onBusyChange}
              showListPicker={showListPicker}
              onToggleListPicker={onToggleListPicker}
              onCloseListPicker={onCloseListPicker}
              onPlayItem={(id, restart, initialPlayback) =>
                onPlayItem(id, restart, undefined, id === detail.id ? explicitVersion?.id : undefined, initialPlayback)
              }
              onPlayTracks={onPlayTracks}
              onEnqueueTrack={onEnqueueTrack}
              onToggleWatched={onToggleWatched}
              onToggleFavorite={onToggleFavorite}
              onDownloadAsset={onDownloadAsset}
              onNotify={onNotify}
            />
            {childrenLoading && (
              <p className="detail-child-status" role="status">{kind === 'album' ? '正在载入曲目…' : '正在载入剧集…'}</p>
            )}
            {childrenError && (
              <div className="detail-child-status" role="status">
                {kind === 'album' ? '无法载入曲目。' : '无法载入剧集。'}
                <button type="button" className="btn btn--ghost" onClick={onRetryChildren}>重试</button>
              </div>
            )}
          </>
        )}
        {panel === 'episodes' && (
          <DetailEpisodesSection
            title={detail.title}
            seasons={seasons}
            selectedSeasonId={selectedSeasonId}
            onSelectSeason={(seasonId) => {
              if (seasonId === selectedSeasonId) return;
              setFocusedEpisodeId(undefined);
              setSettledEpisodeId(undefined);
              onSelectSeason(seasonId);
            }}
            episodes={episodes}
            focusedEpisode={focusedEpisode}
            episodeOverview={episodeDetail?.overview}
            episodeDurationMs={episodeDetail?.duration_ms}
            onFocusEpisode={setFocusedEpisodeId}
            onResetEpisode={() => setFocusedEpisodeId(undefined)}
            onOpenItem={onOpenItem}
            onPlayItem={onPlayItem}
            onToggleEpisodeWatched={onToggleEpisodeWatched}
            onStripExpandChange={setEpisodeStripExpanded}
          />
        )}
        {panel === 'tracks' && (
          <DetailTracksShelf
            tracks={tracks}
            onOpenItem={onOpenItem}
            onPlayItem={onPlayItem}
            onPlayTracks={onPlayTracks}
            onEnqueueTrack={onEnqueueTrack}
          />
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
          <DetailMediaSection
            key={`${resolvedMediaItemId}:${selectedVersionId ?? ''}`}
            itemId={resolvedMediaItemId}
            title={detail.title}
            version={
              episodeMediaId
                ? (episodeMediaQuery.data ? timelineVersion(episodeMediaQuery.data) : undefined)
                : explicitVersion ?? timelineVersion(detail)
            }
            episode={resolvedMediaEpisode}
            artworkUrl={mediaFallbackArtwork}
            loading={episodeMediaQuery.isLoading}
            error={Boolean(episodeMediaQuery.error && !episodeMediaQuery.data)}
            onRetry={() => void episodeMediaQuery.refetch()}
          />
        )}
        {panel === 'admin' && showAdmin && adminAsset && (
          <DetailAdminToolsSection
            key={`admin-tools-${detail.id}-${adminAsset.id}`}
            detail={detail}
            asset={adminAsset}
            onDetailRefreshed={onDetailRefreshed}
            onStateChanged={onStateChanged}
            onNotify={onNotify}
          />
        )}
      </div>
    </div>
  );
}
