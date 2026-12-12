import assert from 'node:assert/strict';
import test from 'node:test';
import { PlayerApiClient, type RealtimeEvent } from './api.ts';
import {
  RealtimeEventClient,
  type RealtimeConnectionStatus,
  type WebSocketLike,
} from './events.ts';

class FakeWebSocket implements WebSocketLike {
  static instances: FakeWebSocket[] = [];
  readyState = 0; // CONNECTING
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  onclose: ((ev: { code?: number; reason?: string }) => void) | null = null;
  readonly url: string;
  readonly sent: string[] = [];
  closeCalls: Array<{ code?: number; reason?: string }> = [];

  constructor(url: string) {
    this.url = url;
    FakeWebSocket.instances.push(this);
  }

  send(data: string): void {
    this.sent.push(data);
  }

  close(code?: number, reason?: string): void {
    this.closeCalls.push({ code, reason });
    this.readyState = 3;
  }

  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.({});
  }

  emitMessage(payload: unknown): void {
    const data = typeof payload === 'string' ? payload : JSON.stringify(payload);
    this.onmessage?.({ data });
  }

  emitClose(code = 1006, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }
}

test('PlayerApiClient.getEventsWebSocketUrl builds ws:// and wss:// URLs with encoded access_token', () => {
  const storageMap = new Map<string, string>();
  const storage = {
    getItem: (k: string) => storageMap.get(k) ?? null,
    setItem: (k: string, v: string) => void storageMap.set(k, v),
    removeItem: (k: string) => void storageMap.delete(k),
  };
  const client = new PlayerApiClient('https://media.example.com/', storage);
  assert.equal(client.getEventsWebSocketUrl(), null);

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
      policy_version: 1,
      auth_gen: 1,
    },
  });
  assert.equal(
    client.getEventsWebSocketUrl(),
    'wss://media.example.com/api/v1/events?access_token=tok%2B1%2F2%3D3',
  );

  const localClient = new PlayerApiClient('', storage);
  assert.equal(
    localClient.getEventsWebSocketUrl('http://127.0.0.1:18080'),
    'ws://127.0.0.1:18080/api/v1/events?access_token=tok%2B1%2F2%3D3',
  );
});

test('RealtimeEventClient dispatches events and reconnects with exponential backoff', (t) => {
  FakeWebSocket.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const received: RealtimeEvent[] = [];
  const statuses: RealtimeConnectionStatus[] = [];

  const client = new RealtimeEventClient({
    getUrl: () => 'ws://127.0.0.1:8080/api/v1/events?access_token=abc',
    onEvent: (ev) => received.push(ev),
    onStatusChange: (s) => statuses.push(s),
    WebSocketImpl: FakeWebSocket,
    baseReconnectMs: 1000,
    maxReconnectMs: 8000,
    random: () => 0,
  });

  client.start();
  assert.equal(FakeWebSocket.instances.length, 1);
  const sock1 = FakeWebSocket.instances[0]!;
  sock1.emitOpen();
  sock1.emitMessage({ type: 'connected', timestamp_ms: 100, session_id: 9 });
  sock1.emitMessage({ type: 'catalog_changed', timestamp_ms: 101, library_id: 2, upserted: 3 });
  sock1.emitMessage({
    type: 'playstate_changed',
    timestamp_ms: 102,
    item_id: 42,
    position_ms: 60_000,
    watched: false,
  });
  sock1.emitMessage('not-json'); // malformed frames are safely ignored

  assert.deepEqual(
    received.map((e) => e.type),
    ['connected', 'catalog_changed', 'playstate_changed'],
  );
  assert.deepEqual(statuses, ['connecting', 'connected']);

  // Abnormal drop -> reconnect after 1000ms, then 2000ms if second attempt fails.
  sock1.emitClose(1006, 'network drop');
  assert.equal(client.getStatus(), 'disconnected');

  t.mock.timers.tick(999);
  assert.equal(FakeWebSocket.instances.length, 1);
  t.mock.timers.tick(1);
  assert.equal(FakeWebSocket.instances.length, 2);

  const sock2 = FakeWebSocket.instances[1]!;
  sock2.emitClose(1006, 'still down');
  t.mock.timers.tick(1999);
  assert.equal(FakeWebSocket.instances.length, 2);
  t.mock.timers.tick(1);
  assert.equal(FakeWebSocket.instances.length, 3);

  client.stop();
  assert.deepEqual(FakeWebSocket.instances[2]!.closeCalls, [{ code: 1000, reason: 'client stop' }]);
});

test('RealtimeEventClient halts reconnect permanently on session_revoked or 1008 close', (t) => {
  FakeWebSocket.instances = [];
  t.mock.timers.enable({ apis: ['setTimeout'] });

  const received: RealtimeEvent[] = [];
  const revokedReasons: string[] = [];

  const client = new RealtimeEventClient({
    getUrl: () => 'ws://127.0.0.1:8080/api/v1/events?access_token=abc',
    onEvent: (ev) => received.push(ev),
    onSessionRevoked: (reason) => revokedReasons.push(reason),
    WebSocketImpl: FakeWebSocket,
    baseReconnectMs: 500,
    random: () => 0,
  });

  client.start();
  const sock1 = FakeWebSocket.instances[0]!;
  sock1.emitOpen();
  sock1.emitMessage({
    type: 'session_revoked',
    timestamp_ms: 200,
    session_id: 7,
    reason: 'user_disabled',
  });

  assert.deepEqual(revokedReasons, ['user_disabled']);
  assert.equal(received.length, 1);

  // Must never reconnect after revocation.
  t.mock.timers.tick(60_000);
  assert.equal(FakeWebSocket.instances.length, 1);

  // Also test direct 1008 close without preceding JSON frame.
  const revokedReasons2: string[] = [];
  const client2 = new RealtimeEventClient({
    getUrl: () => 'ws://127.0.0.1:8080/api/v1/events?access_token=xyz',
    onEvent: () => {},
    onSessionRevoked: (reason) => revokedReasons2.push(reason),
    WebSocketImpl: FakeWebSocket,
    baseReconnectMs: 500,
    random: () => 0,
  });
  client2.start();
  const sock2 = FakeWebSocket.instances[1]!;
  sock2.emitClose(1008, 'session_revoked');
  assert.deepEqual(revokedReasons2, ['session_revoked']);
  t.mock.timers.tick(60_000);
  assert.equal(FakeWebSocket.instances.length, 2);
});
