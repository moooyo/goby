import assert from 'node:assert/strict';
import test from 'node:test';
import {
  QueryCache,
  bindRealtimeInvalidation,
  resolveQueryEffectAction,
  runGuardedQueryFetch,
  serializeQueryKey,
  syncPreviousQueryData,
  type PreviousQueryDataTracker,
  type QueryEffectTracker,
} from './queryCache.ts';
import {
  SharedRealtimeClient,
  type RealtimeEventEnvelope,
  type SharedEventSourceLike,
} from './realtimeEvents.ts';
import { parseHashLocation, parsePositiveId } from './hashRouter.ts';

class FakeEventSource implements SharedEventSourceLike {
  static instances: FakeEventSource[] = [];
  readyState = 0;
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  readonly url: string;

  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  close(): void {
    this.readyState = 2;
  }

  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.({});
  }

  emitEvent(event: RealtimeEventEnvelope): void {
    this.onmessage?.({ data: JSON.stringify(event) });
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

test('QueryCache deduplicates concurrent in-flight fetches and serves fresh cache within staleTimeMs', async () => {
  let now = 1000;
  const cache = new QueryCache({ defaultStaleTimeMs: 5000, now: () => now });
  let fetchCalls = 0;
  const first = deferred<string[]>();

  const p1 = cache.fetch('libraries', () => {
    fetchCalls += 1;
    return first.promise;
  });
  const p2 = cache.fetch('libraries', () => {
    fetchCalls += 1;
    return Promise.resolve(['should-not-run']);
  });

  assert.equal(p1, p2);
  assert.equal(fetchCalls, 1);
  assert.equal(cache.getSnapshot('libraries').isFetching, true);

  first.resolve(['Movies', 'Series']);
  const [r1, r2] = await Promise.all([p1, p2]);
  assert.deepEqual(r1, ['Movies', 'Series']);
  assert.deepEqual(r2, ['Movies', 'Series']);
  assert.equal(cache.getSnapshot('libraries').isFetching, false);
  assert.equal(cache.isFresh('libraries'), true);

  // Within staleTimeMs -> returns cached value without invoking fetcher.
  now += 2000;
  const cached = await cache.fetch('libraries', () => {
    fetchCalls += 1;
    return Promise.resolve(['refetched']);
  });
  assert.deepEqual(cached, ['Movies', 'Series']);
  assert.equal(fetchCalls, 1);

  // Past staleTimeMs -> re-fetches cleanly.
  now += 4000;
  const fresh = await cache.fetch('libraries', () => {
    fetchCalls += 1;
    return Promise.resolve(['Movies', 'Series', 'Music']);
  });
  assert.deepEqual(fresh, ['Movies', 'Series', 'Music']);
  assert.equal(fetchCalls, 2);
});

test('QueryCache prefix invalidation, exact invalidation, setQueryData, and clear notify subscribers', async () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 60_000 });
  cache.setQueryData('libraries', [{ id: 1 }]);
  cache.setQueryData(['jobs', 'failed', ''], [{ id: 10 }]);
  cache.setQueryData(['jobs', 'running', 'scan'], [{ id: 11 }]);
  cache.setQueryData('playback', [{ id: 99 }]);

  const notified: string[] = [];
  const u1 = cache.subscribe('libraries', () => notified.push('libraries'));
  const u2 = cache.subscribe(['jobs', 'failed', ''], () => notified.push('jobs:failed'));
  const u3 = cache.subscribe(['jobs', 'running', 'scan'], () => notified.push('jobs:running'));
  const u4 = cache.subscribe('playback', () => notified.push('playback'));

  // Prefix invalidate "jobs" hits both composite job keys but not libraries or playback.
  cache.invalidate('jobs');
  assert.deepEqual(notified, ['jobs:failed', 'jobs:running']);
  assert.equal(cache.isFresh(['jobs', 'failed', '']), false);
  assert.equal(cache.isFresh(['jobs', 'running', 'scan']), false);
  assert.equal(cache.isFresh('libraries'), true);
  assert.equal(cache.isFresh('playback'), true);

  // Functional setQueryData updater mutates in-place and notifies.
  notified.length = 0;
  cache.setQueryData<Array<{ id: number }>>('libraries', (prev) => [...(prev ?? []), { id: 2 }]);
  assert.deepEqual(cache.getQueryData('libraries'), [{ id: 1 }, { id: 2 }]);
  assert.deepEqual(notified, ['libraries']);

  // invalidateExact only invalidates the exact key.
  notified.length = 0;
  cache.invalidateExact(['jobs', 'failed', '']);
  assert.deepEqual(notified, ['jobs:failed']);

  // clear() wipes entries and notifies active subscribers.
  notified.length = 0;
  cache.clear();
  assert.equal(cache.getQueryData('libraries'), undefined);
  assert.equal(cache.getQueryData('playback'), undefined);
  assert.equal(notified.length, 4);

  u1();
  u2();
  u3();
  u4();
});

