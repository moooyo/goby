// Unified Worker RPC client for off-main-thread Blu-ray PGS and DVD VobSub decoding,
// with graceful inline fallback when Web Workers are unavailable (e.g. Node unit tests).

import {
  decodePgsBufferToTrack,
  decodeVobSubBufferToTrack,
  type BitmapWorkerDecodeRequest,
  type BitmapWorkerDecodeResponse,
  type DecodedPgsTrack,
  type DecodedVobSubTrack,
} from './worker.ts';

function closeBitmap(bitmap: ImageBitmap | null | undefined): void {
  if (bitmap && typeof bitmap.close === 'function') {
    try {
      bitmap.close();
    } catch {
      // Ignore double-close errors.
    }
  }
}

export function disposeDecodedPgsTrack(track: DecodedPgsTrack | null | undefined): void {
  if (!track) return;
  for (const cue of track.cues) {
    for (const obj of cue.objects) {
      closeBitmap(obj.bitmap);
    }
  }
}

export function disposeDecodedVobSubTrack(track: DecodedVobSubTrack | null | undefined): void {
  if (!track) return;
  for (const cue of track.cues) {
    closeBitmap(cue.bitmap);
  }
}

interface PendingJob {
  readonly format: 'pgs' | 'vobsub';
  resolve: (track: DecodedPgsTrack | DecodedVobSubTrack) => void;
  reject: (err: Error) => void;
}

export class BitmapDecodeWorkerClient {
  private worker: Worker | null = null;
  private nextId = 1;
  private readonly pending = new Map<number, PendingJob>();
  private disposed = false;

  constructor() {
    if (typeof Worker === 'function' && typeof window !== 'undefined') {
      try {
        this.worker = new Worker(new URL('./worker.ts', import.meta.url), { type: 'module' });
        this.worker.onmessage = (ev: MessageEvent<BitmapWorkerDecodeResponse>) => {
          const msg = ev.data;
          const job = this.pending.get(msg.id);
          if (!job) {
            if (msg.format === 'vobsub') {
              disposeDecodedVobSubTrack(msg.track);
            } else {
              disposeDecodedPgsTrack(msg.track);
            }
            return;
          }
          this.pending.delete(msg.id);
          if (msg.error || !msg.track) {
            job.reject(new Error(msg.error ?? `Bitmap (${msg.format}) worker decode returned empty track`));
          } else {
            job.resolve(msg.track);
          }
        };
        this.worker.onerror = () => {
          // Drop broken worker and fall back inline for subsequent decodes.
          this.terminateWorker(new Error('Bitmap subtitle decode worker crashed'));
        };
      } catch {
        this.worker = null;
      }
    }
  }

  async decodePgs(buffer: ArrayBuffer): Promise<DecodedPgsTrack> {
    if (this.disposed) {
      return { cues: [] };
    }
    if (!this.worker) {
      return decodePgsBufferToTrack(buffer);
    }
    return this.postDecode('pgs', buffer, decodePgsBufferToTrack);
  }

  async decodeVobSub(buffer: ArrayBuffer): Promise<DecodedVobSubTrack> {
    if (this.disposed) {
      return { canvasWidth: 720, canvasHeight: 480, cues: [] };
    }
    if (!this.worker) {
      return decodeVobSubBufferToTrack(buffer);
    }
    return this.postDecode('vobsub', buffer, decodeVobSubBufferToTrack);
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.terminateWorker(new Error('Bitmap subtitle decode worker disposed'));
  }

  private postDecode<T extends DecodedPgsTrack | DecodedVobSubTrack>(
    format: 'pgs' | 'vobsub',
    buffer: ArrayBuffer,
    inlineFallback: (buf: ArrayBuffer) => Promise<T>,
  ): Promise<T> {
    const id = this.nextId++;
    return new Promise<T>((resolve, reject) => {
      this.pending.set(id, {
        format,
        resolve: resolve as (track: DecodedPgsTrack | DecodedVobSubTrack) => void,
        reject,
      });
      try {
        const req: BitmapWorkerDecodeRequest = { id, format, buffer };
        this.worker!.postMessage(req, [buffer]);
      } catch {
        this.pending.delete(id);
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        void inlineFallback(buffer).then(resolve, reject);
      }
    });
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
