// Zero-dependency keyed in-memory resource cache, React hooks, and SSE invalidation bridge.

import {
  createContext,
  createElement,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
} from 'react';
import type { RealtimeEventEnvelope, SharedRealtimeClient } from './realtimeEvents.ts';

export type QueryKeyPart = string | number | boolean | null | undefined;
export type QueryKey = string | readonly QueryKeyPart[];

export const DEFAULT_MAX_QUERY_CACHE_ENTRIES = 256;

const KEY_SEP = '\x1f';

const EMPTY_SNAPSHOT: QuerySnapshot<never> = Object.freeze({
  data: undefined,
  hasData: false,
  error: null,
  updatedAt: 0,
  invalidationVersion: 0,
  isFetching: false,
});

export function serializeQueryKey(key: QueryKey): string {
  if (typeof key === 'string') {
    return key;
  }
  return key.map((part) => (part === null || part === undefined ? '' : String(part))).join(KEY_SEP);
}

function matchesPrefix(entryKey: string, prefixKey: string): boolean {
  return (
    entryKey === prefixKey ||
    entryKey.startsWith(`${prefixKey}${KEY_SEP}`) ||
    entryKey.startsWith(`${prefixKey}:`) ||
    entryKey.startsWith(`${prefixKey}/`)
  );
}

function isAbortError(err: unknown): boolean {
  if (err instanceof DOMException && err.name === 'AbortError') {
    return true;
  }
  return err instanceof Error && err.name === 'AbortError';
}

function toError(err: unknown): Error {
  return err instanceof Error ? err : new Error(String(err));
}

export interface QuerySnapshot<T> {
  readonly data: T | undefined;
  readonly hasData: boolean;
  readonly error: Error | null;
  readonly updatedAt: number;
  readonly invalidationVersion: number;
  readonly isFetching: boolean;
}

interface InternalEntry<T = unknown> {
  data: T | undefined;
  hasData: boolean;
  error: Error | null;
  updatedAt: number;
  stale: boolean;
  invalidationVersion: number;
  inFlight: Promise<T> | null;
  inFlightController: AbortController | null;
  inFlightSeq: number;
  listeners: Set<() => void>;
  snapshot: QuerySnapshot<T>;
}

export interface QueryCacheOptions {
  defaultStaleTimeMs?: number;
  maxEntries?: number;
  now?: () => number;
}

export interface FetchQueryOptions {
  staleTimeMs?: number;
  force?: boolean;
}

function buildSnapshot<T>(entry: InternalEntry<T>): QuerySnapshot<T> {
  return {
    data: entry.data,
    hasData: entry.hasData,
    error: entry.error,
    updatedAt: entry.updatedAt,
    invalidationVersion: entry.invalidationVersion,
    isFetching: entry.inFlight !== null,
  };
}

export class QueryCache {
  private readonly entries = new Map<string, InternalEntry>();
  private readonly defaultStaleTimeMs: number;
  private readonly maxEntries: number;
  private readonly now: () => number;
  private clearGen = 0;

  constructor(opts: QueryCacheOptions = {}) {
    this.defaultStaleTimeMs = Math.max(0, opts.defaultStaleTimeMs ?? 0);
    this.maxEntries =
      opts.maxEntries !== undefined
        ? Math.max(0, Math.floor(opts.maxEntries))
        : DEFAULT_MAX_QUERY_CACHE_ENTRIES;
    this.now = opts.now ?? Date.now;
  }

  get size(): number {
    return this.entries.size;
  }

  get clearGeneration(): number {
    return this.clearGen;
  }

  getClearGeneration(): number {
    return this.clearGen;
  }

  getEntrySeq(key: QueryKey): number {
    return this.entries.get(serializeQueryKey(key))?.inFlightSeq ?? 0;
  }

  private touchEntry(serializedKey: string, entry: InternalEntry): void {
    this.entries.delete(serializedKey);
    this.entries.set(serializedKey, entry);
  }

  private evictIfNeeded(): void {
    if (this.maxEntries <= 0 || this.entries.size <= this.maxEntries) {
      return;
    }
    for (const [key, entry] of this.entries) {
      if (this.entries.size <= this.maxEntries) {
        break;
      }
      if (entry.listeners.size === 0 && entry.inFlight === null) {
        this.entries.delete(key);
      }
    }
  }

