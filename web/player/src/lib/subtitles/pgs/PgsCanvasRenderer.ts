// Main-thread PGS canvas overlay controller synchronized to an HTMLVideoElement.

import type { PgsOverlayItem, PgsWorkerInMessage, PgsWorkerOutMessage } from './pgs.worker.ts';

export type PgsRendererStatus = 'preparing' | 'ready' | 'error';

export interface VideoContentRect {
  readonly left: number;
  readonly top: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsCanvasRendererCallbacks {
  readonly onStatus?: (status: PgsRendererStatus) => void;
  readonly onError?: (message: string) => void;
}

type VideoWithFrameCallback = HTMLVideoElement & {
  requestVideoFrameCallback?: (
    callback: (now: DOMHighResTimeStamp, metadata: { mediaTime?: number }) => void,
  ) => number;
  cancelVideoFrameCallback?: (handle: number) => void;
};

/**
 * Computes the letterbox/pillarbox content rectangle of media rendered inside
 * a container with `object-fit: contain`.
 */
export function computeContainRect(
  containerWidth: number,
  containerHeight: number,
  mediaWidth: number,
  mediaHeight: number,
): VideoContentRect {
  if (
    !Number.isFinite(containerWidth) ||
    !Number.isFinite(containerHeight) ||
    containerWidth <= 0 ||
    containerHeight <= 0
  ) {
    return { left: 0, top: 0, width: 0, height: 0 };
  }

  if (
    !Number.isFinite(mediaWidth) ||
    !Number.isFinite(mediaHeight) ||
    mediaWidth <= 0 ||
    mediaHeight <= 0
  ) {
    return { left: 0, top: 0, width: containerWidth, height: containerHeight };
  }

  const containerAspect = containerWidth / containerHeight;
  const mediaAspect = mediaWidth / mediaHeight;

  let width: number;
  let height: number;
  if (mediaAspect > containerAspect) {
    width = containerWidth;
    height = containerWidth / mediaAspect;
  } else {
    height = containerHeight;
    width = containerHeight * mediaAspect;
  }

  return {
    left: (containerWidth - width) / 2,
    top: (containerHeight - height) / 2,
    width,
    height,
  };
}

export class PgsCanvasRenderer {
  private readonly video: VideoWithFrameCallback;
  private readonly canvas: HTMLCanvasElement;
  private readonly callbacks: PgsCanvasRendererCallbacks;
  private worker: Worker | null = null;
  private ctx2d: CanvasRenderingContext2D | null = null;
  private offscreenTransferred = false;
  private resizeObserver: ResizeObserver | null = null;
  private rvfcHandle: number | null = null;
  private rafHandle: number | null = null;
  private fallbackVideoWidth = 0;
  private fallbackVideoHeight = 0;
  private lastPostedTime: number | null = null;
  private disposed = false;
  private failed = false;

  private readonly handleLayout = (): void => {
    this.updateCanvasLayout();
  };

  private readonly handleSeeking = (): void => {
    this.postSync(-1);
  };

  private readonly handleSeeked = (): void => {
    this.postSync(this.video.currentTime);
  };

  private readonly handlePlaying = (): void => {
    this.postSync(this.video.currentTime);
    this.ensureSyncLoop();
  };

  private readonly handlePause = (): void => {
    this.stopRafLoop();
    if (!this.video.seeking) {
      this.postSync(this.video.currentTime);
    }
  };

  private readonly handleLoadedData = (): void => {
    this.updateCanvasLayout();
    if (!this.video.seeking) {
      this.postSync(this.video.currentTime);
    }
  };

  private readonly handleEnded = (): void => {
    this.stopRafLoop();
    this.postSync(-1);
  };

  constructor(
    video: HTMLVideoElement,
    canvas: HTMLCanvasElement,
    url: string,
    callbacks: PgsCanvasRendererCallbacks = {},
  ) {
    this.video = video as VideoWithFrameCallback;
    this.canvas = canvas;
    this.callbacks = callbacks;

    this.attachListeners();
    this.updateCanvasLayout();
    this.startWorker(url);
  }