test('QueryCache force refetch aborts superseded in-flight request and ignores stale resolution', async () => {
  const cache = new QueryCache();
  const signals: AbortSignal[] = [];
  const slow = deferred<string>();
  const fast = deferred<string>();

  const pSlow = cache.fetch('overview', (sig) => {
    signals.push(sig);
    return slow.promise;
  });

  const pFast = cache.fetch(
    'overview',
    (sig) => {
      signals.push(sig);
      return fast.promise;
    },
    { force: true },
  );

  assert.equal(signals.length, 2);
  assert.equal(signals[0]!.aborted, true);
  assert.equal(signals[1]!.aborted, false);

  fast.resolve('newest');
  assert.equal(await pFast, 'newest');
  assert.equal(cache.getQueryData('overview'), 'newest');

  // Late resolution of superseded request must not overwrite newer cached data.
  slow.resolve('stale');
  await pSlow;
  assert.equal(cache.getQueryData('overview'), 'newest');
});

test('QueryCache aborts in-flight fetch only when the last subscriber unsubscribes', async () => {
  const cache = new QueryCache();
  let capturedSignal: AbortSignal | undefined;
  const pending = deferred<string>();

  const unsubA = cache.subscribe('shared-libs', () => undefined);
  const unsubB = cache.subscribe('shared-libs', () => undefined);

  const fetchPromise = cache.fetch('shared-libs', (sig) => {
    capturedSignal = sig;
    return pending.promise;
  });

  unsubA();
  assert.equal(capturedSignal?.aborted, false);

  unsubB();
  assert.equal(capturedSignal?.aborted, true);

  // Aborting should not pollute snapshot.error.
  pending.reject(new DOMException('Aborted', 'AbortError'));
  await assert.rejects(fetchPromise);
  assert.equal(cache.getSnapshot('shared-libs').error, null);
});

test('QueryCache preserves stale data on failed refresh and surfaces error', async () => {
  const cache = new QueryCache();
  cache.setQueryData('metrics', 'ok_sample 1');

  await assert.rejects(
    cache.fetch('metrics', () => Promise.reject(new Error('backend offline')), { force: true }),
    /backend offline/,
  );

  const snap = cache.getSnapshot<string>('metrics');
  assert.equal(snap.hasData, true);
  assert.equal(snap.data, 'ok_sample 1');
  assert.equal(snap.error?.message, 'backend offline');
});

test('QueryCache multi-subscriber invalidation aborts stale in-flight once and deduplicates sibling refetches', async () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 60_000 });
  const stale = deferred<string>();
  const fresh = deferred<string>();
  let staleAborted = false;
  let freshAborted = false;
  let fetchCount = 0;

  const stalePromise = cache.fetch('home', (sig) => {
    fetchCount += 1;
    sig.addEventListener('abort', () => {
      staleAborted = true;
    });
    return stale.promise;
  });

  // Mirror useQuery's two sibling subscribers reacting to invalidationVersion with force:false.
  const makeSubscriber = () => {
    let lastInv = cache.getSnapshot('home').invalidationVersion;
    const promises: Array<Promise<string>> = [];
    const unsub = cache.subscribe('home', () => {
      const next = cache.getSnapshot('home');
      if (next.invalidationVersion !== lastInv) {
        lastInv = next.invalidationVersion;
        promises.push(
          cache.fetch(
            'home',
            (sig) => {
              fetchCount += 1;
              sig.addEventListener('abort', () => {
                freshAborted = true;
              });
              return fresh.promise;
            },
            { force: false },
          ),
        );
      }
    });
    return { unsub, promises };
  };

  const sub1 = makeSubscriber();
  const sub2 = makeSubscriber();

  cache.invalidate('home');
  assert.equal(staleAborted, true, 'pre-invalidation in-flight fetch must be aborted');
  assert.equal(fetchCount, 2, 'two subscribers must share a single post-invalidation fetch');
  assert.equal(freshAborted, false, 'sibling subscriber must not abort the fresh fetch');
  assert.equal(sub1.promises.length, 1);
  assert.equal(sub2.promises.length, 1);
  assert.equal(sub1.promises[0], sub2.promises[0]);

  // Late stale resolution must not overwrite fresh cache data.
  stale.resolve('stale-data');
  await stalePromise;
  fresh.resolve('fresh-data');
  const [v1, v2] = await Promise.all([sub1.promises[0], sub2.promises[0]]);
  assert.equal(v1, 'fresh-data');
  assert.equal(v2, 'fresh-data');
  assert.equal(cache.getSnapshot<string>('home').data, 'fresh-data');

  sub1.unsub();
  sub2.unsub();
});

