import assert from 'node:assert/strict';
import test from 'node:test';
import type {
  AuthSession,
  PlaybackEvent,
  PlaybackSession,
} from '../../types.ts';
import {
  DEFAULT_HEARTBEAT_INTERVAL_MS,
  ProgressReporter,
  TICKS_PER_SECOND,
  type ProgressApi,
  type ProgressEventType,
  type ProgressMediaSnapshot,
} from './ProgressReporter.ts';

interface RecordedReport {
  event: ProgressEventType;
  payload: PlaybackEvent;
}

function makeAuth(token = 'tok-1'): AuthSession {
  return {
    serverUrl: 'https://goby.local',
    AccessToken: token,
    ServerId: 'srv-1',
    User: { Id: 'user-1', Name: 'Alice' },
  };
}

function makeSession(playSessionId = 'play-1'): PlaybackSession {
  return {
    info: { PlaySessionId: playSessionId, MediaSources: [] },
    source: { Id: 'src-1', ItemId: 'item-1', RunTimeTicks: 600 * TICKS_PER_SECOND },
    url: 'https://goby.local/emby/Videos/item-1/master.m3u8',
    method: 'Transcode',
    startTimeTicks: 0,
    timelineOffsetSeconds: 0,
  };
}

function createDeferred(): { promise: Promise<void>; resolve: () => void; reject: (err: unknown) => void } {
  let resolve!: () => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<void>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

test('ProgressReporter serializes Started -> Progress -> Stopped -> ActiveEncodings strictly in order', async () => {
  const order: string[] = [];
  const startedGate = createDeferred();
  const progressGate = createDeferred();
  const stopGate = createDeferred();
  const retired: Array<{ itemId: string; done: Promise<void> }> = [];
  let inFlight = 0;
  let maxInFlight = 0;

  const api: ProgressApi = {
    matchesSession: () => true,
    reportPlayback: async (event, payload) => {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      order.push(`begin:${event}${payload.EventName ? `:${payload.EventName}` : ''}`);
      if (event === 'Started') await startedGate.promise;
      else if (event === 'Progress') await progressGate.promise;
      else if (event === 'Stopped') await stopGate.promise;
      order.push(`end:${event}${payload.EventName ? `:${payload.EventName}` : ''}`);
      inFlight -= 1;
    },
    stopActiveEncoding: async (playSessionId) => {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      order.push(`delete:${playSessionId}`);
      inFlight -= 1;
    },
    trackPlaybackRetirement: (itemId, _owner, done) => {
      retired.push({ itemId, done });
    },
  };

  let media: ProgressMediaSnapshot = {
    isPaused: false,
    isMuted: false,
    volume: 0.75,
    playbackRate: 1,
  };

  const reporter = new ProgressReporter(
    {
      itemId: 'item-1',
      session: makeSession('play-serial'),
      owner: makeAuth(),
      selection: { audioStreamIndex: 1, subtitleStreamIndex: 3 },
      generation: 7,
      initialPositionSec: 12,
    },
    { api, readMediaSnapshot: () => media },
  );

  const pStart = reporter.reportStarted(12);
  const pSeek = reporter.reportProgress('Seek', { positionSec: 45 });
  const pStop = reporter.stopNow(90);

  // Only Started should be in-flight until it resolves.
  await Promise.resolve();
  assert.deepEqual(order, ['begin:Started']);

  startedGate.resolve();
  await pStart;
  await Promise.resolve();
  assert.deepEqual(order, ['begin:Started', 'end:Started', 'begin:Progress:Seek']);

  progressGate.resolve();
  await pSeek;
  await Promise.resolve();
  assert.deepEqual(order, [
    'begin:Started',
    'end:Started',
    'begin:Progress:Seek',
    'end:Progress:Seek',
    'begin:Stopped',
  ]);

  stopGate.resolve();
  await pStop;

  assert.deepEqual(order, [
    'begin:Started',
    'end:Started',
    'begin:Progress:Seek',
    'end:Progress:Seek',
    'begin:Stopped',
    'end:Stopped',
    'delete:play-serial',
  ]);
  assert.equal(maxInFlight, 1);
  assert.equal(retired.length, 1);
  assert.equal(retired[0].itemId, 'item-1');
  await retired[0].done;
});

test('ProgressReporter throttles TimeUpdate heartbeats to 4s while playing and skips while paused', async () => {
  const reports: RecordedReport[] = [];
  let now = 10_000;
  let paused = false;

  const api: ProgressApi = {
    matchesSession: () => true,
    reportPlayback: async (event, payload) => {
      reports.push({ event, payload });
    },
    stopActiveEncoding: async () => undefined,
    trackPlaybackRetirement: () => undefined,
  };

  const reporter = new ProgressReporter(
    {
      itemId: 'item-hb',
      session: makeSession('play-hb'),
      owner: makeAuth(),
      selection: {},
    },
    {
      api,
      now: () => now,
      readMediaSnapshot: () => ({
        isPaused: paused,
        isMuted: false,
        volume: 1,
        playbackRate: 1,
      }),
    },
  );

  // Before Started -> ignored
  await reporter.maybeReportHeartbeat(5);
  assert.equal(reports.length, 0);

  await reporter.reportStarted(10);
  assert.equal(reports.length, 1);
  assert.equal(reports[0].event, 'Started');

  // 2s later (< 4s) -> throttled
  now += 2_000;
  await reporter.maybeReportHeartbeat(12);
  assert.equal(reports.length, 1);

  // 3999ms total (< 4s) -> still throttled
  now += 1_999;
  await reporter.maybeReportHeartbeat(14);
  assert.equal(reports.length, 1);

  // Exactly 4000ms -> emits TimeUpdate
  now += 1;
  await reporter.maybeReportHeartbeat(14);
  assert.equal(reports.length, 2);
  assert.equal(reports[1].event, 'Progress');
  assert.equal(reports[1].payload.EventName, 'TimeUpdate');
  assert.equal(reports[1].payload.PositionTicks, 14 * TICKS_PER_SECOND);

  // Paused after another 10s -> skipped
  paused = true;
  now += DEFAULT_HEARTBEAT_INTERVAL_MS * 2.5;
  await reporter.maybeReportHeartbeat(20);
  assert.equal(reports.length, 2);

  // Unpaused -> eligible immediately since >= 4s have passed
  paused = false;
  await reporter.maybeReportHeartbeat(21);
  assert.equal(reports.length, 3);
  assert.equal(reports[2].payload.EventName, 'TimeUpdate');
  assert.equal(reports[2].payload.PositionTicks, 21 * TICKS_PER_SECOND);
});

test('ProgressReporter enforces idempotent single Started and single Stopped with pre-start undefined PositionTicks', async () => {
  const reports: RecordedReport[] = [];
  const deletes: string[] = [];
  let retirements = 0;

  const api: ProgressApi = {
    matchesSession: () => true,
    reportPlayback: async (event, payload) => {
      reports.push({ event, payload });
    },
    stopActiveEncoding: async (id) => {
      deletes.push(id);
    },
    trackPlaybackRetirement: () => {
      retirements += 1;
    },
  };

  // Case 1: Stopped before Started -> PositionTicks must be undefined, Stopped fires once
  let beforeStopCalls = 0;
  const unstarted = new ProgressReporter(
    {
      itemId: 'item-pre',
      session: makeSession('play-pre'),
      owner: makeAuth(),
      selection: {},
      initialPositionSec: 30,
    },
    {
      api,
      readMediaSnapshot: () => ({
        isPaused: true,
        isMuted: false,
        volume: 0.8,
        playbackRate: 1,
      }),
    },
  );

  const s1 = unstarted.stopNow(30, { beforeStop: () => { beforeStopCalls += 1; } });
  const s2 = unstarted.stopNow(35, { beforeStop: () => { beforeStopCalls += 1; } });
  assert.equal(s1, s2);
  await s1;

  // Trying to start or progress after stop is ignored
  await unstarted.reportStarted(40);
  await unstarted.reportProgress('Seek', { positionSec: 45 });

  assert.equal(beforeStopCalls, 1);
  assert.equal(reports.length, 1);
  assert.equal(reports[0].event, 'Stopped');
  assert.equal(reports[0].payload.PositionTicks, undefined);
  assert.deepEqual(deletes, ['play-pre']);
  assert.equal(retirements, 1);

  // Case 2: Started called twice only emits once; Stopped called twice emits once
  reports.length = 0;
  deletes.length = 0;
  retirements = 0;

  const active = new ProgressReporter(
    {
      itemId: 'item-act',
      session: makeSession('play-act'),
      owner: makeAuth(),
      selection: {},
    },
    {
      api,
      readMediaSnapshot: () => ({
        isPaused: false,
        isMuted: false,
        volume: 0.8,
        playbackRate: 1,
      }),
    },
  );

  await active.reportStarted(5);
  await active.reportStarted(8);
  await Promise.all([active.stopNow(50), active.stopNow(55)]);

  assert.deepEqual(
    reports.map((entry) => entry.event),
    ['Started', 'Stopped'],
  );
  assert.equal(reports[0].payload.PositionTicks, 5 * TICKS_PER_SECOND);
  assert.equal(reports[1].payload.PositionTicks, 50 * TICKS_PER_SECOND);
  assert.deepEqual(deletes, ['play-act']);
  assert.equal(retirements, 1);
});

test('ProgressReporter emits Pause, Unpause, Seek, and SubtitleTrackChange event names with updated stream selection', async () => {
  const reports: RecordedReport[] = [];
  let paused = false;

  const api: ProgressApi = {
    matchesSession: () => true,
    reportPlayback: async (event, payload) => {
      reports.push({ event, payload });
    },
    stopActiveEncoding: async () => undefined,
    trackPlaybackRetirement: () => undefined,
  };

  const reporter = new ProgressReporter(
    {
      itemId: 'item-ev',
      session: makeSession('play-ev'),
      owner: makeAuth(),
      selection: { audioStreamIndex: 1, subtitleStreamIndex: -1 },
    },
    {
      api,
      readMediaSnapshot: () => ({
        isPaused: paused,
        isMuted: true,
        volume: 0.5,
        playbackRate: 1.25,
      }),
    },
  );

  await reporter.reportStarted(0);
  paused = true;
  await reporter.reportProgress('Pause', { positionSec: 25 });
  paused = false;
  await reporter.reportProgress('Unpause', { positionSec: 25 });
  await reporter.reportProgress('Seek', { positionSec: 120 });

  reporter.updateSelection({ audioStreamIndex: 1, subtitleStreamIndex: 5 });
  await reporter.reportProgress('SubtitleTrackChange', { positionSec: 121 });

  assert.deepEqual(
    reports.map((entry) => [
      entry.event,
      entry.payload.EventName ?? null,
      entry.payload.PositionTicks,
      entry.payload.SubtitleStreamIndex,
      entry.payload.IsPaused,
    ]),
    [
      ['Started', null, 0, -1, false],
      ['Progress', 'Pause', 25 * TICKS_PER_SECOND, -1, true],
      ['Progress', 'Unpause', 25 * TICKS_PER_SECOND, -1, false],
      ['Progress', 'Seek', 120 * TICKS_PER_SECOND, -1, false],
      ['Progress', 'SubtitleTrackChange', 121 * TICKS_PER_SECOND, 5, false],
    ],
  );
  assert.equal(reports[0].payload.IsMuted, true);
  assert.equal(reports[0].payload.VolumeLevel, 50);
  assert.equal(reports[0].payload.PlaybackRate, 1.25);
});

test('ProgressReporter isolates transport errors, deduplicates error notifications, and skips stale auth sessions', async () => {
  const calls: string[] = [];
  let shouldFail = true;
  let sessionMatches = true;
  let errorNotified = 0;
  let recoveredNotified = 0;

  const api: ProgressApi = {
    matchesSession: () => sessionMatches,
    reportPlayback: async (event, payload) => {
      calls.push(`report:${event}:${payload.EventName ?? ''}`);
      if (shouldFail) throw new Error('network down');
    },
    stopActiveEncoding: async (id) => {
      calls.push(`delete:${id}`);
      throw new Error('delete timeout');
    },
    trackPlaybackRetirement: () => undefined,
  };

  const reporter = new ProgressReporter(
    {
      itemId: 'item-err',
      session: makeSession('play-err'),
      owner: makeAuth(),
      selection: {},
    },
    {
      api,
      readMediaSnapshot: () => ({
        isPaused: false,
        isMuted: false,
        volume: 0.8,
        playbackRate: 1,
      }),
      onReportError: () => {
        errorNotified += 1;
      },
      onReportRecovered: () => {
        recoveredNotified += 1;
      },
    },
  );

  // Two consecutive failures should only notify once and never reject the queue.
  await reporter.reportStarted(1);
  await reporter.reportProgress('Seek', { positionSec: 10 });
  assert.equal(errorNotified, 1);
  assert.equal(recoveredNotified, 0);

  // Recovery clears error flag and notifies recovery.
  shouldFail = false;
  await reporter.reportProgress('Pause', { positionSec: 15 });
  assert.equal(recoveredNotified, 1);

  // Even if Stopped fails and ActiveEncodings delete throws, stopNow resolves cleanly and runs delete.
  shouldFail = true;
  await reporter.stopNow(20);
  assert.equal(errorNotified, 2);
  assert.deepEqual(calls, [
    'report:Started:',
    'report:Progress:Seek',
    'report:Progress:Pause',
    'report:Stopped:',
    'delete:play-err',
  ]);

  // If auth session no longer matches, neither reportPlayback nor stopActiveEncoding runs.
  calls.length = 0;
  sessionMatches = false;
  const stale = new ProgressReporter(
    {
      itemId: 'item-stale',
      session: makeSession('play-stale'),
      owner: makeAuth('old-token'),
      selection: {},
    },
    {
      api,
      readMediaSnapshot: () => ({
        isPaused: false,
        isMuted: false,
        volume: 0.8,
        playbackRate: 1,
      }),
    },
  );
  await stale.reportStarted(0);
  await stale.stopNow(5);
  assert.deepEqual(calls, []);
});
