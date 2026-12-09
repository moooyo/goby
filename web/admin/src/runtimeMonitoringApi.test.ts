import assert from 'node:assert/strict';
import test from 'node:test';
import { adminApi, ApiError, clearSession } from './api.ts';
import {
  evictRemoteWorker,
  formatCompactBytes,
  formatHitRate,
  getRuntimeObservability,
  listRemoteWorkers,
  parseRemoteWorkersResponse,
  parseRuntimeObservabilitySummary,
} from './runtimeMonitoringApi.ts';
import type { RemoteWorkerInfo, RemoteWorkersResponse, RuntimeObservabilitySummary } from './runtimeMonitoringApi.ts';

function sampleSummary(overrides: Partial<RuntimeObservabilitySummary> = {}): RuntimeObservabilitySummary {
  return {
    Node: {
      Role: 'dataplane',
      ControlPlane: false,
      DataPlane: true,
      SharedMediaTicketSecretConfigured: true,
      RemoteWorkersEnabled: true,
    },
    CQRS: {
      Enabled: true,
      Ready: true,
      DocCount: 1240,
      TrigramCount: 18500,
      TrackedUsers: 12,
      CatalogEpoch: 9,
      Hits: 450,
      Fallbacks: 50,
      UserSeeds: 14,
      NotifyReceived: 32,
      NotifyPublished: 18,
      NotifyErrors: 0,
      Rebuilds: 2,
    },
    PipeFMP4: {
      Enabled: true,
      SessionsStarted: 24,
      SessionsActive: 3,
      InitServed: 30,
      SegmentsServed: 720,
      Fallbacks: 2,
      BytesServed: 536870912,
    },
    RemoteTranscode: {
      Enabled: true,
      Dispatched: 15,
      Active: 2,
      ArtifactsServed: 310,
      Fallbacks: 1,
      Errors: 0,
    },
    ...overrides,
  };
}

function sampleWorker(overrides: Partial<RemoteWorkerInfo> = {}): RemoteWorkerInfo {
  return {
    WorkerId: 'gpu-worker-01',
    BaseUrl: 'https://gpu-worker-01.internal:9443',
    Backends: ['vaapi', 'software'],
    Encoders: ['h264_vaapi', 'hevc_vaapi'],
    Decoders: ['h264', 'hevc'],
    MaxEncodeSlots: 4,
    MaxAnalysisSlots: 2,
    ActiveEncode: 1,
    ActiveAnalysis: 0,
    ReservedEncode: 1,
    ReservedAnalysis: 1,
    LoadAverage: 1.42,
    Healthy: true,
    FFmpegSha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
    RegisteredAt: '2026-12-09T10:00:00Z',
    LastHeartbeatAt: '2026-12-09T11:58:30Z',
    ...overrides,
  };
}

