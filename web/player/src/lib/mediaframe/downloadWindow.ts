// The current response is always consumed progressively. Only future segments
// use these bounded queues, so an out-of-order completion cannot delay first paint.
const AHEAD_BYTES = 4 * 1024 * 1024;

// Only a repeated, immutable URL can reuse a browser response within a viewing.
// Probe the browser cache on those seeks only. X-Goby-Cache describes the
// *server* cache: those responses still travel across the network.
export class MediaFetch {
  private readonly immutable = new Set<string>();
  private readonly local = new WeakSet<Response>();

  async get(url: string, signal: AbortSignal, priority: RequestPriority = 'auto'): Promise<Response> {
    const options: RequestInit = { signal, credentials: 'omit', priority };
    if (this.immutable.has(url)) {
      try {
        const hit = await fetch(url, { ...options, mode: 'same-origin', cache: 'only-if-cached' });
        if (hit.ok) {
          this.local.add(hit);
          return hit;
        }
        void hit.body?.cancel().catch(() => {});
      } catch (error) {
        if (signal.aborted) throw error;
        // A miss can reject instead of returning HTTP 504.
      }
    }
    const response = await fetch(url, options);
    if (response.ok && response.headers.get('Cache-Control')?.includes('immutable')) {
      if (this.immutable.size >= 1024) this.immutable.delete(this.immutable.values().next().value!);
      this.immutable.add(url);
    }
    return response;
  }

  fromBrowserCache(response: Response): boolean {
    return this.local.has(response);
  }
}

interface PendingDownload {
  controller: AbortController;
  response: Promise<Response>;
}

/** One video track epoch owns all speculative requests, never the audio lane. */
export class DownloadWindow {
  private readonly pending = new Map<number, PendingDownload>();
  private readonly parent: AbortSignal;
  private readonly media: MediaFetch;

  private readonly onBytes?: (bytes: number) => void;
  private serverLimit = 4;

  constructor(signal: AbortSignal, media: MediaFetch, onBytes?: (bytes: number) => void) {
    this.media = media;
    this.onBytes = onBytes;
    this.parent = signal;
    signal.addEventListener('abort', this.cancel, { once: true });
  }

  fill(current: number, count: number, width: number, resolve: (index: number) => string): void {
    if (this.parent.aborted || this.serverLimit === 1) return;
    if (!Number.isSafeInteger(current) || !Number.isSafeInteger(count)) return;
    const end = Math.min(count, current + Math.min(width, this.serverLimit));
    for (const [index, entry] of this.pending) {
      // A shrinking forward budget stops new work, not already paid-for bytes.
      if (index <= current || index >= count) {
        entry.controller.abort();
        this.pending.delete(index);
      }
    }
    for (let index = current + 1; index < end; index++) {
      if (this.pending.has(index)) continue;
      const controller = new AbortController();
      const response = this.download(resolve(index), controller.signal);
      // A failure matters only if this index becomes the next required segment.
      response.catch(() => undefined);
      this.pending.set(index, { controller, response });
    }
  }

  observePolicy(response: Response): void {
    const raw = response.headers.get('X-Goby-Parallel-Limit');
    if (raw === null) return;
    const limit = /^[1-4]$/.test(raw) ? Number(raw) : 1;
    if (limit >= this.serverLimit) return;
    this.serverLimit = limit;
    // Entries are inserted in playback order. Keep the nearest requests and
    // reserve one slot for the current body, which is not in this map.
    let keep = limit - 1;
    for (const [index, entry] of this.pending) {
      if (keep-- > 0) continue;
      this.pending.delete(index);
      entry.controller.abort();
    }
  }

  private async download(url: string, signal: AbortSignal): Promise<Response> {
    const resp = await this.media.get(url, signal, 'low');
    const count = !this.media.fromBrowserCache(resp);
    this.observePolicy(resp);
    if (!resp.ok || !resp.body) return resp;
    // Read ahead even when the preceding response is slow. Once the queue is
    // full, pipeThrough propagates backpressure instead of buffering a whole GOP.
    const queue = new TransformStream<Uint8Array, Uint8Array>(
      {
        transform: (chunk, controller) => {
          if (count && !signal.aborted) this.onBytes?.(chunk.byteLength);
          controller.enqueue(chunk);
        },
      },
      undefined, new ByteLengthQueuingStrategy({ highWaterMark: AHEAD_BYTES }),
    );
    return new Response(resp.body.pipeThrough(queue, { signal }), {
      status: resp.status, headers: resp.headers,
    });
  }

  take(index: number, signal: AbortSignal): Promise<Response> | undefined {
    const entry = this.pending.get(index);
    if (!entry) return undefined;
    this.pending.delete(index);
    // Ownership passes to the current segment until body consumption finishes.
    if (signal.aborted) entry.controller.abort();
    else signal.addEventListener('abort', () => entry.controller.abort(), { once: true });
    return entry.response;
  }

  cancel = (): void => {
    for (const entry of this.pending.values()) entry.controller.abort();
    this.pending.clear();
  };

  close(): void {
    this.parent.removeEventListener('abort', this.cancel);
    this.cancel();
  }
}
