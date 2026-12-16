import type { WasmAudioWorkerRequest, WasmAudioWorkerResponse } from './wasmAudioWorker.ts';

export interface WasmAudioTranscodeOptions {
  readonly sequenceNumber: number;
  readonly targetChannels: number;
  readonly reset: boolean;
  readonly flushEof: boolean;
  readonly needInit: boolean;
  /**
   * When true and `gbra` spans its full backing ArrayBuffer, transfer it directly
   * to the Worker without an intermediate copy.
   */
  readonly transferInput?: boolean;
}

export interface WasmAudioTranscodeResult {
  readonly initSegment?: Uint8Array;
  readonly mediaSegment?: Uint8Array;
}

export interface WasmAudioStreamOptions extends Omit<WasmAudioTranscodeOptions, 'transferInput'> {
  readonly signal: AbortSignal;
  readonly onBytes?: (bytes: number) => void;
  readonly onFragment: (fragment: WasmAudioTranscodeResult) => void;
  readonly emitThresholdFrames?: number;
}

export interface WasmAudioDecoder {
  transcode(gbra: Uint8Array, opts: WasmAudioTranscodeOptions): Promise<WasmAudioTranscodeResult>;
  transcodeStream?(
    body: ReadableStream<Uint8Array>,
    opts: WasmAudioStreamOptions,
  ): Promise<{ readonly totalBytes: number; readonly emittedFragments: number }>;
  supportsStreaming?(): boolean;
  prewarm?(): void;
  reset(): void;
  destroy(): void;
}

function toOwnedArrayBuffer(chunk: Uint8Array, allowDirectTransfer: boolean): ArrayBuffer {
  if (
    allowDirectTransfer &&
    chunk.byteOffset === 0 &&
    chunk.byteLength === chunk.buffer.byteLength &&
    chunk.buffer instanceof ArrayBuffer
  ) {
    return chunk.buffer;
  }
  return chunk.slice().buffer as ArrayBuffer;
}

/**
 * Main-thread client managing the lazy Web Worker that decodes GBRA v1
 * TrueHD/MLP/DTS/AC-3/E-AC-3 segments into lossless 16/24-bit CMAF fLaC
 * fragments for MSE.
 */
export class WasmAudioWorkerClient implements WasmAudioDecoder {
  private worker: Worker | null = null;
  private nextId = 1;
  private epoch = 0;
  private pending = new Map<
    number,
    {
      resolve: (res: WasmAudioTranscodeResult) => void;
      reject: (err: Error) => void;
    }
  >();
  private destroyed = false;
  private unhealthy = false;
  private prewarmed = false;
  private nativeStreamingSupported = false;
  private readonly wasmModuleUrl?: string;
  private readonly wasmBinaryUrl?: string;

  constructor(wasmModuleUrl?: string, wasmBinaryUrl?: string) {
    this.wasmModuleUrl = wasmModuleUrl;
    this.wasmBinaryUrl = wasmBinaryUrl;
  }

  get moduleUrl(): string | undefined {
    return this.wasmModuleUrl;
  }

  get binaryUrl(): string | undefined {
    return this.wasmBinaryUrl;
  }

  isHealthy(): boolean {
    return !this.destroyed && !this.unhealthy;
  }

  supportsStreaming(): boolean {
    return this.nativeStreamingSupported;
  }

  prewarm(): void {
    if (this.destroyed || this.prewarmed) return;
    this.prewarmed = true;
    try {
      const worker = this.ensureWorker();
      const id = this.nextId++;
      worker.postMessage({
        id,
        kind: 'prewarm',
        ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
        ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
      } satisfies WasmAudioWorkerRequest);
    } catch {
      this.prewarmed = false;
    }
  }

  private ensureWorker(): Worker {
    if (this.destroyed) {
      throw new Error('WasmAudioWorkerClient has been destroyed');
    }
    if (!this.worker) {
      let w: Worker;
      try {
        w = new Worker(new URL('./wasmAudioWorker.ts', import.meta.url), {
          type: 'module',
        });
      } catch (err) {
        this.unhealthy = true;
        throw err;
      }
      w.onmessage = (ev: MessageEvent<WasmAudioWorkerResponse>) => {
        const msg = ev.data;
        if (msg.ok && typeof msg.supportsStreaming === 'boolean') {
          this.nativeStreamingSupported = msg.supportsStreaming;
        }
        const entry = this.pending.get(msg.id);
        if (!entry) return;
        this.pending.delete(msg.id);
        if (!msg.ok) {
          entry.reject(new Error(msg.error));
          return;
        }
        entry.resolve({
          initSegment: msg.initSegment ? new Uint8Array(msg.initSegment) : undefined,
          mediaSegment: msg.mediaSegment ? new Uint8Array(msg.mediaSegment) : undefined,
        });
      };
      w.onerror = (ev: ErrorEvent) => {
        this.unhealthy = true;
        const err = new Error(ev.message || 'WASM audio worker error');
        for (const [, p] of this.pending) {
          p.reject(err);
        }
        this.pending.clear();
      };
      this.worker = w;
    }
    return this.worker;
  }

  private postRequest(
    req: WasmAudioWorkerRequest,
    transfer: Transferable[] = [],
  ): Promise<WasmAudioTranscodeResult> {
    const worker = this.ensureWorker();
    return new Promise<WasmAudioTranscodeResult>((resolve, reject) => {
      this.pending.set(req.id, { resolve, reject });
      worker.postMessage(req, transfer);
    });
  }