  private getOrCreateEntry<T>(serializedKey: string): InternalEntry<T> {
    let entry = this.entries.get(serializedKey) as InternalEntry<T> | undefined;
    if (!entry) {
      entry = {
        data: undefined,
        hasData: false,
        error: null,
        updatedAt: 0,
        stale: false,
        invalidationVersion: 0,
        inFlight: null,
        inFlightController: null,
        inFlightSeq: 0,
        listeners: new Set(),
        snapshot: EMPTY_SNAPSHOT as QuerySnapshot<T>,
      };
      this.entries.set(serializedKey, entry as InternalEntry);
      this.evictIfNeeded();
    } else {
      this.touchEntry(serializedKey, entry as InternalEntry);
    }
    return entry;
  }

  private commitAndNotify(entry: InternalEntry): void {
    entry.snapshot = buildSnapshot(entry);
    for (const listener of entry.listeners) {
      listener();
    }
  }

  getSnapshot<T>(key: QueryKey): QuerySnapshot<T> {
    const serialized = serializeQueryKey(key);
    const entry = this.entries.get(serialized) as InternalEntry<T> | undefined;
    if (!entry) {
      return EMPTY_SNAPSHOT as QuerySnapshot<T>;
    }
    return entry.snapshot;
  }

  getQueryData<T>(key: QueryKey): T | undefined {
    const serialized = serializeQueryKey(key);
    const entry = this.entries.get(serialized) as InternalEntry<T> | undefined;
    if (!entry) {
      return undefined;
    }
    this.touchEntry(serialized, entry as InternalEntry);
    return entry.hasData ? entry.data : undefined;
  }

  setQueryData<T>(key: QueryKey, updater: T | ((prev: T | undefined) => T | undefined)): void {
    const serialized = serializeQueryKey(key);
    const existing = this.entries.get(serialized) as InternalEntry<T> | undefined;
    const next =
      typeof updater === 'function'
        ? (updater as (prev: T | undefined) => T | undefined)(
            existing?.hasData ? existing.data : undefined,
          )
        : updater;
    if (next === undefined && typeof updater === 'function') {
      return;
    }
    const entry = existing ?? this.getOrCreateEntry<T>(serialized);
    if (existing) {
      this.touchEntry(serialized, entry as InternalEntry);
    }
    // Invalidate any pre-mutation in-flight fetch so it cannot clobber optimistic data.
    entry.inFlightSeq += 1;
    if (entry.inFlightController) {
      entry.inFlightController.abort();
      entry.inFlightController = null;
    }
    entry.inFlight = null;
    entry.data = next as T;
    entry.hasData = true;
    entry.error = null;
    entry.updatedAt = this.now();
    entry.stale = false;
    this.commitAndNotify(entry as InternalEntry);
    this.evictIfNeeded();
  }

  isFresh(key: QueryKey, staleTimeMs?: number): boolean {
    const entry = this.entries.get(serializeQueryKey(key));
    if (!entry || !entry.hasData || entry.stale || entry.updatedAt <= 0) {
      return false;
    }
    const ttl = staleTimeMs ?? this.defaultStaleTimeMs;
    return ttl > 0 && this.now() - entry.updatedAt < ttl;
  }

  fetch<T>(
    key: QueryKey,
    fetcher: (signal: AbortSignal) => Promise<T>,
    opts: FetchQueryOptions = {},
  ): Promise<T> {
    const serialized = serializeQueryKey(key);
    const entry = this.getOrCreateEntry<T>(serialized);
    const staleTimeMs = opts.staleTimeMs ?? this.defaultStaleTimeMs;

    if (!opts.force && entry.hasData && !entry.stale && entry.updatedAt > 0 && staleTimeMs > 0) {
      if (this.now() - entry.updatedAt < staleTimeMs) {
        return Promise.resolve(entry.data as T);
      }
    }

    if (!opts.force && entry.inFlight) {
      return entry.inFlight;
    }

    if (opts.force && entry.inFlightController) {
      entry.inFlightController.abort();
    }

    const controller = new AbortController();
    const startClearGen = this.clearGen;
    const seq = ++entry.inFlightSeq;
    entry.inFlightController = controller;

    let rawPromise: Promise<T>;
    try {
      rawPromise = Promise.resolve(fetcher(controller.signal));
    } catch (err: unknown) {
      rawPromise = Promise.reject(err);
    }

    const promise = rawPromise.then(
      (data) => {
        if (
          this.clearGen === startClearGen &&
          entry.inFlightSeq === seq &&
          this.entries.get(serialized) === entry
        ) {
          entry.data = data;
          entry.hasData = true;
          entry.error = null;
          entry.updatedAt = this.now();
          entry.stale = false;
          entry.inFlight = null;
          entry.inFlightController = null;
          this.commitAndNotify(entry as InternalEntry);
          this.evictIfNeeded();
          return data;
        }
        // When superseded on the same cache generation by a newer write/fetch,
        // avoid returning stale data if newer cached data is already present.
        const current = this.entries.get(serialized) as InternalEntry<T> | undefined;
        if (this.clearGen === startClearGen && current && current.hasData) {
          return current.data as T;
        }
        return data;
      },
      (err: unknown) => {
        if (
          this.clearGen === startClearGen &&
          entry.inFlightSeq === seq &&
          this.entries.get(serialized) === entry
        ) {
          entry.inFlight = null;
          entry.inFlightController = null;
          if (!controller.signal.aborted && !isAbortError(err)) {
            entry.error = toError(err);
          }
          this.commitAndNotify(entry as InternalEntry);
          this.evictIfNeeded();
        }
        throw err;
      },
    );

    entry.inFlight = promise;
    this.commitAndNotify(entry as InternalEntry);
    return promise;
  }

