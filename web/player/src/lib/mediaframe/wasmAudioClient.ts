import type {
  WasmAudioPcmPayload,
  WasmAudioWorkerRequest,
  WasmAudioWorkerResponse,
} from './wasmAudioWorker.ts';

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

export type WasmAudioPcmResult = WasmAudioPcmPayload;

export interface WasmAudioDecodePcmOptions {
  readonly reset?: boolean;
  /**
   * When true and `gbra` spans its full backing ArrayBuffer, transfer it directly
   * to the Worker without an intermediate copy.
   */
  readonly transferInput?: boolean;
}

export interface WasmAudioStreamOptions extends Omit<WasmAudioTranscodeOptions, 'transferInput'> {
  readonly signal: AbortSignal;
  readonly onBytes?: (bytes: number) => void;
  readonly onFragment: (fragment: WasmAudioTranscodeResult) => void;
  readonly emitThresholdFrames?: number;
}

export interface WasmAudioPcmStreamOptions {
  readonly codec: string | number;
  readonly maxChannels: number;
  readonly targetSampleRate: number;
  readonly reset?: boolean;
  readonly flushEof: boolean;
  readonly signal: AbortSignal;
  readonly onBytes?: (bytes: number) => void;
  readonly onPcmChunk: (chunk: WasmAudioPcmResult) => void;
}

export interface WasmAudioDecoder {
  readonly directPcmSupported?: boolean;
  readonly streamingPcmSupported?: boolean;
  transcode(gbra: Uint8Array, opts: WasmAudioTranscodeOptions): Promise<WasmAudioTranscodeResult>;
  decodePcm?(
    gbraBytes: Uint8Array,
    codec: string | number,
    maxChannels: number,
    targetSampleRate: number,
    signal?: AbortSignal,
    opts?: WasmAudioDecodePcmOptions,
  ): Promise<WasmAudioPcmResult>;
  decodePcmStream?(
    body: ReadableStream<Uint8Array>,
    opts: WasmAudioPcmStreamOptions,
  ): Promise<{ readonly totalBytes: number; readonly emittedChunks: number }>;
  transcodeStream?(
    body: ReadableStream<Uint8Array>,
    opts: WasmAudioStreamOptions,
  ): Promise<{ readonly totalBytes: number; readonly emittedFragments: number }>;
  supportsStreaming?(): boolean;
  isPrewarmSettled?(): boolean;
  waitForPrewarm?(timeoutMs?: number): Promise<void>;
  prewarm?(): void;
  reset(): void;
  destroy(): void;
}

/**
 * Maps an audio codec string (or numeric GBRA codec ID) to its GBRA v1 wire tag.
 * Returns `0` for unknown/fLaC placeholder strings so WASM reads the authoritative
 * codec tag directly from byte 5 of the GBRA v1 header.
 */
