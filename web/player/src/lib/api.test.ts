import assert from 'node:assert/strict';
import test from 'node:test';
import type { AuthSession, PlaybackInfo } from '../types.ts';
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
  TranscodingProfiles: Array<{
    Type: string;
    Container: string;
    Protocol: string;
    VideoCodec: string;
    AudioCodec: string;
    ManifestSubtitles?: string;
  }>;
  SubtitleProfiles: Array<{
    Format: string;
    Method: string;
    Container?: string;
    Protocol?: string;
  }>;
}

test('browserDeviceProfile declares GobyClientASSV1 and GobyClientPGSV1 with External profiles before Encode', () => {
  resetClientSubtitleCircuitBreakers();
  const profile = browserDeviceProfile({}, {}, { ass: true, pgs: true }) as DeviceProfileShape;

  assert.ok(Array.isArray(profile.DeclaredFeatures));
  assert.ok(profile.DeclaredFeatures.includes('GobyClientASSV1'));
  assert.ok(profile.DeclaredFeatures.includes('GobyClientPGSV1'));

  const externalAssIndex = profile.SubtitleProfiles.findIndex(
    (entry) => entry.Format === 'ass,ssa' && entry.Method === 'External',
  );
  const externalPgsIndex = profile.SubtitleProfiles.findIndex(
    (entry) => entry.Format === 'hdmv_pgs_subtitle' && entry.Method === 'External',
  );
  const encodeFallbackIndex = profile.SubtitleProfiles.findIndex(
    (entry) =>
      entry.Format === 'hdmv_pgs_subtitle,dvd_subtitle,ass,ssa' &&
      entry.Method === 'Encode' &&
      entry.Container === 'ts' &&
      entry.Protocol === 'hls',
  );

  assert.ok(externalAssIndex >= 0, 'External ASS/SSA profile must be present');
  assert.ok(externalPgsIndex >= 0, 'External PGS profile must be present');
  assert.ok(encodeFallbackIndex >= 0, 'Encode fallback profile must remain present');
  assert.ok(
    externalAssIndex < encodeFallbackIndex,
    'External ASS/SSA profile must appear before Encode fallback',
  );
  assert.ok(
    externalPgsIndex < encodeFallbackIndex,
    'External PGS profile must appear before Encode fallback',
  );
});

test('browserDeviceProfile omits GobyClientASSV1, GobyClientPGSV1, and External profiles when disabled', () => {
  resetClientSubtitleCircuitBreakers();
  const profile = browserDeviceProfile({}, {}, { ass: false, pgs: false }) as DeviceProfileShape;

  assert.equal(profile.DeclaredFeatures, undefined);
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format.split(',').includes('ass') && entry.Method === 'External',
    ),
    false,
  );
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format.split(',').includes('hdmv_pgs_subtitle') && entry.Method === 'External',
    ),
    false,
  );
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format === 'hdmv_pgs_subtitle,dvd_subtitle,ass,ssa' && entry.Method === 'Encode',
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

test('browserDeviceProfile advertises fmp4 HLS container support for MSE while preserving native ts profile', () => {
  resetClientSubtitleCircuitBreakers();
  const mseProfile = browserDeviceProfile({}, { externalText: 'mse' }, { ass: false, pgs: true }) as DeviceProfileShape;
  assert.deepEqual(
    mseProfile.TranscodingProfiles.map((entry) => entry.Container),
    ['ts', 'fmp4'],
  );
  assert.equal(mseProfile.TranscodingProfiles[1].Protocol, 'hls');

  const mseFmp4Preferred = browserDeviceProfile({}, { externalText: 'mse', fmp4: true }, { ass: false, pgs: true }) as DeviceProfileShape;
  assert.deepEqual(
    mseFmp4Preferred.TranscodingProfiles.map((entry) => entry.Container),
    ['fmp4', 'ts'],
  );

  const nativeProfile = browserDeviceProfile({}, { externalText: 'native', startupRecovery: true }, { ass: false, pgs: true }) as DeviceProfileShape;
  assert.deepEqual(
    nativeProfile.TranscodingProfiles.map((entry) => entry.Container),
    ['ts'],
  );
});

