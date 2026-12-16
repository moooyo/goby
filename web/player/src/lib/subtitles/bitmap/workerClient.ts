// Unified Worker RPC client for lazy off-main-thread Blu-ray PGS and DVD VobSub
// decoding, with lazy dynamic inline fallback when Web Workers are unavailable
// (e.g. Node unit tests) so PGS & VobSub parsers are never bundled into main chunks.

import type { PgsTrack } from '../pgs/parser.ts';
import type { VobSubTrack } from '../vobsub/parser.ts';
import type {
  BitmapWorkerDecodeRequest,
  BitmapWorkerDecodeResponse,
  DecodedPgsCue,
  DecodedVobSubCueBitmap,
  ParsedPgsTrack,
  ParsedVobSubTrack,
} from './decodeCore.ts';

type InlineBitmapDecodeModule = typeof import('./decodeCore.ts');

function closeBitmap(bitmap: ImageBitmap | null | undefined): void {
  if (bitmap && typeof bitmap.close === 'function') {
    try {
      bitmap.close();
    } catch {
      // Ignore double-close errors.
    }
  }
}

export function disposeDecodedPgsCue(cue: DecodedPgsCue | null | undefined): void {
  if (!cue) return;
  for (const obj of cue.objects) {
    closeBitmap(obj.bitmap);
  }
}

export function disposeDecodedVobSubCueBitmap(
  decoded: DecodedVobSubCueBitmap | null | undefined,
): void {
  if (!decoded) return;
  closeBitmap(decoded.bitmap);
}

/**
 * Bounded LRU cache + in-flight decode deduplication shared by PGS and VobSub
 * bitmap subtitle track sources. Distinguishes foreground (currently active)
 * decodes from background lookahead prefetches so background completions never
 * trigger unnecessary repaints unless playback advances onto them in flight.
 */
export class DecodedCueLru<K, V> {
  private readonly entries = new Map<K, V>();
  private readonly inflight = new Set<K>();
  private readonly foregroundInflight = new Set<K>();
  private readonly maxEntries: number;
  private readonly onEvict: (value: V, key: K) => void;

  constructor(maxEntries: number, onEvict: (value: V, key: K) => void) {
    this.maxEntries = Number.isFinite(maxEntries) && maxEntries >= 1 ? Math.floor(maxEntries) : 1;
    this.onEvict = onEvict;
  }

  get size(): number {
    return this.entries.size;
  }

  get capacity(): number {
    return this.maxEntries;
  }

  has(key: K): boolean {
    return this.entries.has(key);
  }

  isInflight(key: K): boolean {
    return this.inflight.has(key);
  }

  /**
   * Attempts to claim an in-flight decode for `key`. Returns `false` if `key` is
   * already cached or already in-flight (promoting an in-flight background
   * prefetch to foreground when `foreground` is true).
   */
  tryStartInflight(key: K, foreground: boolean): boolean {
    if (this.entries.has(key)) {
      return false;
    }
    if (this.inflight.has(key)) {
      if (foreground) {
        this.foregroundInflight.add(key);
      }
      return false;
    }
    this.inflight.add(key);
    if (foreground) {
      this.foregroundInflight.add(key);
    }
    return true;
  }

  /**
   * Marks an in-flight decode as finished and returns `true` iff the decode was
   * requested (or promoted) as a foreground cue needing an immediate repaint.
   */
  finishInflight(key: K): boolean {
    this.inflight.delete(key);
    return this.foregroundInflight.delete(key);
  }

  /** Looks up `key` and refreshes its LRU recency, or returns null on miss. */
  touch(key: K): V | null {
    const existing = this.entries.get(key);
    if (existing === undefined) {
      return null;
    }
    this.entries.delete(key);
    this.entries.set(key, existing);
    return existing;
  }

  /** Inserts or replaces `key` and evicts oldest entries beyond capacity. */
  put(key: K, value: V): void {
    const prev = this.entries.get(key);
    if (prev !== undefined) {
      this.entries.delete(key);
      if (prev !== value) {
        this.onEvict(prev, key);
      }
    }
    this.entries.set(key, value);

    while (this.entries.size > this.maxEntries) {
      const oldest = this.entries.entries().next();
      if (oldest.done) break;
      const [evictKey, evictVal] = oldest.value;
      this.entries.delete(evictKey);
      this.onEvict(evictVal, evictKey);
    }
  }

