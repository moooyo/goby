import assert from 'node:assert/strict';
import test from 'node:test';
import { QueryCache } from '@goby/shared/queryCache';
import type {
  ItemDetail,
  ItemSummary,
  PlaybackSessionRequest,
  PlaybackStopRequest,
  PlaybackProgressRequest,
  PlaybackSessionResponse,
  RenditionInfo,
} from '../../lib/api.ts';
import type { LocalPlaybackPrefs } from '../../lib/preferences.ts';
import { DEFAULT_USER_PREFS } from '../../lib/preferences.ts';
import type { QualityOption } from '../../lib/quality.ts';
import { computeMemoizedSelection, shallowEqual, type SelectorCache } from './playerSelector.ts';
import type { TrackMemoryEntry } from '../../lib/trackMemory.ts';
import {
  createDefaultPlaybackAdapter,
  DirectPlaybackAdapter,
  SafariHlsPlaybackAdapter,
  type PlaybackAdapter,
  type PlaybackAdapterContext,
} from './playbackAdapter.ts';
import {
  initialPartPositionMs,
  PlayerController,
  type PlayerApiLike,
  type PlayerControllerDeps,
  type PlaybackPhase,
  type TimerHandle,
} from './playerStore.ts';
import {
  computeSubtitleOffsetMs,
  computeTimelineOffsets,
  RecoveryBudget,
} from './sessionNegotiator.ts';

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flushMicrotasks(rounds = 4): Promise<void> {
  for (let i = 0; i < rounds; i += 1) {
    await Promise.resolve();
  }
}

class FakeClock {
  nowMs = 1_700_000_000_000;
  private nextId = 1;
  private readonly timeouts = new Map<number, { fn: () => void; at: number }>();
  private readonly intervals = new Map<number, { fn: () => void; every: number; at: number }>();

  setTimeout = (fn: () => void, ms: number): TimerHandle => {
    const id = this.nextId++;
    this.timeouts.set(id, { fn, at: this.nowMs + ms });
    return id as unknown as TimerHandle;
  };

  clearTimeout = (handle: TimerHandle): void => {
    this.timeouts.delete(handle as unknown as number);
  };

  setInterval = (fn: () => void, ms: number): TimerHandle => {
    const id = this.nextId++;
    this.intervals.set(id, { fn, every: ms, at: this.nowMs + ms });
    return id as unknown as TimerHandle;
  };

  clearInterval = (handle: TimerHandle): void => {
    this.intervals.delete(handle as unknown as number);
  };

  advance(ms: number): void {
    const target = this.nowMs + ms;
    while (true) {
      let nextTime = Number.POSITIVE_INFINITY;
      let nextKind: 'timeout' | 'interval' | null = null;
      let nextKey = -1;

      for (const [id, entry] of this.timeouts) {
        if (entry.at <= target && entry.at < nextTime) {
          nextTime = entry.at;
          nextKind = 'timeout';
          nextKey = id;
        }
      }
      for (const [id, entry] of this.intervals) {
        if (entry.at <= target && entry.at < nextTime) {
          nextTime = entry.at;
          nextKind = 'interval';
          nextKey = id;
        }
      }

      if (!nextKind) break;
      this.nowMs = nextTime;
      if (nextKind === 'timeout') {
        const entry = this.timeouts.get(nextKey);
        this.timeouts.delete(nextKey);
        entry?.fn();
      } else {
        const entry = this.intervals.get(nextKey);
        if (entry) {
          entry.at += entry.every;
          entry.fn();
        }
      }
    }
    this.nowMs = target;
  }

  pendingCount(): number {
    return this.timeouts.size + this.intervals.size;
  }
}

interface FakeVideoElement {
  src: string;
  preload: string;
  currentTime: number;
  duration: number;
  videoWidth: number;
  videoHeight: number;
  volume: number;
  muted: boolean;
  playbackRate: number;
  paused: boolean;
  playCount: number;
  pauseCount: number;
  loadCount: number;
  removedSrcCount: number;
  canPlayHls: boolean;
  frameCallbacks: Map<number, () => void>;
  cancelledFrames: number[];
  emit: (event: string) => void;
  listenerCount: (event: string) => number;
  asHtmlVideoElement: () => HTMLVideoElement;
}

function createFakeVideo(options: { canPlayHls?: boolean; withRvfc?: boolean } = {}): FakeVideoElement {
  const listeners = new Map<string, Set<{ fn: () => void; once: boolean }>>();
  let nextFrameId = 1;
  const frameCallbacks = new Map<number, () => void>();
  const cancelledFrames: number[] = [];

  const fake: FakeVideoElement = {
    src: '',
    preload: '',
    currentTime: 0,
    duration: 120,
    videoWidth: 1920,
    videoHeight: 1080,
    volume: 1,
    muted: false,
    playbackRate: 1,
    paused: true,
    playCount: 0,
    pauseCount: 0,
    loadCount: 0,
    removedSrcCount: 0,
    canPlayHls: options.canPlayHls ?? false,
    frameCallbacks,
    cancelledFrames,
    emit(event: string) {
      const set = listeners.get(event);
      if (!set) return;
      for (const entry of [...set]) {
        if (entry.once) set.delete(entry);
        entry.fn();
      }
    },
    listenerCount(event: string) {
      return listeners.get(event)?.size ?? 0;
    },
    asHtmlVideoElement() {
      return element as unknown as HTMLVideoElement;
    },
  };

  const element: Record<string, unknown> = {
    get src() { return fake.src; },
    set src(v: string) { fake.src = v; },
    get preload() { return fake.preload; },
    set preload(v: string) { fake.preload = v; },
    get currentTime() { return fake.currentTime; },
    set currentTime(v: number) { fake.currentTime = v; },
    get duration() { return fake.duration; },
    get videoWidth() { return fake.videoWidth; },
    get videoHeight() { return fake.videoHeight; },
    get volume() { return fake.volume; },
    set volume(v: number) { fake.volume = v; },
    get muted() { return fake.muted; },
    set muted(v: boolean) { fake.muted = v; },
    get playbackRate() { return fake.playbackRate; },
    set playbackRate(v: number) { fake.playbackRate = v; },
    get paused() { return fake.paused; },
    canPlayType(type: string) {
      return type === 'application/vnd.apple.mpegurl' && fake.canPlayHls ? 'maybe' : '';
    },
    play() {
      fake.playCount += 1;
      fake.paused = false;
      return Promise.resolve();
    },
    pause() {
      fake.pauseCount += 1;
      fake.paused = true;
    },
    removeAttribute(name: string) {
      if (name === 'src') {
        fake.src = '';
        fake.removedSrcCount += 1;
      }
    },
    load() {
      fake.loadCount += 1;
    },
    addEventListener(event: string, fn: () => void, opts?: { once?: boolean }) {
      let set = listeners.get(event);
      if (!set) {
        set = new Set();
        listeners.set(event, set);
      }
      set.add({ fn, once: Boolean(opts?.once) });
    },
    removeEventListener(event: string, fn: () => void) {
      const set = listeners.get(event);
      if (!set) return;
      for (const entry of set) {
        if (entry.fn === fn) {
          set.delete(entry);
          break;
        }
      }
    },
  };

  if (options.withRvfc) {
    element.requestVideoFrameCallback = (cb: () => void) => {
      const id = nextFrameId++;
      frameCallbacks.set(id, cb);
      return id;
    };
    element.cancelVideoFrameCallback = (id: number) => {
      cancelledFrames.push(id);
      frameCallbacks.delete(id);
    };
  }

  return fake;
}

function makeItemDetail(overrides: Partial<ItemDetail> = {}): ItemDetail {
  return {
    id: 101,
    library_id: 1,
    kind: 'episode',
    title: 'Pilot',
    sort_title: 'Pilot',
    series_id: 50,
    group_num: 1,
    item_num: 2,
    overview: '',
    runtime_ms: 2_400_000,
    user_state: {
      watched: false,
      favorite: false,
      position_ms: 0,
    },
    assets: [],
    ...overrides,
  } as ItemDetail;
}

function makeEpisodeSummary(id: number, seasonNum: number, epNum: number): ItemSummary {
  return {
    id,
    library_id: 1,
    kind: 'episode',
    title: `Episode ${epNum}`,
    sort_title: `Episode ${epNum}`,
    series_id: 50,
    group_num: seasonNum,
    item_num: epNum,
  } as ItemSummary;
}

function makeSession(overrides: Partial<PlaybackSessionResponse> = {}): PlaybackSessionResponse {
  return {
    playback_id: '1200000000000', intent_revision: 1, plan_revision: 1,
    session_id: 1,
    item_id: 101,
    asset_id: 501,
    media_revision: 1,
    tier: 'cmaf_remux',
    stream_url: '/media/v1/remux/501/master.m3u8?ticket=t1',
    ticket: 't1',
    expires_at_unix_ms: 1_700_003_600_000,
    position_ms: 12_000,
    duration_ms: 2_400_000,
    selected_audio_idx: 0,
    selected_sub_idx: -1,
    subtitle_delivery: 'external',
    audio_tracks: [
      { index: 0, language: 'eng', title: 'English', codec: 'aac', channels: 2, is_default: true },
      { index: 1, language: 'jpn', title: 'Japanese', codec: 'aac', channels: 2, is_default: false },
    ],
    subtitle_tracks: [
      {
        index: 0,
        language: 'eng',
        title: 'English VTT',
        codec: 'webvtt',
        is_default: false,
        is_forced: false,
        url: '/media/v1/subtitles/501/0.vtt?ticket=t1',
      },
      {
        index: 1,
        language: 'jpn',
        title: 'Japanese PGS',
        codec: 'hdmv_pgs_subtitle',
        is_default: false,
        is_forced: false,
        url: '',
      },
    ],
    markers: [],
    ...overrides,
  } as PlaybackSessionResponse;
}

interface TestHarness {
  controller: PlayerController;
  clock: FakeClock;
  sessionCalls: { req: PlaybackSessionRequest; signal?: AbortSignal }[];
  progressCalls: Array<{ item_id: number; position_ms: number; paused: boolean }>;
  keepaliveCalls: Array<{ item_id: number; position_ms: number; paused: boolean }>;
  stopCalls: Array<{ item_id: number; position_ms: number; duration_ms: number }>;
  savedLocalPrefs: Array<Partial<LocalPlaybackPrefs>>;
  savedTrackMemory: Array<unknown>;
  stateChangedCount: () => number;
  assetResetCount: () => number;
  setTrackMemory: (choice: TrackMemoryEntry | null) => void;
  setSubtitleCaps: (caps: { ass: boolean; pgs: boolean; vobsub: boolean }) => void;
}