  private invalidateEntry(entry: InternalEntry<unknown>): void {
    entry.inFlightSeq += 1;
    if (entry.inFlightController) {
      entry.inFlightController.abort();
      entry.inFlight = null;
      entry.inFlightController = null;
    }
    entry.stale = true;
    entry.invalidationVersion += 1;
    this.commitAndNotify(entry);
  }

  invalidate(prefix: QueryKey): void {
    const serializedPrefix = serializeQueryKey(prefix);
    const matched: InternalEntry[] = [];
    for (const [entryKey, entry] of this.entries) {
      if (matchesPrefix(entryKey, serializedPrefix)) {
        matched.push(entry);
      }
    }
    for (const entry of matched) {
      this.invalidateEntry(entry);
    }
  }

  invalidateMany(prefixes: readonly QueryKey[]): void {
    if (prefixes.length === 0) {
      return;
    }
    const serialized = prefixes.map(serializeQueryKey);
    const matched: InternalEntry[] = [];
    for (const [entryKey, entry] of this.entries) {
      if (serialized.some((p) => matchesPrefix(entryKey, p))) {
        matched.push(entry);
      }
    }
    for (const entry of matched) {
      this.invalidateEntry(entry);
    }
  }

  invalidateExact(key: QueryKey): void {
    const entry = this.entries.get(serializeQueryKey(key));
    if (!entry) {
      return;
    }
    this.invalidateEntry(entry);
  }

  subscribe(key: QueryKey, listener: () => void): () => void {
    const serialized = serializeQueryKey(key);
    const entry = this.getOrCreateEntry(serialized);
    entry.listeners.add(listener);
    return () => {
      entry.listeners.delete(listener);
      if (entry.listeners.size === 0) {
        if (entry.inFlightController) {
          entry.inFlightSeq += 1;
          entry.inFlightController.abort();
          entry.inFlight = null;
          entry.inFlightController = null;
          entry.snapshot = buildSnapshot(entry);
        }
        this.evictIfNeeded();
      }
    };
  }

  clear(): void {
    this.clearGen += 1;
    const entriesToNotify: InternalEntry[] = [];
    for (const [key, entry] of this.entries) {
      entry.inFlightSeq += 1;
      entry.inFlightController?.abort();
      entry.inFlight = null;
      entry.inFlightController = null;
      entry.data = undefined;
      entry.hasData = false;
      entry.error = null;
      entry.updatedAt = 0;
      entry.stale = false;
      if (entry.listeners.size > 0) {
        entry.invalidationVersion += 1;
        entriesToNotify.push(entry);
      } else {
        this.entries.delete(key);
      }
    }
    for (const entry of entriesToNotify) {
      this.commitAndNotify(entry);
    }
  }
}

export type RealtimeInvalidationTarget<TEvent extends RealtimeEventEnvelope> =
  | readonly QueryKey[]
  | ((event: TEvent) => readonly QueryKey[] | null | undefined);

export interface BindRealtimeInvalidationOptions<TEvent extends RealtimeEventEnvelope> {
  debounceMs?: number;
  shouldInvalidate?: (event: TEvent) => boolean;
}

/**
 * Bridges a SharedRealtimeClient SSE stream directly into QueryCache invalidation,
 * coalescing rapid event bursts within a debounce window.
 */
