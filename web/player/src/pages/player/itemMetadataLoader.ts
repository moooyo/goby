import type { ItemDetail, ItemSummary, RenditionInfo } from '../../lib/api.ts';
import { resolveNextEpisode, resolvePreviousEpisode } from '../../lib/upNext.ts';
import type { PlayerControllerDeps } from './playerState.ts';

export interface SeriesEpisodesSnapshot {
  readonly seriesEpisodes: readonly ItemSummary[];
  readonly previousEpisode: ItemSummary | null;
  readonly nextEpisode: ItemSummary | null;
}

/**
 * Coordinates abort-guarded fetches for server playback capabilities, item
 * metadata, series episode navigation lists, and watched/favorite mutations.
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
    const controller = new AbortController();
    this.capabilitiesAbort = controller;
    void this.deps.api
      .getPlaybackCapabilities(controller.signal)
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
    isCurrentMediaEpoch: (epoch: number) => boolean;
    onItem: (detail: ItemDetail) => void;
    onEpisodes: (episodes: SeriesEpisodesSnapshot) => void;
  }): void {
    const controller = new AbortController();
    this.itemAbort = controller;
    void this.deps.api
      .getItem(params.itemId, controller.signal)
      .then((detail) => {
        if (controller.signal.aborted || !params.isCurrentMediaEpoch(params.mediaEpoch)) return;
        params.onItem(detail);
        if (detail.kind === 'episode' && detail.series_id) {
          this.loadSeriesEpisodes(
            detail,
            detail.series_id,
            params.mediaEpoch,
            params.isCurrentMediaEpoch,
            params.onEpisodes,
          );
        }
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
      params.onItemUpdated({
        ...current,
        user_state: { ...current.user_state, watched: updated.watched },
      });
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
      params.onItemUpdated({
        ...current,
        user_state: { ...current.user_state, favorite: updated.favorite },
      });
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
    const controller = new AbortController();
    this.episodesAbort = controller;
    void this.deps.api
      .getSeriesEpisodes(seriesId, undefined, controller.signal)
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
