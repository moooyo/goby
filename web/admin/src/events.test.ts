import assert from 'node:assert/strict';
import test from 'node:test';
import { AdminClient } from './api/adminClient.ts';
import {
  RealtimeEventClient,
  type EventSourceLike,
} from '@goby/shared/realtimeEvents';
import type { RealtimeEvent } from '@goby/shared/generated/v1Types';

class FakeAdminES implements EventSourceLike {
  static instances: FakeAdminES[] = [];
  readyState = 0;
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  readonly url: string;

  constructor(url: string) {
    this.url = url;
    FakeAdminES.instances.push(this);
  }

  close(): void {
    this.readyState = 2;
  }
  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.({});
  }
  emitMessage(payload: unknown): void {
    this.onmessage?.({ data: JSON.stringify(payload) });
  }
  emitError(): void {
    this.readyState = 2;
    this.onerror?.({});
  }
}

test('AdminClient.getEventsUrl omits access_token on same-origin cookie auth and encodes it cross-origin', () => {
  const client = new AdminClient('https://ops.example.com/');
  assert.equal(client.getEventsUrl(), null);
  client.setSession('adm-tok+1');
  assert.equal(
    client.getEventsUrl(),
    'https://ops.example.com/api/v1/events?access_token=adm-tok%2B1',
  );
  client.clearSession();
  assert.equal(client.getEventsUrl(), null);

  const sameOrigin = new AdminClient('');
  sameOrigin.setSession('adm-tok+1');
  assert.equal(
    sameOrigin.getEventsUrl('https://goby.local'),
    'https://goby.local/api/v1/events',
  );
});

test('RealtimeEventClient dispatches admin SSE telemetry signals, triggers onReconnect, and halts on revocation', (t) => {
  FakeAdminES.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const events: RealtimeEvent[] = [];
  const revoked: string[] = [];
  let reconnects = 0;

  const rt = new RealtimeEventClient({
    getUrl: () => 'http://127.0.0.1:8096/api/v1/events',
    onEvent: (ev) => events.push(ev),
    onReconnect: () => {
      reconnects += 1;
    },
    onSessionRevoked: (r) => revoked.push(r),
    EventSourceImpl: FakeAdminES,
    baseReconnectMs: 500,
    random: () => 0,
  });

  rt.start();
  const s1 = FakeAdminES.instances[0]!;
  s1.emitOpen();
  s1.emitMessage({ type: 'connected', timestamp_ms: 1 });
  assert.equal(reconnects, 0);
  s1.emitMessage({ type: 'jobs_changed', timestamp_ms: 2 });
  s1.emitMessage({ type: 'live_sessions_changed', timestamp_ms: 4 });

  assert.deepEqual(
    events.map((e) => e.type),
    ['connected', 'jobs_changed', 'live_sessions_changed'],
  );

  s1.emitError();
  t.mock.timers.tick(500);
  assert.equal(FakeAdminES.instances.length, 2);

  const s2 = FakeAdminES.instances[1]!;
  s2.emitOpen();
  assert.equal(reconnects, 1);
  s2.emitMessage({ type: 'session_revoked', timestamp_ms: 5, reason: 'session_revoked' });
  assert.deepEqual(revoked, ['session_revoked']);

  t.mock.timers.tick(60_000);
  assert.equal(FakeAdminES.instances.length, 2);
});