function makeAuthSession(origin: string, token: string, userId = 'user-1'): AuthSession {
  return {
    serverUrl: origin,
    AccessToken: token,
    ServerId: 'server-1',
    User: { Id: userId, Name: `User ${userId}` },
    SessionInfo: { Id: `sess-${userId}` },
  };
}

function makeMultiAudioPlaybackInfo(itemId: string, token: string, mode: 'directStreamHls' | 'transcodeHls' | 'directPlay'): PlaybackInfo {
  return {
    PlaySessionId: 'play-sess-1',
    MediaSources: [
      {
        Id: 'src-1',
        SupportsDirectPlay: mode === 'directPlay',
        SupportsDirectStream: mode === 'directStreamHls',
        SupportsTranscoding: mode === 'transcodeHls',
        DirectStreamUrl:
          mode === 'directPlay'
            ? `/Videos/${itemId}/stream.mp4?MediaSourceId=src-1&api_key=${token}`
            : mode === 'directStreamHls'
              ? `/Videos/${itemId}/master.m3u8?MediaSourceId=src-1&api_key=${token}`
              : undefined,
        TranscodingUrl:
          mode === 'transcodeHls'
            ? `/Videos/${itemId}/master.m3u8?MediaSourceId=src-1&api_key=${token}`
            : undefined,
        TranscodingSubProtocol: mode === 'directPlay' ? undefined : 'hls',
        DefaultAudioStreamIndex: 1,
        DefaultSubtitleStreamIndex: 3,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'aac', Language: 'eng', DisplayTitle: 'English' },
          { Index: 2, Type: 'Audio', Codec: 'aac', Language: 'jpn', DisplayTitle: 'Japanese' },
          {
            Index: 3,
            Type: 'Subtitle',
            Codec: 'subrip',
            Language: 'chi',
            DeliveryMethod: 'External',
            DeliveryUrl: `/Videos/${itemId}/src-1/Subtitles/3/0/Stream.vtt?api_key=${token}`,
          },
          {
            Index: 4,
            Type: 'Subtitle',
            Codec: 'hdmv_pgs_subtitle',
            Language: 'eng',
            DeliveryMethod: 'External',
            DeliveryUrl: `/Videos/${itemId}/src-1/Subtitles/4/0/Stream.sup?api_key=${token}`,
          },
          {
            Index: 5,
            Type: 'Attachment',
            Filename: 'NotoSans.ttf',
            MimeType: 'font/ttf',
            DeliveryUrl: `/Videos/${itemId}/src-1/Attachments/5?api_key=${token}`,
          },
        ],
      },
    ],
  };
}