function createHarness(options: {
  prefs?: typeof DEFAULT_USER_PREFS;
  initialLocalPrefs?: Partial<LocalPlaybackPrefs>;
  apiOverrides?: Partial<PlayerApiLike>;
  depsOverrides?: Partial<PlayerControllerDeps>;
} = {}): TestHarness {
  const clock = new FakeClock();
  const sessionCalls: { req: PlaybackSessionRequest; signal?: AbortSignal }[] = [];
  const progressCalls: Array<{ item_id: number; position_ms: number; paused: boolean }> = [];
  const keepaliveCalls: Array<{ item_id: number; position_ms: number; paused: boolean }> = [];
  const stopCalls: Array<{ item_id: number; position_ms: number; duration_ms: number }> = [];
  const savedLocalPrefs: Array<Partial<LocalPlaybackPrefs>> = [];
  const savedTrackMemory: Array<unknown> = [];
  let stateChanged = 0;
  let assetReset = 0;
  let trackMemory: TrackMemoryEntry | null = null;
  let subCaps = { ass: true, pgs: true, vobsub: true };

  const localPrefs: LocalPlaybackPrefs = {
    volume: 1,
    muted: false,
    playbackRate: 1,
    qualityCap: 'auto',
    ...options.initialLocalPrefs,
  };

  const mockApi: PlayerApiLike = {
    getPlaybackCapabilities: async () =>
      ({
        api_version: 'v1',
        media_base_path: '/media/v1',
        ticket_query_param: 'ticket',
        ticket_max_ttl_ms: 3_600_000,
        rendition_ladder: [
          { name: '1080p', width: 1920, height: 1080, bitrate_bps: 8_000_000 },
          { name: '720p', width: 1280, height: 720, bitrate_bps: 4_000_000 },
        ] as RenditionInfo[],
      }) as Awaited<ReturnType<PlayerApiLike['getPlaybackCapabilities']>>,
    getItem: async (id) => makeItemDetail({ id }),
    getSeriesEpisodes: async () => ({
      items: [
        makeEpisodeSummary(100, 1, 1),
        makeEpisodeSummary(101, 1, 2),
        makeEpisodeSummary(102, 1, 3),
      ],
      total: 3,
    }),
    startPlaybackSession: async (req, signal) => {
      sessionCalls.push({ req, signal });
      return makeSession({
        session_id: sessionCalls.length,
        item_id: req.item_id,
        position_ms: req.start_position_ms ?? 12_000,
        selected_audio_idx: req.preferred_audio_idx ?? 0,
      });
    },
    reportProgress: async (payload) => {
      progressCalls.push({
        item_id: payload.item_id,
        position_ms: payload.position_ms,
        paused: Boolean(payload.paused),
      });
    },
    reportProgressKeepalive: (payload) => {
      keepaliveCalls.push({
        item_id: payload.item_id,
        position_ms: payload.position_ms,
        paused: Boolean(payload.paused),
      });
    },
    reportStop: async (payload) => {
      stopCalls.push({
        item_id: payload.item_id,
        position_ms: payload.position_ms,
        duration_ms: payload.duration_ms ?? 0,
      });
      return {
        item_id: payload.item_id,
        watched: false,
        position_ms: payload.position_ms,
        play_count: 1,
        favorite: false,
        last_played_unix: 0,
      };
    },
    setWatched: async (itemId, watched) => ({
      item_id: itemId,
      watched,
      position_ms: 0,
      play_count: watched ? 1 : 0,
      favorite: false,
      last_played_unix: 0,
    }),
    setFavorite: async (itemId, favorite) => ({
      item_id: itemId,
      watched: false,
      position_ms: 0,
      play_count: 0,
      favorite,
      last_played_unix: 0,
    }),
    getTrickplayBifUrl: (assetId, ticket) => `/media/v1/trickplay/${assetId}/trickplay.bif?ticket=${ticket}`,
    resolveMediaUrl: (raw) => raw,
    ...options.apiOverrides,
  };

  const controller = new PlayerController({
    prefs: options.prefs ?? DEFAULT_USER_PREFS,
    callbacks: {
      onStateChanged: () => {
        stateChanged += 1;
      },
      onAssetReset: () => {
        assetReset += 1;
      },
      getSupportsNativeHls: () => false,
    },
    deps: {
      api: mockApi,
      buildCapability: () => ({
        video_codecs: ['h264'],
        audio_codecs: ['aac'],
        containers: ['cmaf'],
        prefers_hls: true,
        supports_10bit: false,
        supports_hdr: false,
        max_width: 1920,
        max_height: 1080,
      }),
      detectMseEngine: () => null,
      detectSubtitleCaps: () => subCaps,
      loadLocalPrefs: () => localPrefs,
      saveLocalPrefs: (patch) => {
        savedLocalPrefs.push(patch);
        return { ...localPrefs, ...patch };
      },
      loadTrackMemory: () => trackMemory,
      saveTrackMemory: (params) => {
        savedTrackMemory.push(params);
      },
      supportsMseHls: () => true,
      now: () => clock.nowMs,
      setTimeout: clock.setTimeout,
      clearTimeout: clock.clearTimeout,
      setInterval: clock.setInterval,
      clearInterval: clock.clearInterval,
      ...options.depsOverrides,
    },
  });

  return {
    controller,
    clock,
    sessionCalls,
    progressCalls,
    keepaliveCalls,
    stopCalls,
    savedLocalPrefs,
    savedTrackMemory,
    stateChangedCount: () => stateChanged,
    assetResetCount: () => assetReset,
    setTrackMemory: (choice) => {
      trackMemory = choice;
    },
    setSubtitleCaps: (caps) => {
      subCaps = caps;
    },
  };
}

test('PlayerController progresses cleanly through idle -> loading_item -> negotiating -> attaching -> ready', async () => {
  const harness = createHarness();
  const { controller } = harness;
  const phases: PlaybackPhase[] = [controller.getSnapshot().phase];

  const unsub = controller.subscribe(() => {
    const p = controller.getSnapshot().phase;
    if (phases[phases.length - 1] !== p) {
      phases.push(p);
    }
  });

  const initialSnap = controller.getSnapshot();
  assert.equal(initialSnap.phase, 'idle');
  assert.equal(controller.getSnapshot(), initialSnap);

  controller.loadCapabilities();
  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  const attachingSnap = controller.getSnapshot();
  assert.equal(attachingSnap.phase, 'attaching');
  assert.equal(attachingSnap.loading, false);
  assert.equal(attachingSnap.session?.item_id, 101);
  assert.equal(attachingSnap.item?.id, 101);
  assert.equal(attachingSnap.previousEpisode?.id, 100);
  assert.equal(attachingSnap.nextEpisode?.id, 102);
  assert.equal(attachingSnap.seriesEpisodes.length, 3);
  assert.equal(attachingSnap.renditionLadder.length, 2);
  assert.equal(controller.playbackClock.getPositionMs(), 12_000);

  controller.handleAttachReady(attachingSnap.sessionEpoch, [
    { width: 1920, height: 1080, bitrate_bps: 8_000_000 },
    { width: 1280, height: 720, bitrate_bps: 4_000_000 },
  ]);

  const readySnap = controller.getSnapshot();
  assert.equal(readySnap.phase, 'ready');
  assert.equal(readySnap.hlsLevels.length, 2);
  assert.equal(readySnap.activeHlsLevelIdx, 0);
  assert.equal(readySnap.videoHeightPx, 1080);

  assert.deepEqual(phases, ['idle', 'loading_item', 'negotiating', 'attaching', 'ready']);
  unsub();
  controller.dispose();
});

test('PlayerController epoch guards cancel and ignore stale async responses across episode switches', async () => {
  const item1Def = createDeferred<ItemDetail>();
  const item2Def = createDeferred<ItemDetail>();
  const sess1Def = createDeferred<PlaybackSessionResponse>();
  const sess2Def = createDeferred<PlaybackSessionResponse>();
  const abortedSignals: boolean[] = [];

  const harness = createHarness({
    apiOverrides: {
      getItem: (id) => (id === 101 ? item1Def.promise : item2Def.promise),
      startPlaybackSession: (req, signal) => {
        signal?.addEventListener('abort', () => abortedSignals.push(true));
        return req.item_id === 101 ? sess1Def.promise : sess2Def.promise;
      },
    },
  });
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  const epoch1 = controller.getSnapshot().sessionEpoch;
  assert.equal(controller.getSnapshot().mediaEpoch, 1);

  // Switch to episode 102 before episode 101 settles.
  controller.loadMedia({ itemId: 102, restart: true });
  const epoch2 = controller.getSnapshot().sessionEpoch;
  assert.equal(controller.getSnapshot().mediaEpoch, 2);
  assert.ok(epoch2 > epoch1);
  assert.equal(abortedSignals.length, 1);

  // Resolve episode 102 first.
  item2Def.resolve(makeItemDetail({ id: 102, title: 'Episode Two', series_id: undefined }));
  sess2Def.resolve(makeSession({ session_id: 2, item_id: 102, position_ms: 0 }));
  await flushMicrotasks();

  assert.equal(controller.getSnapshot().item?.id, 102);
  assert.equal(controller.getSnapshot().session?.item_id, 102);
  assert.equal(controller.getSnapshot().phase, 'attaching');

  // Now resolve stale episode 101 promises AND fire stale attach callbacks.
  item1Def.resolve(makeItemDetail({ id: 101, title: 'Stale Episode One' }));
  sess1Def.resolve(makeSession({ session_id: 1, item_id: 101, position_ms: 99_000 }));
  await flushMicrotasks();

  controller.handleAttachReady(epoch1, [{ width: 640, height: 360, bitrate_bps: 1_000_000 }]);
  controller.handleNativeError(epoch1, 'stale error');
  assert.equal(
    controller.handleNativeFallback(epoch1, 'stale fallback', { httpStatus: 500 }, false),
    'ignored',
  );
  controller.handleVideoElementError(epoch1, { code: 2 });

  const snap = controller.getSnapshot();
  assert.equal(snap.item?.id, 102);
  assert.equal(snap.session?.item_id, 102);
  assert.equal(snap.phase, 'attaching');
  assert.equal(snap.error, '');
  assert.equal(snap.hlsLevels.length, 0);

  // Switching to episode 103 after episode 102 was active reports stop once for 102.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.onVideoTimeUpdate(45_000);
  controller.loadMedia({ itemId: 103, restart: false });
  await flushMicrotasks();
  assert.equal(harness.stopCalls.length, 1);
  assert.deepEqual(harness.stopCalls[0], {
    item_id: 102,
    position_ms: 45_000,
    duration_ms: 2_400_000,
  });

  controller.dispose();
});

test('PlayerController audio switching uses zero-RTT MSE hot-switch when supported and renegotiates otherwise', async () => {
  const hotSwitchedTracks: number[] = [];
  let allowHotSwitch = true;
  let attachCount = 0;
  let disposeCount = 0;

  const harness = createHarness({
    depsOverrides: {
      createAdapter: (): PlaybackAdapter => ({
        kind: 'mse',
        attach() {
          attachCount += 1;
        },
        selectAudioTrack(idx) {
          hotSwitchedTracks.push(idx);
          return allowHotSwitch;
        },
        selectVideoVariant: () => true,
        dispose() {
          disposeCount += 1;
        },
      }),
    },
  });
  const { controller } = harness;
  const video = createFakeVideo();
  controller.mountVideo(video.asHtmlVideoElement());

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  assert.equal(attachCount, 1);

  // Hot-switch path: no renegotiation.
  const hotRes = controller.selectAudioTrack(1);
  assert.equal(hotRes.mode, 'hot_switch');
  assert.equal(hotRes.label, 'Japanese');
  assert.deepEqual(hotSwitchedTracks, [1]);
  assert.equal(controller.getSnapshot().selectedAudioIdx, 1);
  assert.equal(controller.getSnapshot().renegotiateCount, 0);
  assert.equal(harness.sessionCalls.length, 1);
  assert.equal(harness.savedTrackMemory.length, 1);

  // Renegotiation path: hot-switch returns false -> renegotiates from current position.
  allowHotSwitch = false;
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.onVideoTimeUpdate(88_000);
  const renegRes = controller.selectAudioTrack(0);
  assert.equal(renegRes.mode, 'renegotiate');
  assert.equal(controller.getSnapshot().negotiatedAudioIdx, 0);
  assert.equal(controller.getSnapshot().renegotiateCount, 1);
  assert.equal(disposeCount, 1);
  await flushMicrotasks();

  assert.equal(harness.sessionCalls.length, 2);
  assert.equal(harness.sessionCalls[1]!.req.preferred_audio_idx, 0);
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, 88_000);
  assert.equal(attachCount, 2);

  controller.dispose();
  assert.equal(disposeCount, 2);
});