  transcode(gbra: Uint8Array, opts: WasmAudioTranscodeOptions): Promise<WasmAudioTranscodeResult> {
    const id = this.nextId++;
    const owned = toOwnedArrayBuffer(gbra, Boolean(opts.transferInput));
    const req: WasmAudioWorkerRequest = {
      id,
      kind: 'transcode',
      epoch: this.epoch,
      gbra: owned,
      sequenceNumber: opts.sequenceNumber,
      targetChannels: opts.targetChannels,
      reset: opts.reset,
      flushEof: opts.flushEof,
      needInit: opts.needInit,
      ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
      ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
    };
    return this.postRequest(req, [owned]);
  }

  async transcodeStream(
    body: ReadableStream<Uint8Array>,
    opts: WasmAudioStreamOptions,
  ): Promise<{ readonly totalBytes: number; readonly emittedFragments: number }> {
    const { signal } = opts;
    if (signal.aborted) {
      void body.cancel().catch(() => undefined);
      throw new DOMException('Aborted', 'AbortError');
    }

    const capturedEpoch = this.epoch;
    await this.postRequest({
      id: this.nextId++,
      kind: 'stream-begin',
      epoch: capturedEpoch,
      sequenceNumber: opts.sequenceNumber,
      targetChannels: opts.targetChannels,
      reset: opts.reset,
      needInit: opts.needInit,
      ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
      ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
    });

    const reader = body.getReader();
    const onAbort = () => {
      void reader.cancel().catch(() => undefined);
    };
    signal.addEventListener('abort', onAbort, { once: true });

    let totalBytes = 0;
    let emittedFragments = 0;
    let completed = false;
    try {
      while (!signal.aborted) {
        const { done, value } = await reader.read();
        if (done) {
          completed = !signal.aborted;
          break;
        }
        if (!value || value.byteLength === 0) continue;
        totalBytes += value.byteLength;
        opts.onBytes?.(value.byteLength);

        const owned = toOwnedArrayBuffer(value, true);
        const res = await this.postRequest(
          {
            id: this.nextId++,
            kind: 'stream-feed',
            epoch: capturedEpoch,
            chunk: owned,
            emitThresholdFrames: opts.emitThresholdFrames,
          },
          [owned],
        );
        if (signal.aborted) break;
        if (res.initSegment?.byteLength || res.mediaSegment?.byteLength) {
          emittedFragments += 1;
          opts.onFragment(res);
        }
      }
    } finally {
      signal.removeEventListener('abort', onAbort);
      if (!completed) {
        await reader.cancel().catch(() => undefined);
      }
      try {
        reader.releaseLock();
      } catch {
        // Ignore if lock was already released.
      }
    }

    if (signal.aborted) {
      throw new DOMException('Aborted', 'AbortError');
    }

    const tail = await this.postRequest({
      id: this.nextId++,
      kind: 'stream-finish',
      epoch: capturedEpoch,
      flushEof: opts.flushEof,
    });
    if (signal.aborted) {
      throw new DOMException('Aborted', 'AbortError');
    }
    if (tail.initSegment?.byteLength || tail.mediaSegment?.byteLength) {
      emittedFragments += 1;
      opts.onFragment(tail);
    }

    return { totalBytes, emittedFragments };
  }

  reset(): void {
    this.epoch += 1;
    if (this.pending.size > 0) {
      const err = new DOMException('WASM audio decoder reset', 'AbortError');
      const entries = [...this.pending.values()];
      this.pending.clear();
      for (const p of entries) {
        p.reject(err);
      }
    }
    if (!this.worker || this.destroyed) return;
    const id = this.nextId++;
    this.worker.postMessage({ id, kind: 'reset', epoch: this.epoch } satisfies WasmAudioWorkerRequest);
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    for (const [, p] of this.pending) {
      p.reject(new Error('WASM audio client destroyed'));
    }
    this.pending.clear();
    if (this.worker) {
      try {
        this.worker.postMessage({ id: 0, kind: 'destroy' } satisfies WasmAudioWorkerRequest);
      } catch {
        // Ignore postMessage failure during teardown.
      }
      this.worker.terminate();
      this.worker = null;
    }
  }
}

// Single-slot reusable Worker pool so episode switches and renegotiations
// avoid re-spawning the Worker and re-compiling goby_audio.wasm.
let pooledWasmClient: WasmAudioWorkerClient | null = null;

export function acquireSharedWasmAudioDecoder(
  wasmModuleUrl?: string,
  wasmBinaryUrl?: string,
): WasmAudioWorkerClient {
  if (
    pooledWasmClient &&
    pooledWasmClient.isHealthy() &&
    pooledWasmClient.moduleUrl === wasmModuleUrl &&
    pooledWasmClient.binaryUrl === wasmBinaryUrl
  ) {
    const reused = pooledWasmClient;
    pooledWasmClient = null;
    return reused;
  }
  return new WasmAudioWorkerClient(wasmModuleUrl, wasmBinaryUrl);
}

export function releaseSharedWasmAudioDecoder(client: WasmAudioWorkerClient): void {
  if (!client.isHealthy()) {
    client.destroy();
    return;
  }
  client.reset();
  if (!pooledWasmClient) {
    pooledWasmClient = client;
  } else if (pooledWasmClient !== client) {
    client.destroy();
  }
}
