// Bounded, concurrency-limited ASS font attachment collector and session cache.

import type { FontAttachmentRef, MediaStream } from '../../../types.ts';

export const MAX_ASS_FONT_ATTACHMENTS = 16;
export const MAX_FONT_ATTACHMENT_BYTES = 16 * 1024 * 1024; // 16 MiB (matches backend MaxFontAttachmentBytes)
export const MAX_TOTAL_FONT_BYTES = 48 * 1024 * 1024; // 48 MiB total budget per media source
export const FONT_FETCH_CONCURRENCY = 2; // Bounded below backend's 4-slot extraction semaphore

export interface CollectFontAttachmentsOptions {
  readonly baseOrigin?: string;
  readonly resolveMediaUrl?: (path: string) => string;
  readonly maxFonts?: number;
}

export interface LoadAssFontsOptions {
  readonly signal?: AbortSignal;
  readonly onFont?: (bytes: Uint8Array, attachment: FontAttachmentRef) => void;
  readonly fetchImpl?: typeof fetch;
  readonly maxFonts?: number;
  readonly maxPerFontBytes?: number;
  readonly maxTotalBytes?: number;
  readonly concurrency?: number;
}

export interface LoadAssFontsResult {
  readonly loaded: FontAttachmentRef[];
  readonly skipped: FontAttachmentRef[];
  readonly failed: FontAttachmentRef[];
  readonly fromCache: number;
  readonly fetched: number;
  readonly totalBytes: number;
  readonly aborted: boolean;
}

interface InFlightFetch {
  readonly controller: AbortController;
  readonly promise: Promise<Uint8Array | null>;
  waiters: number;
}

function defaultBaseOrigin(): string | undefined {
  const loc = (globalThis as { location?: { origin?: unknown } }).location;
  return typeof loc?.origin === 'string' && loc.origin !== 'null'
    ? loc.origin
    : undefined;
}

