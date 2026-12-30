// Unified HTTP media transport owning immutable browser-cache probing, init.mp4
// cache, single-owner prefetch/caller in-flight table, and bounded lookahead
// download queues so abort/release lifecycles cannot drift across epochs.

const AHEAD_BYTES = 4 * 1024 * 1024;

interface InflightEntry {
  readonly url: string;
  readonly controller: AbortController;
  readonly promise: Promise<Response>;
  owner: 'prefetch' | 'caller' | 'closed';
  cleanup?: () => void;
  response?: Response;
}

interface PendingLookahead {
  readonly controller: AbortController;
  readonly response: Promise<Response>;
}

export interface LookaheadQueue {
  fill(current: number, count: number, width: number, resolve: (index: number) => string): void;
  observePolicy(response: Response): void;
  take(index: number, signal: AbortSignal): Promise<Response> | undefined;
  cancel(): void;
  close(): void;
}

/**
 * Single owner of all HTTP media fetches for a playback session:
 * - `initCache` (`url -> Uint8Array`) for CMAF init segments
 * - `inflight` single-owner prefetch/caller table with O(1) response release/abort
 * - immutable browser-cache probing (`fromBrowserCache`)
 * - bounded speculative lookahead queues (`createLookahead`) aborted automatically on `abortAll()`
 */
export class MediaTransport {
  private readonly immutable = new Set<string>();
  private readonly localResponses = new WeakSet<Response>();
  private readonly initCache = new Map<string, Uint8Array>();
  private readonly inflight = new Map<string, InflightEntry>();
  private readonly byResponse = new WeakMap<Response, InflightEntry>();
  private readonly activeLookaheads = new Set<LookaheadQueue>();

  getCachedInit(url: string): Uint8Array | undefined {
    return this.initCache.get(url);
  }

  setCachedInit(url: string, data: Uint8Array): void {
    this.initCache.set(url, data);
  }

  fromBrowserCache(response: Response): boolean {
    return this.localResponses.has(response);
  }

  prefetchInit(url: string): void {
    if (this.initCache.has(url)) return;
    this.startPrefetch(url);
  }

  prefetchSegment(url: string): void {
    this.startPrefetch(url);
  }

  /**
   * Aborts and drops an unclaimed prefetch entry for `url` without disturbing
   * any active caller fetch.
   */
  abortPrefetch(url: string): void {
    const entry = this.inflight.get(url);
    if (entry && entry.owner === 'prefetch') {
      this.closeEntry(entry, true);
    }
  }

  fetchInit(url: string, signal: AbortSignal): Promise<Response> {
    return this.fetchOrAttach(url, signal);
  }

  fetchSegment(url: string, signal: AbortSignal): Promise<Response> {
    return this.fetchOrAttach(url, signal);
  }

  /**
   * Releases an entry cleanly after its response body has been fully consumed
   * or closed without aborting the underlying fetch controller.
   */
  releaseResponse(resp: Response | null | undefined): void {
    if (!resp) return;
    const entry = this.byResponse.get(resp);
    if (!entry) return;
    this.byResponse.delete(resp);
    this.closeEntry(entry, false);
  }

  /**
   * Detaches an entry whose body reading stopped early or failed, aborting the
   * underlying fetch controller.
   */
  abortResponse(resp: Response | null | undefined): void {
    if (!resp) return;
    const entry = this.byResponse.get(resp);
    if (!entry) return;
    this.byResponse.delete(resp);
    this.closeEntry(entry, true);
  }

  /**
   * Creates a bounded speculative lookahead queue owned by this transport.
   * Automatically cancelled on parent signal abort or `transport.abortAll()`.
   */
  createLookahead(
    signal: AbortSignal,
    onBytes?: (bytes: number) => void,
  ): LookaheadQueue | undefined {
    if (typeof TransformStream !== 'function' || typeof ByteLengthQueuingStrategy !== 'function') {
      return undefined;
    }

    const pending = new Map<number, PendingLookahead>();
    let serverLimit = 4;

    const observePolicy = (response: Response): void => {
      const raw = response.headers.get('X-Goby-Parallel-Limit');
      if (raw === null) return;
      const limit = /^[1-4]$/.test(raw) ? Number(raw) : 1;
      if (limit >= serverLimit) return;
      serverLimit = limit;
      let keep = limit - 1;
      for (const [index, entry] of pending) {
        if (keep-- > 0) continue;
        pending.delete(index);
        entry.controller.abort();
      }
    };

    const download = async (url: string, reqSignal: AbortSignal): Promise<Response> => {
      const resp = await this.rawGet(url, reqSignal, 'low');
      const count = !this.fromBrowserCache(resp);
      observePolicy(resp);
      if (!resp.ok || !resp.body) return resp;
      const queue = new TransformStream<Uint8Array, Uint8Array>(
        {
          transform: (chunk, controller) => {
            if (count && !reqSignal.aborted) onBytes?.(chunk.byteLength);
            controller.enqueue(chunk);
          },
        },
        undefined,
        new ByteLengthQueuingStrategy({ highWaterMark: AHEAD_BYTES }),
      );
      return new Response(resp.body.pipeThrough(queue, { signal: reqSignal }), {
        status: resp.status,
        headers: resp.headers,
      });
    };

    const cancel = (): void => {
      for (const entry of pending.values()) entry.controller.abort();
      pending.clear();
    };

    const lookahead: LookaheadQueue = {
      fill(current, count, width, resolve) {
        if (signal.aborted || serverLimit === 1) return;
        if (!Number.isSafeInteger(current) || !Number.isSafeInteger(count)) return;
        const end = Math.min(count, current + Math.min(width, serverLimit));
        for (const [index, entry] of pending) {
          if (index <= current || index >= count) {
            entry.controller.abort();
            pending.delete(index);
          }
        }
        for (let index = current + 1; index < end; index += 1) {
          if (pending.has(index)) continue;
          const controller = new AbortController();
          const response = download(resolve(index), controller.signal);
          response.catch(() => undefined);
          pending.set(index, { controller, response });
        }
      },
      observePolicy,
      take(index, reqSignal) {
        const entry = pending.get(index);
        if (!entry) return undefined;
        pending.delete(index);
        if (reqSignal.aborted) entry.controller.abort();
        else reqSignal.addEventListener('abort', () => entry.controller.abort(), { once: true });
        return entry.response;
      },
      cancel,
      close: () => {
        signal.removeEventListener('abort', cancel);
        this.activeLookaheads.delete(lookahead);
        cancel();
      },
    };

    signal.addEventListener('abort', cancel, { once: true });
    this.activeLookaheads.add(lookahead);
    return lookahead;
  }

