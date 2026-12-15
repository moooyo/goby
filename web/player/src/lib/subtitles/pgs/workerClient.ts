// Re-exports PGS worker client helpers backed by the unified bitmap decode worker.
import { BitmapDecodeWorkerClient, disposeDecodedPgsTrack } from '../bitmap/workerClient.ts';
import type { DecodedPgsTrack } from '../bitmap/worker.ts';

export { disposeDecodedPgsTrack };

export class PgsDecodeWorkerClient {
  private readonly inner = new BitmapDecodeWorkerClient();

  decode(buffer: ArrayBuffer): Promise<DecodedPgsTrack> {
    return this.inner.decodePgs(buffer);
  }

  dispose(): void {
    this.inner.dispose();
  }
}
