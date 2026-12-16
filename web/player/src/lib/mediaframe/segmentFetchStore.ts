import { MediaFetch } from './downloadWindow.ts';

interface InflightEntry {
  readonly url: string;
  readonly controller: AbortController;
  readonly promise: Promise<Response>;
  owner: 'prefetch' | 'caller' | 'closed';
  cleanup?: () => void;
  response?: Response;
}

/**
 * Manages cached `init.mp4` byte payloads and a single-owner in-flight fetch
 * table (`url -> InflightEntry`) for speculative startup prefetches and
 * caller-driven pulls, preserving cancellation from prefetch handoff through
 * response-body consumption with O(1) response release/abort lookup.
 */
export class SegmentFetchStore {
  readonly media = new MediaFetch();
  private readonly initCache = new Map<string, Uint8Array>();
  private readonly inflight = new Map<string, InflightEntry>();
  private readonly byResponse = new WeakMap<Response, InflightEntry>();

  getCachedInit(url: string): Uint8Array | undefined {
    return this.initCache.get(url);
  }

  setCachedInit(url: string, data: Uint8Array): void {
    this.initCache.set(url, data);
  }

  prefetchInit(url: string): void {
    if (this.initCache.has(url)) return;
    this.startPrefetch(url);
  }

  prefetchSegment(url: string): void {
    this.startPrefetch(url);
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
   * Aborts every in-flight fetch (unclaimed prefetches and active callers)
   * and clears the inflight table.
   */
  abortAll(): void {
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

  private startPrefetch(url: string): void {
    if (this.inflight.has(url)) return;
    const controller = new AbortController();
    const promise = this.media.get(url, controller.signal);
    const entry: InflightEntry = {
      url,
      controller,
      promise,
      owner: 'prefetch',
    };
    this.inflight.set(url, entry);

    // Prevent unhandled rejections if destroyed/aborted before consumption, and
    // evict a failed unclaimed prefetch so a subsequent pull starts fresh.
    promise.then(
      () => undefined,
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
      return this.media.get(url, signal);
    }

    const controller = new AbortController();
    const promise = this.media.get(url, controller.signal);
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