  /** Evicts all cached entries matching `predicate` (e.g. an unloaded PGS window). */
  evictWhere(predicate: (value: V, key: K) => boolean): void {
    for (const [key, val] of this.entries) {
      if (predicate(val, key)) {
        this.entries.delete(key);
        this.onEvict(val, key);
      }
    }
  }

  /** Evicts all cached entries and resets in-flight state. */
  clear(): void {
    this.inflight.clear();
    this.foregroundInflight.clear();
    for (const [key, val] of this.entries) {
      this.onEvict(val, key);
    }
    this.entries.clear();
  }
}

interface PendingJob {
  readonly kind: 'pgs-load' | 'pgs-decode-cue' | 'vobsub-load' | 'vobsub-decode-cue';
  resolve: (
    result: ParsedPgsTrack | DecodedPgsCue | ParsedVobSubTrack | DecodedVobSubCueBitmap,
  ) => void;
  reject: (err: Error) => void;
}

export class BitmapDecodeWorkerClient {
  private worker: Worker | null = null;
  private nextId = 1;
  private nextTrackId = 1;
  private readonly pending = new Map<number, PendingJob>();
  private readonly inlinePgsTracks = new Map<number, PgsTrack>();
  private readonly inlineVobSubTracks = new Map<number, VobSubTrack>();
  private inlineMod: InlineBitmapDecodeModule | null = null;
  private inlineModPromise: Promise<InlineBitmapDecodeModule> | null = null;
  private readonly expectedWorker: boolean;
  private crashed = false;
  private disposed = false;

  private async loadInlineModule(): Promise<InlineBitmapDecodeModule> {
    if (this.inlineMod) return this.inlineMod;
    if (!this.inlineModPromise) {
      this.inlineModPromise = import('./decodeCore.ts').then((mod) => {
        this.inlineMod = mod;
        return mod;
      });
    }
    return this.inlineModPromise;
  }

  constructor() {
    this.expectedWorker = typeof Worker === 'function' && typeof window !== 'undefined';
    if (this.expectedWorker) {
      try {
        this.worker = new Worker(new URL('./worker.ts', import.meta.url), { type: 'module' });
        this.worker.onmessage = (ev: MessageEvent<BitmapWorkerDecodeResponse>) => {
          const msg = ev.data;
          const job = this.pending.get(msg.id);
          if (!job) {
            switch (msg.type) {
              case 'pgs-load':
                if (msg.track) this.releasePgs(msg.track.trackId);
                break;
              case 'pgs-decode-cue':
                disposeDecodedPgsCue(msg.decoded);
                break;
              case 'vobsub-load':
                if (msg.track) this.releaseVobSub(msg.track.trackId);
                break;
              case 'vobsub-decode-cue':
                disposeDecodedVobSubCueBitmap(msg.decoded);
                break;
            }
            return;
          }
          this.pending.delete(msg.id);
          switch (msg.type) {
            case 'pgs-load':
              if (msg.error || !msg.track) {
                job.reject(
                  new Error(msg.error ?? 'Bitmap (pgs-load) worker parse returned empty track'),
                );
              } else {
                job.resolve(msg.track);
              }
              return;
            case 'pgs-decode-cue':
              if (msg.error || !msg.decoded) {
                job.reject(
                  new Error(msg.error ?? 'Bitmap (pgs-decode-cue) worker decode returned empty cue'),
                );
              } else {
                job.resolve(msg.decoded);
              }
              return;
            case 'vobsub-load':
              if (msg.error || !msg.track) {
                job.reject(
                  new Error(msg.error ?? 'Bitmap (vobsub-load) worker parse returned empty track'),
                );
              } else {
                job.resolve(msg.track);
              }
              return;
            case 'vobsub-decode-cue':
              if (msg.error || !msg.decoded) {
                job.reject(
                  new Error(
                    msg.error ?? 'Bitmap (vobsub-decode-cue) worker decode returned empty cue',
                  ),
                );
              } else {
                job.resolve(msg.decoded);
              }
              return;
          }
        };
        this.worker.onerror = () => {
          // Drop broken worker and fall back inline for subsequent decodes.
          this.crashed = true;
          this.terminateWorker(new Error('Bitmap subtitle decode worker crashed'));
        };
      } catch {
        this.worker = null;
      }
    }
  }

  get hasWorker(): boolean {
    return this.worker !== null;
  }

  isHealthy(): boolean {
    if (this.disposed || this.crashed) {
      return false;
    }
    const canUseWorker = typeof Worker === 'function' && typeof window !== 'undefined';
    if (this.expectedWorker !== canUseWorker) {
      return false;
    }
    return !canUseWorker || this.worker !== null;
  }