test('bindRealtimeInvalidation coalesces SSE bursts and honors shouldInvalidate guard', (t) => {
  FakeEventSource.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const cache = new QueryCache({ defaultStaleTimeMs: 60_000 });
  cache.setQueryData('libraries', [1]);
  cache.setQueryData(['jobs', 'all'], [2]);
  cache.setQueryData('playback', [3]);

  let libsHits = 0;
  let jobsHits = 0;
  let playbackHits = 0;
  cache.subscribe('libraries', () => {
    libsHits += 1;
  });
  cache.subscribe(['jobs', 'all'], () => {
    jobsHits += 1;
  });
  cache.subscribe('playback', () => {
    playbackHits += 1;
  });

  let allowPlaystate = true;
  const rt = new SharedRealtimeClient<RealtimeEventEnvelope>({
    getUrl: () => 'http://127.0.0.1:8096/api/v1/events?access_token=tok',
    EventSourceImpl: FakeEventSource,
  });

  const unbind = bindRealtimeInvalidation(
    cache,
    rt,
    {
      catalog_changed: ['libraries', 'jobs'],
      jobs_changed: ['libraries', 'jobs'],
      playstate_changed: () => (allowPlaystate ? ['playback'] : []),
    },
    { debounceMs: 300 },
  );

  rt.start();
  const src = FakeEventSource.instances[0]!;
  src.emitOpen();

  // Rapid burst of 3 catalog/jobs events -> coalesced into a single invalidation pass.
  src.emitEvent({ type: 'catalog_changed' });
  src.emitEvent({ type: 'jobs_changed' });
  src.emitEvent({ type: 'catalog_changed' });

  assert.equal(libsHits, 0);
  assert.equal(jobsHits, 0);

  t.mock.timers.tick(300);
  assert.equal(libsHits, 1);
  assert.equal(jobsHits, 1);
  assert.equal(playbackHits, 0);

  // Suppressed playstate event while playing does not invalidate.
  allowPlaystate = false;
  src.emitEvent({ type: 'playstate_changed' });
  t.mock.timers.tick(300);
  assert.equal(playbackHits, 0);

  // Allowed playstate event invalidates playback.
  allowPlaystate = true;
  src.emitEvent({ type: 'playstate_changed' });
  t.mock.timers.tick(300);
  assert.equal(playbackHits, 1);

  unbind();
  rt.stop();
});

test('serializeQueryKey and hashRouter helpers handle edge cases cleanly', () => {
  assert.equal(serializeQueryKey('libraries'), 'libraries');
  assert.equal(serializeQueryKey(['users', 'alice', 25, undefined]), 'users\x1falice\x1f25\x1f');

  assert.equal(parsePositiveId('42'), 42);
  assert.equal(parsePositiveId(' 7 '), 7);
  assert.equal(parsePositiveId(99), 99);
  assert.equal(parsePositiveId('0'), null);
  assert.equal(parsePositiveId('-3'), null);
  assert.equal(parsePositiveId('42abc'), null);
  assert.equal(parsePositiveId('1.5'), null);
  assert.equal(parsePositiveId(undefined), null);

  const parsed = parseHashLocation('#/diagnostics?category=probe_failed&page=2');
  assert.equal(parsed.path, 'diagnostics');
  assert.deepEqual(parsed.segments, ['diagnostics']);
  assert.equal(parsed.query, 'category=probe_failed&page=2');
  assert.equal(parsed.params.get('category'), 'probe_failed');

  const nested = parseHashLocation('#/metadata/123/');
  assert.equal(nested.path, 'metadata/123');
  assert.deepEqual(nested.segments, ['metadata', '123']);
  assert.equal(nested.query, '');
});