export function bindRealtimeInvalidation<TEvent extends RealtimeEventEnvelope>(
  cache: QueryCache,
  events: Pick<SharedRealtimeClient<TEvent>, 'addListener'>,
  topicMap: Partial<Record<TEvent['type'], RealtimeInvalidationTarget<TEvent>>>,
  opts: BindRealtimeInvalidationOptions<TEvent> = {},
): () => void {
  const debounceMs = Math.max(0, opts.debounceMs ?? 300);
  const pendingKeys = new Map<string, QueryKey>();
  let timer: ReturnType<typeof setTimeout> | null = null;

  const flush = () => {
    timer = null;
    if (pendingKeys.size === 0) {
      return;
    }
    const keys = Array.from(pendingKeys.values());
    pendingKeys.clear();
    cache.invalidateMany(keys);
  };

  const unsubscribe = events.addListener((event) => {
    if (opts.shouldInvalidate && !opts.shouldInvalidate(event)) {
      return;
    }
    const target = topicMap[event.type as TEvent['type']] as
      | RealtimeInvalidationTarget<TEvent>
      | undefined;
    if (!target) {
      return;
    }
    const keys = typeof target === 'function' ? target(event) : target;
    if (!keys || keys.length === 0) {
      return;
    }
    for (const key of keys) {
      pendingKeys.set(serializeQueryKey(key), key);
    }
    if (debounceMs === 0) {
      flush();
      return;
    }
    if (timer === null) {
      timer = setTimeout(flush, debounceMs);
    }
  });

  return () => {
    unsubscribe();
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
    pendingKeys.clear();
  };
}

// --- React Context & Hooks ---

const defaultQueryCache = new QueryCache();
const QueryCacheContext = createContext<QueryCache>(defaultQueryCache);

export interface QueryCacheProviderProps {
  cache: QueryCache;
  children: ReactNode;
}

export function QueryCacheProvider({ cache, children }: QueryCacheProviderProps) {
  return createElement(QueryCacheContext.Provider, { value: cache }, children);
}

export function useQueryCache(): QueryCache {
  return useContext(QueryCacheContext);
}

export interface UseQueryOptions<T> {
  enabled?: boolean;
  staleTimeMs?: number;
  pollIntervalMs?: number;
  keepPreviousData?: boolean;
  onSuccess?: (data: T) => void;
  onError?: (err: Error) => void;
}

export interface UseQueryResult<T> {
  readonly data: T | undefined;
  readonly error: Error | null;
  readonly isLoading: boolean;
  readonly isFetching: boolean;
  readonly isRefreshing: boolean;
  readonly isPreviousData: boolean;
  readonly updatedAt: number;
  readonly refetch: (opts?: { silent?: boolean }) => Promise<T | undefined>;
}

export interface QueryEffectTracker {
  lastKey: string | null;
  lastInvalidationVersion: number;
  lastEnabled: boolean;
}

export function resolveQueryEffectAction(
  cache: QueryCache,
  tracker: QueryEffectTracker,
  params: {
    readonly enabled: boolean;
    readonly serializedKey: string | null;
    readonly staleTimeMs: number | undefined;
    readonly invalidationVersion: number;
  },
): { readonly kind: 'none' } | { readonly kind: 'fetch'; readonly silent: boolean } {
  const { enabled, serializedKey, staleTimeMs, invalidationVersion } = params;
  if (!enabled || serializedKey === null) {
    tracker.lastKey = serializedKey;
    tracker.lastInvalidationVersion = invalidationVersion;
    tracker.lastEnabled = false;
    return { kind: 'none' };
  }

  const keyChanged = tracker.lastKey !== serializedKey;
  const enabledJustTurnedOn = !tracker.lastEnabled;
  const invalidated =
    !keyChanged && !enabledJustTurnedOn && invalidationVersion !== tracker.lastInvalidationVersion;

  tracker.lastKey = serializedKey;
  tracker.lastInvalidationVersion = invalidationVersion;
  tracker.lastEnabled = true;

  if (invalidated) {
    return { kind: 'fetch', silent: true };
  }
  if (!cache.isFresh(serializedKey, staleTimeMs)) {
    return { kind: 'fetch', silent: cache.getSnapshot(serializedKey).hasData };
  }
  return { kind: 'none' };
}

export interface PreviousQueryDataTracker<T> {
  cache: QueryCache;
  clearGeneration: number;
  data: T | undefined;
  updatedAt: number;
}

