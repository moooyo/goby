// Zero-dependency keyed in-memory resource cache, React hooks, and SSE invalidation bridge.

import {
  createContext,
  createElement,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import type { RealtimeEventEnvelope, SharedRealtimeClient } from './realtimeEvents.ts';

export type QueryKeyPart = string | number | boolean | null | undefined;
export type QueryKey = string | readonly QueryKeyPart[];

const KEY_SEP = '\x1f';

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
  invalidationVersion: number;
  inFlight: Promise<T> | null;
  inFlightController: AbortController | null;
  inFlightSeq: number;
  listeners: Set<() => void>;
}

export interface QueryCacheOptions {
  defaultStaleTimeMs?: number;
  now?: () => number;
}

export interface FetchQueryOptions {
  staleTimeMs?: number;
  force?: boolean;
}

export class QueryCache {
  private readonly entries = new Map<string, InternalEntry>();
  private readonly defaultStaleTimeMs: number;
  private readonly now: () => number;

  constructor(opts: QueryCacheOptions = {}) {
    this.defaultStaleTimeMs = Math.max(0, opts.defaultStaleTimeMs ?? 0);
    this.now = opts.now ?? Date.now;
  }

  private getOrCreateEntry<T>(serializedKey: string): InternalEntry<T> {
    let entry = this.entries.get(serializedKey) as InternalEntry<T> | undefined;
    if (!entry) {
      entry = {
        data: undefined,
        hasData: false,
        error: null,
        updatedAt: 0,
        invalidationVersion: 0,
        inFlight: null,
        inFlightController: null,
        inFlightSeq: 0,
        listeners: new Set(),
      };
      this.entries.set(serializedKey, entry as InternalEntry);
    }
    return entry;
  }

  private notify(entry: InternalEntry): void {
    for (const listener of entry.listeners) {
      listener();
    }
  }

  getSnapshot<T>(key: QueryKey): QuerySnapshot<T> {
    const entry = this.entries.get(serializeQueryKey(key)) as InternalEntry<T> | undefined;
    if (!entry) {
      return {
        data: undefined,
        hasData: false,
        error: null,
        updatedAt: 0,
        invalidationVersion: 0,
        isFetching: false,
      };
    }
    return {
      data: entry.data,
      hasData: entry.hasData,
      error: entry.error,
      updatedAt: entry.updatedAt,
      invalidationVersion: entry.invalidationVersion,
      isFetching: entry.inFlight !== null,
    };
  }

  getQueryData<T>(key: QueryKey): T | undefined {
    const entry = this.entries.get(serializeQueryKey(key)) as InternalEntry<T> | undefined;
    return entry?.hasData ? entry.data : undefined;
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
    entry.data = next as T;
    entry.hasData = true;
    entry.error = null;
    entry.updatedAt = this.now();
    this.notify(entry as InternalEntry);
  }

  isFresh(key: QueryKey, staleTimeMs?: number): boolean {
    const entry = this.entries.get(serializeQueryKey(key));
    if (!entry || !entry.hasData || entry.updatedAt <= 0) {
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

    if (!opts.force && entry.hasData && entry.updatedAt > 0 && staleTimeMs > 0) {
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
          if (entry.inFlightSeq === seq && this.entries.get(serialized) === entry) {
            entry.data = data;
            entry.hasData = true;
            entry.error = null;
            entry.updatedAt = this.now();
            entry.inFlight = null;
            entry.inFlightController = null;
            this.notify(entry as InternalEntry);
          }
          return data;
        },
        (err: unknown) => {
          if (entry.inFlightSeq === seq && this.entries.get(serialized) === entry) {
            entry.inFlight = null;
            entry.inFlightController = null;
            if (!controller.signal.aborted && !isAbortError(err)) {
              entry.error = toError(err);
            }
            this.notify(entry as InternalEntry);
          }
          throw err;
        },
      );

    entry.inFlight = promise;
    this.notify(entry as InternalEntry);
    return promise;
  }

  private invalidateEntry(entry: InternalEntry<unknown>): void {
    if (entry.inFlightController) {
      entry.inFlightSeq += 1;
      entry.inFlightController.abort();
      entry.inFlight = null;
      entry.inFlightController = null;
    }
    entry.updatedAt = 0;
    entry.invalidationVersion += 1;
    this.notify(entry);
  }

  invalidate(prefix: QueryKey): void {
    const serializedPrefix = serializeQueryKey(prefix);
    for (const [entryKey, entry] of this.entries) {
      if (matchesPrefix(entryKey, serializedPrefix)) {
        this.invalidateEntry(entry);
      }
    }
  }

  invalidateMany(prefixes: readonly QueryKey[]): void {
    if (prefixes.length === 0) {
      return;
    }
    const serialized = prefixes.map(serializeQueryKey);
    for (const [entryKey, entry] of this.entries) {
      if (serialized.some((p) => matchesPrefix(entryKey, p))) {
        this.invalidateEntry(entry);
      }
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
      if (entry.listeners.size === 0 && entry.inFlightController) {
        entry.inFlightSeq += 1;
        entry.inFlightController.abort();
        entry.inFlight = null;
        entry.inFlightController = null;
      }
    };
  }