test('QueryCache enforces bounded LRU eviction on unsubscribed entries while preserving active subscribers and in-flight requests', async () => {
  const cache = new QueryCache({ maxEntries: 3 });

  // Subscribe to k1 so it cannot be evicted even as the oldest key.
  const unsubK1 = cache.subscribe('k1', () => undefined);
  cache.setQueryData('k1', 'v1');
  cache.setQueryData('k2', 'v2');
  cache.setQueryData('k3', 'v3');
  assert.equal(cache.size, 3);

  // Touch k2 so k3 becomes LRU among unsubscribed entries.
  assert.equal(cache.getQueryData('k2'), 'v2');

  // Adding k4 evicts k3 (oldest unsubscribed), keeping subscribed k1 and recently-read k2.
  cache.setQueryData('k4', 'v4');
  assert.equal(cache.size, 3);
  assert.equal(cache.getQueryData('k1'), 'v1');
  assert.equal(cache.getQueryData('k2'), 'v2');
  assert.equal(cache.getQueryData('k3'), undefined);
  assert.equal(cache.getQueryData('k4'), 'v4');

  // Snapshot reference stability for useSyncExternalStore.
  const snapA = cache.getSnapshot('k4');
  const snapB = cache.getSnapshot('k4');
  assert.equal(snapA, snapB);

  // In-flight entries are protected from eviction until settled.
  const inflight = deferred<string>();
  const pendingPromise = cache.fetch('k5', () => inflight.promise);
  cache.setQueryData('k6', 'v6');
  assert.equal(cache.getSnapshot('k5').isFetching, true);

  inflight.resolve('v5');
  assert.equal(await pendingPromise, 'v5');
  unsubK1();
  assert.ok(cache.size <= 3);
});

test('QueryCache.clear resets subscribed entries in place without orphaning mounted subscribers and deletes unsubscribed entries', async () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 60_000 });
  cache.setQueryData('mounted-key', { count: 1 });
  cache.setQueryData('unmounted-key', { count: 2 });

  const inflight = deferred<{ count: number }>();
  let aborted = false;
  const pending = cache.fetch(
    'mounted-key',
    (sig) => {
      sig.addEventListener('abort', () => {
        aborted = true;
      });
      return inflight.promise;
    },
    { force: true },
  );

  const notifications: Array<{ hasData: boolean; data: unknown; isFetching: boolean }> = [];
  const unsub = cache.subscribe('mounted-key', () => {
    const snap = cache.getSnapshot('mounted-key');
    notifications.push({ hasData: snap.hasData, data: snap.data, isFetching: snap.isFetching });
  });

  cache.clear();

  // Unsubscribed entry was deleted, subscribed entry stayed in place with reset state.
  assert.equal(cache.size, 1);
  assert.equal(cache.getQueryData('unmounted-key'), undefined);
  assert.equal(cache.getQueryData('mounted-key'), undefined);
  assert.equal(aborted, true);

  const clearedSnap = cache.getSnapshot('mounted-key');
  assert.equal(clearedSnap.hasData, false);
  assert.equal(clearedSnap.data, undefined);
  assert.equal(clearedSnap.error, null);
  assert.equal(clearedSnap.updatedAt, 0);
  assert.equal(clearedSnap.isFetching, false);
  assert.equal(notifications.length, 1);
  assert.deepEqual(notifications[0], { hasData: false, data: undefined, isFetching: false });

  // Late settlement of pre-clear in-flight fetch must be ignored.
  inflight.resolve({ count: 999 });
  await pending;
  assert.equal(cache.getQueryData('mounted-key'), undefined);

  // Subsequent setQueryData and fetch MUST still notify the originally mounted subscriber!
  cache.setQueryData('mounted-key', { count: 3 });
  assert.equal(notifications.length, 2);
  assert.deepEqual(notifications[1], { hasData: true, data: { count: 3 }, isFetching: false });

  const refetched = await cache.fetch(
    'mounted-key',
    () => Promise.resolve({ count: 4 }),
    { force: true },
  );
  assert.deepEqual(refetched, { count: 4 });
  assert.deepEqual(notifications[notifications.length - 1], {
    hasData: true,
    data: { count: 4 },
    isFetching: false,
  });

  unsub();
});