test('PlayerController subtitle switching distinguishes client-side render vs burn-in renegotiation', async () => {
  const harness = createHarness();
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  controller.setSecondarySubtitleTrack(0);
  assert.equal(controller.getSnapshot().secondarySubIdx, 0);

  // Selecting track 0 (external WebVTT) switches client-side and clears matching secondary track.
  const clientRes = controller.selectSubtitleTrack(0);
  assert.equal(clientRes.mode, 'client');
  assert.equal(controller.getSnapshot().selectedSubIdx, 0);
  assert.equal(controller.getSnapshot().secondarySubIdx, -1);
  assert.equal(controller.getSnapshot().renegotiateCount, 0);

  // Selecting track 1 (PGS with empty external URL) requires server burn-in renegotiation.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.onVideoTimeUpdate(33_000);
  const renegRes = controller.selectSubtitleTrack(1);
  assert.equal(renegRes.mode, 'renegotiate');
  assert.equal(controller.getSnapshot().selectedSubIdx, 1);
  assert.equal(controller.getSnapshot().renegotiateCount, 1);
  await flushMicrotasks();

  assert.equal(harness.sessionCalls.length, 2);
  assert.equal(harness.sessionCalls[1]!.req.preferred_sub_idx, 1);
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, 33_000);

  controller.dispose();
});

test('PlayerController quality switching supports instant ABR lock, server cap renegotiation, and Auto reset', async () => {
  const variantSelections: Array<'auto' | number> = [];
  const harness = createHarness({
    depsOverrides: {
      createAdapter: (): PlaybackAdapter => ({
        kind: 'mse',
        attach() {},
        selectAudioTrack: () => false,
        selectVideoVariant(target) {
          variantSelections.push(target);
          return true;
        },
        dispose() {},
      }),
    },
  });
  const { controller } = harness;
  controller.mountVideo(createFakeVideo().asHtmlVideoElement());

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // Instant ABR level switch when hlsLevelIndex is bound.
  const abrOpt: QualityOption = {
    id: 'rung:720p',
    label: '720p',
    width: 1280,
    height: 720,
    bitrateBps: 4_000_000,
    hlsLevelIndex: 1,
  };
  const instantRes = controller.selectQualityOption(abrOpt);
  assert.equal(instantRes.mode, 'instant');
  assert.deepEqual(variantSelections, [1]);
  assert.equal(controller.getSnapshot().activeHlsLevelIdx, 1);
  assert.equal(controller.getSnapshot().selectedQualityId, 'rung:720p');
  assert.equal(controller.getSnapshot().renegotiateCount, 0);
  assert.deepEqual(harness.savedLocalPrefs[0], { qualityCap: 'rung:720p' });

  // Returning to Auto without an active server cap resets ABR without renegotiation.
  const autoInstant = controller.selectQualityOption({ id: 'auto', label: 'Auto' });
  assert.equal(autoInstant.mode, 'instant');
  assert.deepEqual(variantSelections, [1, 'auto']);
  assert.equal(controller.getSnapshot().renegotiateCount, 0);

  // Server cap option (no hlsLevelIndex) renegotiates with qualityCap.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.onVideoTimeUpdate(55_000);
  const capRes = controller.selectQualityOption({
    id: 'rung:720p',
    label: '720p',
    width: 1280,
    height: 720,
    bitrateBps: 4_000_000,
  });
  assert.equal(capRes.mode, 'renegotiate');
  assert.equal(controller.getSnapshot().qualityCap?.id, 'rung:720p');
  assert.equal(controller.getSnapshot().renegotiateCount, 1);
  await flushMicrotasks();
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, 55_000);

  // Switching back to Auto while a server cap is active renegotiates to remove the cap.
  const autoReneg = controller.selectQualityOption({ id: 'auto', label: 'Auto' });
  assert.equal(autoReneg.mode, 'renegotiate');
  assert.equal(controller.getSnapshot().qualityCap, null);
  assert.equal(controller.getSnapshot().selectedQualityId, 'auto');
  assert.equal(controller.getSnapshot().renegotiateCount, 2);

  controller.dispose();
});

test('PlayerController retry preserves undefined resume target on initial failure and recovers cleanly', async () => {
  let attempt = 0;
  const harness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        attempt += 1;
        harness.sessionCalls.push({ req });
        if (attempt === 1) {
          throw new Error('503 Service Unavailable');
        }
        return makeSession({ session_id: 2, position_ms: 42_000 });
      },
    },
  });
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.equal(controller.getSnapshot().phase, 'error');
  assert.equal(controller.getSnapshot().loading, false);
  assert.equal(controller.getSnapshot().error, '503 Service Unavailable');
  assert.equal(harness.sessionCalls[0]!.req.start_position_ms, undefined);

  controller.retry();
  assert.equal(controller.getSnapshot().phase, 'negotiating');
  assert.equal(controller.getSnapshot().error, '');
  await flushMicrotasks();

  // Retry of a failed initial start must NOT pass start_position_ms: 0.
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, undefined);
  assert.equal(controller.getSnapshot().phase, 'attaching');
  assert.equal(controller.getSnapshot().session?.position_ms, 42_000);

  controller.dispose();
});

test('PlayerController handles expired ticket refresh, HTTP 422 force_transcode, and Safari HLS fallback', async () => {
  const harness = createHarness();
  const { controller, clock } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // 1) Expired ticket (401 after expires_at_unix_ms) refreshes transparently once.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.onVideoTimeUpdate(120_000);
  clock.advance(4_000_000); // past expires_at_unix_ms (1_700_003_600_000)
  const epoch1 = controller.getSnapshot().sessionEpoch;
  const ticketOutcome = controller.handleNativeFallback(
    epoch1,
    'http_401',
    { httpStatus: 401 },
    false,
  );
  assert.equal(ticketOutcome, 'renegotiating');
  await flushMicrotasks();
  assert.equal(harness.sessionCalls.length, 2);
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, 120_000);

  // 2) HTTP 422 on cmaf_remux triggers Tier 3 force_transcode renegotiation.
  const epoch2 = controller.getSnapshot().sessionEpoch;
  const outcome422 = controller.handleNativeFallback(
    epoch2,
    'init_422',
    { httpStatus: 422 },
    false,
  );
  assert.equal(outcome422, 'renegotiating');
  assert.equal(controller.isForceTranscodeActive(), true);
  await flushMicrotasks();
  assert.equal(harness.sessionCalls.length, 3);
  assert.equal(harness.sessionCalls[2]!.req.force_transcode, true);

  // 3) Safari native HLS fallback returns 'safari_hls' without erroring.
  const epoch3 = controller.getSnapshot().sessionEpoch;
  assert.equal(
    controller.handleNativeFallback(epoch3, 'mse_unsupported', undefined, true),
    'safari_hls',
  );
  assert.equal(controller.getSnapshot().phase, 'attaching');

  // 4) Non-Safari fallback surfaces truthful error.
  assert.equal(
    controller.handleNativeFallback(epoch3, 'codec_decode_failed', undefined, false),
    'error',
  );
  assert.equal(controller.getSnapshot().phase, 'error');
  assert.match(controller.getSnapshot().error, /codec_decode_failed/);

  controller.dispose();
});

test('PlayerController applies late series track memory only when user has not manually touched tracks', async () => {
  const itemDef = createDeferred<ItemDetail>();
  const harness = createHarness({
    apiOverrides: {
      getItem: () => itemDef.promise,
    },
  });
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  assert.equal(controller.getSnapshot().selectedAudioIdx, 0);

  // Simulate series memory preferring Japanese audio arriving with item detail.
  harness.setTrackMemory({
    audio: { language: 'jpn', title: 'Japanese', codec: 'aac', channels: 2 },
    updatedAt: Date.now(),
  });
  itemDef.resolve(makeItemDetail({ id: 101, series_id: 50 }));
  await flushMicrotasks();

  assert.equal(controller.getSnapshot().selectedAudioIdx, 1);
  assert.equal(controller.getSnapshot().negotiatedAudioIdx, 1);
  assert.equal(harness.sessionCalls.length, 2);
  assert.equal(harness.sessionCalls[1]!.req.preferred_audio_idx, 1);

  controller.dispose();
});

test('computeMemoizedSelection + shallowEqual stabilize slices across unrelated PlayerState mutations', () => {
  const { controller } = createHarness();
  const cache: SelectorCache<{ paused: boolean; subtitleOffsetMs: number }> = {
    hasValue: false,
    state: null,
    value: { paused: true, subtitleOffsetMs: 0 },
    selector: null,
  };
  const selectTransport = (s: ReturnType<typeof controller.getSnapshot>) => ({
    paused: s.paused,
    subtitleOffsetMs: s.subtitleOffsetMs,
  });

  const snap1 = computeMemoizedSelection(
    cache,
    controller.getSnapshot(),
    selectTransport,
    shallowEqual,
  );
  // Mutate unrelated fields (volume, muted, pip): selected slice reference must stay identical.
  controller.setVolume(0.4);
  controller.setPip(true);
  const snap2 = computeMemoizedSelection(
    cache,
    controller.getSnapshot(),
    selectTransport,
    shallowEqual,
  );
  assert.strictEqual(snap2, snap1);

  // Mutate subscribed field (subtitleOffsetMs): new reference returned with updated value.
  controller.setSubtitleOffsetMs(250);
  const snap3 = computeMemoizedSelection(
    cache,
    controller.getSnapshot(),
    selectTransport,
    shallowEqual,
  );
  assert.notStrictEqual(snap3, snap1);
  assert.deepEqual(snap3, { paused: true, subtitleOffsetMs: 250 });

  controller.dispose();
});