  /**
   * Aborts every in-flight fetch (unclaimed prefetches, active callers, and
   * active lookahead queues) and clears the inflight table.
   */
  abortAll(): void {
    for (const lookahead of this.activeLookaheads) {
      lookahead.cancel();
    }
    for (const entry of this.inflight.values()) {
      entry.cleanup?.();
      entry.cleanup = undefined;
      entry.owner = 'closed';
      if (entry.response) {
        this.byResponse.delete(entry.response);
        entry.response = undefined;
      }
      entry.controller.abort();
    }
    this.inflight.clear();
  }

  abortAllPrefetches(): void {
    this.abortAll();
  }

  private async rawGet(
    url: string,
    signal: AbortSignal,
    priority: RequestPriority = 'auto',
  ): Promise<Response> {
    const options: RequestInit = { signal, credentials: 'omit', priority };
    if (this.immutable.has(url)) {
      try {
        const hit = await fetch(url, { ...options, mode: 'same-origin', cache: 'only-if-cached' });
        if (hit.ok) {
          this.localResponses.add(hit);
          return hit;
        }
        void hit.body?.cancel().catch(() => {});
      } catch (error) {
        if (signal.aborted) throw error;
      }
    }
    const response = await fetch(url, options);
    if (response.ok && response.headers.get('Cache-Control')?.includes('immutable')) {
      if (this.immutable.size >= 1024) {
        this.immutable.delete(this.immutable.values().next().value!);
      }
      this.immutable.add(url);
    }
    return response;
  }

  private startPrefetch(url: string): void {
    if (this.inflight.has(url)) return;
    const controller = new AbortController();
    const promise = this.rawGet(url, controller.signal);
    const entry: InflightEntry = {
      url,
      controller,
      promise,
      owner: 'prefetch',
    };
    this.inflight.set(url, entry);

    promise.then(
      (resp) => {
        if (entry.owner === 'closed') {
          void resp.body?.cancel().catch(() => undefined);
          return;
        }
        entry.response = resp;
      },
      () => {
        if (entry.owner === 'prefetch') {
          this.closeEntry(entry, false);
        }
      },
    );
  }

  private fetchOrAttach(url: string, signal: AbortSignal): Promise<Response> {
    const existing = this.inflight.get(url);
    if (existing && existing.owner === 'prefetch') {
      if (signal.aborted) {
        this.closeEntry(existing, true);
        return Promise.reject(new DOMException('Aborted', 'AbortError'));
      }
      return this.claimEntry(existing, signal);
    }

    if (signal.aborted) {
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }

    if (existing) {
      return this.rawGet(url, signal);
    }

    const controller = new AbortController();
    const promise = this.rawGet(url, controller.signal);
    promise.catch(() => undefined);
    const entry: InflightEntry = {
      url,
      controller,
      promise,
      owner: 'caller',
    };
    this.inflight.set(url, entry);
    return this.claimEntry(entry, signal);
  }

  private claimEntry(entry: InflightEntry, signal: AbortSignal): Promise<Response> {
    return new Promise<Response>((resolve, reject) => {
      let settled = false;
      const onAbort = () => {
        this.closeEntry(entry, true);
        if (!settled) {
          settled = true;
          reject(new DOMException('Aborted', 'AbortError'));
        }
      };

      entry.owner = 'caller';
      entry.cleanup = () => {
        signal.removeEventListener('abort', onAbort);
      };
      signal.addEventListener('abort', onAbort, { once: true });

      entry.promise.then(
        (resp) => {
          if (settled || signal.aborted || entry.owner !== 'caller') {
            this.closeEntry(entry, true);
            void resp.body?.cancel().catch(() => undefined);
            if (!settled) {
              settled = true;
              reject(new DOMException('Aborted', 'AbortError'));
            }
            return;
          }
          entry.response = resp;
          this.byResponse.set(resp, entry);
          settled = true;
          resolve(resp);
        },
        (err) => {
          this.closeEntry(entry, false);
          if (!settled) {
            settled = true;
            reject(err);
          }
        },
      );
    });
  }

  private closeEntry(entry: InflightEntry, abort: boolean): void {
    if (entry.owner === 'closed') return;
    entry.owner = 'closed';
    entry.cleanup?.();
    entry.cleanup = undefined;
    if (entry.response) {
      this.byResponse.delete(entry.response);
      if (abort) {
        void entry.response.body?.cancel().catch(() => undefined);
      }
      entry.response = undefined;
    }
    if (this.inflight.get(entry.url) === entry) {
      this.inflight.delete(entry.url);
    }
    if (abort) {
      entry.controller.abort();
    }
  }
}

export { MediaTransport as SegmentFetchStore };