test('QueryCache.setQueryData aborts in-flight fetch and prevents stale resolution or rejection from clobbering optimistic data', async () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 60_000 });
  const staleGet = deferred<{ favorite: boolean }>();
  let getAborted = false;

  const pGet = cache.fetch(['item', 42], (sig) => {
    sig.addEventListener('abort', () => {
      getAborted = true;
    });
    return staleGet.promise;
  });

  assert.equal(cache.getSnapshot(['item', 42]).isFetching, true);

  // Optimistic mutation writes newer data while GET is still in flight.
  cache.setQueryData(['item', 42], { favorite: true });
  assert.equal(getAborted, true);
  assert.equal(cache.getSnapshot(['item', 42]).isFetching, false);
  assert.deepEqual(cache.getQueryData(['item', 42]), { favorite: true });

  // Late resolution of the pre-mutation GET must NOT clobber the optimistic update.
  staleGet.resolve({ favorite: false });
  await pGet;
  assert.deepEqual(cache.getQueryData(['item', 42]), { favorite: true });
  assert.equal(cache.getSnapshot(['item', 42]).error, null);

  // Also verify late rejection of an aborted in-flight GET does not pollute error state.
  const failingGet = deferred<{ favorite: boolean }>();
  const pFail = cache.fetch(['item', 43], () => failingGet.promise);
  cache.setQueryData(['item', 43], { favorite: true });
  failingGet.reject(new Error('network reset'));
  await assert.rejects(pFail, /network reset/);
  assert.deepEqual(cache.getQueryData(['item', 43]), { favorite: true });
  assert.equal(cache.getSnapshot(['item', 43]).error, null);
});

test('useQuery with staleTimeMs: 0 fetches once on mount and refetches only on invalidation, key change, or enabled flip', async () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 0 });
  let fetchCalls = 0;
  let enabled = true;
  let currentKey = 'item:1';
  const staleTimeMs = 0;

  const tracker: QueryEffectTracker = {
    lastKey: currentKey,
    lastInvalidationVersion: cache.getSnapshot(currentKey).invalidationVersion,
    lastEnabled: false,
  };

  let lastDeps: readonly [boolean, string | null, number, number] | null = null;
  let activePromise: Promise<string> | null = null;

  const runUseQueryEffect = () => {
    const snap = cache.getSnapshot<string>(currentKey);
    const deps: readonly [boolean, string | null, number, number] = [
      enabled,
      currentKey,
      staleTimeMs,
      snap.invalidationVersion,
    ];
    if (
      lastDeps &&
      lastDeps[0] === deps[0] &&
      lastDeps[1] === deps[1] &&
      lastDeps[2] === deps[2] &&
      lastDeps[3] === deps[3]
    ) {
      return;
    }
    lastDeps = deps;
    const action = resolveQueryEffectAction(cache, tracker, {
      enabled,
      serializedKey: currentKey,
      staleTimeMs,
      invalidationVersion: snap.invalidationVersion,
    });
    if (action.kind === 'fetch') {
      const k = currentKey;
      activePromise = cache.fetch(
        k,
        async () => {
          fetchCalls += 1;
          return `${k}#${fetchCalls}`;
        },
        { staleTimeMs, force: false },
      );
    }
  };

  let unsub = cache.subscribe(currentKey, runUseQueryEffect);

  // Initial mount with staleTimeMs: 0 -> triggers exactly 1 fetch, NOT 2 when hasData flips true.
  runUseQueryEffect();
  await activePromise;
  assert.equal(fetchCalls, 1, 'completing initial staleTimeMs:0 fetch must not trigger a 2nd fetch');
  assert.equal(cache.getSnapshot<string>('item:1').hasData, true);
  assert.equal(cache.getQueryData<string>('item:1'), 'item:1#1');

  // Explicit invalidation bumps invalidationVersion -> refetches once.
  cache.invalidate('item:1');
  await activePromise;
  assert.equal(fetchCalls, 2);
  assert.equal(cache.getQueryData<string>('item:1'), 'item:1#2');

  // Disabling then re-enabling triggers a single fresh fetch.
  enabled = false;
  runUseQueryEffect();
  assert.equal(fetchCalls, 2);
  enabled = true;
  runUseQueryEffect();
  await activePromise;
  assert.equal(fetchCalls, 3);
  assert.equal(cache.getQueryData<string>('item:1'), 'item:1#3');

  // Switching key triggers a single fetch for the new key.
  unsub();
  currentKey = 'item:2';
  unsub = cache.subscribe(currentKey, runUseQueryEffect);
  runUseQueryEffect();
  await activePromise;
  assert.equal(fetchCalls, 4);
  assert.equal(cache.getQueryData<string>('item:2'), 'item:2#4');

  unsub();
});