test('PlayerController coordinates transport state, buffering debounce, heartbeats, seeked progress, stop, and dispose', async () => {
  const harness = createHarness();
  const { controller, clock } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);

  // Volume, mute, playbackRate, subtitle offset clamping.
  assert.deepEqual(controller.setVolume(0), { volume: 0, muted: true });
  assert.deepEqual(controller.toggleMute(), { volume: 0.5, muted: false });
  controller.updatePlaybackRate(1.5);
  assert.equal(controller.getSnapshot().playbackRate, 1.5);
  assert.equal(controller.adjustSubtitleOffsetMs(50_000), 30_000);
  assert.equal(controller.adjustSubtitleOffsetMs(-70_000), -30_000);
  controller.resetSubtitleOffsetMs();
  assert.equal(controller.getSnapshot().subtitleOffsetMs, 0);

  // Buffering debounce: cancelled before 250ms, triggers at 250ms.
  controller.onVideoWaiting();
  clock.advance(200);
  assert.equal(controller.getSnapshot().buffering, false);
  controller.onVideoPlaying();
  clock.advance(100);
  assert.equal(controller.getSnapshot().buffering, false);

  controller.onVideoWaiting();
  clock.advance(250);
  assert.equal(controller.getSnapshot().buffering, true);
  controller.onVideoCanPlay();
  assert.equal(controller.getSnapshot().buffering, false);

  // Heartbeat ticks only while playing.
  controller.onVideoPlay();
  controller.onVideoTimeUpdate(20_000);
  clock.advance(8_000);
  assert.equal(harness.progressCalls.length, 1);
  assert.deepEqual(harness.progressCalls[0], {
    item_id: 101,
    position_ms: 20_000,
    paused: false,
  });

  // Pause reports paused progress immediately; subsequent heartbeat interval skips while paused.
  controller.onVideoPause();
  assert.equal(harness.progressCalls.length, 2);
  assert.equal(harness.progressCalls[1]!.paused, true);
  clock.advance(8_000);
  assert.equal(harness.progressCalls.length, 2);

  // Seeked coalesces progress reports over 350ms.
  controller.onVideoSeeked(60_000, false, true);
  controller.onVideoSeeked(75_000, false, true);
  clock.advance(350);
  assert.equal(harness.progressCalls.length, 3);
  assert.equal(harness.progressCalls[2]!.position_ms, 75_000);

  // Watched & favorite toggles update item state and notify caller.
  const watched = await controller.toggleWatched();
  assert.deepEqual(watched, { watched: true });
  assert.equal(controller.getSnapshot().item?.user_state.watched, true);
  const fav = await controller.toggleFavorite();
  assert.deepEqual(fav, { favorite: true });
  assert.equal(controller.getSnapshot().item?.user_state.favorite, true);
  assert.equal(harness.stateChangedCount(), 2);

  // Video ended reports stop once; subsequent flushProgressOnUnload is a no-op.
  controller.onVideoEnded(2400);
  await flushMicrotasks();
  assert.equal(controller.getSnapshot().ended, true);
  assert.equal(harness.stopCalls.length, 1);
  assert.equal(harness.stopCalls[0]!.position_ms, 2_400_000);
  controller.flushProgressOnUnload();
  assert.equal(harness.keepaliveCalls.length, 0);

  // Dispose cleans up all timers and returns to idle; subsequent loadMedia works cleanly.
  controller.dispose();
  assert.equal(controller.getSnapshot().phase, 'idle');
  assert.equal(clock.pendingCount(), 0);

  controller.loadMedia({ itemId: 102, restart: true });
  await flushMicrotasks();
  assert.equal(controller.getSnapshot().phase, 'attaching');
  assert.equal(controller.getSnapshot().session?.item_id, 102);

  // Unload keepalive fires once when session is active and not yet stopped.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.onVideoTimeUpdate(5_000);
  controller.flushProgressOnUnload();
  controller.flushProgressOnUnload();
  assert.equal(harness.keepaliveCalls.length, 1);
  assert.deepEqual(harness.keepaliveCalls[0], {
    item_id: 102,
    position_ms: 5_000,
    paused: true,
  });

  // bfcache restore (pageshow) or playback resume clears unloadFlushed so subsequent unload flushes again.
  controller.onPageShow();
  controller.onVideoTimeUpdate(9_000);
  controller.flushProgressOnUnload();
  assert.equal(harness.keepaliveCalls.length, 2);
  assert.deepEqual(harness.keepaliveCalls[1], {
    item_id: 102,
    position_ms: 9_000,
    paused: true,
  });

  controller.onVideoPlay();
  controller.onVideoTimeUpdate(14_000);
  controller.flushProgressOnUnload();
  assert.equal(harness.keepaliveCalls.length, 3);
  assert.deepEqual(harness.keepaliveCalls[2], {
    item_id: 102,
    position_ms: 14_000,
    paused: true,
  });

  controller.dispose();
});

test('PlayerController auto-selects hot-switchable preferred audio track without extra renegotiation RTT', async () => {
  const receivedInitialAudio: Array<number | undefined> = [];
  const harness = createHarness({
    prefs: { ...DEFAULT_USER_PREFS, preferred_audio_lang: 'jpn' },
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({
          selected_audio_idx: 0,
          native_stream: {
            protocol: 'mediaframe.v1',
            video_variants: [],
            audio_tracks: [
              { index: 0, codec: 'mp4a.40.2', init_url: '/media/v1/a0/init.mp4', segment_url_template: '' },
              { index: 1, codec: 'mp4a.40.2', init_url: '/media/v1/a1/init.mp4', segment_url_template: '' },
            ],
          } as unknown as PlaybackSessionResponse['native_stream'],
        });
      },
    },
    depsOverrides: {
      detectMseEngine: () =>
        ({
          kind: 'standard',
          ctor: { isTypeSupported: () => true } as unknown as typeof MediaSource,
        }) as ReturnType<PlayerControllerDeps['detectMseEngine']>,
      createAdapter: (ctx): PlaybackAdapter => {
        receivedInitialAudio.push(ctx.initialAudioTrackIdx);
        return {
          kind: 'mse',
          attach() {},
          selectAudioTrack: () => true,
          selectVideoVariant: () => true,
          dispose() {},
        };
      },
    },
  });
  const { controller } = harness;
  const video = createFakeVideo();
  controller.mountVideo(video.asHtmlVideoElement());

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.equal(harness.sessionCalls.length, 1);
  assert.equal(controller.getSnapshot().phase, 'attaching');
  assert.equal(controller.getSnapshot().selectedAudioIdx, 1);
  assert.deepEqual(receivedInitialAudio, [1]);

  // Remounting a new <video> element for the same session does not re-consume the one-shot initial track.
  controller.mountVideo(createFakeVideo().asHtmlVideoElement());
  assert.deepEqual(receivedInitialAudio, [1, undefined]);

  controller.dispose();
});

test('PlayerController respects manual track selection over late series memory and caps ticket refresh to once per session', async () => {
  const itemDef = createDeferred<ItemDetail>();
  const harness = createHarness({
    apiOverrides: {
      getItem: () => itemDef.promise,
    },
    depsOverrides: {
      createAdapter: (): PlaybackAdapter => ({
        kind: 'mse',
        attach() {},
        selectAudioTrack: () => true,
        selectVideoVariant: () => true,
        dispose() {},
      }),
    },
  });
  const { controller, clock } = harness;
  controller.mountVideo(createFakeVideo().asHtmlVideoElement());

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // User explicitly selects audio track 0 and subtitle track 0 before item detail resolves.
  controller.selectSubtitleTrack(0);
  controller.selectAudioTrack(0);

  // Late item detail carries series memory pointing to Japanese audio & PGS sub.
  harness.setTrackMemory({
    audio: { language: 'jpn', title: 'Japanese', codec: 'aac', channels: 2 },
    subtitle: { off: false, language: 'jpn', title: 'Japanese PGS', codec: 'hdmv_pgs_subtitle' },
    updatedAt: Date.now(),
  });
  itemDef.resolve(makeItemDetail({ id: 101, series_id: 50 }));
  await flushMicrotasks();

  // Manual user selections must NOT be overwritten.
  assert.equal(controller.getSnapshot().selectedAudioIdx, 0);
  assert.equal(controller.getSnapshot().selectedSubIdx, 0);
  assert.equal(harness.sessionCalls.length, 1);

  // Direct selectQualityCap updates cap, saves local pref, and renegotiates.
  controller.selectQualityCap({
    id: 'rung:720p',
    width: 1280,
    height: 720,
    bitrateBps: 4_000_000,
  });
  await flushMicrotasks();
  assert.equal(controller.getSnapshot().qualityCap?.id, 'rung:720p');
  assert.equal(harness.sessionCalls.length, 2);

  // Expired ticket on handleNativeError refreshes once for a session_id; a second 403 on the
  // same session_id must surface an error rather than looping indefinitely.
  const sameSessionId = 99;
  const fixedHarness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        fixedHarness.sessionCalls.push({ req });
        return makeSession({
          session_id: sameSessionId,
          expires_at_unix_ms: 1_700_000_001_000,
        });
      },
    },
  });
  fixedHarness.controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  fixedHarness.clock.advance(10_000);

  const firstOutcome = fixedHarness.controller.handleNativeError(
    fixedHarness.controller.getSnapshot().sessionEpoch,
    'segment_403',
    { httpStatus: 403 },
  );
  assert.equal(firstOutcome, 'renegotiating');
  await flushMicrotasks();
  assert.equal(fixedHarness.sessionCalls.length, 2);

  const secondOutcome = fixedHarness.controller.handleNativeError(
    fixedHarness.controller.getSnapshot().sessionEpoch,
    'segment_403',
    { httpStatus: 403 },
  );
  assert.equal(secondOutcome, 'error');
  assert.equal(fixedHarness.controller.getSnapshot().phase, 'error');
  assert.match(fixedHarness.controller.getSnapshot().error, /segment_403/);

  void clock;
  controller.dispose();
  fixedHarness.controller.dispose();
});

test('PlayerController preserves BIF fetch across same-asset renegotiation and resets on asset change', async () => {
  let currentAssetId = 501;
  const fetchedUrls: string[] = [];
  const harness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({
          session_id: harness.sessionCalls.length,
          item_id: req.item_id,
          asset_id: currentAssetId,
          media_revision: 1,
        });
      },
    },
    depsOverrides: {
      fetchFn: (async (input: RequestInfo | URL) => {
        fetchedUrls.push(String(input));
        return new Response(new Uint8Array(0), { status: 404 });
      }) as typeof fetch,
    },
  });
  const { controller, clock } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // Schedule BIF prefetch without mounted video; deferred past BIF_PREFETCH_POLL_MS (1000ms), not 250ms.
  controller.scheduleBifPrefetch();
  clock.advance(250);
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 0);
  clock.advance(750);
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 1);

  const resetsBeforeReneg = harness.assetResetCount();
  // Renegotiating on the SAME asset_id:media_revision must NOT reset BIF state.
  controller.requestRenegotiate();
  await flushMicrotasks();
  assert.equal(harness.assetResetCount(), resetsBeforeReneg);
  controller.ensureBifLoaded();
  assert.equal(fetchedUrls.length, 1);

  // Changing asset_id resets BIF state and allows fetching for the new asset.
  currentAssetId = 502;
  controller.requestRenegotiate();
  await flushMicrotasks();
  assert.equal(harness.assetResetCount(), resetsBeforeReneg + 1);
  controller.ensureBifLoaded();
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 2);

  controller.dispose();
});