  private attachListeners(): void {
    this.video.addEventListener('loadedmetadata', this.handleLayout);
    this.video.addEventListener('resize', this.handleLayout);
    this.video.addEventListener('loadeddata', this.handleLoadedData);
    this.video.addEventListener('seeking', this.handleSeeking);
    this.video.addEventListener('seeked', this.handleSeeked);
    this.video.addEventListener('playing', this.handlePlaying);
    this.video.addEventListener('pause', this.handlePause);
    this.video.addEventListener('ended', this.handleEnded);
    if (typeof window !== 'undefined') {
      window.addEventListener('resize', this.handleLayout);
    }
    if (typeof ResizeObserver === 'function') {
      this.resizeObserver = new ResizeObserver(this.handleLayout);
      this.resizeObserver.observe(this.video);
    }
  }

  private startWorker(url: string): void {
    let worker: Worker;
    try {
      worker = new Worker(new URL('./pgs.worker.ts', import.meta.url), { type: 'module' });
    } catch (err) {
      this.fail(err instanceof Error ? err.message : 'Unable to start PGS worker');
      return;
    }

    this.worker = worker;
    worker.onmessage = (event: MessageEvent<PgsWorkerOutMessage>) => {
      this.handleWorkerMessage(event.data);
    };
    worker.onerror = (event: ErrorEvent) => {
      this.fail(event.message || 'PGS worker encountered an error');
    };
    worker.onmessageerror = () => {
      this.fail('PGS worker message deserialization failed');
    };

    let transferred: OffscreenCanvas | undefined;
    if (typeof this.canvas.transferControlToOffscreen === 'function') {
      try {
        transferred = this.canvas.transferControlToOffscreen();
        this.offscreenTransferred = true;
      } catch {
        transferred = undefined;
        this.offscreenTransferred = false;
      }
    }

    if (!transferred) {
      this.ctx2d = this.canvas.getContext('2d');
      if (!this.ctx2d) {
        this.fail('Unable to acquire 2D canvas context for PGS subtitles');
        return;
      }
    }

    const initMessage: PgsWorkerInMessage = transferred
      ? { type: 'init', url, canvas: transferred }
      : { type: 'init', url };

    try {
      if (transferred) {
        worker.postMessage(initMessage, [transferred]);
      } else {
        worker.postMessage(initMessage);
      }
    } catch (err) {
      this.fail(err instanceof Error ? err.message : 'Unable to initialize PGS worker');
      return;
    }

    this.ensureSyncLoop();
    if (this.video.readyState >= HTMLMediaElement.HAVE_METADATA && !this.video.seeking) {
      this.postSync(this.video.currentTime);
    }
  }

  private handleWorkerMessage(message: PgsWorkerOutMessage | undefined): void {
    if (!message) return;
    if (this.disposed || this.failed) {
      if (message.type === 'frame') {
        for (const item of message.items) item.bitmap.close();
      }
      return;
    }

    switch (message.type) {
      case 'status': {
        this.callbacks.onStatus?.(message.status);
        break;
      }
      case 'dimensions': {
        if (
          message.videoWidth !== this.fallbackVideoWidth ||
          message.videoHeight !== this.fallbackVideoHeight
        ) {
          this.fallbackVideoWidth = message.videoWidth;
          this.fallbackVideoHeight = message.videoHeight;
          this.updateCanvasLayout();
        }
        break;
      }
      case 'frame': {
        this.drawMainThreadFrame(message.videoWidth, message.videoHeight, message.items);
        break;
      }
      case 'clear': {
        this.clearMainThreadCanvas();
        break;
      }
      case 'error': {
        this.fail(message.message);
        break;
      }
    }
  }

  private drawMainThreadFrame(
    videoWidth: number,
    videoHeight: number,
    items: readonly PgsOverlayItem[],
  ): void {
    try {
      if (this.offscreenTransferred || !this.ctx2d) return;
      if (this.canvas.width !== videoWidth || this.canvas.height !== videoHeight) {
        this.canvas.width = videoWidth;
        this.canvas.height = videoHeight;
      } else {
        this.ctx2d.clearRect(0, 0, this.canvas.width, this.canvas.height);
      }
      for (const item of items) {
        this.ctx2d.drawImage(item.bitmap, item.x, item.y, item.width, item.height);
      }
    } finally {
      for (const item of items) {
        item.bitmap.close();
      }
    }
  }

  private clearMainThreadCanvas(): void {
    if (this.offscreenTransferred || !this.ctx2d) return;
    this.ctx2d.clearRect(0, 0, this.canvas.width, this.canvas.height);
  }