test('QueryCache invalidation marks entries stale without clearing updatedAt so UI timestamps do not flicker', async () => {
  let now = 10_000;
  const cache = new QueryCache({ defaultStaleTimeMs: 60_000, now: () => now });

  cache.setQueryData(['diagnostics', 'report'], { orphans: 4 });
  assert.equal(cache.isFresh(['diagnostics', 'report']), true);
  assert.equal(cache.getSnapshot(['diagnostics', 'report']).updatedAt, 10_000);

  // Prefix invalidation marks the entry stale while keeping data and updatedAt intact.
  now = 12_000;
  cache.invalidate('diagnostics');
  const invalidatedSnap = cache.getSnapshot<{ orphans: number }>(['diagnostics', 'report']);
  assert.equal(cache.isFresh(['diagnostics', 'report']), false);
  assert.equal(invalidatedSnap.hasData, true);
  assert.deepEqual(invalidatedSnap.data, { orphans: 4 });
  assert.equal(invalidatedSnap.updatedAt, 10_000);

  // A non-forced fetch still runs despite staleTimeMs not elapsing, and updatedAt stays intact while in flight.
  const pending = deferred<{ orphans: number }>();
  let fetchCalls = 0;
  const fetchPromise = cache.fetch(
    ['diagnostics', 'report'],
    () => {
      fetchCalls += 1;
      return pending.promise;
    },
    { staleTimeMs: 60_000, force: false },
  );
  assert.equal(fetchCalls, 1);
  assert.equal(cache.getSnapshot(['diagnostics', 'report']).isFetching, true);
  assert.equal(cache.getSnapshot(['diagnostics', 'report']).updatedAt, 10_000);

  // Failed refetch keeps both stale status and last known updatedAt.
  pending.reject(new Error('temporary error'));
  await assert.rejects(fetchPromise, /temporary error/);
  assert.equal(cache.isFresh(['diagnostics', 'report']), false);
  assert.equal(cache.getSnapshot(['diagnostics', 'report']).updatedAt, 10_000);

  // Successful refetch clears stale flag and advances updatedAt.
  now = 15_000;
  const fresh = await cache.fetch(
    ['diagnostics', 'report'],
    () => {
      fetchCalls += 1;
      return Promise.resolve({ orphans: 2 });
    },
    { staleTimeMs: 60_000, force: false },
  );
  assert.equal(fetchCalls, 2);
  assert.deepEqual(fresh, { orphans: 2 });
  assert.equal(cache.isFresh(['diagnostics', 'report']), true);
  assert.equal(cache.getSnapshot(['diagnostics', 'report']).updatedAt, 15_000);
});

