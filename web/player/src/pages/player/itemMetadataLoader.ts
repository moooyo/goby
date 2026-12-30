import type {
  CapabilitiesResponse,
  ItemDetail,
  ItemListResponse,
  ItemSummary,
  RenditionInfo,
} from '../../lib/api.ts';
import { resolveNextEpisode, resolvePreviousEpisode } from '../../lib/upNext.ts';
import type { PlayerControllerDeps } from './playerState.ts';

const CAPABILITIES_STALE_TIME_MS = 60_000;
const ITEM_STALE_TIME_MS = 60_000;
const SERIES_EPISODES_STALE_TIME_MS = 60_000;

export interface SeriesEpisodesSnapshot {
  readonly seriesEpisodes: readonly ItemSummary[];
  readonly previousEpisode: ItemSummary | null;
  readonly nextEpisode: ItemSummary | null;
}

/**
 * Coordinates abort-guarded fetches for server playback capabilities, item
 * metadata, series episode navigation lists, and watched/favorite mutations,
 * reusing fresh `QueryCache` entries when available.
 */
export class ItemMetadataLoader {
  private readonly deps: PlayerControllerDeps;
  private capabilitiesAbort: AbortController | null = null;
  private capabilitiesLoaded = false;
  private itemAbort: AbortController | null = null;
  private episodesAbort: AbortController | null = null;

  constructor(deps: PlayerControllerDeps) {
    this.deps = deps;
  }

  loadCapabilities(onLadder: (ladder: readonly RenditionInfo[]) => void): void {
    if (this.capabilitiesLoaded || this.capabilitiesAbort) return;
    const cache = this.deps.queryCache;
    if (cache?.isFresh('playback-capabilities', CAPABILITIES_STALE_TIME_MS)) {
      const cached = cache.getQueryData<CapabilitiesResponse>('playback-capabilities');
      if (cached) {
        this.capabilitiesLoaded = true;
        if (cached.rendition_ladder && cached.rendition_ladder.length > 0) {
          onLadder(cached.rendition_ladder);
        }
        return;
      }
    }

    const controller = new AbortController();
    this.capabilitiesAbort = controller;
    const req = cache
      ? cache.fetch(
          'playback-capabilities',
          (signal) => this.deps.api.getPlaybackCapabilities(signal),
          { staleTimeMs: CAPABILITIES_STALE_TIME_MS },
        )
      : this.deps.api.getPlaybackCapabilities(controller.signal);

    void req
      .then((caps) => {
        if (controller.signal.aborted) return;
        this.capabilitiesLoaded = true;
        if (caps.rendition_ladder && caps.rendition_ladder.length > 0) {
          onLadder(caps.rendition_ladder);
        }
      })
      .catch(() => undefined)
      .finally(() => {
        if (this.capabilitiesAbort === controller) {
          this.capabilitiesAbort = null;
        }
      });
  }

  loadItem(params: {
    itemId: number;
    mediaEpoch: number;
    existingSeriesEpisodes?: readonly ItemSummary[];
    isCurrentMediaEpoch: (epoch: number) => boolean;
    onItem: (detail: ItemDetail) => void;
    onEpisodes: (episodes: SeriesEpisodesSnapshot) => void;
  }): void {
    const handleDetail = (detail: ItemDetail): void => {
      params.onItem(detail);
      if (detail.kind !== 'episode' || !detail.series_id) return;
      const existing = params.existingSeriesEpisodes;
      if (
        existing &&
        existing.length > 0 &&
        existing[0]?.series_id === detail.series_id &&
        existing.some((ep) => ep.id === detail.id)
      ) {
        params.onEpisodes({
          seriesEpisodes: existing,
          previousEpisode: resolvePreviousEpisode(detail, existing),
          nextEpisode: resolveNextEpisode(detail, existing),
        });
        return;
      }
      this.loadSeriesEpisodes(
        detail,
        detail.series_id,
        params.mediaEpoch,
        params.isCurrentMediaEpoch,
        params.onEpisodes,
      );
    };

    const cache = this.deps.queryCache;
    const itemKey = ['item', params.itemId] as const;
    if (cache?.isFresh(itemKey, ITEM_STALE_TIME_MS)) {
      const cached = cache.getQueryData<ItemDetail>(itemKey);
      if (cached) {
        handleDetail(cached);
        return;
      }
    }

    const controller = new AbortController();
    this.itemAbort = controller;
    const req = cache
      ? cache.fetch(itemKey, (signal) => this.deps.api.getItem(params.itemId, signal), {
          staleTimeMs: ITEM_STALE_TIME_MS,
        })
      : this.deps.api.getItem(params.itemId, controller.signal);

    void req
      .then((detail) => {
        if (controller.signal.aborted || !params.isCurrentMediaEpoch(params.mediaEpoch)) return;
        handleDetail(detail);
      })
      .catch(() => undefined);
  }

