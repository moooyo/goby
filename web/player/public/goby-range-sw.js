// Service Worker for bounded parallel HTTP byte-range streaming of explicitly
// opted-in Goby direct media assets (/media/v1/assets/{id}/direct).
//
// Invariants:
// - Ignores every request except same-origin GET /media/v1/assets/{id}/direct
//   carrying the explicit __goby_range opt-in query parameter.
// - Never stores tickets, URLs, or media bytes in Cache Storage / IndexedDB,
//   and never broadcasts across clients; sessions are bound to Client.id and
//   communicate only over a private per-session MessagePort.
// - Bounds lookahead memory to at most (effectiveWidth - 1) * CHUNK_SIZE.
// - Validates strong ETag, total size, Content-Range, and Content-Length on
//   every stitched chunk, and immediately aborts in-flight work on seek,
//   stream cancellation, or session disposal.

'use strict';

const RANGE_PARAM = '__goby_range';
const DIRECT_PATH_RE = /^\/media\/v1\/assets\/[^/]+\/direct$/;
const SINGLE_RANGE_RE = /^bytes=(\d+)-(\d*)$/i;
const CONTENT_RANGE_RE = /^bytes\s+(\d+)-(\d+)\/(\d+)$/i;
const DIGITS_RE = /^\d+$/;

const CHUNK_SIZE = 2 * 1024 * 1024; // 2 MiB (matches mediaplane block cache)
const MAX_WIDTH = 4;
const BYTES_FLUSH_THRESHOLD = 256 * 1024;
const BYTES_FLUSH_INTERVAL_MS = 25;

/** @type {Map<string, any>} */
const sessions = new Map();

