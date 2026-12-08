import assert from 'node:assert/strict';
import test from 'node:test';
import type { SignedMediaTicket } from '../../types.ts';
import {
  DEFAULT_TICKET_REFRESH_LEAD_MS,
  MIN_TICKET_REFRESH_DELAY_MS,
  TicketRefresher,
  type TicketTimerHandle,
} from './ticketRefresher.ts';

interface ScheduledTimer {
  readonly id: number;
  readonly delayMs: number;
  readonly callback: () => void;
  cleared: boolean;
}

function createFakeScheduler() {
  let nextId = 1;
  const timers: ScheduledTimer[] = [];

  const setTimeoutFn = (callback: () => void, delayMs: number): TicketTimerHandle => {
    const entry: ScheduledTimer = {
      id: nextId++,
      delayMs,
      callback,
      cleared: false,
    };
    timers.push(entry);
    return entry.id as unknown as TicketTimerHandle;
  };

  const clearTimeoutFn = (handle: TicketTimerHandle): void => {
    const id = handle as unknown as number;
    const entry = timers.find((item) => item.id === id);
    if (entry) entry.cleared = true;
  };

  const activeTimers = () => timers.filter((item) => !item.cleared);

  return { timers, setTimeoutFn, clearTimeoutFn, activeTimers };
}

function makeTicket(overrides: Partial<SignedMediaTicket> = {}): SignedMediaTicket {
  return {
    Ticket: 'initial.ticket.mac',
    ItemId: 'movie-1',
    PathPrefix: '/emby/Videos/movie-1/',
    ExpiresUnix: 1_700_000_900,
    TtlSeconds: 900,
    ...overrides,
  };
}

test('TicketRefresher rewrites scoped URLs, strips legacy tokens, and ignores out-of-scope or untrusted URLs', () => {
  const scheduler = createFakeScheduler();
  const initial = makeTicket();
  const refresher = new TicketRefresher({
    initialTicket: initial,
    pathPrefix: '/emby/Videos/movie-1/',
    baseOrigin: 'https://goby.example',
    now: () => 1_700_000_000_000,
    setTimeoutFn: scheduler.setTimeoutFn,
    clearTimeoutFn: scheduler.clearTimeoutFn,
    issueTicket: async () => initial,
  });

  try {
    assert.deepEqual(refresher.currentTicket(), initial);

    // Rewrites absolute same-origin URL under pathPrefix, stripping api_key/X-Emby-Token/stale goby_ticket.
    const rewrittenAbs = refresher.rewriteUrl(
      'https://goby.example/emby/Videos/movie-1/hls2/s1/multiaudio/video/seg-001.m4s?PlaySessionId=ps1&api_key=permanent&X-Emby-Token=leak&goby_ticket=old',
    );
    const parsedAbs = new URL(rewrittenAbs);
    assert.equal(parsedAbs.origin, 'https://goby.example');
    assert.equal(parsedAbs.pathname, '/emby/Videos/movie-1/hls2/s1/multiaudio/video/seg-001.m4s');
    assert.equal(parsedAbs.searchParams.get('PlaySessionId'), 'ps1');
    assert.equal(parsedAbs.searchParams.get('api_key'), null);
    assert.equal(parsedAbs.searchParams.get('X-Emby-Token'), null);
    assert.deepEqual(parsedAbs.searchParams.getAll('goby_ticket'), ['initial.ticket.mac']);

    // Rewrites relative /Videos/... URL by normalizing to /emby/Videos/...
    const rewrittenRel = refresher.rewriteUrl('/Videos/movie-1/src-1/Subtitles/3/0/Stream.sup?Api_Key=secret');
    const parsedRel = new URL(rewrittenRel);
    assert.equal(parsedRel.pathname, '/emby/Videos/movie-1/src-1/Subtitles/3/0/Stream.sup');
    assert.equal(parsedRel.searchParams.get('Api_Key'), null);
    assert.equal(parsedRel.searchParams.get('goby_ticket'), 'initial.ticket.mac');

    // Out-of-scope paths remain untouched.
    const imageUrl = 'https://goby.example/emby/Items/movie-1/Images/Primary?api_key=permanent';
    assert.equal(refresher.rewriteUrl(imageUrl), imageUrl);

    // Segment boundary: /emby/Videos/movie-10/ must not match /emby/Videos/movie-1/
    const otherMovieUrl = 'https://goby.example/emby/Videos/movie-10/master.m3u8?api_key=permanent';
    assert.equal(refresher.rewriteUrl(otherMovieUrl), otherMovieUrl);

    // Cross-origin, protocol-relative, credentialed, and non-HTTP URLs never receive the ticket.
    for (const untrusted of [
      'https://evil.example/emby/Videos/movie-1/master.m3u8?api_key=secret',
      '//evil.example/emby/Videos/movie-1/master.m3u8',
      'http://goby.example/emby/Videos/movie-1/master.m3u8',
      'https://user:pass@goby.example/emby/Videos/movie-1/master.m3u8',
      'blob:https://goby.example/1234-5678',
    ]) {
      assert.equal(refresher.rewriteUrl(untrusted), untrusted);
    }
  } finally {
    refresher.dispose();
  }
});

