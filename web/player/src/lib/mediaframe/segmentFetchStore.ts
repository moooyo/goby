import { MediaFetch } from './downloadWindow.ts';

interface ConsumerHandle {
  readonly kind: 'prefetch' | 'caller';
  readonly cleanup?: () => void;
  response?: Response;
}

interface InflightEntry {
  readonly url: string;
  readonly controller: AbortController;
  readonly promise: Promise<Response>;
  readonly consumers: Set<ConsumerHandle>;
  prefetchToken: ConsumerHandle | null;
}

/**
 * Manages cached `init.mp4` byte payloads and a single ref-counted in-flight
 * fetch table (`url -> InflightEntry`) for speculative startup prefetches and
 * caller-driven pulls, preserving cancellation from prefetch handoff all the
 * way through response-body consumption.
 */
export class SegmentFetchStore {
  readonly media = new MediaFetch();
  private readonly initCache = new Map<string, Uint8Array>();
  private readonly inflight = new Map<string, InflightEntry>();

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
   * Releases a consumer cleanly after its response body has been fully
   * consumed or closed without aborting the underlying fetch controller.
   */
  releaseResponse(resp: Response | null | undefined): void {
    if (!resp) return;
    const match = this.findConsumerByResponse(resp);
    if (!match) return;
    this.detachConsumer(match.entry, match.consumer, false);
  }

  /**
   * Detaches a consumer whose body reading stopped early or failed, aborting
   * the underlying fetch controller once zero consumers remain.
   */
  abortResponse(resp: Response | null | undefined): void {
    if (!resp) return;
    const match = this.findConsumerByResponse(resp);
    if (!match) return;
    this.detachConsumer(match.entry, match.consumer, true);
  }

  /**
   * Aborts every in-flight fetch (unclaimed prefetches and active consumers)
   * and clears the inflight table.
   */
  abortAll(): void {
    for (const entry of this.inflight.values()) {
      for (const consumer of entry.consumers) {
        consumer.cleanup?.();
      }
      entry.consumers.clear();
      entry.prefetchToken = null;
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
    const prefetchToken: ConsumerHandle = { kind: 'prefetch' };
    const entry: InflightEntry = {
      url,
      controller,
      promise,
      consumers: new Set([prefetchToken]),
      prefetchToken,
    };
    this.inflight.set(url, entry);

    // Prevent unhandled rejections if destroyed/aborted before consumption, and
    // evict a failed unclaimed prefetch so a subsequent pull starts fresh.
    promise.then(
      () => undefined,
      () => {
        if (
          entry.prefetchToken === prefetchToken &&
          entry.consumers.size === 1 &&
          entry.consumers.has(prefetchToken)
        ) {
          this.detachConsumer(entry, prefetchToken, false);
        }
      },
    );
  }

  private fetchOrAttach(url: string, signal: AbortSignal): Promise<Response> {
    const existing = this.inflight.get(url);
    if (existing && existing.prefetchToken) {
      if (signal.aborted) {
        this.detachConsumer(existing, existing.prefetchToken, true);
        return Promise.reject(new DOMException('Aborted', 'AbortError'));
      }
      return this.attachConsumer(existing, signal);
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
      consumers: new Set(),
      prefetchToken: null,
    };
    this.inflight.set(url, entry);
    return this.attachConsumer(entry, signal);
  }

  private attachConsumer(entry: InflightEntry, signal: AbortSignal): Promise<Response> {
    return new Promise<Response>((resolve, reject) => {
      let settled = false;
      const onAbort = () => {
        this.detachConsumer(entry, consumer, true);
        if (!settled) {
          settled = true;
          reject(new DOMException('Aborted', 'AbortError'));
        }
      };
      const consumer: ConsumerHandle = {
        kind: 'caller',
        cleanup: () => {
          signal.removeEventListener('abort', onAbort);
        },
      };

      // Attach caller before removing the prefetch token so the ref-count never
      // dips to zero during handoff.
      entry.consumers.add(consumer);
      if (entry.prefetchToken) {
        this.detachConsumer(entry, entry.prefetchToken, false);
      }
      signal.addEventListener('abort', onAbort, { once: true });

      entry.promise.then(
        (resp) => {
          if (settled || signal.aborted || !entry.consumers.has(consumer)) {
            this.detachConsumer(entry, consumer, true);
            if (entry.consumers.size === 0) {
              void resp.body?.cancel().catch(() => undefined);
            }
            if (!settled) {
              settled = true;
              reject(new DOMException('Aborted', 'AbortError'));
            }
            return;
          }
          consumer.response = resp;
          settled = true;
          resolve(resp);
        },
        (err) => {
          this.detachConsumer(entry, consumer, false);
          if (!settled) {
            settled = true;
            reject(err);
          }
        },
      );
    });
  }

  private detachConsumer(
    entry: InflightEntry,
    consumer: ConsumerHandle,
    abortIfLast: boolean,
  ): void {
    if (!entry.consumers.delete(consumer)) return;
    consumer.cleanup?.();
    if (entry.prefetchToken === consumer) {
      entry.prefetchToken = null;
    }
    if (entry.consumers.size === 0) {
      if (this.inflight.get(entry.url) === entry) {
        this.inflight.delete(entry.url);
      }
      if (abortIfLast) {
        entry.controller.abort();
      }
    }
  }

  private findConsumerByResponse(
    resp: Response,
  ): { readonly entry: InflightEntry; readonly consumer: ConsumerHandle } | null {
    for (const entry of this.inflight.values()) {
      for (const consumer of entry.consumers) {
        if (consumer.response === resp) {
          return { entry, consumer };
        }
      }
    }
    return null;
  }
}