function validateSameOriginCandidate(
  candidate: string,
  baseOrigin: string | undefined,
): string | undefined {
  if (baseOrigin) {
    try {
      const parsed = new URL(candidate, baseOrigin);
      if (
        (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') ||
        parsed.origin !== baseOrigin ||
        parsed.username ||
        parsed.password
      ) {
        return undefined;
      }
      return parsed.href;
    } catch {
      return undefined;
    }
  }

  // Without a known browser origin (e.g. headless Node), only allow clean
  // origin-relative paths (rejecting scheme-relative `//host` and absolute URLs).
  if (candidate.startsWith('/') && !candidate.startsWith('//')) {
    return candidate;
  }
  return undefined;
}

function resolveSameOriginUrl(
  rawUrl: string,
  baseOrigin: string | undefined,
  resolveMediaUrl?: (path: string) => string,
): string | undefined {
  const trimmed = rawUrl.trim();
  if (!trimmed) return undefined;

  // Validate the raw server-supplied URL before handing it to any resolver so
  // cross-origin, scheme-relative, or non-HTTP(S) URLs can never be rewritten
  // into a same-origin path.
  const preValidated = validateSameOriginCandidate(trimmed, baseOrigin);
  if (!preValidated) return undefined;

  if (!resolveMediaUrl) {
    return preValidated;
  }

  let resolved: string;
  try {
    resolved = resolveMediaUrl(trimmed);
  } catch {
    return undefined;
  }
  return validateSameOriginCandidate(resolved, baseOrigin);
}

/**
 * Collects embedded font attachments (`Type === 'Attachment'`) with valid
 * same-origin `DeliveryUrl`s, deduplicated by stream index and capped at 16 fonts.
 */
export function collectFontAttachments(
  streams: readonly MediaStream[] | undefined,
  options: CollectFontAttachmentsOptions = {},
): FontAttachmentRef[] {
  if (!Array.isArray(streams) || streams.length === 0) {
    return [];
  }
  const baseOrigin = options.baseOrigin ?? defaultBaseOrigin();
  const maxFonts = Math.max(
    0,
    Math.min(options.maxFonts ?? MAX_ASS_FONT_ATTACHMENTS, MAX_ASS_FONT_ATTACHMENTS),
  );
  if (maxFonts === 0) return [];

  const collected: FontAttachmentRef[] = [];
  const seen = new Set<number>();

  for (const stream of streams) {
    if (collected.length >= maxFonts) break;
    if (!stream || stream.Type !== 'Attachment') continue;
    if (typeof stream.Index !== 'number' || !Number.isInteger(stream.Index) || stream.Index < 0) {
      continue;
    }
    if (seen.has(stream.Index)) continue;
    if (typeof stream.DeliveryUrl !== 'string' || !stream.DeliveryUrl.trim()) {
      continue;
    }
    const resolved = resolveSameOriginUrl(
      stream.DeliveryUrl,
      baseOrigin,
      options.resolveMediaUrl,
    );
    if (!resolved) continue;
    seen.add(stream.Index);
    collected.push({
      index: stream.Index,
      url: resolved,
      ...(stream.Filename ? { filename: stream.Filename } : {}),
      ...(stream.MimeType ? { mimeType: stream.MimeType } : {}),
    });
  }

  return collected;
}

async function readBoundedBytes(
  response: Response,
  maxBytes: number,
  signal: AbortSignal,
): Promise<Uint8Array | null> {
  if (maxBytes <= 0 || signal.aborted) return null;

  const contentLengthHeader = response.headers?.get?.('content-length');
  if (contentLengthHeader) {
    const declared = Number(contentLengthHeader);
    if (Number.isFinite(declared) && declared > maxBytes) {
      void response.body?.cancel?.().catch(() => undefined);
      return null;
    }
  }

  if (response.body && typeof response.body.getReader === 'function') {
    const reader = response.body.getReader();
    const chunks: Uint8Array[] = [];
    let total = 0;
    try {
      for (;;) {
        if (signal.aborted) {
          await reader.cancel().catch(() => undefined);
          return null;
        }
        const { done, value } = await reader.read();
        if (done) break;
        if (!value || value.byteLength === 0) continue;
        total += value.byteLength;
        if (total > maxBytes) {
          await reader.cancel().catch(() => undefined);
          return null;
        }
        chunks.push(value);
      }
    } finally {
      reader.releaseLock();
    }
    if (total === 0) return null;
    const merged = new Uint8Array(total);
    let offset = 0;
    for (const chunk of chunks) {
      merged.set(chunk, offset);
      offset += chunk.byteLength;
    }
    return merged;
  }

  const buffer = await response.arrayBuffer();
  if (signal.aborted) return null;
  if (buffer.byteLength === 0 || buffer.byteLength > maxBytes) return null;
  return new Uint8Array(buffer);
}

/**
 * Session-scoped ASS font attachment loader with per-MediaSourceId in-memory
 * caching, bounded concurrency (<= 2), and 16-font / 16 MiB per-font / 48 MiB
 * total memory budgets.
 */
export class AssFontLoader {
  private readonly cache = new Map<string, Map<number, Uint8Array>>();
  private readonly inFlight = new Map<string, Map<number, InFlightFetch>>();
  private readonly defaultFetch: typeof fetch;

  constructor(fetchImpl: typeof fetch = (...args) => globalThis.fetch(...args)) {
    this.defaultFetch = fetchImpl;
  }

  getCached(mediaSourceId: string, streamIndex: number): Uint8Array | undefined {
    return this.cache.get(mediaSourceId)?.get(streamIndex);
  }

  clearCache(mediaSourceId?: string): void {
    if (mediaSourceId !== undefined) {
      this.cache.delete(mediaSourceId);
      return;
    }
    this.cache.clear();
  }

  async load(
    mediaSourceId: string,
    attachments: readonly FontAttachmentRef[],
    options: LoadAssFontsOptions = {},
  ): Promise<LoadAssFontsResult> {
    const signal = options.signal;
    const maxFonts = Math.max(
      0,
      Math.min(
        options.maxFonts ?? MAX_ASS_FONT_ATTACHMENTS,
        MAX_ASS_FONT_ATTACHMENTS,
      ),
    );
    const maxPerFontBytes = Math.max(
      0,
      Math.min(
        options.maxPerFontBytes ?? MAX_FONT_ATTACHMENT_BYTES,
        MAX_FONT_ATTACHMENT_BYTES,
      ),
    );
    const maxTotalBytes = Math.max(
      0,
      Math.min(
        options.maxTotalBytes ?? MAX_TOTAL_FONT_BYTES,
        MAX_TOTAL_FONT_BYTES,
      ),
    );
    const concurrency = Math.max(
      1,
      Math.min(options.concurrency ?? FONT_FETCH_CONCURRENCY, FONT_FETCH_CONCURRENCY),
    );
    const fetchImpl = options.fetchImpl ?? this.defaultFetch;

    const loaded: FontAttachmentRef[] = [];
    const skipped: FontAttachmentRef[] = [];
    const failed: FontAttachmentRef[] = [];
    let fromCache = 0;
    let fetched = 0;
    let totalBytes = 0;

    if (signal?.aborted) {
      return {
        loaded,
        skipped: [...attachments],
        failed,
        fromCache,
        fetched,
        totalBytes,
        aborted: true,
      };
    }

    const candidates = attachments.slice(0, maxFonts);
    if (attachments.length > maxFonts) {
      skipped.push(...attachments.slice(maxFonts));
    }

    let sourceCache = this.cache.get(mediaSourceId);
    if (!sourceCache) {
      sourceCache = new Map<number, Uint8Array>();
      this.cache.set(mediaSourceId, sourceCache);
    }

    const toFetch: FontAttachmentRef[] = [];
    for (const attachment of candidates) {
      if (signal?.aborted) {
        return {
          loaded,
          skipped,
          failed,
          fromCache,
          fetched,
          totalBytes,
          aborted: true,
        };
      }
      const cached = sourceCache.get(attachment.index);
      if (cached) {
        if (
          cached.byteLength <= maxPerFontBytes &&
          totalBytes + cached.byteLength <= maxTotalBytes
        ) {
          totalBytes += cached.byteLength;
          fromCache += 1;
          loaded.push(attachment);
          options.onFont?.(cached, attachment);
        } else {
          skipped.push(attachment);
        }
      } else {
        toFetch.push(attachment);
      }
    }

    let nextIndex = 0;
    const workerCount = Math.min(concurrency, toFetch.length);

    const runWorker = async (): Promise<void> => {
      while (nextIndex < toFetch.length) {
        if (signal?.aborted) return;
        const attachment = toFetch[nextIndex];
        nextIndex += 1;

        const remainingBudget = maxTotalBytes - totalBytes;
        if (remainingBudget <= 0) {
          skipped.push(attachment);
          continue;
        }

        // Re-check cache in case another caller populated it while queued.
        const cachedNow = sourceCache.get(attachment.index);
        if (cachedNow) {
          if (
            cachedNow.byteLength <= maxPerFontBytes &&
            totalBytes + cachedNow.byteLength <= maxTotalBytes
          ) {
            totalBytes += cachedNow.byteLength;
            fromCache += 1;
            loaded.push(attachment);
            options.onFont?.(cachedNow, attachment);
          } else {
            skipped.push(attachment);
          }
          continue;
        }

        const readLimit = Math.min(maxPerFontBytes, remainingBudget);
        try {
          const outcome = await this.fetchWithDeduplication(
            mediaSourceId,
            attachment,
            readLimit,
            fetchImpl,
            signal,
          );
          if (signal?.aborted) return;

          if (outcome.status === 'failed') {
            failed.push(attachment);
            continue;
          }
          const bytes = outcome.bytes;
          if (
            !bytes ||
            bytes.byteLength === 0 ||
            bytes.byteLength > maxPerFontBytes ||
            totalBytes + bytes.byteLength > maxTotalBytes
          ) {
            skipped.push(attachment);
            continue;
          }

          sourceCache.set(attachment.index, bytes);
          totalBytes += bytes.byteLength;
          if (outcome.deduplicated) {
            fromCache += 1;
          } else {
            fetched += 1;
          }
          loaded.push(attachment);
          options.onFont?.(bytes, attachment);
        } catch {
          if (signal?.aborted) return;
          failed.push(attachment);
        }
      }
    };

    const workers: Promise<void>[] = [];
    for (let i = 0; i < workerCount; i += 1) {
      workers.push(runWorker());
    }
    await Promise.all(workers);

    return {
      loaded,
      skipped,
      failed,
      fromCache,
      fetched,
      totalBytes,
      aborted: Boolean(signal?.aborted),
    };
  }

  private async fetchWithDeduplication(
    mediaSourceId: string,
    attachment: FontAttachmentRef,
    maxBytes: number,
    fetchImpl: typeof fetch,
    callerSignal?: AbortSignal,
  ): Promise<{
    readonly status: 'ok' | 'oversize' | 'failed';
    readonly bytes: Uint8Array | null;
    readonly deduplicated: boolean;
  }> {
    let sourceInFlight = this.inFlight.get(mediaSourceId);
    if (!sourceInFlight) {
      sourceInFlight = new Map<number, InFlightFetch>();
      this.inFlight.set(mediaSourceId, sourceInFlight);
    }

    const existing = sourceInFlight.get(attachment.index);
    let deduplicated = false;
    let entry: InFlightFetch;

    if (existing) {
      deduplicated = true;
      entry = existing;
      entry.waiters += 1;
    } else {
      const controller = new AbortController();
      let failedFetch = false;
      const promise = (async (): Promise<Uint8Array | null> => {
        try {
          const response = await fetchImpl(attachment.url, {
            signal: controller.signal,
            credentials: 'omit',
          });
          if (!response.ok) {
            failedFetch = true;
            return null;
          }
          return await readBoundedBytes(response, maxBytes, controller.signal);
        } catch {
          failedFetch = true;
          return null;
        } finally {
          const bucket = this.inFlight.get(mediaSourceId);
          if (bucket?.get(attachment.index)?.controller === controller) {
            bucket.delete(attachment.index);
            if (bucket.size === 0) {
              this.inFlight.delete(mediaSourceId);
            }
          }
        }
      })();
      entry = {
        controller,
        promise: promise.then((bytes) => {
          if (failedFetch && !controller.signal.aborted) {
            throw new Error('font_fetch_failed');
          }
          return bytes;
        }),
        waiters: 1,
      };
      sourceInFlight.set(attachment.index, entry);
    }

    let released = false;
    const releaseWaiter = (abortIfEmpty: boolean): void => {
      if (released) return;
      released = true;
      entry.waiters = Math.max(0, entry.waiters - 1);
      if (abortIfEmpty && entry.waiters === 0) {
        entry.controller.abort();
      }
    };

    if (callerSignal) {
      const onAbort = (): void => {
        releaseWaiter(true);
      };
      if (callerSignal.aborted) {
        onAbort();
        return { status: 'oversize', bytes: null, deduplicated };
      }
      callerSignal.addEventListener('abort', onAbort, { once: true });
      try {
        const bytes = await entry.promise;
        return {
          status: bytes ? 'ok' : 'oversize',
          bytes,
          deduplicated,
        };
      } catch {
        return { status: 'failed', bytes: null, deduplicated };
      } finally {
        callerSignal.removeEventListener('abort', onAbort);
        releaseWaiter(false);
      }
    }

    try {
      const bytes = await entry.promise;
      return {
        status: bytes ? 'ok' : 'oversize',
        bytes,
        deduplicated,
      };
    } catch {
      return { status: 'failed', bytes: null, deduplicated };
    } finally {
      releaseWaiter(false);
    }
  }
}

export const defaultAssFontLoader = new AssFontLoader();

/**
 * Convenience helper backed by the shared session-scoped `defaultAssFontLoader`.
 */
export function loadAssFonts(
  mediaSourceId: string,
  attachments: readonly FontAttachmentRef[],
  options?: LoadAssFontsOptions,
): Promise<LoadAssFontsResult> {
  return defaultAssFontLoader.load(mediaSourceId, attachments, options);
}