self.addEventListener('install', () => {
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener('message', (event) => {
  const data = event.data;
  if (!data || data.type !== 'goby-direct-range:register') return;

  const port = event.ports && event.ports[0];
  const clientId = event.source && typeof event.source.id === 'string' ? event.source.id : '';
  const sessionId = typeof data.sessionId === 'string' ? data.sessionId : '';
  const assetPath = typeof data.assetPath === 'string' ? data.assetPath : '';
  if (!port || !clientId || !sessionId || !DIRECT_PATH_RE.test(assetPath)) {
    if (port) {
      try { port.close(); } catch {}
    }
    return;
  }

  if (sessions.has(sessionId)) {
    port.close();
    return;
  }

  const width = clampWidth(data.width);
  const session = {
    id: sessionId,
    clientId,
    assetPath,
    width,
    port,
    activeStreams: new Set(),
    pendingBytes: 0,
    flushTimer: null,
    disposed: false,
  };
  sessions.set(sessionId, session);

  port.onmessage = (msgEvent) => {
    if (msgEvent.data && msgEvent.data.type === 'dispose') {
      disposeSession(sessionId);
    }
  };

  try {
    port.postMessage({ type: 'ack', sessionId });
  } catch {
    disposeSession(sessionId);
    return;
  }

  // Opportunistically reap sessions from tabs that closed without aborting.
  pruneDeadSessions(clientId);
});

self.addEventListener('fetch', (event) => {
  const request = event.request;
  if (request.method !== 'GET') return;

  let url;
  try {
    url = new URL(request.url);
  } catch {
    return;
  }
  if (url.origin !== self.location.origin) return;
  if (!DIRECT_PATH_RE.test(url.pathname)) return;

  const sessionId = url.searchParams.get(RANGE_PARAM);
  if (!sessionId) return;

  const upstreamUrl = stripRangeParam(url);
  const session = sessions.get(sessionId);

  // Enforce strict per-client and per-asset isolation. If the session is gone
  // (e.g. SW restarted after idle eviction) or belongs to another client, strip
  // the opt-in param and pass through directly without touching session state.
  if (
    !session ||
    session.disposed ||
    !event.clientId ||
    session.clientId !== event.clientId ||
    session.assetPath !== url.pathname
  ) {
    event.respondWith(fetchPlainPassthrough(request, upstreamUrl));
    return;
  }

  event.respondWith(handleSessionFetch(request, upstreamUrl, session));
});

function clampWidth(value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return 1;
  return Math.max(1, Math.min(MAX_WIDTH, Math.floor(value)));
}

// Never let a late response from before a downgrade widen the window again.
function observeLimit(session, headers) {
  const raw = headers.get('X-Goby-Parallel-Limit');
  if (raw === null) return;
  const limit = /^[1-4]$/.test(raw) ? Number(raw) : 1;
  if (limit >= session.width) return;
  session.width = limit;
  for (const stream of session.activeStreams) stream.trimAhead(limit - 1);
}

function parseByteRange(header) {
  if (!header) return null;
  const match = SINGLE_RANGE_RE.exec(header.trim());
  if (!match) return null;
  const start = Number(match[1]);
  const end = match[2] === '' ? null : Number(match[2]);
  if (!Number.isSafeInteger(start) || start < 0) return null;
  if (end !== null && (!Number.isSafeInteger(end) || end < start)) return null;
  return { start, end };
}

function parseContentRange(header) {
  if (!header) return null;
  const match = CONTENT_RANGE_RE.exec(header.trim());
  if (!match) return null;
  const start = Number(match[1]);
  const end = Number(match[2]);
  const total = Number(match[3]);
  if (
    !Number.isSafeInteger(start) ||
    !Number.isSafeInteger(end) ||
    !Number.isSafeInteger(total) ||
    start < 0 ||
    end < start ||
    total <= 0 ||
    end >= total
  ) {
    return null;
  }
  return { start, end, total };
}

function validateContentLength(headers, expectedLen) {
  const raw = headers.get('Content-Length');
  if (raw === null) return true;
  const trimmed = raw.trim();
  if (!DIGITS_RE.test(trimmed)) return false;
  return Number(trimmed) === expectedLen;
}

function isStrongEtag(etag) {
  return /^"[^"\x00-\x20\x7f]*"$/.test(etag);
}

function stripRangeParam(url) {
  const raw = url.search.startsWith('?') ? url.search.slice(1) : '';
  const kept = raw
    .split('&')
    .filter((part) => part.length > 0 && part !== RANGE_PARAM && !part.startsWith(RANGE_PARAM + '='));
  const search = kept.length > 0 ? '?' + kept.join('&') : '';
  return url.origin + url.pathname + search + url.hash;
}

function copyPassthroughHeaders(src) {
  const headers = new Headers();
  for (const name of ['Range', 'If-Range', 'If-None-Match', 'If-Modified-Since']) {
    const val = src.get(name);
    if (val !== null) headers.set(name, val);
  }
  return headers;
}

function addSessionBytes(session, n) {
  if (session.disposed || !(n > 0)) return;
  session.pendingBytes += n;
  if (session.pendingBytes >= BYTES_FLUSH_THRESHOLD) {
    flushSessionBytes(session);
  } else if (session.flushTimer === null) {
    session.flushTimer = setTimeout(() => flushSessionBytes(session), BYTES_FLUSH_INTERVAL_MS);
  }
}

function flushSessionBytes(session) {
  if (session.flushTimer !== null) {
    clearTimeout(session.flushTimer);
    session.flushTimer = null;
  }
  if (session.disposed || session.pendingBytes <= 0) {
    session.pendingBytes = 0;
    return;
  }
  const bytes = session.pendingBytes;
  session.pendingBytes = 0;
  try {
    session.port.postMessage({ type: 'bytes', bytes });
  } catch {
    disposeSession(session.id);
  }
}

function disposeSession(sessionId) {
  const session = sessions.get(sessionId);
  if (!session) return;
  session.disposed = true;
  sessions.delete(sessionId);
  if (session.flushTimer !== null) {
    clearTimeout(session.flushTimer);
    session.flushTimer = null;
  }
  session.pendingBytes = 0;
  for (const stream of Array.from(session.activeStreams)) {
    stream.abort();
  }
  session.activeStreams.clear();
  session.port.onmessage = null;
  try {
    session.port.close();
  } catch {}
}

function pruneDeadSessions(currentClientId) {
  if (!self.clients || typeof self.clients.get !== 'function') return;
  for (const [id, session] of sessions) {
    if (session.clientId === currentClientId || session.activeStreams.size > 0) continue;
    self.clients.get(session.clientId).then(
      (client) => {
        if (!client) disposeSession(id);
      },
      () => {},
    );
  }
}

function fetchPlainPassthrough(request, upstreamUrl) {
  const init = {
    method: 'GET',
    headers: copyPassthroughHeaders(request.headers),
    credentials: request.credentials,
    cache: 'no-store',
  };
  if (request.signal) init.signal = request.signal;
  return fetch(upstreamUrl, { ...init, redirect: 'error' });
}

// Every stitched chunk has a validated upper bound. Future bodies drain into
// bounded byte queues; the current body streams immediately under backpressure.
function countedBody(response, session, signal, length, speculative) {
  let received = 0;
  const counter = new TransformStream({
    transform(bytes, out) {
      received += bytes.byteLength;
      if (length !== null && received > length) throw new TypeError('Oversized direct range');
      addSessionBytes(session, bytes.byteLength);
      out.enqueue(bytes);
    },
    flush() {
      if (length !== null && received !== length) throw new TypeError('Truncated direct range');
      flushSessionBytes(session);
    },
  }, undefined, { highWaterMark: speculative ? CHUNK_SIZE : 0, size: (bytes) => bytes.byteLength });
  return response.body.pipeThrough(counter, { signal }).getReader();
}

function checkedRange(response, start, end) {
  const range = parseContentRange(response.headers.get('Content-Range'));
  const encoding = response.headers.get('Content-Encoding');
  if (response.status !== 206 || !response.body || !range || range.start !== start ||
      range.end !== Math.min(end, range.total - 1) || (encoding && encoding.toLowerCase() !== 'identity') ||
      !validateContentLength(response.headers, range.end - start + 1)) {
    throw new TypeError('Inconsistent direct range response');
  }
  return range;
}

async function handleSessionFetch(request, upstreamUrl, session) {
  const pending = new Map();
  let current = new AbortController();
  let reader;
  let output;
  let finished = false;
  function trimAhead(keep) {
    // Map insertion order is byte order; preserve the closest ranges.
    for (const [start, entry] of pending) {
      if (keep-- > 0) continue;
      pending.delete(start);
      entry.controller.abort();
    }
  }
  function finish(error) {
    if (finished) return;
    finished = true;
    request.signal?.removeEventListener('abort', abort);
    session.activeStreams.delete(handle);
    trimAhead(0);
    if (error) {
      current.abort();
      reader?.cancel().catch(() => {});
      output?.error(error);
    }
    flushSessionBytes(session);
  }
  function abort() { finish(new Error('Direct range cancelled')); }
  const handle = { abort, trimAhead };
  session.activeStreams.add(handle);
  request.signal?.addEventListener('abort', abort, { once: true });
  if (request.signal?.aborted) abort();

  async function fetchMedia(headers, signal) {
    const response = await fetch(upstreamUrl, {
      headers, signal, credentials: request.credentials, cache: 'no-store', redirect: 'error',
    });
    if (signal.aborted) throw signal.reason;
    observeLimit(session, response.headers);
    if (signal.aborted) throw signal.reason;
    return response;
  }

  const range = parseByteRange(request.headers.get('Range'));
  const split = session.width > 1 && range && (range.end === null || range.end - range.start >= CHUNK_SIZE);
  let end = -1;
  let total;
  let etag;
  let offset = 0;

  async function nextChunk(start, signal, speculative) {
    const last = Math.min(start + CHUNK_SIZE - 1, end);
    const headers = new Headers({ Range: `bytes=${start}-${last}`, 'If-Range': etag });
    const response = await fetchMedia(headers, signal);
    try {
      const part = checkedRange(response, start, last);
      if (part.total !== total || response.headers.get('ETag') !== etag) {
        throw new TypeError('Direct media changed between ranges');
      }
      return countedBody(response, session, signal, last - start + 1, speculative);
    } catch (error) {
      response.body?.cancel().catch(() => {});
      throw error;
    }
  }

  function fill() {
    for (let i = 0; i < session.width - 1; i++) {
      const start = offset + i * CHUNK_SIZE;
      if (start > end || pending.has(start)) continue;
      const controller = new AbortController();
      const promise = nextChunk(start, controller.signal, true);
      promise.catch(() => {}); // Surface errors in byte order, not on speculative arrival.
      pending.set(start, { controller, promise });
    }
  }

  try {
    const headers = copyPassthroughHeaders(request.headers);
    const firstEnd = split ? Math.min(range.start + CHUNK_SIZE - 1, range.end ?? Infinity) : -1;
    if (split) headers.set('Range', `bytes=${range.start}-${firstEnd}`);
    let response = await fetchMedia(headers, current.signal);
    let length = null;
    if (split && response.status === 206) {
      const first = checkedRange(response, range.start, firstEnd);
      total = first.total;
      const last = Math.min(range.end ?? Infinity, total - 1);
      etag = response.headers.get('ETag') || '';
      if (first.end < last && !isStrongEtag(etag)) {
        // No reliable identity: retry the original range without stitching.
        current.abort();
        current = new AbortController();
        response = await fetchMedia(copyPassthroughHeaders(request.headers), current.signal);
      } else {
        length = first.end - first.start + 1;
        end = last;
        offset = first.end + 1;
      }
    }
    if (!response.ok || !response.body) {
      finish();
      return response;
    }
    const resultHeaders = new Headers(response.headers);
    if (length !== null) {
      resultHeaders.set('Accept-Ranges', 'bytes');
      resultHeaders.set('Content-Range', `bytes ${range.start}-${end}/${total}`);
      resultHeaders.set('Content-Length', String(end - range.start + 1));
    }
    reader = countedBody(response, session, current.signal, length, false);
    fill();
    const body = new ReadableStream({
      start(controller) { output = controller; },
      async pull(controller) {
        try {
          while (!finished) {
            const { done, value } = await reader.read();
            if (finished) return;
            if (!done) return controller.enqueue(value);
            if (offset > end) {
              finish();
              controller.close();
              return;
            }
            const entry = pending.get(offset);
            pending.delete(offset);
            current = entry?.controller ?? new AbortController();
            const next = entry?.promise ?? nextChunk(offset, current.signal, false);
            offset += CHUNK_SIZE;
            fill();
            reader = await next;
          }
        } catch (error) { finish(error); }
      },
      cancel: abort,
    });
    return new Response(body, { status: response.status, statusText: response.statusText, headers: resultHeaders });
  } catch (error) {
    finish(error);
    throw error;
  }
}
