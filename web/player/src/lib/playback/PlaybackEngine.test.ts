import assert from 'node:assert/strict';
import test from 'node:test';
import type {
  AuthSession,
  MediaItem,
  MediaStream,
  PlaybackEvent,
  PlaybackSession,
} from '../../types.ts';
import {
  isClientPGSDisabled,
  resetClientSubtitleCircuitBreakers,
} from '../subtitles/subtitleCapabilities.ts';
import type { ResolvedSubtitleTrack } from '../subtitles/SubtitleController.ts';
import { PlaybackEngine } from './PlaybackEngine.ts';
import {
  TICKS_PER_SECOND,
  type ProgressApi,
  type ProgressEventType,
} from './ProgressReporter.ts';
import type {
  PlaybackNegotiationParams,
  PlaybackNegotiationResult,
} from './types.ts';

function makeAuth(token = 'tok-1'): AuthSession {
  return {
    serverUrl: 'https://goby.local',
    AccessToken: token,
    ServerId: 'srv-1',
    User: { Id: 'user-1', Name: 'Alice' },
  };
}

function makeItem(id = 'item-1', durationSec = 1200): MediaItem {
  return {
    Id: id,
    Name: `Video ${id}`,
    Type: 'Episode',
    RunTimeTicks: durationSec * TICKS_PER_SECOND,
  };
}

