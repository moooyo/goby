import assert from 'node:assert/strict';
import test from 'node:test';
import {
  ApiError,
  GobyApi,
  MEDIA_TICKET_QUERY_PARAM,
  browserDeviceProfile,
  parseNativePlaybackCapabilities,
  parseSignedMediaTicket,
  type SignedMediaTicket,
} from './api.ts';
import {
  disableClientPGS,
  resetClientSubtitleCircuitBreakers,
} from './subtitles/subtitleCapabilities.ts';

interface DeviceProfileShape {
  DeclaredFeatures?: string[];
  SubtitleProfiles: Array<{
    Format: string;
    Method: string;
    Container?: string;
    Protocol?: string;
  }>;
}

test('browserDeviceProfile declares GobyClientPGSV1 and prepends External PGS before Encode when pgs is true', () => {
  resetClientSubtitleCircuitBreakers();
  const profile = browserDeviceProfile({}, {}, { ass: true, pgs: true }) as DeviceProfileShape;

  assert.ok(Array.isArray(profile.DeclaredFeatures));
  assert.ok(profile.DeclaredFeatures.includes('GobyClientPGSV1'));
  // ASS WASM renderer is not bundled yet; GobyClientASSV1 must not be declared.
  assert.equal(profile.DeclaredFeatures.includes('GobyClientASSV1'), false);

  const externalPgsIndex = profile.SubtitleProfiles.findIndex(
    (entry) => entry.Format === 'hdmv_pgs_subtitle' && entry.Method === 'External',
  );
  const encodeBitmapIndex = profile.SubtitleProfiles.findIndex(
    (entry) =>
      entry.Format === 'hdmv_pgs_subtitle,dvd_subtitle' &&
      entry.Method === 'Encode' &&
      entry.Container === 'ts' &&
      entry.Protocol === 'hls',
  );

  assert.ok(externalPgsIndex >= 0, 'External PGS profile must be present');
  assert.ok(encodeBitmapIndex >= 0, 'Encode bitmap fallback profile must remain present');
  assert.ok(
    externalPgsIndex < encodeBitmapIndex,
    'External PGS profile must appear before Encode fallback',
  );
});

test('browserDeviceProfile omits GobyClientPGSV1 and External PGS when pgs is false', () => {
  resetClientSubtitleCircuitBreakers();
  const profile = browserDeviceProfile({}, {}, { ass: false, pgs: false }) as DeviceProfileShape;

  assert.equal(profile.DeclaredFeatures, undefined);
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format.split(',').includes('hdmv_pgs_subtitle') && entry.Method === 'External',
    ),
    false,
  );
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format === 'hdmv_pgs_subtitle,dvd_subtitle' && entry.Method === 'Encode',
    ),
    true,
  );
});

test('browserDeviceProfile preserves HLS declared features alongside GobyClientPGSV1', () => {
  resetClientSubtitleCircuitBreakers();
  const mseProfile = browserDeviceProfile(
    {},
    { externalText: 'mse' },
    { ass: false, pgs: true },
  ) as DeviceProfileShape;
  assert.deepEqual(mseProfile.DeclaredFeatures, [
    'GobyMSEHLSExternalTextV1',
    'GobyClientPGSV1',
  ]);

  const nativeProfile = browserDeviceProfile(
    {},
    { externalText: 'native', startupRecovery: true },
    { ass: false, pgs: true },
  ) as DeviceProfileShape;
  assert.deepEqual(nativeProfile.DeclaredFeatures, [
    'GobyNativeHLSExternalTextV1',
    'GobyNativeHLSStartupRecoveryV1',
    'GobyClientPGSV1',
  ]);

  const nativeNoPgs = browserDeviceProfile(
    {},
    { externalText: 'native', startupRecovery: true },
    { ass: false, pgs: false },
  ) as DeviceProfileShape;
  assert.deepEqual(nativeNoPgs.DeclaredFeatures, [
    'GobyNativeHLSExternalTextV1',
    'GobyNativeHLSStartupRecoveryV1',
  ]);
});

test('browserDeviceProfile defaults safely in Node and respects PGS circuit breaker', () => {
  resetClientSubtitleCircuitBreakers();
  const defaultNodeProfile = browserDeviceProfile() as DeviceProfileShape;
  assert.equal(defaultNodeProfile.DeclaredFeatures, undefined);
  assert.equal(
    defaultNodeProfile.SubtitleProfiles.some((entry) => entry.Format === 'hdmv_pgs_subtitle'),
    false,
  );

  disableClientPGS();
  const trippedProfile = browserDeviceProfile() as DeviceProfileShape;
  assert.equal(trippedProfile.DeclaredFeatures, undefined);
  resetClientSubtitleCircuitBreakers();
});