export function syncPreviousQueryData<T>(
  tracker: PreviousQueryDataTracker<T>,
  cache: QueryCache,
  snapshot: QuerySnapshot<T>,
): { readonly data: T | undefined; readonly updatedAt: number } {
  if (tracker.cache !== cache || tracker.clearGeneration !== cache.clearGeneration) {
    tracker.cache = cache;
    tracker.clearGeneration = cache.clearGeneration;
    tracker.data = undefined;
    tracker.updatedAt = 0;
  }
  if (snapshot.hasData) {
    tracker.data = snapshot.data;
    tracker.updatedAt = snapshot.updatedAt;
  }
  return { data: tracker.data, updatedAt: tracker.updatedAt };
}

export interface GuardedQueryFetchHooks<T> {
  readonly isMounted: () => boolean;
  readonly isEnabled: () => boolean;
  readonly getActiveKey: () => string | null;
  readonly nextFetchSeq: () => number;
  readonly getFetchSeq: () => number;
  readonly getOnSuccess: () => ((data: T) => void) | undefined;
  readonly getOnError: () => ((err: Error) => void) | undefined;
}

/**
 * Executes a `QueryCache.fetch` and invokes `onSuccess`/`onError` ONLY if the
 * caller is still mounted, enabled, on the same serialized key, on the same
 * cache clear generation, and not superseded by a newer `setQueryData`,
 * `invalidate`, or fetch sequence.
 */
export async function runGuardedQueryFetch<T>(
  cache: QueryCache,
  serializedKey: string,
  fetcher: (signal: AbortSignal) => Promise<T>,
  fetchOpts: FetchQueryOptions,
  hooks: GuardedQueryFetchHooks<T>,
): Promise<T | undefined> {
  const myFetchSeq = hooks.nextFetchSeq();
  const startGen = cache.getClearGeneration();
  const fetchPromise = cache.fetch<T>(serializedKey, fetcher, fetchOpts);
  const entrySeq = cache.getEntrySeq(serializedKey);

  const isStillCurrent = (): boolean =>
    hooks.isMounted() &&
    hooks.isEnabled() &&
    hooks.getActiveKey() === serializedKey &&
    hooks.getFetchSeq() === myFetchSeq &&
    cache.getClearGeneration() === startGen &&
    cache.getEntrySeq(serializedKey) === entrySeq;

  try {
    const result = await fetchPromise;
    if (!isStillCurrent()) {
      return undefined;
    }
    hooks.getOnSuccess()?.(result);
    return result;
  } catch (err: unknown) {
    if (isStillCurrent() && !isAbortError(err)) {
      hooks.getOnError()?.(toError(err));
    }
    return undefined;
  }
}