  async toggleWatched(params: {
    item: ItemDetail | null;
    mediaEpoch: number;
    getCurrentItem: () => ItemDetail | null;
    isCurrentMediaEpoch: (epoch: number) => boolean;
    onItemUpdated: (item: ItemDetail) => void;
    onStateChanged?: () => void;
  }): Promise<{ watched: boolean } | null> {
    if (!params.item) return null;
    const updated = await this.deps.api.setWatched(params.item.id, !params.item.user_state.watched);
    const current = params.getCurrentItem();
    if (params.isCurrentMediaEpoch(params.mediaEpoch) && current?.id === params.item.id) {
      const nextItem: ItemDetail = {
        ...current,
        user_state: { ...current.user_state, watched: updated.watched },
      };
      this.deps.queryCache?.setQueryData<ItemDetail>(['item', nextItem.id], nextItem);
      params.onItemUpdated(nextItem);
    }
    params.onStateChanged?.();
    return { watched: updated.watched };
  }

  async toggleFavorite(params: {
    item: ItemDetail | null;
    mediaEpoch: number;
    getCurrentItem: () => ItemDetail | null;
    isCurrentMediaEpoch: (epoch: number) => boolean;
    onItemUpdated: (item: ItemDetail) => void;
    onStateChanged?: () => void;
  }): Promise<{ favorite: boolean } | null> {
    if (!params.item) return null;
    const updated = await this.deps.api.setFavorite(
      params.item.id,
      !params.item.user_state.favorite,
    );
    const current = params.getCurrentItem();
    if (params.isCurrentMediaEpoch(params.mediaEpoch) && current?.id === params.item.id) {
      const nextItem: ItemDetail = {
        ...current,
        user_state: { ...current.user_state, favorite: updated.favorite },
      };
      this.deps.queryCache?.setQueryData<ItemDetail>(['item', nextItem.id], nextItem);
      params.onItemUpdated(nextItem);
    }
    params.onStateChanged?.();
    return { favorite: updated.favorite };
  }

  abortMedia(): void {
    this.itemAbort?.abort();
    this.itemAbort = null;
    this.episodesAbort?.abort();
    this.episodesAbort = null;
  }

  dispose(): void {
    this.capabilitiesAbort?.abort();
    this.capabilitiesAbort = null;
    this.abortMedia();
  }

  private loadSeriesEpisodes(
    detail: ItemDetail,
    seriesId: number,
    mediaEpoch: number,
    isCurrentMediaEpoch: (epoch: number) => boolean,
    onEpisodes: (episodes: SeriesEpisodesSnapshot) => void,
  ): void {
    this.episodesAbort?.abort();
    const cache = this.deps.queryCache;
    const key = ['series-episodes', seriesId] as const;
    if (cache?.isFresh(key, SERIES_EPISODES_STALE_TIME_MS)) {
      const cached = cache.getQueryData<ItemListResponse>(key);
      if (cached) {
        const eps = cached.items ?? [];
        onEpisodes({
          seriesEpisodes: eps,
          previousEpisode: resolvePreviousEpisode(detail, eps),
          nextEpisode: resolveNextEpisode(detail, eps),
        });
        return;
      }
    }

    const controller = new AbortController();
    this.episodesAbort = controller;
    const req = cache
      ? cache.fetch(
          key,
          (signal) => this.deps.api.getSeriesEpisodes(seriesId, undefined, signal),
          { staleTimeMs: SERIES_EPISODES_STALE_TIME_MS },
        )
      : this.deps.api.getSeriesEpisodes(seriesId, undefined, controller.signal);

    void req
      .then((resp) => {
        if (controller.signal.aborted || !isCurrentMediaEpoch(mediaEpoch)) return;
        const eps = resp.items ?? [];
        onEpisodes({
          seriesEpisodes: eps,
          previousEpisode: resolvePreviousEpisode(detail, eps),
          nextEpisode: resolveNextEpisode(detail, eps),
        });
      })
      .catch(() => undefined);
  }
}
