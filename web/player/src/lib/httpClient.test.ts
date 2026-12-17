import assert from 'node:assert/strict';
import test from 'node:test';
import {
  ApiError,
  HttpClient,
  buildOperationPath,
  buildPathWithQuery,
  interpolatePath,
  nonNegativeInt,
  parseErrorResponse,
  positiveInt,
  trimNonEmpty,
  type FetchFn,
} from '@goby/shared/httpClient';
import { NativeApiError } from '@goby/shared/nativeSdk';

test('HttpClient injects Bearer token, skips auth on anonymous requests, and triggers onUnauthorized on 401', async () => {
  const calls: Array<{ url: string; init?: RequestInit }> = [];
  let unauthorizedCalls = 0;

  const fetchImpl: FetchFn = async (input, init) => {
    calls.push({ url: input, init });
    if (input.endsWith('/api/v1/public')) {
      return new Response(JSON.stringify({ ok: true }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (input.endsWith('/api/v1/expired')) {
      return new Response(
        JSON.stringify({ error: { code: 'token_expired', message: 'session expired' } }),
        { status: 401, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (input.endsWith('/api/v1/empty')) {
      return new Response(null, { status: 204 });
    }
    if (input.endsWith('/api/v1/text')) {
      return new Response('hello text', { status: 200 });
    }
    if (input.endsWith('/api/v1/blob')) {
      return new Response(new Uint8Array([1, 2, 3]), {
        status: 200,
        headers: { 'Content-Type': 'application/octet-stream' },
      });
    }
    return new Response(JSON.stringify({ value: 42 }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  };

  const client = new HttpClient({
    baseUrl: 'https://goby.example///',
    fetchImpl,
    credentials: 'omit',
    cache: 'no-store',
    onUnauthorized: () => {
      unauthorizedCalls += 1;
    },
    createError: (status, code, message) => new NativeApiError(status, code, message),
  });

  assert.equal(client.getBaseUrl(), 'https://goby.example');
  assert.equal(client.hasToken(), false);
  assert.equal(client.buildEventsUrl(), null);

  client.setToken('  tok-abc  ');
  assert.equal(client.getToken(), 'tok-abc');
  assert.equal(client.hasToken(), true);
  assert.equal(
    client.buildEventsUrl(),
    'https://goby.example/api/v1/events?access_token=tok-abc',
  );

  // Anonymous GET request does not send Authorization or X-Goby-CSRF header.
  const pub = await client.requestJson<{ ok: boolean }>('GET', '/api/v1/public', undefined, {
    anonymous: true,
  });
  assert.equal(pub.ok, true);
  assert.equal((calls[0].init?.headers as Record<string, string>).Authorization, undefined);
  assert.equal((calls[0].init?.headers as Record<string, string>)['X-Goby-CSRF'], undefined);
  assert.equal(calls[0].init?.credentials, 'omit');
  assert.equal(calls[0].init?.cache, 'no-store');

  // Authenticated JSON POST sends Bearer token, X-Goby-CSRF: 1, and forwards AbortSignal.
  const controller = new AbortController();
  const data = await client.requestJson<{ value: number }>(
    'POST',
    '/api/v1/data',
    { a: 1 },
    { signal: controller.signal },
  );
  assert.equal(data.value, 42);
  assert.equal((calls[1].init?.headers as Record<string, string>).Authorization, 'Bearer tok-abc');
  assert.equal(
    (calls[1].init?.headers as Record<string, string>)['Content-Type'],
    'application/json',
  );
  assert.equal((calls[1].init?.headers as Record<string, string>)['X-Goby-CSRF'], '1');
  assert.equal(calls[1].init?.signal, controller.signal);

  // 204 returns undefined, text and blob helpers decode cleanly; DELETE/POST include X-Goby-CSRF: 1.
  assert.equal(await client.requestJson<void>('DELETE', '/api/v1/empty'), undefined);
  assert.equal((calls[2].init?.headers as Record<string, string>)['X-Goby-CSRF'], '1');
  await client.requestVoid('POST', '/api/v1/empty', { done: true });
  assert.equal((calls[3].init?.headers as Record<string, string>)['X-Goby-CSRF'], '1');
  assert.equal(await client.requestText('GET', '/api/v1/text'), 'hello text');
  assert.equal((calls[4].init?.headers as Record<string, string>)['X-Goby-CSRF'], undefined);
  const blob = await client.requestBlob('GET', '/api/v1/blob');
  assert.equal(blob.size, 3);

  // 401 on authenticated request fires onUnauthorized and throws custom ApiError subclass.
  await assert.rejects(
    () => client.requestJson('GET', '/api/v1/expired'),
    (err: unknown) =>
      err instanceof NativeApiError &&
      err instanceof ApiError &&
      err.status === 401 &&
      err.code === 'token_expired' &&
      err.message === 'session expired',
  );
  assert.equal(unauthorizedCalls, 1);

  // 401 on anonymous request does NOT fire onUnauthorized.
  await assert.rejects(
    () => client.requestJson('GET', '/api/v1/expired', undefined, { anonymous: true }),
    (err: unknown) => err instanceof NativeApiError && err.status === 401,
  );
  assert.equal(unauthorizedCalls, 1);

  // Keepalive fire-and-forget posts with keepalive=true and X-Goby-CSRF: 1 when token is present.
  client.sendJsonKeepalive('/api/v1/playback/progress', { position_ms: 1234 });
  const keepaliveCall = calls[calls.length - 1];
  assert.equal(keepaliveCall.url, 'https://goby.example/api/v1/playback/progress');
  assert.equal(keepaliveCall.init?.keepalive, true);
  assert.equal(
    (keepaliveCall.init?.headers as Record<string, string>).Authorization,
    'Bearer tok-abc',
  );
  assert.equal((keepaliveCall.init?.headers as Record<string, string>)['X-Goby-CSRF'], '1');

  // Blank token clears session.
  client.setToken('   ');
  assert.equal(client.hasToken(), false);
  const countBefore = calls.length;
  client.sendJsonKeepalive('/api/v1/playback/progress', { position_ms: 5678 });
  assert.equal(calls.length, countBefore);
});

test('parseErrorResponse falls back cleanly for non-JSON and empty error bodies', async () => {
  const plainErr = await parseErrorResponse(new Response('Bad Gateway upstream', { status: 502 }));
  assert.ok(plainErr instanceof ApiError);
  assert.equal(plainErr.status, 502);
  assert.equal(plainErr.code, 'http_502');
  assert.equal(plainErr.message, 'Bad Gateway upstream');

  const emptyErr = await parseErrorResponse(new Response('', { status: 500 }));
  assert.equal(emptyErr.status, 500);
  assert.equal(emptyErr.code, 'http_500');
  assert.equal(emptyErr.message, 'Request failed with HTTP 500');
});

test('buildPathWithQuery and numeric/string sanitizers serialize clean query strings', () => {
  assert.equal(trimNonEmpty('  hello  '), 'hello');
  assert.equal(trimNonEmpty('   '), undefined);
  assert.equal(positiveInt(12.9), 12);
  assert.equal(positiveInt(0), undefined);
  assert.equal(positiveInt(Number.NaN), undefined);
  assert.equal(nonNegativeInt(0), 0);
  assert.equal(nonNegativeInt(-1), undefined);

  assert.equal(
    buildPathWithQuery('/api/v1/items', {
      q: trimNonEmpty('  dune  '),
      genre: ['Sci-Fi', ' Drama ', ''],
      year: [2021, Number.NaN, 2024],
      watched: false,
      limit: positiveInt(25),
      offset: nonNegativeInt(0),
      empty: undefined,
      blank: '',
    }),
    '/api/v1/items?q=dune&genre=Sci-Fi%2CDrama&year=2021%2C2024&watched=false&limit=25&offset=0',
  );
  assert.equal(buildPathWithQuery('/api/v1/items', { q: undefined, list: [] }), '/api/v1/items');
});

test('interpolatePath, buildOperationPath, and HttpClient.callOp dispatch typed OpenAPI operations', async () => {
  assert.equal(
    interpolatePath('/api/v1/items/{itemId}/markers/{kind}', { itemId: 42, kind: 'intro' }),
    '/api/v1/items/42/markers/intro',
  );
  assert.equal(
    interpolatePath('/media/v1/blobs/{blobKey}', { blobKey: 'a/b c' }),
    '/media/v1/blobs/a%2Fb%20c',
  );
  assert.throws(() => interpolatePath('/api/v1/items/{itemId}', {}), /Missing required path parameter: itemId/);
  assert.equal(
    buildOperationPath('/api/v1/libraries/{libraryId}/items', { libraryId: 7 }, { limit: 25, watched: false }),
    '/api/v1/libraries/7/items?limit=25&watched=false',
  );

  interface SampleOps {
    getItem: {
      method: 'GET';
      path: '/api/items/{id}';
      pathParams: { id: number };
      queryParams: { detail?: boolean };
      responses: { 200: { id: number; name: string } };
    };
    deleteItem: {
      method: 'DELETE';
      path: '/api/items/{id}';
      pathParams: { id: number };
      responses: { 204: void };
    };
  }

  const SPECS = {
    getItem: { method: 'GET', path: '/api/items/{id}' },
    deleteItem: { method: 'DELETE', path: '/api/items/{id}' },
  } as const;

  const calls: Array<{ url: string; method?: string }> = [];
  const client = new HttpClient({
    baseUrl: 'https://goby.example',
    fetchImpl: async (input, init) => {
      calls.push({ url: input, method: init?.method });
      if (init?.method === 'DELETE') {
        return new Response(null, { status: 204 });
      }
      return new Response(JSON.stringify({ id: 9, name: 'Dune' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    },
  });

  const op = client.op<SampleOps>(SPECS);
  const item = await op('getItem', { path: { id: 9 }, query: { detail: true } });
  assert.deepEqual(item, { id: 9, name: 'Dune' });
  const deleted = await op('deleteItem', { path: { id: 9 } });
  assert.equal(deleted, undefined);

  assert.deepEqual(calls, [
    { url: 'https://goby.example/api/items/9?detail=true', method: 'GET' },
    { url: 'https://goby.example/api/items/9', method: 'DELETE' },
  ]);
});

test('HttpClient defaults to same-origin credentials and omits SSE access_token on cookie auth', async () => {
  const inits: RequestInit[] = [];
  let unauthCalls = 0;
  const client = new HttpClient({
    fetchImpl: async (_input, init) => {
      inits.push(init ?? {});
      return new Response(null, { status: 401 });
    },
    onUnauthorized: () => {
      unauthCalls += 1;
    },
  });

  assert.equal(client.getCredentials(), 'same-origin');
  assert.equal(client.hasAuth(), false);
  assert.equal(client.buildEventsUrl('https://goby.local'), null);

  client.setCookieAuth(true);
  assert.equal(client.hasAuth(), true);
  assert.equal(
    client.buildEventsUrl('https://goby.local'),
    'https://goby.local/api/v1/events',
  );

  // suppressUnauthorized avoids firing onUnauthorized on startup cookie probes.
  await assert.rejects(() =>
    client.requestJson('GET', '/api/v1/auth/me', undefined, { suppressUnauthorized: true }),
  );
  assert.equal(unauthCalls, 0);
  assert.equal(inits[0]?.credentials, 'same-origin');
  assert.equal((inits[0]?.headers as Record<string, string>)['X-Goby-CSRF'], undefined);

  // Cookie-authenticated sendJsonKeepalive attaches X-Goby-CSRF: 1 without Authorization.
  client.sendJsonKeepalive('/api/v1/playback/progress', { position_ms: 999 });
  const cookieKeepalive = inits[inits.length - 1];
  assert.equal(cookieKeepalive?.credentials, 'same-origin');
  assert.equal(cookieKeepalive?.keepalive, true);
  assert.equal((cookieKeepalive?.headers as Record<string, string>).Authorization, undefined);
  assert.equal((cookieKeepalive?.headers as Record<string, string>)['X-Goby-CSRF'], '1');
});

test('HttpClient attaches X-Goby-CSRF: 1 on unsafe methods only', async () => {
  const seen: Array<{ method: string; csrf: string | undefined }> = [];
  const client = new HttpClient({
    fetchImpl: async (_input, init) => {
      seen.push({
        method: init?.method ?? '',
        csrf: (init?.headers as Record<string, string> | undefined)?.['X-Goby-CSRF'],
      });
      return new Response(null, { status: 204 });
    },
  });

  for (const method of ['GET', 'HEAD', 'OPTIONS', 'POST', 'PUT', 'PATCH', 'DELETE']) {
    await client.requestRaw(method, '/api/v1/ping');
  }

  assert.deepEqual(seen, [
    { method: 'GET', csrf: undefined },
    { method: 'HEAD', csrf: undefined },
    { method: 'OPTIONS', csrf: undefined },
    { method: 'POST', csrf: '1' },
    { method: 'PUT', csrf: '1' },
    { method: 'PATCH', csrf: '1' },
    { method: 'DELETE', csrf: '1' },
  ]);
});