test('PlayerController defers BIF prefetch until >=15s buffered and fetches immediately on scrubber interaction', async () => {
  const fetchedUrls: string[] = [];
  let bufferedEndSec = 4;
  const listeners = new Map<string, Set<() => void>>();
  const fakeVideo = {
    currentTime: 0,
    duration: 3600,
    paused: false,
    ended: false,
    playbackRate: 1,
    volume: 1,
    muted: false,
    videoHeight: 1080,
    buffered: {
      get length() {
        return 1;
      },
      start: () => 0,
      end: () => bufferedEndSec,
    },
    addEventListener(ev: string, fn: () => void) {
      let set = listeners.get(ev);
      if (!set) {
        set = new Set();
        listeners.set(ev, set);
      }
      set.add(fn);
    },
    removeEventListener(ev: string, fn: () => void) {
      listeners.get(ev)?.delete(fn);
    },
    canPlayType: () => '',
  } as unknown as HTMLVideoElement;

  const harness = createHarness({
    depsOverrides: {
      fetchFn: (async (input: RequestInfo | URL) => {
        fetchedUrls.push(String(input));
        return new Response(new Uint8Array(0), { status: 404 });
      }) as typeof fetch,
    },
  });
  const { controller, clock } = harness;
  controller.mountVideo(fakeVideo, { pipSupported: false });
  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // At 4s buffered (< 15s cushion), loadeddata + timer polls must NOT download BIF yet.
  for (const fn of listeners.get('loadeddata') ?? []) fn();
  clock.advance(5_000);
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 0);

  // Once buffer cushion reaches >= 15s, progress triggers BIF prefetch cleanly.
  bufferedEndSec = 16;
  for (const fn of listeners.get('progress') ?? []) fn();
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 1);

  // On a new media load with < 15s buffered, explicit ensureBifLoaded() (hover/seek) fetches immediately.
  bufferedEndSec = 2;
  controller.loadMedia({ itemId: 102, restart: false });
  await flushMicrotasks();
  for (const fn of listeners.get('loadeddata') ?? []) fn();
  clock.advance(2_000);
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 1);

  controller.ensureBifLoaded();
  await flushMicrotasks();
  assert.equal(fetchedUrls.length, 2);

  controller.dispose();
});

test('PlayerController sends preferred and series-remembered language hints on the initial 1-RTT session request', async () => {
  const seenRequests: PlaybackSessionRequest[] = [];
  const harness = createHarness({
    prefs: {
      ...DEFAULT_USER_PREFS,
      preferred_audio_lang: 'eng',
      preferred_sub_lang: 'spa',
    },
    apiOverrides: {
      getItem: async (id) => makeItemDetail({ id, series_id: 77 }),
      startPlaybackSession: async (req) => {
        seenRequests.push(req);
        return makeSession({
          item_id: req.item_id,
          selected_audio_idx: req.preferred_audio_lang === 'jpn' ? 2 : 1,
          selected_sub_idx: req.preferred_sub_lang === 'zho' ? 4 : -1,
          audio_tracks: [
            { index: 1, codec: 'aac', channels: 2, language: 'eng', is_default: true },
            { index: 2, codec: 'aac', channels: 2, language: 'jpn', is_default: false },
          ],
          subtitle_tracks: [
            { index: 3, codec: 'vtt', language: 'spa', is_default: false, is_forced: false, is_external: true, url: '/media/v1/blobs/s3' },
            { index: 4, codec: 'vtt', language: 'zho', is_default: false, is_forced: false, is_external: true, url: '/media/v1/blobs/s4' },
          ],
        });
      },
    },
    depsOverrides: {
      loadTrackMemory: (_itemId, seriesId) =>
        seriesId === 77
          ? {
              audio: { language: 'jpn' },
              subtitle: { off: false, language: 'zho' },
              updatedAt: 1,
            }
          : null,
    },
  });

  // Seed seriesId from QueryCache -> remembered series language hints are sent on RTT #1 with ZERO renegotiation!
  harness.controller.loadMedia({ itemId: 202, seriesId: 77, restart: false });
  await flushMicrotasks();

  assert.equal(seenRequests.length, 1);
  assert.equal(seenRequests[0]!.preferred_audio_lang, 'jpn');
  assert.equal(seenRequests[0]!.preferred_sub_lang, 'zho');
  assert.equal(seenRequests[0]!.preferred_sub_disabled, undefined);
  assert.equal(harness.controller.getSnapshot().selectedAudioIdx, 2);
  assert.equal(harness.controller.getSnapshot().selectedSubIdx, 4);

  harness.controller.dispose();
});



test('explicit detail tracks and quality apply to the first negotiation without overriding saved defaults', async () => {
  const h = createHarness({
    prefs: { ...DEFAULT_USER_PREFS, preferred_audio_lang: 'eng', preferred_sub_lang: 'eng' },
    depsOverrides: {
      buildCapability: (opts) => ({
        containers: ['cmaf'], video_codecs: ['h264'], audio_codecs: ['aac'],
        max_width: opts?.maxWidth, max_height: opts?.maxHeight, max_bitrate_bps: opts?.maxBitrateBps,
      }),
    },
  });
  h.setTrackMemory({ audio: { language: 'eng' }, subtitle: { off: false, language: 'eng' }, updatedAt: 1 });
  h.controller.loadMedia({ itemId: 201, versionId: 5, restart: false, initialPlayback: {
    audioIndex: 2, subtitleIndex: -1, qualityCap: { id: 'rung:720p-3m', width: 1280, height: 720, bitrateBps: 3_000_000 },
  } });
  await flushMicrotasks();
  assert.equal(h.sessionCalls.length, 1);
  assert.equal(h.sessionCalls[0]?.req.selection, 'version');
  assert.equal(h.sessionCalls[0]?.req.version_id, 5);
  assert.equal(h.sessionCalls[0]?.req.preferred_audio_idx, 2);
  assert.equal(h.sessionCalls[0]?.req.preferred_sub_idx, -1);
  assert.equal(h.sessionCalls[0]?.req.client?.max_height, 720);
  assert.equal(h.sessionCalls[0]?.req.client?.max_bitrate_bps, 3_000_000);
  assert.equal(h.controller.getSnapshot().selectedAudioIdx, 2);
  assert.equal(h.controller.getSnapshot().selectedSubIdx, -1);
  assert.equal(h.savedLocalPrefs.length, 0);
  h.controller.loadMedia({ itemId: 202, restart: false });
  await flushMicrotasks();
  assert.equal(h.sessionCalls[1]?.req.preferred_audio_idx, undefined);
  assert.equal(h.sessionCalls[1]?.req.client?.max_height, undefined);
  h.controller.dispose();
});

test('early duration collapse is not completion and stop fences queued seek progress', async () => {
  const h = createHarness();
  const c = h.controller;
  c.loadMedia({ itemId: 101, restart: true });
  await flushMicrotasks();
  c.onVideoPlaying();
  c.onVideoSeeked(2000, false, false);
  c.onVideoDurationChange(2000);
  c.onVideoEnded();
  h.clock.advance(8000);
  assert.equal(c.getSnapshot().ended, false);
  assert.equal(c.getSnapshot().phase, 'error');
  assert.equal(h.progressCalls.length, 0);
  assert.equal(h.stopCalls.length, 1);
  assert.equal(h.stopCalls[0]!.duration_ms, 2400000);
  assert.equal(h.stopCalls[0]!.position_ms, 2000);
  c.dispose();
});

test('natural completion cancels queued progress and ignores late pause', async () => {
  const h = createHarness();
  const c = h.controller;
  c.loadMedia({ itemId: 101, restart: true });
  await flushMicrotasks();
  c.onVideoPlaying();
  c.onVideoSeeked(2399980, false, false);
  c.onVideoEnded();
  c.onVideoPause();
  h.clock.advance(8000);
  assert.equal(c.getSnapshot().ended, true);
  assert.equal(h.progressCalls.length, 0);
  assert.equal(h.stopCalls.length, 1);
  c.dispose();
});


test('replay after completion opens a new progress session at the selected position', async (t) => {
  for (const [name, seekMs] of [['from the beginning', null], ['after seeking back', 2_390_000]] as const) {
    await t.test(name, async () => {
      const progress: PlaybackProgressRequest[] = [];
      const stops: PlaybackStopRequest[] = [];
      const h = createHarness({ apiOverrides: {
        startPlaybackSession: async (req) => {
          h.sessionCalls.push({ req });
          return makeSession({
            playback_id: String(1_200_000_000_000 + h.sessionCalls.length),
            position_ms: req.start_position_ms ?? 0,
          });
        },
        reportProgress: async (req) => { progress.push(req); },
        reportStop: async (req) => {
          stops.push(req);
          return { item_id: req.item_id, watched: true, position_ms: 0, play_count: 1, favorite: false, last_played_unix: 1 };
        },
      } });
      const c = h.controller;
      c.loadMedia({ itemId: 101, restart: false });
      await flushMicrotasks();
      const firstSession = c.getSnapshot().session!;
      c.confirmPresentation(c.getSnapshot().sessionEpoch);
      c.onVideoEnded(firstSession.duration_ms / 1000);
      assert.equal(c.getSnapshot().ended, true);
      assert.equal(stops[0]?.reason, 'completed');

      if (seekMs !== null) {
        c.onVideoSeeked(seekMs, false, true);
        assert.equal(c.getSnapshot().ended, false);
        h.clock.advance(8_000);
        assert.equal(progress.length, 1, 'seeking must not report progress on the stopped session');
        assert.equal(h.sessionCalls.length, 1, 'seeking alone must not open a new session');
      }

      c.onVideoPlay();
      await flushMicrotasks();
      const startMs = seekMs ?? 0;
      assert.equal(h.sessionCalls.length, 2);
      const replay = h.sessionCalls[1]!.req;
      assert.equal(replay.playback_id, undefined);
      assert.notEqual(replay.create_op_id, h.sessionCalls[0]!.req.create_op_id);
      assert.equal(replay.start_position_ms, startMs);
      const replayId = c.getSnapshot().session!.playback_id;
      assert.notEqual(replayId, firstSession.playback_id);

      c.onVideoPlay();
      c.confirmPresentation(c.getSnapshot().sessionEpoch);
      c.onVideoTimeUpdate(startMs + 1_000);
      h.clock.advance(8_000);
      assert.equal(h.sessionCalls.length, 2, 'attaching the replay must not open another session');
      assert.deepEqual(progress.slice(1).map((req) => [req.playback_id, req.event_seq, req.position_ms]), [
        [replayId, 1, startMs],
        [replayId, 2, startMs + 1_000],
      ]);
      c.sendStopOnce();
      assert.deepEqual(stops.map((req) => [req.playback_id, req.reason]), [
        [firstSession.playback_id, 'completed'],
        [replayId, 'normal'],
      ]);
      c.dispose();
    });
  }
});

test('presentation and stop use one sequence; retries reuse the entire terminal operation', async () => {
  const progress: PlaybackProgressRequest[] = [];
  const stops: PlaybackStopRequest[] = [];
  const h = createHarness({ apiOverrides: {
    reportProgress: async (payload) => { progress.push(payload); },
    reportStop: async (payload) => {
      stops.push(payload);
      if (stops.length === 1) throw new Error('response lost');
      return { item_id: 101, watched: true, position_ms: 0, play_count: 1, favorite: false, last_played_unix: 1 };
    },
  } });
  const c = h.controller;
  c.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  const epoch = c.getSnapshot().sessionEpoch;
  c.confirmPresentation(epoch - 1);
  assert.equal(progress.length, 0);
  c.confirmPresentation(epoch);
  c.confirmPresentation(epoch);
  assert.equal(progress.length, 1);
  c.onVideoEnded(2400);
  await flushMicrotasks();
  h.clock.advance(250);
  await flushMicrotasks();
  assert.equal(stops.length, 2);
  assert.deepEqual(stops[0], stops[1]);
  assert.equal(stops[0]!.reason, 'completed');
  assert.equal(stops[0]!.event_seq, progress[0]!.event_seq + 1);
  assert.equal(stops[0]!.playback_id, progress[0]!.playback_id);
  c.dispose();
});

