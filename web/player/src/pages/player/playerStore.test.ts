import assert from 'node:assert/strict';
import test from 'node:test';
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
import type { TrackMemoryEntry } from '../../lib/trackMemory.ts';
import {
  initialPartPositionMs,
  PlayerController,
  type NativePlayerHandle,
  type PlayerApiLike,
  type PlayerControllerDeps,
  type PlaybackPhase,
  type TimerHandle,
} from './playerStore.ts';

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

  controller.handleAttachReady(attachingSnap.sessionAttachedEpoch, [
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
  const harness = createHarness();
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  const epoch1 = controller.getSnapshot().sessionAttachedEpoch;
  const hotSwitchedTracks: number[] = [];
  let allowHotSwitch = true;
  const mockNativePlayer: NativePlayerHandle = {
    selectAudioTrack: (idx) => {
      hotSwitchedTracks.push(idx);
      return allowHotSwitch;
    },
    selectVideoVariant: () => true,
  };
  assert.equal(controller.registerNativePlayer(epoch1, mockNativePlayer), true);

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
  controller.onVideoTimeUpdate(88_000);
  const renegRes = controller.selectAudioTrack(0);
  assert.equal(renegRes.mode, 'renegotiate');
  assert.equal(controller.getSnapshot().negotiatedAudioIdx, 0);
  assert.equal(controller.getSnapshot().renegotiateCount, 1);
  await flushMicrotasks();

  assert.equal(harness.sessionCalls.length, 2);
  assert.equal(harness.sessionCalls[1]!.req.preferred_audio_idx, 0);
  assert.equal(harness.sessionCalls[1]!.req.start_position_ms, 88_000);

  controller.dispose();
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
  const harness = createHarness();
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  const epoch1 = controller.getSnapshot().sessionAttachedEpoch;
  const variantSelections: Array<'auto' | number> = [];
  const mockNativePlayer: NativePlayerHandle = {
    selectAudioTrack: () => false,
    selectVideoVariant: (target) => {
      variantSelections.push(target);
      return true;
    },
  };
  controller.registerNativePlayer(epoch1, mockNativePlayer);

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
  controller.onVideoTimeUpdate(120_000);
  clock.advance(4_000_000); // past expires_at_unix_ms (1_700_003_600_000)
  const epoch1 = controller.getSnapshot().sessionAttachedEpoch;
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
  const epoch2 = controller.getSnapshot().sessionAttachedEpoch;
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
  const epoch3 = controller.getSnapshot().sessionAttachedEpoch;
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

test('PlayerController coordinates transport state, buffering debounce, heartbeats, seeked progress, stop, and dispose', async () => {
  const harness = createHarness();
  const { controller, clock } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();
  controller.handleAttachReady(controller.getSnapshot().sessionAttachedEpoch);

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
  controller.onVideoTimeUpdate(5_000);
  controller.flushProgressOnUnload();
  controller.flushProgressOnUnload();
  assert.equal(harness.keepaliveCalls.length, 1);
  assert.deepEqual(harness.keepaliveCalls[0], {
    item_id: 102,
    position_ms: 5_000,
    paused: true,
  });

  controller.dispose();
});

test('PlayerController auto-selects hot-switchable preferred audio track without extra renegotiation RTT', async () => {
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
    },
  });
  const { controller } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  assert.equal(harness.sessionCalls.length, 1);
  assert.equal(controller.getSnapshot().phase, 'attaching');
  assert.equal(controller.getSnapshot().selectedAudioIdx, 1);
  assert.equal(
    controller.consumePendingInitialAudioTrackIdx(controller.getSnapshot().sessionAttachedEpoch),
    1,
  );
  // Consuming a second time returns undefined.
  assert.equal(
    controller.consumePendingInitialAudioTrackIdx(controller.getSnapshot().sessionAttachedEpoch),
    undefined,
  );

  controller.dispose();
});

test('PlayerController respects manual track selection over late series memory and caps ticket refresh to once per session', async () => {
  const itemDef = createDeferred<ItemDetail>();
  const harness = createHarness({
    apiOverrides: {
      getItem: () => itemDef.promise,
    },
  });
  const { controller, clock } = harness;

  controller.loadMedia({ itemId: 101, restart: false });
  await flushMicrotasks();

  // User explicitly selects audio track 0 and subtitle track 0 before item detail resolves.
  controller.selectSubtitleTrack(0);
  const epoch1 = controller.getSnapshot().sessionAttachedEpoch;
  controller.registerNativePlayer(epoch1, {
    selectAudioTrack: () => true,
    selectVideoVariant: () => true,
  });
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
    fixedHarness.controller.getSnapshot().sessionAttachedEpoch,
    'segment_403',
    { httpStatus: 403 },
  );
  assert.equal(firstOutcome, 'renegotiating');
  await flushMicrotasks();
  assert.equal(fixedHarness.sessionCalls.length, 2);

  const secondOutcome = fixedHarness.controller.handleNativeError(
    fixedHarness.controller.getSnapshot().sessionAttachedEpoch,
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

  // Schedule BIF prefetch after loadeddata; fires after 250ms.
  controller.scheduleBifPrefetch();
  clock.advance(250);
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