async function withMockBrowserEnv(
  origin: string,
  mockFetch: typeof fetch | undefined,
  fn: (client: GobyApi) => Promise<void> | void,
): Promise<void> {
  const globalObj = globalThis as unknown as {
    window?: unknown;
    fetch?: typeof fetch;
  };
  const hadWindow = Object.prototype.hasOwnProperty.call(globalObj, 'window');
  const prevWindow = globalObj.window;
  const prevFetch = globalObj.fetch;

  globalObj.window = {
    location: { origin },
    dispatchEvent() { return true; },
  };
  if (mockFetch) {
    globalObj.fetch = mockFetch;
  }

  try {
    const client = new GobyApi();
    await fn(client);
  } finally {
    if (hadWindow) {
      globalObj.window = prevWindow;
    } else {
      delete globalObj.window;
    }
    globalObj.fetch = prevFetch;
  }
}

test('appendMediaTicket strips api_key/X-Emby-Token, attaches goby_ticket, and enforces same-origin', async () => {
  await withMockBrowserEnv('https://goby.example', undefined, (client) => {
    const ticket: SignedMediaTicket = {
      Ticket: 'eyJzaWQiOiJzMSJ9.sig123',
      ItemId: 'item-1',
      PathPrefix: '/emby/Videos/item-1/hls2/sess-1/multiaudio/',
      ExpiresUnix: 1_800_000_000,
      TtlSeconds: 600,
    };

    const relativeRewritten = client.appendMediaTicket(
      '/Videos/item-1/hls2/sess-1/multiaudio/master.m3u8?PlaySessionId=ps-1&api_key=permanent-secret&X-Emby-Token=other-secret',
      ticket,
    );
    const parsedRel = new URL(relativeRewritten);
    assert.equal(parsedRel.origin, 'https://goby.example');
    assert.equal(parsedRel.pathname, '/emby/Videos/item-1/hls2/sess-1/multiaudio/master.m3u8');
    assert.equal(parsedRel.searchParams.get('PlaySessionId'), 'ps-1');
    assert.equal(parsedRel.searchParams.get('api_key'), null);
    assert.equal(parsedRel.searchParams.get('X-Emby-Token'), null);
    assert.equal(parsedRel.searchParams.get(MEDIA_TICKET_QUERY_PARAM), ticket.Ticket);

    // Case-insensitive Api_Key and stale goby_ticket replacement with string ticket
    const absoluteRewritten = client.appendMediaTicket(
      'https://goby.example/emby/Videos/item-1/hls2/sess-1/multiaudio/video/seg0.m4s?Api_Key=leak&goby_ticket=stale',
      'fresh.ticket',
    );
    const parsedAbs = new URL(absoluteRewritten);
    assert.equal(parsedAbs.searchParams.get('Api_Key'), null);
    assert.equal(parsedAbs.searchParams.get('api_key'), null);
    assert.deepEqual(parsedAbs.searchParams.getAll(MEDIA_TICKET_QUERY_PARAM), ['fresh.ticket']);

    // Empty URL returns empty string
    assert.equal(client.appendMediaTicket('', 'fresh.ticket'), '');

    // Empty ticket is rejected
    assert.throws(
      () => client.appendMediaTicket('/emby/Videos/item-1/master.m3u8', '   '),
      (err: unknown) => err instanceof ApiError && err.code === 'invalid_media_ticket',
    );

    // Cross-origin, protocol-relative, and credentialed URLs are rejected
    for (const badUrl of [
      'https://evil.example/emby/Videos/item-1/master.m3u8?api_key=secret',
      '//evil.example/emby/Videos/item-1/master.m3u8',
      'http://goby.example/emby/Videos/item-1/master.m3u8',
      'https://user:pass@goby.example/emby/Videos/item-1/master.m3u8',
    ]) {
      assert.throws(
        () => client.appendMediaTicket(badUrl, ticket),
        (err: unknown) => err instanceof ApiError && err.code === 'untrusted_media_url',
        `expected cross-origin rejection for ${badUrl}`,
      );
    }
  });
});