test('plan mismatch refresh is bounded and retains the playback instance', async () => {
  const h = createHarness();
  const c = h.controller;
  c.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  const first = c.getSnapshot();
  assert.equal(c.handleNativeError(first.sessionEpoch, 'grid changed', { httpStatus: 409 }), 'renegotiating');
  await flushMicrotasks();
  assert.equal(h.sessionCalls[1]!.req.playback_id, first.session!.playback_id);
  assert.equal(h.sessionCalls[1]!.req.intent_revision, 2);
  assert.equal(c.handleNativeError(c.getSnapshot().sessionEpoch, 'grid changed', { httpStatus: 409 }), 'error');
  assert.equal(h.sessionCalls.length, 2);
  c.dispose();
});


test('parallel buffering requests optional remux, not forced conversion', async () => {
  const h = createHarness({ prefs: { ...DEFAULT_USER_PREFS, parallel_downloads: 3 } });
  h.controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  assert.equal(h.sessionCalls[0]!.req.client.prefer_parallel_buffering, true);
  assert.equal(h.sessionCalls[0]!.req.force_transcode, undefined);
  h.controller.dispose();
});


test('ordered parts share one viewing, support reverse seeks and stop only at the final boundary', async () => {
  const h = createHarness({ apiOverrides: {
    startPlaybackSession: async (req) => {
      h.sessionCalls.push({ req });
      const pos = req.start_position_ms ?? 9000;
      const last = pos >= 8000;
      return makeSession({ position_ms: pos, duration_ms: 12000, asset_id: last ? 502 : 501,
        part_version_id: 701, part_offset_ms: last ? 8000 : 0, part_duration_ms: last ? 4000 : 8000,
        source_start_ms: last ? 1000 : 0, intent_revision: req.intent_revision, plan_revision: h.sessionCalls.length });
    },
  } });
  const c = h.controller;
  c.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  assert.equal(c.toElementSec(9000), 1);
  assert.equal(c.toPresentationMs(1), 9000);
  assert.equal(c.toSourceMs(9000), 2000);
  c.onVideoPlaying();
  c.confirmPresentation(c.getSnapshot().sessionEpoch);
  const video = { currentTime: 1 };
  c.seekPresentation(video, 7000);
  assert.equal(video.currentTime, 1);
  await flushMicrotasks();
  assert.equal(h.sessionCalls[1]!.req.version_id, 701);
  assert.equal(h.sessionCalls[1]!.req.track_source_asset_id, 502);
  assert.equal(h.sessionCalls[1]!.req.playback_id, '1200000000000');
  assert.equal(c.getSnapshot().session?.asset_id, 501);
  c.onVideoDurationChange(8000);
  c.onVideoEnded(8);
  c.onVideoEnded(8);
  await flushMicrotasks();
  assert.equal(h.sessionCalls.length, 3);
  assert.equal(h.sessionCalls[2]!.req.start_position_ms, 8000);
  assert.equal(h.sessionCalls[2]!.req.intent_revision, 3);
  assert.equal(h.stopCalls.length, 0);
  assert.equal(c.getSnapshot().ended, false);
  c.onVideoDurationChange(4000);
  c.onVideoEnded(4);
  assert.equal(c.getSnapshot().ended, true);
  assert.deepEqual(h.stopCalls, [{ item_id: 101, position_ms: 12000, duration_ms: 12000 }]);
  c.dispose();
});

test('a truncated non-final part does not advance to the next file', async () => {
  const h = createHarness({ apiOverrides: { startPlaybackSession: async (req) => {
    h.sessionCalls.push({ req });
    return makeSession({ part_version_id: 701, part_duration_ms: 8000, position_ms: 0, duration_ms: 12000 });
  } } });
  h.controller.loadMedia({ itemId: 101, restart: true });
  await flushMicrotasks();
  h.controller.onVideoDurationChange(5600);
  h.controller.onVideoEnded(5.6);
  assert.equal(h.controller.getSnapshot().phase, 'error');
  assert.equal(h.sessionCalls.length, 1);
  assert.equal(h.stopCalls[0]?.position_ms, 5600);
  h.controller.dispose();
});

test('cross-part initial seeks stay inside the last file, including the exact end', () => {
  const session = makeSession({ part_version_id: 701, part_offset_ms: 8000, part_duration_ms: 4000, duration_ms: 12000 });
  assert.equal(initialPartPositionMs({ ...session, position_ms: 8000 }), 0);
  assert.equal(initialPartPositionMs({ ...session, position_ms: 9100 }), 1100);
  assert.equal(initialPartPositionMs({ ...session, position_ms: 12000 }), 3999);
  assert.equal(initialPartPositionMs(makeSession({ position_ms: 1000 })), 1000);
});

test('PlayerController mountVideo manages adapter attach, Safari HLS fallback, PiP, download meter, and teardown without React effects', async () => {
  const events: string[] = [];
  const createdContexts: Array<{ ctx: PlaybackAdapterContext; forceSafariHls: boolean }> = [];

  const harness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({
          session_id: harness.sessionCalls.length,
          item_id: req.item_id,
          parallel_limit: 4,
          position_ms: req.start_position_ms ?? 15_000,
        });
      },
    },
    depsOverrides: {
      createAdapter: (ctx, options): PlaybackAdapter => {
        const forceSafariHls = Boolean(options?.forceSafariHls);
        createdContexts.push({ ctx, forceSafariHls });
        const kind = forceSafariHls ? 'safari_hls' : 'mse';
        return {
          kind,
          attach() {
            events.push(`attach:${kind}:${ctx.parallelDownloads}`);
          },
          selectAudioTrack: () => false,
          selectVideoVariant: () => false,
          dispose() {
            events.push(`dispose:${kind}`);
          },
        };
      },
    },
  });
  const { controller } = harness;
  controller.setParallelDownloads(3);

  // Negotiate before mounting <video>; mounting afterwards attaches immediately.
  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  assert.deepEqual(events, []);

  const video = createFakeVideo({ canPlayHls: true });
  controller.mountVideo(video.asHtmlVideoElement());
  assert.deepEqual(events, ['attach:mse:3']);

  // DownloadMeter receives bytes recorded through adapter callback and resets per session.
  const meter1 = controller.getDownloadMeter();
  createdContexts[0]!.ctx.onBytes(16_384);
  assert.notEqual(meter1.bytesPerSecond(), null);

  // PiP events and playbackRate stay synced with the mounted element.
  video.emit('enterpictureinpicture');
  assert.equal(controller.getSnapshot().isPip, true);
  video.emit('leavepictureinpicture');
  assert.equal(controller.getSnapshot().isPip, false);
  controller.updatePlaybackRate(1.75);
  assert.equal(video.playbackRate, 1.75);

  // MSE fallback to Safari HLS disposes MSE adapter and attaches Safari HLS adapter on the same epoch.
  createdContexts[0]!.ctx.onFallback('mse_unsupported', undefined, true);
  assert.deepEqual(events, ['attach:mse:3', 'dispose:mse', 'attach:safari_hls:3']);
  assert.equal(createdContexts[1]!.forceSafariHls, true);

  // Switching media tears down current adapter and replaces the download meter.
  controller.loadMedia({ itemId: 102, restart: true });
  await flushMicrotasks();
  assert.notEqual(controller.getDownloadMeter(), meter1);
  assert.deepEqual(events, [
    'attach:mse:3',
    'dispose:mse',
    'attach:safari_hls:3',
    'dispose:safari_hls',
    'attach:mse:3',
  ]);

  // Unmounting video tears down adapter and PiP listeners cleanly.
  controller.mountVideo(null);
  assert.equal(video.listenerCount('enterpictureinpicture'), 0);
  assert.equal(video.listenerCount('leavepictureinpicture'), 0);
  assert.deepEqual(events.at(-1), 'dispose:mse');

  controller.dispose();
});

test('DirectPlaybackAdapter and SafariHlsPlaybackAdapter handle initial seek, rVFC confirmation, unsupported HLS, and dispose', () => {
  const video = createFakeVideo({ canPlayHls: false, withRvfc: true });
  let confirmed = 0;
  let metaSeen: { durationSec: number; videoHeight: number } | null = null;
  let unsupportedMsg = '';
  const prefs = { volume: 0.7, muted: false, playbackRate: 1.25 };

  const baseCtx = (overrides: Partial<PlaybackAdapterContext> = {}): PlaybackAdapterContext => ({
    video: video.asHtmlVideoElement(),
    session: makeSession({ tier: 'direct_play', stream_url: '/media/v1/direct/501.mp4' }),
    resolvedUrl: '/media/v1/direct/501.mp4',
    startSec: 25,
    parallelDownloads: 1,
    initialAudioTrackIdx: undefined,
    resolveUrl: (raw) => raw,
    getPlaybackPrefs: () => prefs,
    isStillCurrent: () => true,
    onBytes: () => {},
    onPresentationConfirmed: () => {
      confirmed += 1;
    },
    onLoadedMetadata: (durationSec, videoHeight) => {
      metaSeen = { durationSec, videoHeight };
    },
    onReady: () => {},
    onVideoVariantChanged: () => {},
    onFallback: () => {},
    onError: () => {},
    onUnsupported: (msg) => {
      unsupportedMsg = msg;
    },
    ...overrides,
  });

  // 1) Direct Play with startSec > 0 uses preload='metadata', defers play() until
  //    loadedmetadata applies currentTime = startSec, confirms via rVFC, and cleans up on dispose.
  const factory = createDefaultPlaybackAdapter(() => null);
  const direct = factory(baseCtx());
  assert.equal(direct instanceof DirectPlaybackAdapter, true);
  direct.attach();
  assert.equal(video.src, '/media/v1/direct/501.mp4');
  assert.equal(video.preload, 'metadata');
  assert.equal(video.volume, 0.7);
  assert.equal(video.playbackRate, 1.25);
  assert.equal(video.playCount, 0, 'resume attach must defer play() until loadedmetadata sets currentTime');

  video.emit('loadedmetadata');
  assert.equal(video.currentTime, 25);
  assert.equal(video.playCount, 1, 'play() runs immediately after currentTime = startSec in loadedmetadata');
  assert.deepEqual(metaSeen, { durationSec: 120, videoHeight: 1080 });

  video.emit('playing');
  assert.equal(confirmed, 0);
  assert.equal(video.frameCallbacks.size, 1);
  const [frameId, cb] = [...video.frameCallbacks.entries()][0]!;
  video.frameCallbacks.delete(frameId);
  cb();
  assert.equal(confirmed, 1);
  assert.ok(frameId > 0);

  direct.dispose();
  assert.equal(video.pauseCount, 1);
  assert.equal(video.removedSrcCount, 1);
  assert.equal(video.loadCount, 1);
  assert.equal(video.listenerCount('playing'), 0);
  assert.equal(video.listenerCount('loadedmetadata'), 0);

  // 1b) Direct Play with startSec === 0 calls play() immediately on attach.
  const directFromZero = factory(baseCtx({ startSec: 0 }));
  directFromZero.attach();
  assert.equal(video.playCount, 2);
  directFromZero.dispose();

  // 2) Safari HLS reports unsupported when browser lacks native HLS, without touching video.src.
  const hlsCtx = baseCtx({
    session: makeSession({ tier: 'cmaf_remux', stream_url: '/media/v1/remux/501/master.m3u8' }),
    resolvedUrl: '/media/v1/remux/501/master.m3u8',
  });
  const safariUnsupported = factory(hlsCtx);
  assert.equal(safariUnsupported instanceof SafariHlsPlaybackAdapter, true);
  safariUnsupported.attach();
  assert.match(unsupportedMsg, /不支持/);
  assert.equal(video.src, '');
  safariUnsupported.dispose();
  assert.equal(video.loadCount, 2); // never attached, so no spurious load()

  // 3) Safari HLS with startSec > 0 also defers play() until loadedmetadata and cancels pending rVFC on dispose.
  video.canPlayHls = true;
  video.currentTime = 0;
  const playCountBeforeSafari = video.playCount;
  const safari = factory(hlsCtx, { forceSafariHls: true });
  safari.attach();
  assert.equal(video.src, '/media/v1/remux/501/master.m3u8');
  assert.equal(video.preload, 'metadata');
  assert.equal(video.playCount, playCountBeforeSafari);
  video.emit('loadedmetadata');
  assert.equal(video.currentTime, 25);
  assert.equal(video.playCount, playCountBeforeSafari + 1);
  video.emit('playing');
  assert.equal(video.frameCallbacks.size, 1);
  safari.dispose();
  assert.equal(video.cancelledFrames.length, 1);
  assert.equal(confirmed, 1);
});

