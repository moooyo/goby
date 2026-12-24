import {
  api,
  safeResolveMediaUrl,
  type CollectionDetail,
  type CollectionKind,
  type CollectionVisibility,
} from './api.ts';

export function formatCollectionKind(kind: CollectionKind): string {
  return kind === 'boxset' ? '合集' : '片单';
}

export function formatCollectionVisibility(visibility: CollectionVisibility): string {
  switch (visibility) {
    case 'public':
      return '公开';
    case 'shared':
      return '共享';
    default:
      return '私有';
  }
}

export function extractCollectionCoverPosters(
  detail: Pick<CollectionDetail, 'entries' | 'poster_url'>,
  limit = 4,
): string[] {
  const fromEntries = (detail.entries ?? [])
    .map((entry) => safeResolveMediaUrl(api, entry.item?.poster_url || entry.item?.backdrop_url))
    .filter((url): url is string => url !== null)
    .slice(0, limit);
  if (fromEntries.length > 0) return fromEntries;
  const fallback = safeResolveMediaUrl(api, detail.poster_url);
  return fallback ? [fallback] : [];
}

export function getCollectionCoverClass(posterCount: number): string {
  if (posterCount <= 0) return 'is-empty';
  if (posterCount === 1) return 'is-single';
  if (posterCount === 2) return 'is-collage is-two';
  if (posterCount === 3) return 'is-collage is-three';
  return 'is-collage';
}

export async function runWithConcurrency<T>(
  items: readonly T[],
  limit: number,
  signal: AbortSignal,
  workerFn: (item: T, signal: AbortSignal) => Promise<void>,
): Promise<void> {
  if (items.length === 0 || signal.aborted) return;
  let cursor = 0;
  async function worker() {
    while (!signal.aborted) {
      const idx = cursor++;
      if (idx >= items.length) break;
      await workerFn(items[idx]!, signal);
    }
  }
  const count = Math.max(1, Math.min(limit, items.length));
  await Promise.all(Array.from({ length: count }, () => worker()));
}