  async loadPgs(buffer: ArrayBuffer): Promise<ParsedPgsTrack> {
    if (this.disposed) {
      return { trackId: 0, cues: [] };
    }
    const trackId = this.nextTrackId++;
    if (!this.worker) {
      const mod = await this.loadInlineModule();
      const parsed = mod.parsePgsSup(buffer);
      this.inlinePgsTracks.set(trackId, parsed);
      return mod.toParsedPgsTrack(trackId, parsed);
    }
    const id = this.nextId++;
    return new Promise<ParsedPgsTrack>((resolve, reject) => {
      this.pending.set(id, {
        kind: 'pgs-load',
        resolve: resolve as PendingJob['resolve'],
        reject,
      });
      try {
        const req: BitmapWorkerDecodeRequest = { id, type: 'pgs-load', trackId, buffer };
        this.worker!.postMessage(req, [buffer]);
      } catch {
        this.pending.delete(id);
        this.crashed = true;
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        void this.loadInlineModule()
          .then((mod) => {
            const parsed = mod.parsePgsSup(buffer);
            this.inlinePgsTracks.set(trackId, parsed);
            resolve(mod.toParsedPgsTrack(trackId, parsed));
          })
          .catch((err) => {
            reject(err instanceof Error ? err : new Error(String(err)));
          });
      }
    });
  }

  async decodePgsCue(trackId: number, cueIndex: number): Promise<DecodedPgsCue> {
    if (this.disposed) {
      throw new Error('Bitmap subtitle decode worker disposed');
    }
    const inlineTrack = this.inlinePgsTracks.get(trackId);
    if (inlineTrack) {
      const mod = await this.loadInlineModule();
      return mod.decodePgsCueFromTrack(inlineTrack, cueIndex);
    }
    if (!this.worker) {
      throw new Error(`PGS track ${trackId} is not available`);
    }
    const id = this.nextId++;
    return new Promise<DecodedPgsCue>((resolve, reject) => {
      this.pending.set(id, {
        kind: 'pgs-decode-cue',
        resolve: resolve as PendingJob['resolve'],
        reject,
      });
      try {
        const req: BitmapWorkerDecodeRequest = {
          id,
          type: 'pgs-decode-cue',
          trackId,
          cueIndex,
        };
        this.worker!.postMessage(req);
      } catch (err) {
        this.pending.delete(id);
        this.crashed = true;
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        reject(err instanceof Error ? err : new Error(String(err)));
      }
    });
  }

  decodePgsCueSync(trackId: number, cueIndex: number): DecodedPgsCue | null {
    if (this.disposed || !this.inlineMod) {
      return null;
    }
    const inlineTrack = this.inlinePgsTracks.get(trackId);
    if (!inlineTrack || cueIndex < 0 || cueIndex >= inlineTrack.cues.length) {
      return null;
    }
    return this.inlineMod.decodePgsCueFromTrackSync(inlineTrack, cueIndex);
  }

  releasePgs(trackId: number): void {
    this.inlinePgsTracks.delete(trackId);
    if (this.worker && !this.disposed) {
      try {
        const req: BitmapWorkerDecodeRequest = { type: 'pgs-release', trackId };
        this.worker.postMessage(req);
      } catch {
        // Ignore postMessage failure during cleanup.
      }
    }
  }

  async loadVobSub(buffer: ArrayBuffer): Promise<ParsedVobSubTrack> {
    if (this.disposed) {
      return { trackId: 0, canvasWidth: 720, canvasHeight: 480, cues: [] };
    }
    const trackId = this.nextTrackId++;
    if (!this.worker) {
      const mod = await this.loadInlineModule();
      const parsed = mod.parseGvob(buffer);
      this.inlineVobSubTracks.set(trackId, parsed);
      return mod.toParsedVobSubTrack(trackId, parsed);
    }
    const id = this.nextId++;
    return new Promise<ParsedVobSubTrack>((resolve, reject) => {
      this.pending.set(id, {
        kind: 'vobsub-load',
        resolve: resolve as PendingJob['resolve'],
        reject,
      });
      try {
        const req: BitmapWorkerDecodeRequest = { id, type: 'vobsub-load', trackId, buffer };
        this.worker!.postMessage(req, [buffer]);
      } catch {
        this.pending.delete(id);
        this.crashed = true;
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        void this.loadInlineModule()
          .then((mod) => {
            const parsed = mod.parseGvob(buffer);
            this.inlineVobSubTracks.set(trackId, parsed);
            resolve(mod.toParsedVobSubTrack(trackId, parsed));
          })
          .catch((err) => {
            reject(err instanceof Error ? err : new Error(String(err)));
          });
      }
    });
  }

