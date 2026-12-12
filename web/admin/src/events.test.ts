import assert from 'node:assert/strict';
import test from 'node:test';
import { AdminClient } from './api/adminClient.ts';
import {
  AdminRealtimeClient,
  type AdminRealtimeEvent,
  type AdminWebSocketLike,
} from './lib/events.ts';

class FakeAdminWS implements AdminWebSocketLike {
  static instances: FakeAdminWS[] = [];
  readyState = 0;
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  onclose: ((ev: { code?: number; reason?: string }) => void) | null = null;
  readonly url: string;

  constructor(url: string) {
    this.url = url;
    FakeAdminWS.instances.push(this);
  }

  send(_data: string): void {}
  close(): void {
    this.readyState = 3;
  }
  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.({});
  }
  emitMessage(payload: unknown): void {
    this.onmessage?.({ data: JSON.stringify(payload) });
  }
  emitClose(code = 1006, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }
}

test('AdminClient.getEventsWebSocketUrl uses in-memory credential only', () => {
  const client = new AdminClient('https://ops.example.com/');
  assert.equal(client.getEventsWebSocketUrl(), null);
  client.setSession('adm-tok+1');
  assert.equal(
    client.getEventsWebSocketUrl(),
    'wss://ops.example.com/api/v1/events?access_token=adm-tok%2B1',
  );
  client.clearSession();
  assert.equal(client.getEventsWebSocketUrl(), null);
});

test('AdminRealtimeClient dispatches admin telemetry signals and halts on revocation', (t) => {
  FakeAdminWS.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const events: AdminRealtimeEvent[] = [];
  const revoked: string[] = [];

  const rt = new AdminRealtimeClient({
    getUrl: () => 'ws://127.0.0.1:8096/api/v1/events?access_token=adm',
    onEvent: (ev) => events.push(ev),
    onSessionRevoked: (r) => revoked.push(r),
    WebSocketImpl: FakeAdminWS,
    baseReconnectMs: 500,
    random: () => 0,
  });

  rt.start();
  const s1 = FakeAdminWS.instances[0]!;
  s1.emitOpen();
  s1.emitMessage({ type: 'connected', timestamp_ms: 1 });
  s1.emitMessage({ type: 'jobs_changed', timestamp_ms: 2 });
  s1.emitMessage({ type: 'workers_changed', timestamp_ms: 3 });
  s1.emitMessage({ type: 'live_sessions_changed', timestamp_ms: 4 });

  assert.deepEqual(
    events.map((e) => e.type),
    ['connected', 'jobs_changed', 'workers_changed', 'live_sessions_changed'],
  );

  s1.emitClose(1006, 'transient');
  t.mock.timers.tick(500);
  assert.equal(FakeAdminWS.instances.length, 2);

  const s2 = FakeAdminWS.instances[1]!;
  s2.emitOpen();
  s2.emitMessage({ type: 'session_revoked', timestamp_ms: 5, reason: 'session_revoked' });
  assert.deepEqual(revoked, ['session_revoked']);

  t.mock.timers.tick(60_000);
  assert.equal(FakeAdminWS.instances.length, 2);
});
