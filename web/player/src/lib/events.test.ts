import assert from 'node:assert/strict';
import test from 'node:test';
import { PlayerApiClient, type RealtimeEvent } from './api.ts';
import {
  RealtimeEventClient,
  type EventSourceLike,
  type RealtimeStatus,
} from '@goby/shared/realtimeEvents';

class FakeEventSource implements EventSourceLike {
  static instances: FakeEventSource[] = [];
  readyState = 0; // CONNECTING
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  readonly url: string;
  closeCalls = 0;

  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  close(): void {
    this.closeCalls++;
    this.readyState = 2;
  }

  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.({});
  }

  emitMessage(payload: unknown): void {
    const data = typeof payload === 'string' ? payload : JSON.stringify(payload);
    this.onmessage?.({ data });
  }

  emitError(): void {
    this.readyState = 2;
    this.onerror?.({});
  }
}

test('PlayerApiClient.getEventsUrl omits access_token on same-origin cookie auth and encodes it cross-origin', () => {
  const storageMap = new Map<string, string>();
  const storage = {
    getItem: (k: string) => storageMap.get(k) ?? null,
    setItem: (k: string, v: string) => void storageMap.set(k, v),
    removeItem: (k: string) => void storageMap.delete(k),
  };
  const client = new PlayerApiClient('https://media.example.com/', storage);
  assert.equal(client.getEventsUrl(), null);

  client.setSession({
    token: 'tok+1/2=3',
    sessionId: 7,
    user: {
      id: 1,
      username: 'alice',
      role: 'user',
      disabled: false,
      allow_transcode: true,
      allow_download: false,
      max_bitrate_bps: 0,
      max_active_sessions: 0,
      policy_version: 1,
      auth_gen: 1,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    },
  });
  assert.equal(
    client.getEventsUrl(),
    'https://media.example.com/api/v1/events?access_token=tok%2B1%2F2%3D3',
  );

  // Same-origin client relies on HttpOnly goby_session cookie with zero ?access_token= leakage,
  // and never persists raw access tokens into localStorage.
  const localClient = new PlayerApiClient('', storage);
  assert.equal(localClient.getEventsUrl('http://127.0.0.1:18080'), null);
  localClient.setSession({
    token: '',
    sessionId: 8,
    user: {
      id: 1,
      username: 'alice',
      role: 'user',
      disabled: false,
      allow_transcode: true,
      allow_download: false,
      max_bitrate_bps: 0,
      max_active_sessions: 0,
      policy_version: 1,
      auth_gen: 1,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    },
  });
  assert.equal(
    localClient.getEventsUrl('http://127.0.0.1:18080'),
    'http://127.0.0.1:18080/api/v1/events',
  );
});

test('RealtimeEventClient dispatches SSE events, fires onReconnect after error recovery, and halts on revocation', (t) => {
  FakeEventSource.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const received: RealtimeEvent[] = [];
  const statuses: RealtimeStatus[] = [];
  const revoked: string[] = [];
  let reconnectCount = 0;

  const client = new RealtimeEventClient({
    getUrl: () => 'http://127.0.0.1:8080/api/v1/events',
    onEvent: (ev) => received.push(ev),
    onReconnect: () => {
      reconnectCount += 1;
    },
    onStatusChange: (s) => statuses.push(s),
    onSessionRevoked: (r) => revoked.push(r),
    EventSourceImpl: FakeEventSource,
    baseReconnectMs: 1000,
    maxReconnectMs: 8000,
    random: () => 0,
  });

  client.start();
  assert.equal(FakeEventSource.instances.length, 1);
  const src1 = FakeEventSource.instances[0]!;
  src1.emitOpen();
  src1.emitMessage({ type: 'connected', timestamp_ms: 100, session_id: 9 });
  assert.equal(reconnectCount, 0, 'initial connect must not trigger onReconnect');
  src1.emitMessage({ type: 'catalog_changed', timestamp_ms: 101, library_id: 2, upserted: 3 });
  src1.emitMessage({
    type: 'playstate_changed',
    timestamp_ms: 102,
    item_id: 42,
    position_ms: 60_000,
    watched: false,
  });
  src1.emitMessage('not-json');

  assert.deepEqual(
    received.map((e) => e.type),
    ['connected', 'catalog_changed', 'playstate_changed'],
  );

  src1.emitError();
  t.mock.timers.tick(1000);
  assert.equal(FakeEventSource.instances.length, 2);

  const src2 = FakeEventSource.instances[1]!;
  src2.emitOpen();
  src2.emitMessage({ type: 'connected', timestamp_ms: 103, session_id: 9 });
  assert.equal(reconnectCount, 1, 'reconnect must trigger onReconnect exactly once per recovery');
  src2.emitMessage({ type: 'session_revoked', timestamp_ms: 104, reason: 'session_revoked' });
  assert.deepEqual(revoked, ['session_revoked']);

  t.mock.timers.tick(60_000);
  assert.equal(FakeEventSource.instances.length, 2);
});