  async decodeVobSubCue(trackId: number, cueIndex: number): Promise<DecodedVobSubCueBitmap> {
    if (this.disposed) {
      throw new Error('Bitmap subtitle decode worker disposed');
    }
    const inlineTrack = this.inlineVobSubTracks.get(trackId);
    if (inlineTrack) {
      const mod = await this.loadInlineModule();
      return mod.decodeVobSubCueFromTrack(inlineTrack, cueIndex);
    }
    if (!this.worker) {
      throw new Error(`VobSub track ${trackId} is not available`);
    }
    const id = this.nextId++;
    return new Promise<DecodedVobSubCueBitmap>((resolve, reject) => {
      this.pending.set(id, {
        kind: 'vobsub-decode-cue',
        resolve: resolve as PendingJob['resolve'],
        reject,
      });
      try {
        const req: BitmapWorkerDecodeRequest = {
          id,
          type: 'vobsub-decode-cue',
          trackId,
          cueIndex,
        };
        this.worker!.postMessage(req);
      } catch (err) {
        this.pending.delete(id);
        this.crashed = true;
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        reject(err instanceof Error ? err : new Error(String(err)));
      }
    });
  }

  decodeVobSubCueSync(trackId: number, cueIndex: number): DecodedVobSubCueBitmap | null {
    if (this.disposed || !this.inlineMod) {
      return null;
    }
    const inlineTrack = this.inlineVobSubTracks.get(trackId);
    if (!inlineTrack || cueIndex < 0 || cueIndex >= inlineTrack.cues.length) {
      return null;
    }
    return this.inlineMod.decodeVobSubCueFromTrackSync(inlineTrack, cueIndex);
  }

  releaseVobSub(trackId: number): void {
    this.inlineVobSubTracks.delete(trackId);
    if (this.worker && !this.disposed) {
      try {
        const req: BitmapWorkerDecodeRequest = { type: 'vobsub-release', trackId };
        this.worker.postMessage(req);
      } catch {
        // Ignore postMessage failure during cleanup.
      }
    }
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.inlinePgsTracks.clear();
    this.inlineVobSubTracks.clear();
    this.terminateWorker(new Error('Bitmap subtitle decode worker disposed'));
  }

  private terminateWorker(reason: Error): void {
    if (this.worker) {
      try {
        this.worker.terminate();
      } catch {
        // Ignore terminate errors.
      }
      this.worker = null;
    }
    for (const [, job] of this.pending) {
      job.reject(reason);
    }
    this.pending.clear();
  }
}

// Refcounted shared Worker pool so PGS and VobSub tracks share one pooled
// OS Worker thread and avoid respawning Workers on track/episode switches.
let pooledBitmapWorker: BitmapDecodeWorkerClient | null = null;
let pooledBitmapWorkerRefs = 0;

export function acquireSharedBitmapDecodeWorker(): BitmapDecodeWorkerClient {
  if (pooledBitmapWorker && pooledBitmapWorker.isHealthy()) {
    pooledBitmapWorkerRefs += 1;
    return pooledBitmapWorker;
  }
  if (pooledBitmapWorker && pooledBitmapWorkerRefs === 0) {
    pooledBitmapWorker.dispose();
  }
  pooledBitmapWorker = new BitmapDecodeWorkerClient();
  pooledBitmapWorkerRefs = 1;
  return pooledBitmapWorker;
}

export function releaseSharedBitmapDecodeWorker(client: BitmapDecodeWorkerClient): void {
  if (client === pooledBitmapWorker) {
    pooledBitmapWorkerRefs = Math.max(0, pooledBitmapWorkerRefs - 1);
    if (!client.isHealthy() && pooledBitmapWorkerRefs === 0) {
      pooledBitmapWorker = null;
      client.dispose();
    }
    return;
  }
  if (!client.isHealthy()) {
    client.dispose();
  }
}

export function getSharedBitmapDecodeWorkerRefCount(): number {
  return pooledBitmapWorkerRefs;
}

export function disposeSharedBitmapDecodeWorker(): void {
  const existing = pooledBitmapWorker;
  pooledBitmapWorker = null;
  pooledBitmapWorkerRefs = 0;
  existing?.dispose();
}
