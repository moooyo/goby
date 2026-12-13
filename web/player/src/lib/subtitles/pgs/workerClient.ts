// Worker RPC client for off-main-thread Blu-ray PGS parsing & RLE decoding,
// with graceful inline fallback when Web Workers are unavailable (e.g. Node unit tests).

import {
  decodePgsBufferToTrack,
  type DecodedPgsTrack,
  type PgsWorkerDecodeResponse,
} from './worker.ts';

interface PendingJob {
  resolve: (track: DecodedPgsTrack) => void;
  reject: (err: Error) => void;
}

export function disposeDecodedPgsTrack(track: DecodedPgsTrack | null | undefined): void {
  if (!track) return;
  for (const cue of track.cues) {
    for (const obj of cue.objects) {
      if (obj.bitmap && typeof obj.bitmap.close === 'function') {
        try {
          obj.bitmap.close();
        } catch {
          // Ignore double-close errors.
        }
      }
    }
  }
}

export class PgsDecodeWorkerClient {
  private worker: Worker | null = null;
  private nextId = 1;
  private readonly pending = new Map<number, PendingJob>();
  private disposed = false;

  constructor() {
    if (typeof Worker === 'function' && typeof window !== 'undefined') {
      try {
        this.worker = new Worker(new URL('./worker.ts', import.meta.url), { type: 'module' });
        this.worker.onmessage = (ev: MessageEvent<PgsWorkerDecodeResponse>) => {
          const msg = ev.data;
          const job = this.pending.get(msg.id);
          if (!job) {
            disposeDecodedPgsTrack(msg.track);
            return;
          }
          this.pending.delete(msg.id);
          if (msg.error || !msg.track) {
            job.reject(new Error(msg.error ?? 'PGS worker decode returned empty track'));
          } else {
            job.resolve(msg.track);
          }
        };
        this.worker.onerror = () => {
          // Drop broken worker and fall back inline for subsequent windows.
          this.terminateWorker(new Error('PGS decode worker crashed'));
        };
      } catch {
        this.worker = null;
      }
    }
  }

  async decode(buffer: ArrayBuffer): Promise<DecodedPgsTrack> {
    if (this.disposed) {
      return { cues: [] };
    }
    if (!this.worker) {
      return decodePgsBufferToTrack(buffer);
    }

    const id = this.nextId++;
    return new Promise<DecodedPgsTrack>((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      try {
        this.worker!.postMessage({ id, buffer }, [buffer]);
      } catch {
        this.pending.delete(id);
        this.terminateWorker(new Error('PGS worker postMessage failed'));
        void decodePgsBufferToTrack(buffer).then(resolve, reject);
      }
    });
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.terminateWorker(new Error('PGS decode worker disposed'));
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