  clear(): void {
    const previousEntries = Array.from(this.entries.values());
    this.entries.clear();
    for (const entry of previousEntries) {
      entry.inFlightSeq += 1;
      entry.inFlightController?.abort();
      entry.inFlight = null;
      entry.inFlightController = null;
      this.notify(entry);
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
  readonly updatedAt: number;
  readonly refetch: (opts?: { silent?: boolean }) => Promise<T | undefined>;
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
  const mountedRef = useRef(true);
  const previousDataRef = useRef<T | undefined>(undefined);
  const lastInvalidationRef = useRef<number>(
    serializedKey !== null ? cache.getSnapshot<T>(serializedKey).invalidationVersion : 0,
  );

  const [snapshot, setSnapshot] = useState<QuerySnapshot<T>>(() =>
    serializedKey !== null
      ? cache.getSnapshot<T>(serializedKey)
      : {
          data: undefined,
          hasData: false,
          error: null,
          updatedAt: 0,
          invalidationVersion: 0,
          isFetching: false,
        },
  );
  const [manualRefreshing, setManualRefreshing] = useState(false);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  if (snapshot.hasData) {
    previousDataRef.current = snapshot.data;
  }

  const runFetch = useCallback(
    async (fetchOpts: { force?: boolean; silent?: boolean } = {}): Promise<T | undefined> => {
      if (!enabled || serializedKey === null) {
        return undefined;
      }
      const hadData = cache.getSnapshot<T>(serializedKey).hasData;
      const showManualRefresh = !fetchOpts.silent && hadData && Boolean(fetchOpts.force);
      if (showManualRefresh && mountedRef.current) {
        setManualRefreshing(true);
      }
      try {
        const result = await cache.fetch<T>(serializedKey, (signal) => fetcherRef.current(signal), {
          staleTimeMs: opts.staleTimeMs,
          force: fetchOpts.force,
        });
        if (mountedRef.current) {
          onSuccessRef.current?.(result);
        }
        return result;
      } catch (err: unknown) {
        if (mountedRef.current && !isAbortError(err)) {
          onErrorRef.current?.(toError(err));
        }
        return undefined;
      } finally {
        if (showManualRefresh && mountedRef.current) {
          setManualRefreshing(false);
        }
      }
    },
    [cache, enabled, serializedKey, opts.staleTimeMs],
  );

  useEffect(() => {
    if (!enabled || serializedKey === null) {
      setSnapshot(
        serializedKey !== null
          ? cache.getSnapshot<T>(serializedKey)
          : {
              data: undefined,
              hasData: false,
              error: null,
              updatedAt: 0,
              invalidationVersion: 0,
              isFetching: false,
            },
      );
      return undefined;
    }

    const initial = cache.getSnapshot<T>(serializedKey);
    lastInvalidationRef.current = initial.invalidationVersion;
    setSnapshot(initial);

    const unsubscribe = cache.subscribe(serializedKey, () => {
      if (!mountedRef.current) {
        return;
      }
      const next = cache.getSnapshot<T>(serializedKey);
      setSnapshot(next);
      if (next.invalidationVersion !== lastInvalidationRef.current) {
        lastInvalidationRef.current = next.invalidationVersion;
        // invalidateEntry() already cleared updatedAt and aborted any pre-invalidation
        // in-flight request, so force:false starts exactly one fresh request and lets
        // sibling subscribers on the same key deduplicate onto it.
        void runFetch({ force: false, silent: true });
      }
    });

    if (!cache.isFresh(serializedKey, opts.staleTimeMs)) {
      void runFetch({ force: false, silent: initial.hasData });
    }

    return unsubscribe;
  }, [cache, enabled, serializedKey, opts.staleTimeMs, runFetch]);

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

  const resolvedData =
    snapshot.hasData
      ? snapshot.data
      : opts.keepPreviousData
        ? previousDataRef.current
        : undefined;
  const hasVisibleData = snapshot.hasData || (Boolean(opts.keepPreviousData) && previousDataRef.current !== undefined);

  return {
    data: resolvedData,
    error: snapshot.error,
    isLoading: enabled && !hasVisibleData && (snapshot.isFetching || snapshot.error === null),
    isFetching: enabled && snapshot.isFetching,
    isRefreshing: enabled && manualRefreshing,
    updatedAt: snapshot.updatedAt,
    refetch,
  };
}

export interface UseMutationOptions<TResult> {
  invalidateKeys?: readonly QueryKey[];
  onSuccess?: (result: TResult) => void;
  onError?: (err: Error) => void;
}

export interface UseMutationResult<TArgs extends unknown[], TResult> {
  readonly mutate: (...args: TArgs) => Promise<TResult>;
  readonly isPending: boolean;
  readonly error: Error | null;
  readonly reset: () => void;
}

export function useMutation<TArgs extends unknown[], TResult>(
  fn: (...args: TArgs) => Promise<TResult>,
  opts: UseMutationOptions<TResult> = {},
): UseMutationResult<TArgs, TResult> {
  const cache = useQueryCache();
  const fnRef = useRef(fn);
  fnRef.current = fn;
  const optsRef = useRef(opts);
  optsRef.current = opts;
  const mountedRef = useRef(true);
  const [isPending, setIsPending] = useState(false);
  const [error, setError] = useState<Error | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const reset = useCallback(() => {
    setError(null);
  }, []);

  const mutate = useCallback(
    async (...args: TArgs): Promise<TResult> => {
      if (mountedRef.current) {
        setIsPending(true);
        setError(null);
      }
      try {
        const result = await fnRef.current(...args);
        const keys = optsRef.current.invalidateKeys;
        if (keys && keys.length > 0) {
          cache.invalidateMany(keys);
        }
        if (mountedRef.current) {
          optsRef.current.onSuccess?.(result);
        }
        return result;
      } catch (err: unknown) {
        const normalized = toError(err);
        if (mountedRef.current) {
          setError(normalized);
          optsRef.current.onError?.(normalized);
        }
        throw err;
      } finally {
        if (mountedRef.current) {
          setIsPending(false);
        }
      }
    },
    [cache],
  );

  return { mutate, isPending, error, reset };
}