test('TicketRefresher schedules renewal 2 minutes before expiry, updates URLs seamlessly, and clamps short delays >= 30s', async () => {
  const scheduler = createFakeScheduler();
  let currentNowMs = 1_700_000_000_000; // 1,700,000,000s
  const refreshedEvents: SignedMediaTicket[] = [];
  let issueCalls = 0;

  const initial = makeTicket({
    Ticket: 'ticket-v1.mac',
    ExpiresUnix: 1_700_000_900, // +900s (15 min)
  });
  const renewed = makeTicket({
    Ticket: 'ticket-v2.mac',
    ExpiresUnix: 1_700_001_680, // +900s from 780s mark
  });
  const shortLived = makeTicket({
    Ticket: 'ticket-v3.mac',
    ExpiresUnix: 1_700_001_600, // Only 40s from renewed time -> lead makes target negative -> must clamp to 30s
  });

  const refresher = new TicketRefresher({
    initialTicket: initial,
    pathPrefix: '/emby/Videos/movie-1/',
    baseOrigin: 'https://goby.example',
    now: () => currentNowMs,
    setTimeoutFn: scheduler.setTimeoutFn,
    clearTimeoutFn: scheduler.clearTimeoutFn,
    onRefresh: (ticket) => refreshedEvents.push(ticket),
    issueTicket: async () => {
      issueCalls += 1;
      return issueCalls === 1 ? renewed : shortLived;
    },
  });

  try {
    // 900s TTL - 120s lead = 780s = 780,000 ms
    assert.equal(scheduler.timers.length, 1);
    assert.equal(scheduler.timers[0].delayMs, 900_000 - DEFAULT_TICKET_REFRESH_LEAD_MS);

    // Advance clock to renewal trigger and fire timer
    currentNowMs += 780_000;
    scheduler.timers[0].callback();
    await new Promise((resolve) => setImmediate(resolve));

    assert.equal(issueCalls, 1);
    assert.deepEqual(refresher.currentTicket(), renewed);
    assert.deepEqual(refreshedEvents, [renewed]);

    // Outgoing segment URLs now carry the renewed ticket
    const segUrl = refresher.rewriteUrl(
      'https://goby.example/emby/Videos/movie-1/hls2/s1/multiaudio/video/seg-130.m4s?goby_ticket=ticket-v1.mac',
    );
    assert.equal(new URL(segUrl).searchParams.get('goby_ticket'), 'ticket-v2.mac');

    // Second timer scheduled for next 13 minutes (780,000 ms)
    assert.equal(scheduler.timers.length, 2);
    assert.equal(scheduler.timers[1].delayMs, 780_000);

    // Fire second renewal returning a short-lived ticket -> next delay must clamp >= 30s
    currentNowMs = 1_700_001_560_000;
    scheduler.timers[1].callback();
    await new Promise((resolve) => setImmediate(resolve));

    assert.equal(issueCalls, 2);
    assert.equal(refresher.currentTicket().Ticket, 'ticket-v3.mac');
    assert.equal(scheduler.timers.length, 3);
    assert.equal(scheduler.timers[2].delayMs, MIN_TICKET_REFRESH_DELAY_MS);
  } finally {
    refresher.dispose();
  }
});