export function useQuery<T>(
  key: QueryKey | null,
  fetcher: (signal: AbortSignal) => Promise<T>,
  opts: UseQueryOptions<T> = {},
): UseQueryResult<T> {
  const cache = useQueryCache();
  const enabled = opts.enabled !== false && key !== null;
  const serializedKey = key !== null ? serializeQueryKey(key) : null;

  const fetcherRef = useRef(fetcher);
  fetcherRef.current = fetcher;
  const onSuccessRef = useRef(opts.onSuccess);
  onSuccessRef.current = opts.onSuccess;
  const onErrorRef = useRef(opts.onError);
  onErrorRef.current = opts.onError;
  const activeKeyRef = useRef<string | null>(serializedKey);
  activeKeyRef.current = serializedKey;
  const enabledRef = useRef<boolean>(enabled);
  enabledRef.current = enabled;
  const fetchSeqRef = useRef(0);
  const manualRefreshCountRef = useRef(0);
  const mountedRef = useRef(true);
  const previousDataRef = useRef<PreviousQueryDataTracker<T>>({
    cache,
    clearGeneration: cache.clearGeneration,
    data: undefined,
    updatedAt: 0,
  });
  const effectTrackerRef = useRef<QueryEffectTracker>({
    lastKey: serializedKey,
    lastInvalidationVersion:
      serializedKey !== null ? cache.getSnapshot<T>(serializedKey).invalidationVersion : 0,
    lastEnabled: false,
  });

  const subscribeToKey = useCallback(
    (onStoreChange: () => void) => {
      if (!enabled || serializedKey === null) {
        return () => undefined;
      }
      return cache.subscribe(serializedKey, onStoreChange);
    },
    [cache, enabled, serializedKey],
  );

  const getKeySnapshot = useCallback((): QuerySnapshot<T> => {
    if (serializedKey === null) {
      return EMPTY_SNAPSHOT as QuerySnapshot<T>;
    }
    return cache.getSnapshot<T>(serializedKey);
  }, [cache, serializedKey]);

  const snapshot = useSyncExternalStore(subscribeToKey, getKeySnapshot, getKeySnapshot);
  const [manualRefreshing, setManualRefreshing] = useState(false);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const previous = syncPreviousQueryData(previousDataRef.current, cache, snapshot);

  const runFetch = useCallback(
    async (fetchOpts: { force?: boolean; silent?: boolean } = {}): Promise<T | undefined> => {
      if (!enabled || serializedKey === null) {
        return undefined;
      }
      const hadData = cache.getSnapshot<T>(serializedKey).hasData;
      const showManualRefresh = !fetchOpts.silent && hadData && Boolean(fetchOpts.force);
      if (showManualRefresh && mountedRef.current) {
        manualRefreshCountRef.current += 1;
        setManualRefreshing(true);
      }
      try {
        return await runGuardedQueryFetch<T>(
          cache,
          serializedKey,
          (signal) => fetcherRef.current(signal),
          {
            staleTimeMs: opts.staleTimeMs,
            force: fetchOpts.force,
          },
          {
            isMounted: () => mountedRef.current,
            isEnabled: () => enabledRef.current,
            getActiveKey: () => activeKeyRef.current,
            nextFetchSeq: () => ++fetchSeqRef.current,
            getFetchSeq: () => fetchSeqRef.current,
            getOnSuccess: () => onSuccessRef.current,
            getOnError: () => onErrorRef.current,
          },
        );
      } finally {
        if (showManualRefresh) {
          manualRefreshCountRef.current = Math.max(0, manualRefreshCountRef.current - 1);
          if (manualRefreshCountRef.current === 0 && mountedRef.current) {
            setManualRefreshing(false);
          }
        }
      }
    },
    [cache, enabled, serializedKey, opts.staleTimeMs],
  );

  // Trigger initial fetch when stale, and refetch on key changes, enabled flips,
  // or SSE/manual invalidationVersion bumps. Intentionally excludes `snapshot.hasData`
  // so completing a `staleTimeMs: 0` fetch never fires a duplicate second request.
  useEffect(() => {
    const action = resolveQueryEffectAction(cache, effectTrackerRef.current, {
      enabled,
      serializedKey,
      staleTimeMs: opts.staleTimeMs,
      invalidationVersion: snapshot.invalidationVersion,
    });
    if (action.kind === 'fetch') {
      // invalidateEntry() already marked the entry stale and aborted any pre-invalidation
      // in-flight request, so force:false starts exactly one fresh request and lets
      // sibling subscribers on the same key deduplicate onto it.
      void runFetch({ force: false, silent: action.silent });
    }
  }, [
    cache,
    enabled,
    serializedKey,
    opts.staleTimeMs,
    snapshot.invalidationVersion,
    runFetch,
  ]);

  useEffect(() => {
    const intervalMs = opts.pollIntervalMs;
    if (!enabled || serializedKey === null || !intervalMs || intervalMs <= 0) {
      return undefined;
    }
    const timer = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) {
        return;
      }
      void runFetch({ force: true, silent: true });
    }, intervalMs);
    return () => clearInterval(timer);
  }, [enabled, serializedKey, opts.pollIntervalMs, runFetch]);

  const refetch = useCallback(
    (refetchOpts?: { silent?: boolean }) =>
      runFetch({ force: true, silent: refetchOpts?.silent ?? false }),
    [runFetch],
  );

  const isPreviousData =
    !snapshot.hasData && Boolean(opts.keepPreviousData) && previous.data !== undefined;
  const resolvedData = snapshot.hasData ? snapshot.data : isPreviousData ? previous.data : undefined;
  const resolvedUpdatedAt =
    snapshot.hasData ? snapshot.updatedAt : isPreviousData ? previous.updatedAt : 0;
  const hasVisibleData = snapshot.hasData || isPreviousData;

  return {
    data: resolvedData,
    error: snapshot.error,
    isLoading: enabled && !hasVisibleData && (snapshot.isFetching || snapshot.error === null),
    isFetching: enabled && snapshot.isFetching,
    isRefreshing: enabled && manualRefreshing,
    isPreviousData,
    updatedAt: resolvedUpdatedAt,
    refetch,
  };
}