  private updateCanvasLayout(): void {
    if (this.disposed) return;
    const containerWidth = this.video.clientWidth;
    const containerHeight = this.video.clientHeight;
    const mediaWidth = this.video.videoWidth || this.fallbackVideoWidth;
    const mediaHeight = this.video.videoHeight || this.fallbackVideoHeight;
    const rect = computeContainRect(containerWidth, containerHeight, mediaWidth, mediaHeight);

    this.canvas.style.left = `${this.video.offsetLeft + rect.left}px`;
    this.canvas.style.top = `${this.video.offsetTop + rect.top}px`;
    this.canvas.style.width = `${rect.width}px`;
    this.canvas.style.height = `${rect.height}px`;
  }

  private postSync(time: number): void {
    if (this.disposed || this.failed || !this.worker) return;
    const normalized = Number.isFinite(time) ? time : -1;
    if (this.lastPostedTime === normalized) return;
    this.lastPostedTime = normalized;
    const message: PgsWorkerInMessage = { type: 'sync', time: normalized };
    this.worker.postMessage(message);
  }

  private ensureSyncLoop(): void {
    if (this.disposed || this.failed) return;

    if (typeof this.video.requestVideoFrameCallback === 'function') {
      if (this.rvfcHandle !== null) return;
      const tick = (_now: DOMHighResTimeStamp, metadata: { mediaTime?: number }) => {
        this.rvfcHandle = null;
        if (this.disposed || this.failed) return;
        const mediaTime =
          metadata && typeof metadata.mediaTime === 'number' && Number.isFinite(metadata.mediaTime)
            ? metadata.mediaTime
            : this.video.currentTime;
        if (!this.video.seeking) {
          this.postSync(mediaTime);
        }
        this.rvfcHandle = this.video.requestVideoFrameCallback?.(tick) ?? null;
      };
      this.rvfcHandle = this.video.requestVideoFrameCallback(tick);
      return;
    }

    if (this.rafHandle !== null || this.video.paused || this.video.ended) return;
    const tick = () => {
      this.rafHandle = null;
      if (this.disposed || this.failed || this.video.paused || this.video.ended) return;
      if (!this.video.seeking) {
        this.postSync(this.video.currentTime);
      }
      this.rafHandle = requestAnimationFrame(tick);
    };
    this.rafHandle = requestAnimationFrame(tick);
  }

  private stopRafLoop(): void {
    if (this.rafHandle !== null) {
      cancelAnimationFrame(this.rafHandle);
      this.rafHandle = null;
    }
  }

  private fail(message: string): void {
    if (this.disposed || this.failed) return;
    this.failed = true;
    this.teardown();
    this.callbacks.onStatus?.('error');
    this.callbacks.onError?.(message);
  }

  private teardown(): void {
    if (this.rvfcHandle !== null) {
      this.video.cancelVideoFrameCallback?.(this.rvfcHandle);
      this.rvfcHandle = null;
    }
    this.stopRafLoop();

    this.resizeObserver?.disconnect();
    this.resizeObserver = null;

    this.video.removeEventListener('loadedmetadata', this.handleLayout);
    this.video.removeEventListener('resize', this.handleLayout);
    this.video.removeEventListener('loadeddata', this.handleLoadedData);
    this.video.removeEventListener('seeking', this.handleSeeking);
    this.video.removeEventListener('seeked', this.handleSeeked);
    this.video.removeEventListener('playing', this.handlePlaying);
    this.video.removeEventListener('pause', this.handlePause);
    this.video.removeEventListener('ended', this.handleEnded);
    if (typeof window !== 'undefined') {
      window.removeEventListener('resize', this.handleLayout);
    }

    if (this.worker) {
      try {
        const stopMessage: PgsWorkerInMessage = { type: 'stop' };
        this.worker.postMessage(stopMessage);
      } catch {
        // Ignore postMessage failure while terminating.
      }
      this.worker.onmessage = null;
      this.worker.onerror = null;
      this.worker.onmessageerror = null;
      this.worker.terminate();
      this.worker = null;
    }

    this.clearMainThreadCanvas();
    this.ctx2d = null;
    this.canvas.style.left = '';
    this.canvas.style.top = '';
    this.canvas.style.width = '';
    this.canvas.style.height = '';
  }

  stop(): void {
    this.destroy();
  }

  destroy(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.teardown();
  }
}