export function mapAudioCodecToGbraId(codec?: string | number): number {
  if (typeof codec === 'number') {
    return Number.isInteger(codec) && codec >= 0 && codec <= 5 ? codec : 0;
  }
  if (!codec) return 0;
  const low = codec.trim().toLowerCase();
  if (low.includes('truehd') || low === 'mlpa') return 4;
  if (low.includes('mlp')) return 5;
  if (
    low.includes('dts') ||
    low.includes('dca') ||
    low === 'dtsc' ||
    low === 'dtsh' ||
    low === 'dtsl' ||
    low === 'dtse'
  ) {
    return 3;
  }
  if (low.includes('eac3') || low.includes('ec-3') || low === 'eac-3') return 2;
  if (low.includes('ac3') || low.includes('ac-3')) return 1;
  return 0;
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
      cleanup?: () => void;
    }
  >();
  private pendingPcm = new Map<
    number,
    {
      resolve: (res: WasmAudioPcmResult) => void;
      reject: (err: Error) => void;
      cleanup?: () => void;
    }
  >();
  private destroyed = false;
  private unhealthy = false;
  private prewarmed = false;
  private prewarmSettled = false;
  private prewarmId: number | null = null;
  private prewarmPromise: Promise<void> | null = null;
  private prewarmResolve: (() => void) | null = null;
  private nativeStreamingSupported = false;
  private directPcmCapable = false;
  private streamingPcmCapable = false;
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

  get directPcmSupported(): boolean {
    return this.directPcmCapable;
  }

  get streamingPcmSupported(): boolean {
    return this.streamingPcmCapable;
  }

  isHealthy(): boolean {
    return !this.destroyed && !this.unhealthy;
  }

  supportsStreaming(): boolean {
    return this.nativeStreamingSupported;
  }

  isPrewarmSettled(): boolean {
    return this.prewarmSettled;
  }

  waitForPrewarm(timeoutMs = 250): Promise<void> {
    if (this.prewarmSettled || this.destroyed || this.unhealthy) {
      return Promise.resolve();
    }
    if (!this.prewarmed) {
      this.prewarm();
    }
    const p = this.prewarmPromise;
    if (!p || this.prewarmSettled) {
      return Promise.resolve();
    }
    if (timeoutMs <= 0) {
      return p;
    }
    return new Promise<void>((resolve) => {
      let done = false;
      const finish = () => {
        if (done) return;
        done = true;
        clearTimeout(timer);
        resolve();
      };
      const timer = setTimeout(finish, timeoutMs);
      void p.then(finish, finish);
    });
  }

  prewarm(): void {
    if (this.destroyed || this.prewarmed) return;
    this.prewarmed = true;
    try {
      const worker = this.ensureWorker();
      const id = this.nextId++;
      this.prewarmId = id;
      this.prewarmPromise = new Promise<void>((resolve) => {
        this.prewarmResolve = resolve;
      });
      worker.postMessage({
        id,
        kind: 'prewarm',
        ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
        ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
      } satisfies WasmAudioWorkerRequest);
    } catch {
      this.unhealthy = true;
      this.prewarmed = false;
      this.settlePrewarm();
    }
  }

  private settlePrewarm(): void {
    this.prewarmSettled = true;
    this.prewarmId = null;
    const resolve = this.prewarmResolve;
    this.prewarmResolve = null;
    resolve?.();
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
        if (msg.ok && typeof msg.directPcmSupported === 'boolean') {
          this.directPcmCapable = msg.directPcmSupported;
        }
        if (msg.ok && typeof msg.streamingPcmSupported === 'boolean') {
          this.streamingPcmCapable = msg.streamingPcmSupported;
        }
        if (!msg.ok && msg.initFailed) {
          this.unhealthy = true;
        }
        if (this.prewarmId !== null && msg.id === this.prewarmId) {
          if (!msg.ok) {
            this.unhealthy = true;
          }
          this.settlePrewarm();
        }
        const pcmEntry = this.pendingPcm.get(msg.id);
        if (pcmEntry) {
          this.pendingPcm.delete(msg.id);
          pcmEntry.cleanup?.();
          if (!msg.ok) {
            pcmEntry.reject(new Error(msg.error));
            return;
          }
          pcmEntry.resolve(
            msg.pcm ?? {
              channels: [],
              frames: 0,
              sampleRate: 48_000,
              firstPtsMs: 0,
            },
          );
          return;
        }
        const entry = this.pending.get(msg.id);
        if (!entry) return;
        this.pending.delete(msg.id);
        entry.cleanup?.();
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
        this.settlePrewarm();
        const err = new Error(ev.message || 'WASM audio worker error');
        for (const [, p] of this.pending) {
          p.cleanup?.();
          p.reject(err);
        }
        this.pending.clear();
        for (const [, p] of this.pendingPcm) {
          p.cleanup?.();
          p.reject(err);
        }
        this.pendingPcm.clear();
      };
      this.worker = w;
    }
    return this.worker;
  }

  private postRequest(
    req: WasmAudioWorkerRequest,
    transfer: Transferable[] = [],
    signal?: AbortSignal,
  ): Promise<WasmAudioTranscodeResult> {
    if (signal?.aborted) {
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }
    const worker = this.ensureWorker();
    return new Promise<WasmAudioTranscodeResult>((resolve, reject) => {
      let onAbort: (() => void) | undefined;
      const cleanup = () => {
        if (signal && onAbort) {
          signal.removeEventListener('abort', onAbort);
          onAbort = undefined;
        }
      };
      if (signal) {
        onAbort = () => {
          if (this.pending.delete(req.id)) {
            cleanup();
            reject(new DOMException('Aborted', 'AbortError'));
          }
        };
        signal.addEventListener('abort', onAbort, { once: true });
      }
      this.pending.set(req.id, { resolve, reject, cleanup });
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

  private postPcmRequest(
    req: WasmAudioWorkerRequest,
    transfer: Transferable[] = [],
    signal?: AbortSignal,
  ): Promise<WasmAudioPcmResult> {
    if (signal?.aborted) {
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }
    const worker = this.ensureWorker();
    return new Promise<WasmAudioPcmResult>((resolve, reject) => {
      let onAbort: (() => void) | undefined;
      const cleanup = () => {
        if (signal && onAbort) {
          signal.removeEventListener('abort', onAbort);
          onAbort = undefined;
        }
      };
      if (signal) {
        onAbort = () => {
          if (this.pendingPcm.delete(req.id)) {
            cleanup();
            reject(new DOMException('Aborted', 'AbortError'));
          }
        };
        signal.addEventListener('abort', onAbort, { once: true });
      }
      this.pendingPcm.set(req.id, { resolve, reject, cleanup });
      worker.postMessage(req, transfer);
    });
  }

  /**
   * Decodes one GBRA v1 segment directly to planar `Float32Array[]` PCM in the
   * Web Worker (bypassing FLAC encoding and ISO-BMFF muxing), honoring `signal`.
   */
  decodePcm(
    gbraBytes: Uint8Array,
    codec: string | number,
    maxChannels: number,
    targetSampleRate: number,
    signal?: AbortSignal,
    opts?: WasmAudioDecodePcmOptions,
  ): Promise<WasmAudioPcmResult> {
    if (signal?.aborted) {
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }
    const id = this.nextId++;
    const owned = toOwnedArrayBuffer(gbraBytes, Boolean(opts?.transferInput));
    const req: WasmAudioWorkerRequest = {
      id,
      kind: 'decode-pcm',
      epoch: this.epoch,
      gbra: owned,
      codecId: mapAudioCodecToGbraId(codec),
      maxChannels,
      targetSampleRate,
      ...(opts?.reset ? { reset: true } : {}),
      ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
      ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
    };
    return this.postPcmRequest(req, [owned], signal);
  }

  /**
   * Incrementally streams HTTP GBRA chunks into the WASM worker and invokes
   * `opts.onPcmChunk` as decoded planar Float32 PCM frames become available.
   */
  async decodePcmStream(
    body: ReadableStream<Uint8Array>,
    opts: WasmAudioPcmStreamOptions,
  ): Promise<{ readonly totalBytes: number; readonly emittedChunks: number }> {
    const { signal } = opts;
    if (signal.aborted) {
      void body.cancel().catch(() => undefined);
      throw new DOMException('Aborted', 'AbortError');
    }

    const capturedEpoch = this.epoch;
    await this.postPcmRequest(
      {
        id: this.nextId++,
        kind: 'pcm-stream-begin',
        epoch: capturedEpoch,
        codecId: mapAudioCodecToGbraId(opts.codec),
        maxChannels: opts.maxChannels,
        targetSampleRate: opts.targetSampleRate,
        ...(opts.reset ? { reset: true } : {}),
        ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
        ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
      },
      [],
      signal,
    );

    const reader = body.getReader();
    const onAbort = () => {
      void reader.cancel().catch(() => undefined);
    };
    signal.addEventListener('abort', onAbort, { once: true });

    let totalBytes = 0;
    let emittedChunks = 0;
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
        const res = await this.postPcmRequest(
          {
            id: this.nextId++,
            kind: 'pcm-stream-feed',
            epoch: capturedEpoch,
            chunk: owned,
          },
          [owned],
          signal,
        );
        if (signal.aborted) break;
        if (res.frames > 0 && res.channels.length > 0) {
          emittedChunks += 1;
          opts.onPcmChunk(res);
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

    const tail = await this.postPcmRequest(
      {
        id: this.nextId++,
        kind: 'pcm-stream-flush',
        epoch: capturedEpoch,
        flushEof: opts.flushEof,
      },
      [],
      signal,
    );
    if (signal.aborted) {
      throw new DOMException('Aborted', 'AbortError');
    }
    if (tail.frames > 0 && tail.channels.length > 0) {
      emittedChunks += 1;
      opts.onPcmChunk(tail);
    }

    return { totalBytes, emittedChunks };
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
    await this.postRequest(
      {
        id: this.nextId++,
        kind: 'stream-begin',
        epoch: capturedEpoch,
        sequenceNumber: opts.sequenceNumber,
        targetChannels: opts.targetChannels,
        reset: opts.reset,
        needInit: opts.needInit,
        ...(this.wasmModuleUrl ? { wasmModuleUrl: this.wasmModuleUrl } : {}),
        ...(this.wasmBinaryUrl ? { wasmBinaryUrl: this.wasmBinaryUrl } : {}),
      },
      [],
      signal,
    );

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
          signal,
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

    const tail = await this.postRequest(
      {
        id: this.nextId++,
        kind: 'stream-finish',
        epoch: capturedEpoch,
        flushEof: opts.flushEof,
      },
      [],
      signal,
    );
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
    if (this.pending.size > 0 || this.pendingPcm.size > 0) {
      const err = new DOMException('WASM audio decoder reset', 'AbortError');
      const entries = [...this.pending.values()];
      this.pending.clear();
      for (const p of entries) {
        p.cleanup?.();
        p.reject(err);
      }
      const pcmEntries = [...this.pendingPcm.values()];
      this.pendingPcm.clear();
      for (const p of pcmEntries) {
        p.cleanup?.();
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
    this.settlePrewarm();
    for (const [, p] of this.pending) {
      p.cleanup?.();
      p.reject(new Error('WASM audio client destroyed'));
    }
    this.pending.clear();
    for (const [, p] of this.pendingPcm) {
      p.cleanup?.();
      p.reject(new Error('WASM audio client destroyed'));
    }
    this.pendingPcm.clear();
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