test('RecoveryBudget bounds one-shot fallbacks and resets cleanly on part switch vs media load', () => {
  const budget = new RecoveryBudget();
  assert.equal(budget.directPlayFailed, false);
  assert.equal(budget.consumeDirectPlayFallback(), true);
  assert.equal(budget.directPlayFailed, true);
  assert.equal(budget.consumeDirectPlayFallback(), false);

  assert.equal(budget.consumePlanRefresh(), true);
  assert.equal(budget.consumePlanRefresh(), false);

  assert.equal(budget.rejectWasmCodec('FLAC'), true);
  assert.equal(budget.rejectWasmCodec('flac'), false);
  assert.equal(budget.rejectWasmCodec(undefined), false);
  assert.deepEqual(budget.filterWasmCodecs(['flac', 'opus']), ['opus']);

  assert.equal(budget.hasRefreshedGrant('ticket-1'), false);
  budget.markGrantRefreshed('ticket-1');
  assert.equal(budget.hasRefreshedGrant('ticket-1'), true);
  assert.equal(budget.hasRefreshedGrant('ticket-2'), false);

  // Part switch resets direct-play failure only while preserving session-level recovery caps.
  budget.resetForPartSwitch();
  assert.equal(budget.directPlayFailed, false);
  assert.equal(budget.consumeDirectPlayFallback(), true);
  assert.equal(budget.consumePlanRefresh(), false);
  assert.deepEqual(budget.filterWasmCodecs(['flac', 'opus']), ['opus']);
  assert.equal(budget.hasRefreshedGrant('ticket-1'), true);

  // Full media load resets every recovery budget atomically.
  budget.resetForMediaLoad();
  assert.equal(budget.directPlayFailed, false);
  assert.equal(budget.consumePlanRefresh(), true);
  assert.deepEqual(budget.filterWasmCodecs(['flac', 'opus']), ['flac', 'opus']);
  assert.equal(budget.hasRefreshedGrant('ticket-1'), false);
});

test('computeTimelineOffsets and computeSubtitleOffsetMs unify preroll, part, and source-start math', () => {
  const empty = computeTimelineOffsets(null);
  assert.deepEqual(empty, {
    prerollMs: 0,
    partOffsetMs: 0,
    sourceStartMs: 0,
    mediaSessionPrerollMs: 0,
  });
  assert.equal(computeSubtitleOffsetMs(null, 250), 250);

  const session = makeSession({
    part_offset_ms: 120_000,
    source_start_ms: 5_000,
    native_stream: {
      duration_ms: 600_000,
      grid_duration_ms: 2_000,
      preroll_ms: 300,
      video_variants: [],
      audio_tracks: [],
    },
  });
  const offsets = computeTimelineOffsets(session);
  assert.deepEqual(offsets, {
    prerollMs: 300,
    partOffsetMs: 120_000,
    sourceStartMs: 5_000,
    mediaSessionPrerollMs: -119_700,
  });
  // Primary server subtitle: user + preroll - sourceStart
  assert.equal(computeSubtitleOffsetMs(session, 500), 500 + 300 - 5_000);
  // Primary local subtitle: user + preroll - partOffset
  assert.equal(computeSubtitleOffsetMs(session, 500, { isLocal: true }), 500 + 300 - 120_000);
});

test('PlayerController mountVideo binds and cleans up <video> media DOM events directly', async () => {
  const harness = createHarness();
  const { controller } = harness;
  const video = createFakeVideo({ canPlayHls: false });

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  controller.mountVideo(video.asHtmlVideoElement());

  // Media events drive controller state directly without React JSX handlers.
  video.playbackRate = 1;
  controller.updatePlaybackRate(1.5);
  video.emit('play');
  assert.equal(controller.getSnapshot().paused, false);
  assert.equal(video.playbackRate, 1.5);

  video.currentTime = 42.5;
  video.emit('timeupdate');
  assert.equal(controller.getLatestPositionMs(), 42_500);

  video.videoHeight = 1080;
  video.emit('resize');
  assert.equal(controller.getSnapshot().videoHeightPx, 1080);

  video.emit('pause');
  assert.equal(controller.getSnapshot().paused, true);

  // Unmounting removes every bound media and PiP event listener cleanly.
  controller.mountVideo(null);
  for (const ev of [
    'play',
    'waiting',
    'playing',
    'canplay',
    'pause',
    'error',
    'loadeddata',
    'timeupdate',
    'durationchange',
    'resize',
    'seeked',
    'ended',
    'enterpictureinpicture',
    'leavepictureinpicture',
  ]) {
    assert.equal(video.listenerCount(ev), 0, `expected zero '${ev}' listeners after unmount`);
  }

  controller.dispose();
});

test('PlayerController awaits ensureCapabilitiesWarmed before buildCapability on initial negotiation', async () => {
  const events: string[] = [];
  const warmDef = createDeferred<void>();

  const harness = createHarness({
    depsOverrides: {
      ensureCapabilitiesWarmed: () => {
        events.push('warm-start');
        return warmDef.promise.then(() => {
          events.push('warm-done');
        });
      },
      buildCapability: () => {
        events.push('build-capability');
        return {
          video_codecs: ['h264'],
          audio_codecs: ['aac'],
          containers: ['cmaf'],
          supports_10bit: false,
          supports_hdr: false,
        };
      },
    },
  });

  harness.controller.loadMedia({ itemId: 101, restart: false });
  assert.deepEqual(events, ['warm-start']);
  assert.equal(harness.sessionCalls.length, 0);

  warmDef.resolve();
  await flushMicrotasks();

  assert.deepEqual(events, ['warm-start', 'warm-done', 'build-capability']);
  assert.equal(harness.sessionCalls.length, 1);
  harness.controller.dispose();
});

test('PlayerController exposes isDirectPcmActive and returns adapter setNightMode status', async () => {
  const nightCalls: boolean[] = [];
  let pcmActive = true;
  let nightReturn = true;

  const harness = createHarness({
    depsOverrides: {
      createAdapter: (ctx) => ({
        kind: 'mse',
        attach() {
          ctx.onReady();
        },
        selectAudioTrack: () => false,
        selectVideoVariant: () => false,
        isDirectPcmActive: () => pcmActive,
        setNightMode: (enabled) => {
          nightCalls.push(enabled);
          return nightReturn;
        },
        dispose() {},
      }),
    },
  });

  const video = createFakeVideo({ canPlayHls: false });
  harness.controller.mountVideo(video.asHtmlVideoElement());
  harness.controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.equal(harness.controller.isDirectPcmActive(), true);
  assert.equal(harness.controller.setNightMode(true), true);
  assert.deepEqual(nightCalls, [true]);

  nightReturn = false;
  assert.equal(harness.controller.setNightMode(true), false);

  pcmActive = false;
  assert.equal(harness.controller.isDirectPcmActive(), false);
  harness.controller.dispose();
  assert.equal(harness.controller.isDirectPcmActive(), false);
});

test('PlayerController coordinates nightMode across Direct-PCM attaching, episode switch to DirectPlay/CMAF, and back to Direct-PCM', async () => {
  const enhancerEvents: string[] = [];
  let enhancerCreated = 0;
  const adapterNightCalls: Array<{ session: number; enabled: boolean }> = [];
  let adapterIdx = 0;
  let nextAdapterMode: 'pcm_attaching' | 'direct_play' | 'pcm_ready' = 'pcm_attaching';
  let triggerPcmReady: (() => void) | null = null;
  let pcmActive = false;
  let pcmPending = true;

  const harness = createHarness({
    depsOverrides: {
      createAudioEnhancer: () => {
        enhancerCreated += 1;
        let mode: 'off' | 'night' = 'off';
        return {
          getMode: () => mode,
          apply(_video, next) {
            mode = next;
            enhancerEvents.push(`apply:${next}`);
            return true;
          },
          destroy() {
            enhancerEvents.push('destroy');
          },
        };
      },
      createAdapter: (ctx) => {
        const idx = ++adapterIdx;
        const mode = nextAdapterMode;
        if (mode === 'pcm_attaching') {
          pcmActive = false;
          pcmPending = true;
        } else if (mode === 'pcm_ready') {
          pcmActive = true;
          pcmPending = false;
        } else {
          pcmActive = false;
          pcmPending = false;
        }
        return {
          kind: mode === 'direct_play' ? 'direct' : 'mse',
          attach() {
            if (mode === 'pcm_attaching') {
              triggerPcmReady = () => {
                pcmActive = true;
                pcmPending = false;
                ctx.onReady();
              };
            } else {
              ctx.onReady();
            }
          },
          selectAudioTrack: () => false,
          selectVideoVariant: () => false,
          isDirectPcmActive: () => pcmActive,
          isDirectPcmPending: () => pcmPending,
          setNightMode: (enabled) => {
            adapterNightCalls.push({ session: idx, enabled });
            return true;
          },
          dispose() {},
        };
      },
    },
  });

  const video = createFakeVideo({ canPlayHls: false });
  harness.controller.mountVideo(video.asHtmlVideoElement());

  // 1. Load Episode 1 with Direct-PCM still in 'attaching' state, enable night mode:
  //    MUST NOT create an idle VideoAudioEnhancer AudioContext!
  harness.controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  assert.equal(harness.controller.getSnapshot().phase, 'attaching');
  assert.equal(harness.controller.setNightMode(true), true);
  assert.equal(harness.controller.getSnapshot().nightMode, true);
  assert.equal(enhancerCreated, 0, 'must never create idle VideoAudioEnhancer during Direct-PCM attaching');
  assert.deepEqual(adapterNightCalls, [{ session: 1, enabled: true }]);

  // Direct-PCM finishes attaching -> still zero VideoAudioEnhancer allocations.
  triggerPcmReady!();
  assert.equal(enhancerCreated, 0);

  // 2. Switch to Episode 2 (DirectPlay / CMAF) -> nightMode automatically wires VideoAudioEnhancer!
  nextAdapterMode = 'direct_play';
  harness.controller.loadMedia({ itemId: 102, restart: false });
  await flushMicrotasks();
  assert.equal(harness.controller.getSnapshot().nightMode, true);
  assert.equal(enhancerCreated, 1);
  assert.equal(enhancerEvents[enhancerEvents.length - 1], 'apply:night');

  // 3. Switch to Episode 3 (Direct-PCM) -> VideoAudioEnhancer true-bypasses to 'off' while PcmAudioEngine runs nightMode!
  nextAdapterMode = 'pcm_ready';
  harness.controller.loadMedia({ itemId: 103, restart: false });
  await flushMicrotasks();
  assert.equal(enhancerCreated, 1);
  assert.equal(enhancerEvents[enhancerEvents.length - 1], 'apply:off');
  assert.ok(adapterNightCalls.some((c) => c.session === 3 && c.enabled === true));

  harness.controller.dispose();
  assert.equal(harness.controller.getSnapshot().nightMode, false);
  assert.equal(enhancerEvents[enhancerEvents.length - 1], 'destroy');
});

