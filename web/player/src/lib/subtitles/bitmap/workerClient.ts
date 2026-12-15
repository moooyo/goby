// Unified Worker RPC client for lazy off-main-thread Blu-ray PGS and DVD VobSub
// decoding, with graceful inline fallback when Web Workers are unavailable
// (e.g. Node unit tests).

import { parsePgsSup, type PgsTrack } from '../pgs/parser.ts';
import { parseGvob, type VobSubTrack } from '../vobsub/parser.ts';
import {
  decodePgsCueFromTrack,
  decodePgsCueFromTrackSync,
  decodeVobSubCueFromTrack,
  decodeVobSubCueFromTrackSync,
  toParsedPgsTrack,
  toParsedVobSubTrack,
  type BitmapWorkerDecodeRequest,
  type BitmapWorkerDecodeResponse,
  type DecodedPgsCue,
  type DecodedVobSubCueBitmap,
  type ParsedPgsTrack,
  type ParsedVobSubTrack,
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
  private disposed = false;

  constructor() {
    if (typeof Worker === 'function' && typeof window !== 'undefined') {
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

  async loadPgs(buffer: ArrayBuffer): Promise<ParsedPgsTrack> {
    if (this.disposed) {
      return { trackId: 0, cues: [] };
    }
    const trackId = this.nextTrackId++;
    if (!this.worker) {
      const parsed = parsePgsSup(buffer);
      this.inlinePgsTracks.set(trackId, parsed);
      return toParsedPgsTrack(trackId, parsed);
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
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        try {
          const parsed = parsePgsSup(buffer);
          this.inlinePgsTracks.set(trackId, parsed);
          resolve(toParsedPgsTrack(trackId, parsed));
        } catch (err) {
          reject(err instanceof Error ? err : new Error(String(err)));
        }
      }
    });
  }

  async decodePgsCue(trackId: number, cueIndex: number): Promise<DecodedPgsCue> {
    if (this.disposed) {
      throw new Error('Bitmap subtitle decode worker disposed');
    }
    const inlineTrack = this.inlinePgsTracks.get(trackId);
    if (inlineTrack) {
      return decodePgsCueFromTrack(inlineTrack, cueIndex);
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
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        reject(err instanceof Error ? err : new Error(String(err)));
      }
    });
  }

  decodePgsCueSync(trackId: number, cueIndex: number): DecodedPgsCue | null {
    if (this.disposed) {
      return null;
    }
    const inlineTrack = this.inlinePgsTracks.get(trackId);
    if (!inlineTrack || cueIndex < 0 || cueIndex >= inlineTrack.cues.length) {
      return null;
    }
    return decodePgsCueFromTrackSync(inlineTrack, cueIndex);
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
      const parsed = parseGvob(buffer);
      this.inlineVobSubTracks.set(trackId, parsed);
      return toParsedVobSubTrack(trackId, parsed);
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
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        try {
          const parsed = parseGvob(buffer);
          this.inlineVobSubTracks.set(trackId, parsed);
          resolve(toParsedVobSubTrack(trackId, parsed));
        } catch (err) {
          reject(err instanceof Error ? err : new Error(String(err)));
        }
      }
    });
  }

  async decodeVobSubCue(trackId: number, cueIndex: number): Promise<DecodedVobSubCueBitmap> {
    if (this.disposed) {
      throw new Error('Bitmap subtitle decode worker disposed');
    }
    const inlineTrack = this.inlineVobSubTracks.get(trackId);
    if (inlineTrack) {
      return decodeVobSubCueFromTrack(inlineTrack, cueIndex);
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
        this.terminateWorker(new Error('Bitmap subtitle worker postMessage failed'));
        reject(err instanceof Error ? err : new Error(String(err)));
      }
    });
  }

  decodeVobSubCueSync(trackId: number, cueIndex: number): DecodedVobSubCueBitmap | null {
    if (this.disposed) {
      return null;
    }
    const inlineTrack = this.inlineVobSubTracks.get(trackId);
    if (!inlineTrack || cueIndex < 0 || cueIndex >= inlineTrack.cues.length) {
      return null;
    }
    return decodeVobSubCueFromTrackSync(inlineTrack, cueIndex);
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