async function withMockSession(
  csrfToken: string,
  handler: (input: string | URL | Request, init?: RequestInit) => Promise<Response> | Response,
  run: () => Promise<void>,
): Promise<void> {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    if (url === '/admin/v1/session' && (!init?.method || init.method === 'GET')) {
      return new Response(JSON.stringify({
        User: {
          Id: 'user-1',
          Name: 'admin',
          IsAdministrator: true,
          IsDisabled: false,
          HasPassword: true,
          CreatedAt: '2026-01-01T00:00:00Z',
        },
        CSRFToken: csrfToken,
      }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    return handler(input, init);
  }) as typeof fetch;

  try {
    clearSession();
    await adminApi.getSession();
    await run();
  } finally {
    clearSession();
    globalThis.fetch = originalFetch;
  }
}

test('formatHitRate formats hit ratios and edge cases', () => {
  assert.equal(formatHitRate(0, 0), '—');
  assert.equal(formatHitRate(-1, 5), '—');
  assert.equal(formatHitRate(Number.NaN, 1), '—');
  assert.equal(formatHitRate(100, 0), '100%');
  assert.equal(formatHitRate(0, 10), '0%');
  assert.equal(formatHitRate(3, 1), '75%');
  assert.equal(formatHitRate(995, 5), '99.5%');
  assert.equal(formatHitRate(1, 3), '25%');
});

test('formatCompactBytes formats byte counts cleanly', () => {
  assert.equal(formatCompactBytes(0), '0 B');
  assert.equal(formatCompactBytes(-10), '0 B');
  assert.equal(formatCompactBytes(Number.NaN), '0 B');
  assert.equal(formatCompactBytes(512), '512 B');
  assert.equal(formatCompactBytes(1024), '1 KiB');
  assert.equal(formatCompactBytes(1536), '1.5 KiB');
  assert.equal(formatCompactBytes(1024 * 1024), '1 MiB');
  assert.equal(formatCompactBytes(536870912), '512 MiB');
  assert.equal(formatCompactBytes(2 * 1024 * 1024 * 1024), '2 GiB');
});

test('parseRuntimeObservabilitySummary validates exact schema and rejects malformed payloads', () => {
  const valid = sampleSummary();
  assert.deepEqual(parseRuntimeObservabilitySummary(valid), valid);

  assert.equal(parseRuntimeObservabilitySummary(null), null);
  assert.equal(parseRuntimeObservabilitySummary({ ...valid, Extra: true }), null);
  assert.equal(parseRuntimeObservabilitySummary({
    ...valid,
    Node: { ...valid.Node, Role: 'unknown' },
  }), null);
  assert.equal(parseRuntimeObservabilitySummary({
    ...valid,
    CQRS: { ...valid.CQRS, Hits: -1 },
  }), null);
  assert.equal(parseRuntimeObservabilitySummary({
    ...valid,
    PipeFMP4: { ...valid.PipeFMP4, BytesServed: '1024' },
  }), null);
  assert.equal(parseRuntimeObservabilitySummary({
    ...valid,
    RemoteTranscode: { ...valid.RemoteTranscode, Errors: 1.5 },
  }), null);
});

test('parseRemoteWorkersResponse validates workers and rejects duplicates or invalid fields', () => {
  const workerNoHash = sampleWorker();
  delete workerNoHash.FFmpegSha256;
  const payload: RemoteWorkersResponse = {
    Enabled: true,
    Workers: [sampleWorker(), { ...workerNoHash, WorkerId: 'cpu-worker-02' }],
  };
  assert.deepEqual(parseRemoteWorkersResponse(payload), payload);

  assert.deepEqual(parseRemoteWorkersResponse({ Enabled: false, Workers: [] }), {
    Enabled: false,
    Workers: [],
  });

  // Duplicate worker ID rejected
  assert.equal(parseRemoteWorkersResponse({
    Enabled: true,
    Workers: [sampleWorker(), sampleWorker()],
  }), null);

  // Negative load average rejected
  assert.equal(parseRemoteWorkersResponse({
    Enabled: true,
    Workers: [sampleWorker({ LoadAverage: -0.1 })],
  }), null);

  // Invalid timestamp rejected
  assert.equal(parseRemoteWorkersResponse({
    Enabled: true,
    Workers: [sampleWorker({ LastHeartbeatAt: 'not-a-date' })],
  }), null);

  // Extra field rejected
  assert.equal(parseRemoteWorkersResponse({
    Enabled: true,
    Workers: [{ ...sampleWorker(), Secret: 'leaked' }],
  }), null);
});

test('getRuntimeObservability fetches and validates /admin/v1/observability/runtime', async () => {
  const expected = sampleSummary();
  let seenUrl = '';
  await withMockSession('csrf-runtime-1', (input) => {
    seenUrl = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    return new Response(JSON.stringify(expected), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  }, async () => {
    const got = await getRuntimeObservability();
    assert.equal(seenUrl, '/admin/v1/observability/runtime');
    assert.deepEqual(got, expected);
  });

  await withMockSession('csrf-runtime-2', () => new Response(JSON.stringify({ Node: {} }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  }), async () => {
    await assert.rejects(
      () => getRuntimeObservability(),
      (error: unknown) => error instanceof ApiError && error.code === 'invalid_response',
    );
  });
});

test('listRemoteWorkers fetches and validates /admin/v1/workers', async () => {
  const expected: RemoteWorkersResponse = {
    Enabled: true,
    Workers: [sampleWorker()],
  };
  let seenUrl = '';
  await withMockSession('csrf-workers-1', (input) => {
    seenUrl = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    return new Response(JSON.stringify(expected), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  }, async () => {
    const got = await listRemoteWorkers();
    assert.equal(seenUrl, '/admin/v1/workers');
    assert.deepEqual(got, expected);
  });

  await withMockSession('csrf-workers-2', () => new Response(JSON.stringify({ Enabled: true, Workers: 'bad' }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  }), async () => {
    await assert.rejects(
      () => listRemoteWorkers(),
      (error: unknown) => error instanceof ApiError && error.code === 'invalid_response',
    );
  });
});

test('evictRemoteWorker sends DELETE with CSRF token and validates worker ID', async () => {
  let seenMethod = '';
  let seenUrl = '';
  let seenCsrf = '';

  await withMockSession('csrf-evict-token', (input, init) => {
    seenUrl = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    seenMethod = init?.method ?? 'GET';
    const headers = new Headers(init?.headers);
    seenCsrf = headers.get('X-CSRF-Token') ?? '';
    return new Response(null, { status: 204 });
  }, async () => {
    await evictRemoteWorker('gpu-worker-01:main');
    assert.equal(seenMethod, 'DELETE');
    assert.equal(seenUrl, '/admin/v1/workers/gpu-worker-01%3Amain');
    assert.equal(seenCsrf, 'csrf-evict-token');

    await assert.rejects(
      () => evictRemoteWorker('../bad/id'),
      (error: unknown) => error instanceof ApiError && error.code === 'invalid_worker_id',
    );
  });
});