function makeStreams(): MediaStream[] {
  return [
    { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
    { Index: 1, Type: 'Audio', Codec: 'aac', Language: 'jpn' },
    { Index: 2, Type: 'Audio', Codec: 'aac', Language: 'eng' },
    {
      Index: 3,
      Type: 'Subtitle',
      Codec: 'webvtt',
      Language: 'chi',
      IsTextSubtitleStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.vtt',
    },
    {
      Index: 4,
      Type: 'Subtitle',
      Codec: 'webvtt',
      Language: 'eng',
      IsTextSubtitleStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/4/0/Stream.vtt',
    },
    {
      Index: 5,
      Type: 'Subtitle',
      Codec: 'hdmv_pgs_subtitle',
      Language: 'chi',
      IsTextSubtitleStream: false,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/5/0/Stream.sup',
    },
    {
      Index: 7,
      Type: 'Subtitle',
      Codec: 'dvd_subtitle',
      Language: 'eng',
      IsTextSubtitleStream: false,
      DeliveryMethod: 'Encode',
    },
  ];
}

function makeSession(
  playSessionId: string,
  options: {
    method?: PlaybackSession['method'];
    streams?: MediaStream[];
    externalPgsSubtitles?: Record<number, string>;
  } = {},
): PlaybackSession {
  const disablePgs = isClientPGSDisabled();
  return {
    info: { PlaySessionId: playSessionId, MediaSources: [] },
    source: {
      Id: 'src-1',
      ItemId: 'item-1',
      RunTimeTicks: 1200 * TICKS_PER_SECOND,
      DefaultAudioStreamIndex: 1,
      DefaultSubtitleStreamIndex: -1,
      MediaStreams: options.streams ?? makeStreams(),
    },
    url: `https://goby.local/emby/Videos/item-1/stream?PlaySessionId=${playSessionId}`,
    method: options.method ?? 'DirectPlay',
    startTimeTicks: 0,
    timelineOffsetSeconds: 0,
    externalPgsSubtitles:
      options.externalPgsSubtitles ??
      (disablePgs
        ? undefined
        : {
            5: 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/5/0/Stream.sup?api_key=tok-1',
          }),
  };
}

function createHarness() {
  const reports: Array<{ event: ProgressEventType; payload: PlaybackEvent }> = [];
  const deletes: string[] = [];
  const negotiations: PlaybackNegotiationParams[] = [];
  const attachedSubtitles: Array<{ track: ResolvedSubtitleTrack; generation: number }> = [];
  const auth = makeAuth();

  const progressApi: ProgressApi = {
    matchesSession: (owner) => owner.AccessToken === auth.AccessToken,
    reportPlayback: async (event, payload) => {
      reports.push({ event, payload });
    },
    stopActiveEncoding: async (playSessionId) => {
      deletes.push(playSessionId);
    },
    trackPlaybackRetirement: () => undefined,
  };

  return { reports, deletes, negotiations, attachedSubtitles, auth, progressApi };
}

test('PlaybackEngine drives full FSM lifecycle and satisfies useSyncExternalStore snapshot stability', async () => {
  resetClientSubtitleCircuitBreakers();
  const h = createHarness();
  let seq = 0;

  const engine = new PlaybackEngine({
    progressApi: h.progressApi,
    getAuthSession: () => h.auth,
    negotiate: async (params) => {
      h.negotiations.push(params);
      seq += 1;
      return {
        session: makeSession(`play-${seq}`),
        intro: { from: 30, to: 120 },
        credits: [{ from: 1140, to: 1200 }],
        hasNextEpisode: true,
        autoSkip: false,
        autoNext: false,
      };
    },
    onSubtitleTrackAttached: (track, _session, generation) => {
      h.attachedSubtitles.push({ track, generation });
    },
  });

  // Snapshot is referentially stable between mutations
  const initialSnap = engine.getSnapshot();
  assert.equal(initialSnap.phase, 'idle');
  assert.equal(engine.getSnapshot(), initialSnap);

  const phases: string[] = [];
  const unsubscribe = engine.subscribe(() => {
    phases.push(engine.getSnapshot().phase);
  });

  const started = await engine.start(makeItem('ep-1'), { quality: 'original' }, { positionSec: 15 });
  assert.equal(started, true);
  assert.equal(engine.getSnapshot().phase, 'opening');
  assert.equal(engine.getSnapshot().generation, 1);

  // Native recovery -> opening -> playing -> buffering -> paused -> playing -> ended
  assert.equal(engine.beginNativeRecovery(1), true);
  assert.equal(engine.getSnapshot().phase, 'recovering_native');
  assert.equal(engine.completeNativeRecovery(1), true);
  assert.equal(engine.getSnapshot().phase, 'opening');

  assert.equal(engine.onMediaPlaying(15, 1), true);
  assert.equal(engine.getSnapshot().phase, 'playing');

  assert.equal(engine.onMediaBuffering(1), true);
  assert.equal(engine.getSnapshot().phase, 'buffering');

  assert.equal(engine.onMediaPaused(20, 1), true);
  assert.equal(engine.getSnapshot().phase, 'paused');

  assert.equal(engine.onMediaPlaying(20, 1), true);
  assert.equal(engine.getSnapshot().phase, 'playing');

  // Time update enters intro window
  const tick = engine.onTimeUpdate(45, 0.5, 1);
  assert.ok(tick);
  assert.equal(tick.state.inIntro, true);
  assert.equal(engine.getSnapshot().introCredits.inIntro, true);

  assert.equal(engine.onMediaEnded(1200, 1), true);
  assert.equal(engine.getSnapshot().phase, 'ended');
  assert.equal(engine.getSnapshot().ended, true);

  await engine.dispose();
  assert.equal(engine.getSnapshot().disposed, true);
  unsubscribe();

  assert.deepEqual(phases, [
    'negotiating',
    'opening',
    'recovering_native',
    'opening',
    'playing',
    'buffering',
    'paused',
    'playing',
    'playing',
    'ended',
    'idle',
  ]);
  assert.deepEqual(
    h.reports.map((entry) => [entry.event, entry.payload.EventName ?? null]),
    [
      ['Started', null],
      ['Progress', 'Pause'],
      ['Progress', 'Unpause'],
      ['Stopped', null],
    ],
  );
  // Stopped fired only once even though dispose() ran after onMediaEnded()
  assert.deepEqual(h.deletes, ['play-1']);
});

test('PlaybackEngine aborts stale negotiations and never overwrites active session or fires Stopped for stale generation', async () => {
  resetClientSubtitleCircuitBreakers();
  const h = createHarness();
  let resolveFirst!: (result: PlaybackNegotiationResult) => void;
  let resolveSecond!: (result: PlaybackNegotiationResult) => void;
  let firstSignal!: AbortSignal;
  let call = 0;

  const engine = new PlaybackEngine({
    progressApi: h.progressApi,
    getAuthSession: () => h.auth,
    negotiate: async (params) => {
      call += 1;
      if (call === 1) {
        firstSignal = params.signal;
        return new Promise<PlaybackNegotiationResult>((resolve) => {
          resolveFirst = resolve;
        });
      }
      return new Promise<PlaybackNegotiationResult>((resolve) => {
        resolveSecond = resolve;
      });
    },
  });

  const p1 = engine.start(makeItem('ep-1'), { quality: '1080p' });
  const p2 = engine.start(makeItem('ep-2'), { quality: '720p' });

  // First negotiation signal must be aborted immediately when second starts
  assert.equal(firstSignal.aborted, true);

  // Even if the first negotiation resolves late, it must not overwrite gen 2 or emit Stopped
  resolveSecond({ session: makeSession('play-gen-2') });
  assert.equal(await p2, true);
  assert.equal(engine.getSnapshot().generation, 2);
  assert.equal(engine.getSnapshot().session?.info.PlaySessionId, 'play-gen-2');

  resolveFirst({ session: makeSession('play-gen-1-stale') });
  assert.equal(await p1, false);

  // Active session must remain gen 2 and stale gen 1 events must be ignored
  assert.equal(engine.getSnapshot().generation, 2);
  assert.equal(engine.getSnapshot().session?.info.PlaySessionId, 'play-gen-2');
  assert.equal(engine.onMediaPlaying(10, 1), false);
  assert.equal(h.reports.length, 0);
  assert.equal(h.deletes.length, 0);

  await engine.dispose();
});

test('PlaybackEngine switches Off <-> VTT <-> External PGS in-place and renegotiates for burn-in, audio, or quality', async () => {
  resetClientSubtitleCircuitBreakers();
  const h = createHarness();
  let seq = 0;

  const engine = new PlaybackEngine({
    progressApi: h.progressApi,
    getAuthSession: () => h.auth,
    negotiate: async (params) => {
      h.negotiations.push(params);
      seq += 1;
      return { session: makeSession(`play-${seq}`) };
    },
    onSubtitleTrackAttached: (track, _session, generation) => {
      h.attachedSubtitles.push({ track, generation });
    },
  });

  await engine.start(makeItem('ep-1'), {
    quality: 'original',
    audioStreamIndex: 1,
    subtitleStreamIndex: -1,
  });
  engine.onMediaPlaying(42, 1);
  assert.equal(h.negotiations.length, 1);

  // 1. In-place switch: Off (-1) -> External VTT (3)
  const toVtt = await engine.selectStreams({ subtitleStreamIndex: 3 });
  assert.equal(toVtt.action, 'in-place-subtitle');
  assert.equal(toVtt.activeSubtitle?.mode, 'vtt');
  assert.equal(h.negotiations.length, 1);
  assert.equal(engine.getSnapshot().generation, 1);

  // 2. In-place switch: External VTT (3) -> External PGS (5)
  const toPgs = await engine.selectStreams({ subtitleStreamIndex: 5 });
  assert.equal(toPgs.action, 'in-place-subtitle');
  assert.equal(toPgs.activeSubtitle?.mode, 'pgs');
  assert.equal(h.negotiations.length, 1);

  // 3. Same track -> noop
  const same = await engine.selectStreams({ subtitleStreamIndex: 5 });
  assert.equal(same.action, 'noop');
  assert.equal(h.negotiations.length, 1);

  // 4. Burn-in subtitle (7) -> must renegotiate!
  const toBurn = await engine.selectStreams({ subtitleStreamIndex: 7 });
  assert.equal(toBurn.action, 'renegotiated');
  assert.equal(toBurn.subtitleDecision?.reason, 'burn-in');
  assert.equal(h.negotiations.length, 2);
  assert.equal(engine.getSnapshot().generation, 2);
  assert.equal(engine.getSnapshot().activeSubtitle.mode, 'burn');
  assert.equal(h.negotiations[1].positionSec, 42);

  // 5. Audio track switch -> must renegotiate!
  engine.onMediaPlaying(60, 2);
  const toAudio = await engine.selectStreams({ audioStreamIndex: 2 });
  assert.equal(toAudio.action, 'renegotiated');
  assert.equal(h.negotiations.length, 3);
  assert.equal(engine.getSnapshot().generation, 3);
  assert.equal(engine.getSnapshot().selection.audioStreamIndex, 2);
  assert.equal(h.negotiations[2].positionSec, 60);

  // 6. Quality switch -> must renegotiate!
  const toQuality = await engine.selectStreams({ quality: '720p' });
  assert.equal(toQuality.action, 'renegotiated');
  assert.equal(h.negotiations.length, 4);
  assert.equal(engine.getSnapshot().selection.quality, '720p');

  await engine.dispose();

  // Verify SubtitleTrackChange was emitted for the two in-place switches
  const subChanges = h.reports.filter(
    (entry) => entry.payload.EventName === 'SubtitleTrackChange',
  );
  assert.deepEqual(
    subChanges.map((entry) => entry.payload.SubtitleStreamIndex),
    [3, 5],
  );
});

test('PlaybackEngine tripPgsCircuitBreaker disables client PGS and renegotiates once into server burn-in', async () => {
  resetClientSubtitleCircuitBreakers();
  const h = createHarness();
  let seq = 0;

  const engine = new PlaybackEngine({
    progressApi: h.progressApi,
    getAuthSession: () => h.auth,
    negotiate: async (params) => {
      h.negotiations.push(params);
      seq += 1;
      return { session: makeSession(`play-pgs-${seq}`) };
    },
  });

  await engine.start(makeItem('ep-pgs'), { subtitleStreamIndex: 5 });
  engine.onMediaPlaying(88, 1);
  assert.equal(engine.getSnapshot().activeSubtitle.mode, 'pgs');
  assert.equal(isClientPGSDisabled(), false);

  // Trip circuit breaker twice on same session -> only triggers once
  assert.equal(engine.tripPgsCircuitBreaker(1), true);
  assert.equal(engine.tripPgsCircuitBreaker(1), false);
  assert.equal(isClientPGSDisabled(), true);

  // Wait for triggered renegotiation to finish
  await new Promise((resolve) => setTimeout(resolve, 10));

  assert.equal(h.negotiations.length, 2);
  assert.equal(h.negotiations[1].positionSec, 88);
  assert.equal(engine.getSnapshot().generation, 2);
  assert.equal(engine.getSnapshot().activeSubtitle.mode, 'burn');

  await engine.dispose();
  resetClientSubtitleCircuitBreakers();
});