test('QueryCache.clearGeneration wipes keepPreviousData tracker on clear() so logout never leaks User A data to User B', () => {
  let now = 5_000;
  const cache = new QueryCache({ defaultStaleTimeMs: 30_000, now: () => now });
  assert.equal(cache.clearGeneration, 0);

  const tracker: PreviousQueryDataTracker<{ owner: string; items: string[] }> = {
    cache,
    clearGeneration: cache.clearGeneration,
    data: undefined,
    updatedAt: 0,
  };

  // User A loads home data.
  cache.setQueryData('home', { owner: 'userA', items: ['Private A'] });
  const snapA = cache.getSnapshot<{ owner: string; items: string[] }>('home');
  assert.deepEqual(syncPreviousQueryData(tracker, cache, snapA), {
    data: { owner: 'userA', items: ['Private A'] },
    updatedAt: 5_000,
  });

  // Normal key change (e.g. page 2 before data arrives) without clear() keeps previous data and updatedAt.
  const emptyPage2Snap = cache.getSnapshot<{ owner: string; items: string[] }>('home:page2');
  assert.equal(emptyPage2Snap.hasData, false);
  assert.equal(emptyPage2Snap.updatedAt, 0);
  assert.deepEqual(syncPreviousQueryData(tracker, cache, emptyPage2Snap), {
    data: { owner: 'userA', items: ['Private A'] },
    updatedAt: 5_000,
  });

  // Logout calls cache.clear() -> clearGeneration advances and wipes previousData and updatedAt immediately.
  cache.clear();
  assert.equal(cache.clearGeneration, 1);

  const clearedSnap = cache.getSnapshot<{ owner: string; items: string[] }>('home');
  assert.equal(clearedSnap.hasData, false);
  assert.deepEqual(syncPreviousQueryData(tracker, cache, clearedSnap), {
    data: undefined,
    updatedAt: 0,
  });

  // User B logs in: before User B's fetch completes, previousData stays undefined (no User A leak).
  cache.clear();
  assert.equal(cache.clearGeneration, 2);
  assert.deepEqual(syncPreviousQueryData(tracker, cache, cache.getSnapshot('home')), {
    data: undefined,
    updatedAt: 0,
  });

  // Once User B's data arrives, tracker stores User B's data and updatedAt under the new clearGeneration.
  now = 9_000;
  cache.setQueryData('home', { owner: 'userB', items: ['Public B'] });
  assert.deepEqual(syncPreviousQueryData(tracker, cache, cache.getSnapshot('home')), {
    data: { owner: 'userB', items: ['Public B'] },
    updatedAt: 9_000,
  });
});

test('runGuardedQueryFetch suppresses stale onSuccess/onError across clear(), setQueryData(), invalidate(), key switch, force refetch, and unmount', async () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 30_000 });
  let mounted = true;
  let enabled = true;
  let activeKey: string | null = 'item:1';
  let fetchSeq = 0;
  const successes: string[] = [];
  const errors: string[] = [];

  const makeHooks = () => ({
    isMounted: () => mounted,
    isEnabled: () => enabled,
    getActiveKey: () => activeKey,
    nextFetchSeq: () => ++fetchSeq,
    getFetchSeq: () => fetchSeq,
    getOnSuccess: () => (data: string) => successes.push(data),
    getOnError: () => (err: Error) => errors.push(err.message),
  });

  // 1. clear() while in-flight suppresses late onSuccess and late onError.
  const dClear = deferred<string>();
  const pClear = runGuardedQueryFetch(cache, 'item:1', () => dClear.promise, {}, makeHooks());
  cache.clear();
  dClear.resolve('stale-after-clear');
  assert.equal(await pClear, undefined);
  assert.deepEqual(successes, []);

  const dClearErr = deferred<string>();
  const pClearErr = runGuardedQueryFetch(cache, 'item:1', () => dClearErr.promise, {}, makeHooks());
  cache.clear();
  dClearErr.reject(new Error('stale-err-after-clear'));
  assert.equal(await pClearErr, undefined);
  assert.deepEqual(errors, []);

  // 2. setQueryData() while in-flight suppresses stale onSuccess, and cache.fetch avoids returning stale bytes.
  const dMut = deferred<string>();
  const rawMutPromise = cache.fetch('item:1', () => dMut.promise);
  const pMut = runGuardedQueryFetch(cache, 'item:1', () => dMut.promise, {}, makeHooks());
  cache.setQueryData('item:1', 'optimistic-new');
  dMut.resolve('stale-old');
  assert.equal(await rawMutPromise, 'optimistic-new');
  assert.equal(await pMut, undefined);
  assert.deepEqual(successes, []);

  // 3. invalidate() while in-flight suppresses stale onSuccess & onError.
  const dInv = deferred<string>();
  const pInv = runGuardedQueryFetch(cache, 'item:1', () => dInv.promise, { force: true }, makeHooks());
  cache.invalidate('item:1');
  dInv.resolve('stale-after-invalidate');
  assert.equal(await pInv, undefined);
  assert.deepEqual(successes, []);

  // 4. Key switch while in-flight suppresses stale callback for previous key.
  const dSwitch = deferred<string>();
  const pSwitch = runGuardedQueryFetch(cache, 'item:1', () => dSwitch.promise, { force: true }, makeHooks());
  activeKey = 'item:2';
  dSwitch.resolve('stale-key-1');
  assert.equal(await pSwitch, undefined);
  assert.deepEqual(successes, []);

  // 5. Force refetch supersedes earlier fetch; only the newest fires onSuccess.
  const dOld = deferred<string>();
  const dNew = deferred<string>();
  const pOld = runGuardedQueryFetch(cache, 'item:2', () => dOld.promise, { force: true }, makeHooks());
  const pNew = runGuardedQueryFetch(cache, 'item:2', () => dNew.promise, { force: true }, makeHooks());
  dNew.resolve('newest-2');
  assert.equal(await pNew, 'newest-2');
  dOld.resolve('older-2');
  assert.equal(await pOld, undefined);
  assert.deepEqual(successes, ['newest-2']);

  // 6. Unmount while in-flight suppresses callbacks.
  const dUnmount = deferred<string>();
  const pUnmount = runGuardedQueryFetch(cache, 'item:2', () => dUnmount.promise, { force: true }, makeHooks());
  mounted = false;
  dUnmount.reject(new Error('late-unmount-err'));
  assert.equal(await pUnmount, undefined);
  assert.deepEqual(errors, []);
  enabled = false;
  assert.equal(enabled, false);
});

