// The current response is always consumed progressively. Only future segments
// use these bounded queues, so an out-of-order completion cannot delay first paint.
const AHEAD_BYTES = 4 * 1024 * 1024;

interface PendingDownload {
  controller: AbortController;
  response: Promise<Response>;
}

/** One video track epoch owns all speculative requests, never the audio lane. */
export class DownloadWindow {
  private readonly pending = new Map<number, PendingDownload>();
  private readonly parent: AbortSignal;

  constructor(signal: AbortSignal) {
    this.parent = signal;
    signal.addEventListener('abort', this.cancel, { once: true });
  }

  fill(current: number, count: number, width: number, resolve: (index: number) => string): void {
    if (this.parent.aborted) return;
    if (!Number.isSafeInteger(current) || !Number.isSafeInteger(count)) return;
    const end = Math.min(count, current + width);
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

  private async download(url: string, signal: AbortSignal): Promise<Response> {
    const resp = await fetch(url, { signal, credentials: 'omit', priority: 'low' });
    if (!resp.ok || !resp.body) return resp;
    // Read ahead even when the preceding response is slow. Once the queue is
    // full, pipeThrough propagates backpressure instead of buffering a whole GOP.
    const queue = new TransformStream<Uint8Array, Uint8Array>(
      undefined, undefined, new ByteLengthQueuingStrategy({ highWaterMark: AHEAD_BYTES }),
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