test('TicketRefresher survives transient renewal failures without losing the active ticket and retries cleanly', async () => {
  const scheduler = createFakeScheduler();
  const currentNowMs = 1_700_000_000_000;
  const errors: unknown[] = [];
  let attempts = 0;

  const initial = makeTicket({ Ticket: 'ticket-initial.mac', ExpiresUnix: 1_700_000_900 });
  const recovered = makeTicket({ Ticket: 'ticket-recovered.mac', ExpiresUnix: 1_700_001_800 });

  const refresher = new TicketRefresher({
    initialTicket: initial,
    pathPrefix: '/emby/Videos/movie-1/',
    baseOrigin: 'https://goby.example',
    now: () => currentNowMs,
    setTimeoutFn: scheduler.setTimeoutFn,
    clearTimeoutFn: scheduler.clearTimeoutFn,
    onError: (err) => errors.push(err),
    issueTicket: async () => {
      attempts += 1;
      if (attempts === 1) {
        throw new Error('temporary network failure');
      }
      return recovered;
    },
  });

  try {
    // First renewal fails -> retains initial ticket and schedules retry >= 30s
    const failedResult = await refresher.refreshNow();
    assert.equal(failedResult, null);
    assert.equal(errors.length, 1);
    assert.equal(refresher.currentTicket().Ticket, 'ticket-initial.mac');
    assert.equal(
      new URL(
        refresher.rewriteUrl('https://goby.example/emby/Videos/movie-1/master.m3u8'),
      ).searchParams.get('goby_ticket'),
      'ticket-initial.mac',
    );
    const activeAfterFail = scheduler.activeTimers();
    assert.equal(activeAfterFail.length, 1);
    assert.equal(activeAfterFail[0].delayMs, MIN_TICKET_REFRESH_DELAY_MS);

    // Retry fires and succeeds
    activeAfterFail[0].callback();
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(attempts, 2);
    assert.equal(refresher.currentTicket().Ticket, 'ticket-recovered.mac');
    assert.equal(
      new URL(
        refresher.rewriteUrl('https://goby.example/emby/Videos/movie-1/master.m3u8'),
      ).searchParams.get('goby_ticket'),
      'ticket-recovered.mac',
    );
  } finally {
    refresher.dispose();
  }
});

test('TicketRefresher dispose cancels pending timers, aborts in-flight renewals, and ignores late resolutions', async () => {
  const scheduler = createFakeScheduler();
  let capturedSignal: AbortSignal | undefined;
  let resolveLate!: (ticket: SignedMediaTicket) => void;
  const refreshed: SignedMediaTicket[] = [];

  const initial = makeTicket({ Ticket: 'ticket-initial.mac', ExpiresUnix: 1_700_000_900 });
  const lateTicket = makeTicket({ Ticket: 'ticket-late.mac', ExpiresUnix: 1_700_002_000 });

  const refresher = new TicketRefresher({
    initialTicket: initial,
    pathPrefix: '/emby/Videos/movie-1/',
    baseOrigin: 'https://goby.example',
    now: () => 1_700_000_000_000,
    setTimeoutFn: scheduler.setTimeoutFn,
    clearTimeoutFn: scheduler.clearTimeoutFn,
    onRefresh: (ticket) => refreshed.push(ticket),
    issueTicket: (signal) => {
      capturedSignal = signal;
      return new Promise<SignedMediaTicket>((resolve) => {
        resolveLate = resolve;
      });
    },
  });

  assert.equal(scheduler.activeTimers().length, 1);

  const pending = refresher.refreshNow();
  assert.ok(capturedSignal, 'issueTicket should receive an AbortSignal');
  assert.equal(capturedSignal.aborted, false);

  // Dispose while renewal is in flight
  refresher.dispose();
  assert.equal(refresher.isDisposed(), true);
  assert.equal(capturedSignal.aborted, true);
  assert.equal(scheduler.activeTimers().length, 0);

  // Late resolution after dispose must not mutate state or schedule new timers
  resolveLate(lateTicket);
  const result = await pending;
  assert.equal(result, null);
  assert.equal(refresher.currentTicket().Ticket, 'ticket-initial.mac');
  assert.deepEqual(refreshed, []);
  assert.equal(scheduler.activeTimers().length, 0);

  // Subsequent refreshNow and dispose calls are safe no-ops
  assert.equal(await refresher.refreshNow(), null);
  refresher.dispose();
  assert.equal(scheduler.activeTimers().length, 0);
});