test('PlayerController ignores pre-seek timeupdate(0) while phase is attaching so resume position is never corrupted', async () => {
  const harness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({ position_ms: 185_000 });
      },
    },
  });
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.equal(controller.getSnapshot().phase, 'attaching');
  assert.equal(controller.getLatestPositionMs(), 185_000);

  // Browser emits an initial timeupdate(0) on src attach before the resume seek completes.
  controller.onVideoTimeUpdate(0);
  assert.equal(
    controller.getLatestPositionMs(),
    185_000,
    'timeupdate during attaching must not clobber resume position',
  );

  // Fallback during attaching must still renegotiate from the true 185_000ms resume target.
  const epoch = controller.getSnapshot().sessionEpoch;
  controller.handleNativeFallback(epoch, 'init_422', { httpStatus: 422 }, false);
  await flushMicrotasks();
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, 185_000);

  // Once ready, timeupdate updates latestPosMs normally.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  assert.equal(controller.getSnapshot().phase, 'ready');
  controller.onVideoTimeUpdate(186_500);
  assert.equal(controller.getLatestPositionMs(), 186_500);

  controller.dispose();
});

test('PlayerController auto_skip_intro advances attach startSec past intro marker before attach with zero t=0 fetch and skips once', async () => {
  const attachedStartSecs: number[] = [];
  const harness = createHarness({
    prefs: { ...DEFAULT_USER_PREFS, auto_skip_intro: true },
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({
          session_id: harness.sessionCalls.length,
          item_id: req.item_id,
          position_ms: req.start_position_ms ?? 0,
          markers: [
            { kind: 'intro', start_ms: 0, end_ms: 90_000, title: 'Opening' },
          ],
        });
      },
    },
    depsOverrides: {
      createAdapter: (ctx): PlaybackAdapter => {
        attachedStartSecs.push(ctx.startSec);
        return {
          kind: 'mse',
          attach() {},
          selectAudioTrack: () => false,
          selectVideoVariant: () => false,
          dispose() {},
        };
      },
    },
  });
  const { controller } = harness;
  const video = createFakeVideo();
  controller.mountVideo(video.asHtmlVideoElement());

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.deepEqual(attachedStartSecs, [90], 'adapter must attach directly at intro marker end_ms');
  assert.equal(controller.getLatestPositionMs(), 90_000);
  assert.equal(controller.playbackClock.getPositionMs(), 90_000);
  assert.equal(controller.getSnapshot().session?.position_ms, 90_000);
  assert.deepEqual(controller.getSnapshot().initialAutoSkip, {
    marker: { kind: 'intro', start_ms: 0, end_ms: 90_000, title: 'Opening' },
    key: 'intro:0:90000',
    fromMs: 0,
  });

  // If user seeks back into the intro (e.g. Undo) and renegotiates, the same marker is NOT re-skipped.
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);
  controller.seekPresentation(video.asHtmlVideoElement(), 5_000);
  controller.requestRenegotiate();
  await flushMicrotasks();
  assert.deepEqual(attachedStartSecs, [90, 5]);
  assert.equal(controller.getLatestPositionMs(), 5_000);

  controller.dispose();
});

test('PlayerController suppresses duplicate seeked progress report for initial resume seek while reporting user seeks', async () => {
  const harness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({ position_ms: 180_000 });
      },
    },
    depsOverrides: {
      createAdapter: (): PlaybackAdapter => ({
        kind: 'direct',
        attach() {},
        selectAudioTrack: () => false,
        selectVideoVariant: () => false,
        dispose() {},
      }),
    },
  });
  const { controller, clock } = harness;
  const video = createFakeVideo();
  controller.mountVideo(video.asHtmlVideoElement());

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // Initial resume seek emits seeked at 180s -> MUST NOT schedule duplicate progress POST.
  video.currentTime = 180;
  video.emit('seeked');
  clock.advance(500);
  assert.equal(harness.progressCalls.length, 0);

  // Subsequent user seek emits seeked -> MUST report progress normally.
  video.currentTime = 240;
  video.emit('seeked');
  clock.advance(350);
  assert.equal(harness.progressCalls.length, 1);
  assert.equal(harness.progressCalls[0]!.position_ms, 240_000);

  controller.dispose();
});

test('PlayerController debounces rapid key-repeat seeks on Direct Play and Safari HLS while committing isolated seeks at 0ms', async () => {
  const writes: number[] = [];
  const harness = createHarness({
    apiOverrides: {
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({ tier: 'direct_play', position_ms: 100_000 });
      },
    },
    depsOverrides: {
      createAdapter: (): PlaybackAdapter => ({
        kind: 'direct',
        attach() {},
        selectAudioTrack: () => false,
        selectVideoVariant: () => false,
        dispose() {},
      }),
    },
  });
  const { controller, clock } = harness;
  const video = createFakeVideo();
  controller.mountVideo(video.asHtmlVideoElement());
  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  controller.handleAttachReady(controller.getSnapshot().sessionEpoch);

  const trackedVideo = {
    _t: 100,
    get currentTime() {
      return this._t;
    },
    set currentTime(val: number) {
      this._t = val;
      writes.push(val);
    },
  };

  // First isolated seek commits immediately (0ms).
  controller.seekByPresentation(trackedVideo, 10_000);
  assert.deepEqual(writes, [110]);
  assert.equal(controller.getLatestPositionMs(), 110_000);

  // Rapid key-repeat seeks inside 320ms window accumulate visually without hammering video.currentTime.
  clock.advance(40);
  controller.seekByPresentation(trackedVideo, 10_000);
  clock.advance(40);
  controller.seekByPresentation(trackedVideo, 10_000);
  clock.advance(40);
  controller.seekByPresentation(trackedVideo, 10_000);
  assert.deepEqual(writes, [110], 'rapid follow-up seeks must not hammer video.currentTime');
  assert.equal(controller.getLatestPositionMs(), 140_000);

  // Stale timeupdate while debounce timer is armed must not clobber accumulated target.
  controller.onVideoTimeUpdate(110_500);
  assert.equal(controller.getLatestPositionMs(), 140_000);

  // After 120ms trailing debounce settles, video.currentTime writes once to 140s.
  clock.advance(120);
  assert.deepEqual(writes, [110, 140]);
  assert.equal(controller.getLatestPositionMs(), 140_000);

  controller.dispose();
});

test('PlayerController reuses fresh QueryCache metadata and preserves seriesEpisodes across same-series episode switches for 1-RTT track memory', async () => {
  const clockNow = { ms: 1_700_000_000_000 };
  const queryCache = new QueryCache({ now: () => clockNow.ms });
  let capFetches = 0;
  let itemFetches = 0;
  let epFetches = 0;

  queryCache.setQueryData('playback-capabilities', {
    api_version: 'v1',
    media_base_path: '/media/v1',
    ticket_query_param: 'ticket',
    ticket_max_ttl_ms: 3_600_000,
    rendition_ladder: [
      { name: '1080p', width: 1920, height: 1080, bitrate_bps: 8_000_000 },
    ],
  });
  queryCache.setQueryData(['item', 101], makeItemDetail({ id: 101, series_id: 50, item_num: 2 }));
  queryCache.setQueryData(['series-episodes', 50], {
    items: [
      makeEpisodeSummary(100, 1, 1),
      makeEpisodeSummary(101, 1, 2),
      makeEpisodeSummary(102, 1, 3),
    ],
    total: 3,
  });

  const harness = createHarness({
    apiOverrides: {
      getPlaybackCapabilities: async () => {
        capFetches += 1;
        return {
          api_version: 'v1',
          media_base_path: '/media/v1',
          ticket_query_param: 'ticket',
          ticket_max_ttl_ms: 3_600_000,
          rendition_ladder: [],
        } as unknown as Awaited<ReturnType<PlayerApiLike['getPlaybackCapabilities']>>;
      },
      getItem: async (id) => {
        itemFetches += 1;
        return makeItemDetail({ id, series_id: 50, item_num: id === 102 ? 3 : 2 });
      },
      getSeriesEpisodes: async () => {
        epFetches += 1;
        return { items: [], total: 0 };
      },
      startPlaybackSession: async (req) => {
        harness.sessionCalls.push({ req });
        return makeSession({
          session_id: harness.sessionCalls.length,
          item_id: req.item_id,
          selected_audio_idx: req.preferred_audio_lang === 'jpn' ? 1 : 0,
        });
      },
    },
    depsOverrides: {
      queryCache,
      loadTrackMemory: (_itemId, seriesId) =>
        seriesId === 50
          ? { audio: { language: 'jpn', title: 'Japanese', codec: 'aac', channels: 2 }, updatedAt: 1 }
          : null,
    },
  });
  const { controller } = harness;

  // 1) Capabilities, item 101, and series 50 episodes all hit QueryCache with ZERO network fetches.
  controller.loadCapabilities();
  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.equal(capFetches, 0, 'fresh playback-capabilities must reuse QueryCache');
  assert.equal(itemFetches, 0, 'fresh item detail must reuse QueryCache');
  assert.equal(epFetches, 0, 'fresh series-episodes must reuse QueryCache');
  assert.equal(controller.getSnapshot().renditionLadder.length, 1);
  assert.equal(controller.getSnapshot().seriesEpisodes.length, 3);
  assert.equal(harness.sessionCalls.length, 1);
  assert.equal(harness.sessionCalls[0]!.req.preferred_audio_lang, 'jpn');

  // 2) Switch to uncached episode 102 in the SAME series WITHOUT passing seriesId:
  //    preserved seriesEpisodes must supply seriesId=50 BEFORE startNegotiation (1-RTT, zero renegotiation, zero getSeriesEpisodes)!
  controller.loadMedia({ itemId: 102, restart: false });
  assert.equal(controller.getSnapshot().seriesEpisodes.length, 3);
  assert.equal(controller.getSnapshot().previousEpisode?.id, 101);
  assert.equal(controller.getSnapshot().nextEpisode, null);
  await flushMicrotasks();

  assert.equal(itemFetches, 1, 'uncached episode 102 fetches item detail once');
  assert.equal(epFetches, 0, 'same-series switch must not refetch series episodes');
  assert.equal(harness.sessionCalls.length, 2, 'zero post-attach renegotiation');
  assert.equal(harness.sessionCalls[1]!.req.preferred_audio_lang, 'jpn');
  assert.equal(controller.getSnapshot().selectedAudioIdx, 1);

  controller.dispose();
});