test('getNativeCapabilities parses capabilities and gracefully falls back to {} on 404/non-Goby servers', async () => {
  const seenUrls: string[] = [];
  const mockFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    seenUrls.push(urlStr);
    return new Response(
      JSON.stringify({
        NativePlaybackV1: true,
        DemuxedMultiAudioHLS: true,
        NativeFMP4Remux: true,
        SignedMediaTickets: true,
        ClientPGSExternal: false,
        UnknownExtra: 'ignored',
      }),
      { status: 200, headers: { 'Content-Type': 'application/json' } },
    );
  }) as typeof fetch;

  await withMockBrowserEnv('https://goby.example', mockFetch, async (client) => {
    const caps = await client.getNativeCapabilities();
    assert.deepEqual(caps, {
      NativePlaybackV1: true,
      DemuxedMultiAudioHLS: true,
      NativeFMP4Remux: true,
      SignedMediaTickets: true,
      ClientPGSExternal: false,
    });
    assert.equal(seenUrls[0], 'https://goby.example/api/v1/playback/capabilities');
  });

  // 404 on non-Goby server -> {}
  const notFoundFetch = (async () => new Response('Not Found', { status: 404 })) as typeof fetch;
  await withMockBrowserEnv('https://emby.example', notFoundFetch, async (client) => {
    const caps = await client.getNativeCapabilities();
    assert.deepEqual(caps, {});
  });

  // Non-JSON HTML fallback on non-Goby SPA -> {}
  const htmlFetch = (async () => new Response('<html>not api</html>', { status: 200 })) as typeof fetch;
  await withMockBrowserEnv('https://emby.example', htmlFetch, async (client) => {
    const caps = await client.getNativeCapabilities();
    assert.deepEqual(caps, {});
  });

  // 401 auth error must still propagate
  const unauthFetch = (async () => new Response('Unauthorized', { status: 401 })) as typeof fetch;
  await withMockBrowserEnv('https://goby.example', unauthFetch, async (client) => {
    await assert.rejects(
      () => client.getNativeCapabilities(),
      (err: unknown) => err instanceof ApiError && err.status === 401,
    );
  });
});

test('issueMediaTicket posts to /api/v1/playback/tickets and validates parsed ticket payload', async () => {
  let capturedMethod = '';
  let capturedUrl = '';
  let capturedBody: Record<string, unknown> | undefined;

  const mockFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    capturedUrl = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    capturedMethod = init?.method ?? 'GET';
    capturedBody = init?.body ? JSON.parse(String(init.body)) as Record<string, unknown> : undefined;
    return new Response(
      JSON.stringify({
        Ticket: 'payload.mac',
        ItemId: 'movie-42',
        PathPrefix: '/emby/Videos/movie-42/hls2/sess-9/multiaudio/',
        ExpiresUnix: 1_800_000_600,
        TtlSeconds: 600,
      }),
      { status: 200, headers: { 'Content-Type': 'application/json' } },
    );
  }) as typeof fetch;

  await withMockBrowserEnv('https://goby.example', mockFetch, async (client) => {
    const issued = await client.issueMediaTicket(
      'movie-42',
      '/emby/Videos/movie-42/hls2/sess-9/multiaudio/',
      600,
    );
    assert.equal(capturedMethod, 'POST');
    assert.equal(capturedUrl, 'https://goby.example/api/v1/playback/tickets');
    assert.deepEqual(capturedBody, {
      ItemId: 'movie-42',
      PathPrefix: '/emby/Videos/movie-42/hls2/sess-9/multiaudio/',
      TtlSeconds: 600,
    });
    assert.deepEqual(issued, {
      Ticket: 'payload.mac',
      ItemId: 'movie-42',
      PathPrefix: '/emby/Videos/movie-42/hls2/sess-9/multiaudio/',
      ExpiresUnix: 1_800_000_600,
      TtlSeconds: 600,
    });
  });

  // Malformed response rejected
  assert.deepEqual(parseNativePlaybackCapabilities(null), {});
  assert.deepEqual(parseNativePlaybackCapabilities({ NativePlaybackV1: 'yes', NativeFMP4Remux: true }), {
    NativeFMP4Remux: true,
  });
  assert.throws(
    () => parseSignedMediaTicket({ Ticket: '', ItemId: 'm1', PathPrefix: '/emby/Videos/m1/', ExpiresUnix: 100, TtlSeconds: 60 }),
    (err: unknown) => err instanceof ApiError && err.code === 'invalid_response',
  );
  assert.throws(
    () => parseSignedMediaTicket({ Ticket: 'a.b', ItemId: 'm1', PathPrefix: 'relative/path', ExpiresUnix: 100, TtlSeconds: 60 }),
    (err: unknown) => err instanceof ApiError && err.code === 'invalid_response',
  );
});