test('negotiatePlayback adds GobyMultiAudio=true, upgrades scoped URLs to signed tickets, caches capabilities, and resets cache on setSession', async () => {
  const origin = 'https://goby.example';
  let capCalls = 0;
  const ticketRequests: Array<{ ItemId: string; PathPrefix: string; TtlSeconds?: number }> = [];
  const playbackInfoBodies: Array<Record<string, unknown>> = [];
  let playbackMode: 'directStreamHls' | 'transcodeHls' | 'directPlay' = 'directStreamHls';

  const mockFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const parsed = new URL(urlStr);
    if (parsed.pathname === '/api/v1/playback/capabilities') {
      capCalls += 1;
      return new Response(
        JSON.stringify({
          NativePlaybackV1: true,
          DemuxedMultiAudioHLS: true,
          NativeFMP4Remux: true,
          SignedMediaTickets: true,
          ClientPGSExternal: true,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/playback/tickets') {
      const reqBody = JSON.parse(String(init?.body ?? '{}')) as { ItemId: string; PathPrefix: string; TtlSeconds?: number };
      ticketRequests.push(reqBody);
      return new Response(
        JSON.stringify({
          Ticket: `signed-ticket-${ticketRequests.length}.mac`,
          ItemId: reqBody.ItemId,
          PathPrefix: reqBody.PathPrefix,
          ExpiresUnix: 1_800_000_900,
          TtlSeconds: reqBody.TtlSeconds ?? 900,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/emby/Items/movie-1/PlaybackInfo') {
      playbackInfoBodies.push(JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>);
      return new Response(
        JSON.stringify(makeMultiAudioPlaybackInfo('movie-1', 'secret-token-a', playbackMode)),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockBrowserEnv(origin, mockFetch, async (client) => {
    client.setSession(makeAuthSession(origin, 'secret-token-a', 'user-a'));

    const session = await client.negotiatePlayback(
      'movie-1',
      { audioStreamIndex: 1, subtitleStreamIndex: 3 },
      { externalText: 'mse', mse: true },
    );

    assert.equal(capCalls, 1);
    assert.equal(ticketRequests.length, 1);
    assert.deepEqual(ticketRequests[0], {
      ItemId: 'movie-1',
      PathPrefix: '/emby/Videos/movie-1/',
      TtlSeconds: 900,
    });

    // PlaybackInfo preferred fmp4 first when NativeFMP4Remux is enabled on MSE.
    const profile = playbackInfoBodies[0].DeviceProfile as DeviceProfileShape;
    assert.deepEqual(
      profile.TranscodingProfiles.map((entry) => entry.Container),
      ['fmp4', 'ts'],
    );

    // Master URL includes GobyMultiAudio=true, strips api_key, and applies goby_ticket.
    const streamUrl = new URL(session.url);
    assert.equal(streamUrl.searchParams.get('GobyMultiAudio'), 'true');
    assert.equal(streamUrl.searchParams.get('api_key'), null);
    assert.equal(streamUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), 'signed-ticket-1.mac');

    // subtitleUrl, externalPgsSubtitles, and fontAttachments under /emby/Videos/movie-1/ are all upgraded.
    assert.ok(session.subtitleUrl);
    const subUrl = new URL(session.subtitleUrl);
    assert.equal(subUrl.searchParams.get('api_key'), null);
    assert.equal(subUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), 'signed-ticket-1.mac');

    assert.ok(session.externalPgsSubtitles?.[4]);
    const pgsUrl = new URL(session.externalPgsSubtitles[4]);
    assert.equal(pgsUrl.searchParams.get('api_key'), null);
    assert.equal(pgsUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), 'signed-ticket-1.mac');

    assert.ok(session.fontAttachments?.[0]);
    const fontUrl = new URL(session.fontAttachments[0].url);
    assert.equal(fontUrl.searchParams.get('api_key'), null);
    assert.equal(fontUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), 'signed-ticket-1.mac');

    assert.equal(session.mediaTicketPathPrefix, '/emby/Videos/movie-1/');
    assert.equal(session.mediaTicket?.Ticket, 'signed-ticket-1.mac');

    // Second play in same auth session reuses cached capabilities (zero extra capabilities fetch).
    playbackMode = 'directPlay';
    const directSession = await client.negotiatePlayback(
      'movie-1',
      { audioStreamIndex: 1, subtitleStreamIndex: 3 },
      { externalText: 'mse', mse: true },
    );
    assert.equal(capCalls, 1);
    const directUrl = new URL(directSession.url);
    assert.equal(directUrl.searchParams.get('GobyMultiAudio'), null);
    assert.equal(directUrl.searchParams.get('api_key'), null);
    assert.equal(directUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), 'signed-ticket-2.mac');

    // Switching auth session resets cachedCapabilities.
    client.setSession(makeAuthSession(origin, 'secret-token-b', 'user-b'));
    await client.getNativeCapabilities();
    assert.equal(capCalls, 2);

    // External player negotiation skips capabilities and ticket issuance.
    const externalSession = await client.negotiatePlayback('movie-1', { external: true });
    assert.equal(capCalls, 2);
    assert.equal(ticketRequests.length, 2);
    assert.equal(externalSession.mediaTicket, undefined);
    assert.equal(new URL(externalSession.url).searchParams.get('api_key'), 'secret-token-a');
  });
});

test('negotiatePlayback falls back cleanly to api_key URLs when capabilities returns 404 or ticket issuance fails', async () => {
  const origin = 'https://emby.example';
  let capCalls = 0;

  // Case 1: /api/v1/playback/capabilities returns 404 (non-Goby server or unmocked fixture)
  const notFoundFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const parsed = new URL(urlStr);
    if (parsed.pathname === '/api/v1/playback/capabilities') {
      capCalls += 1;
      return new Response('Not Found', { status: 404 });
    }
    if (parsed.pathname === '/emby/Items/movie-2/PlaybackInfo') {
      return new Response(
        JSON.stringify(makeMultiAudioPlaybackInfo('movie-2', 'legacy-api-key', 'directStreamHls')),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockBrowserEnv(origin, notFoundFetch, async (client) => {
    client.setSession(makeAuthSession(origin, 'legacy-api-key', 'user-legacy'));

    const session = await client.negotiatePlayback(
      'movie-2',
      { audioStreamIndex: 1, subtitleStreamIndex: 3 },
      { externalText: 'mse', mse: true },
    );

    assert.equal(capCalls, 1);
    const streamUrl = new URL(session.url);
    assert.equal(streamUrl.searchParams.get('GobyMultiAudio'), null);
    assert.equal(streamUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), null);
    assert.equal(streamUrl.searchParams.get('api_key'), 'legacy-api-key');

    assert.equal(new URL(session.subtitleUrl!).searchParams.get('api_key'), 'legacy-api-key');
    assert.equal(new URL(session.externalPgsSubtitles![4]).searchParams.get('api_key'), 'legacy-api-key');
    assert.equal(new URL(session.fontAttachments![0].url).searchParams.get('api_key'), 'legacy-api-key');
    assert.equal(session.mediaTicket, undefined);
    assert.equal(session.mediaTicketPathPrefix, undefined);

    // 404 fallback is cached for the session (no repeated 404 spam on next play).
    await client.negotiatePlayback(
      'movie-2',
      { audioStreamIndex: 1, subtitleStreamIndex: 3 },
      { externalText: 'mse', mse: true },
    );
    assert.equal(capCalls, 1);
  });

  // Case 2: capabilities advertises SignedMediaTickets, but /api/v1/playback/tickets fails with 503
  const ticketErrorFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const parsed = new URL(urlStr);
    if (parsed.pathname === '/api/v1/playback/capabilities') {
      return new Response(
        JSON.stringify({ SignedMediaTickets: true, DemuxedMultiAudioHLS: true }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/playback/tickets') {
      return new Response(
        JSON.stringify({ Error: { Code: 'media_tickets_unavailable', Message: 'Unavailable' } }),
        { status: 503, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/emby/Items/movie-3/PlaybackInfo') {
      return new Response(
        JSON.stringify(makeMultiAudioPlaybackInfo('movie-3', 'fallback-api-key', 'transcodeHls')),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockBrowserEnv(origin, ticketErrorFetch, async (client) => {
    client.setSession(makeAuthSession(origin, 'fallback-api-key', 'user-fallback'));

    const session = await client.negotiatePlayback(
      'movie-3',
      { audioStreamIndex: 1, subtitleStreamIndex: 3 },
      { externalText: 'mse', mse: true },
    );

    const streamUrl = new URL(session.url);
    assert.equal(streamUrl.searchParams.get('GobyMultiAudio'), 'true');
    assert.equal(streamUrl.searchParams.get(MEDIA_TICKET_QUERY_PARAM), null);
    assert.equal(streamUrl.searchParams.get('api_key'), 'fallback-api-key');
    assert.equal(session.mediaTicket, undefined);
    assert.equal(session.mediaTicketPathPrefix, undefined);
  });
});