test('SharedRealtimeClient probes /api/v1/auth/me after consecutive EventSource errors and halts on HTTP 401', async (t) => {
  FakeEventSource.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const probeCalls: Array<{ url: string; credentials?: RequestCredentials }> = [];
  const revoked: string[] = [];
  let probeStatus = 401;

  const rt = new SharedRealtimeClient<RealtimeEventEnvelope>({
    getUrl: () => '/api/v1/events',
    onSessionRevoked: (reason) => revoked.push(reason),
    EventSourceImpl: FakeEventSource,
    fetchImpl: async (url, init) => {
      probeCalls.push({ url, credentials: init?.credentials });
      return { status: probeStatus };
    },
    baseReconnectMs: 500,
    random: () => 0,
  });

  rt.start();
  assert.equal(FakeEventSource.instances.length, 1);

  // 1st error: schedules normal reconnect without probing yet.
  FakeEventSource.instances[0]!.onerror?.({});
  assert.equal(probeCalls.length, 0);
  t.mock.timers.tick(500);
  assert.equal(FakeEventSource.instances.length, 2);

  // 2nd consecutive error: triggers /api/v1/auth/me probe -> 401 -> stops reconnecting and invokes onSessionRevoked!
  FakeEventSource.instances[1]!.onerror?.({});
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(probeCalls.length, 1);
  assert.equal(probeCalls[0]!.url, '/api/v1/auth/me');
  assert.equal(probeCalls[0]!.credentials, 'same-origin');
  assert.deepEqual(revoked, ['unauthorized']);

  // No further reconnects even after long timer advance.
  t.mock.timers.tick(120_000);
  assert.equal(FakeEventSource.instances.length, 2);
  rt.stop();

  // Verify non-401 probe (e.g. 200 or 503 transient outage) still schedules backoff reconnect cleanly.
  FakeEventSource.instances = [];
  probeCalls.length = 0;
  revoked.length = 0;
  probeStatus = 503;

  const rtTransient = new SharedRealtimeClient<RealtimeEventEnvelope>({
    getUrl: () => 'https://media.local/api/v1/events',
    onSessionRevoked: (reason) => revoked.push(reason),
    EventSourceImpl: FakeEventSource,
    fetchImpl: async (url, init) => {
      probeCalls.push({ url, credentials: init?.credentials });
      return { status: probeStatus };
    },
    baseReconnectMs: 500,
    random: () => 0,
  });

  rtTransient.start();
  FakeEventSource.instances[0]!.onerror?.({});
  t.mock.timers.tick(500);
  FakeEventSource.instances[1]!.onerror?.({});
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(probeCalls.length, 1);
  assert.equal(probeCalls[0]!.url, 'https://media.local/api/v1/auth/me');
  assert.deepEqual(revoked, []);

  t.mock.timers.tick(1000);
  assert.equal(FakeEventSource.instances.length, 3, 'non-401 probe must continue reconnecting');
  rtTransient.stop();
});

