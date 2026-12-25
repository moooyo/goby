import type { PlaybackSessionResponse, PlaybackStopRequest } from '../../lib/api.ts';
import { BifThumbnailCache, parseBif } from '../../lib/bif.ts';
import type { PlayerControllerDeps, TimerHandle } from './playerState.ts';
import { BUFFERING_DEBOUNCE_MS, HEARTBEAT_INTERVAL_MS } from './types.ts';

const SEEKED_PROGRESS_DEBOUNCE_MS = 350;
export const BIF_PREFETCH_MIN_BUFFER_SEC = 15;
export const BIF_PREFETCH_POLL_MS = 1_000;

export interface BifBufferState {
  readonly aheadSec: number;
  readonly remainingSec: number;
}

/**
 * Manages playback progress heartbeats, debounced seek/pause/presentation
 * reporting, terminal stop commits with retry, unload keepalive flushes, and
 * BIF trickplay thumbnail archive loading.
 */
export class ProgressReporter {
  private readonly deps: PlayerControllerDeps;

  private bufferingTimer: TimerHandle | null = null;
  private seekedProgressTimer: TimerHandle | null = null;
  private bifPrefetchTimer: TimerHandle | null = null;
  private heartbeatTimer: TimerHandle | null = null;

  private bifAbort: AbortController | null = null;
  private bifCache: BifThumbnailCache | null = null;
  private bifFetchKey = '';

  private eventSeq = 0;
  private presented = false;
  private presentedEpoch = -1;
  private stopKind: 'ended' | 'other' | null = null;
  private unloadFlushed = false;

  constructor(deps: PlayerControllerDeps) {
    this.deps = deps;
  }

  isStopped(): boolean {
    return this.stopKind !== null;
  }

  isStoppedAfterEnd(): boolean {
    return this.stopKind === 'ended';
  }

  getBifCache(): BifThumbnailCache | null {
    return this.bifCache;
  }

  resetForMediaLoad(): void {
    this.clearTimers();
    this.disposeBifCache();
    this.stopKind = null;
    this.unloadFlushed = false;
  }

  resetForNewPlayback(): void {
    this.eventSeq = 0;
    this.presented = false;
  }

  prepareForNegotiation(): void {
    this.stopHeartbeat();
    this.clearSeekedProgressTimer();
    this.stopKind = null;
    this.unloadFlushed = false;
  }

  confirmPresentation(
    session: PlaybackSessionResponse | null,
    epoch: number,
    latestPosMs: number,
    isActiveValid: boolean,
  ): void {
    if (!session || this.isStopped() || this.presentedEpoch === epoch || !isActiveValid) return;
    this.presentedEpoch = epoch;
    this.presented = true;
    void this.deps.api
      .reportProgress({ ...this.nextEvent(session, latestPosMs), paused: false })
      .catch(() => undefined);
  }

  reportPaused(session: PlaybackSessionResponse, latestPosMs: number): void {
    void this.deps.api
      .reportProgress({
        ...this.nextEvent(session, latestPosMs),
        paused: true,
      })
      .catch(() => undefined);
  }

  scheduleSeekedProgress(
    session: PlaybackSessionResponse,
    capturedSessionEpoch: number,
    getCurrentSessionEpoch: () => number,
    getLatestPosMs: () => number,
    isPaused: boolean,
    getPaused?: () => boolean,
  ): void {
    this.clearSeekedProgressTimer();
    this.seekedProgressTimer = this.deps.setTimeout(() => {
      this.seekedProgressTimer = null;
      if (getCurrentSessionEpoch() !== capturedSessionEpoch) return;
      void this.deps.api
        .reportProgress({
          ...this.nextEvent(session, getLatestPosMs()),
          paused: getPaused ? getPaused() : isPaused,
        })
        .catch(() => undefined);
    }, SEEKED_PROGRESS_DEBOUNCE_MS);
  }

  startHeartbeat(
    session: PlaybackSessionResponse,
    capturedEpoch: number,
    getCurrentSessionEpoch: () => number,
    getLatestPosMs: () => number,
    isPlaying: () => boolean,
  ): void {
    this.stopHeartbeat();
    this.heartbeatTimer = this.deps.setInterval(() => {
      if (getCurrentSessionEpoch() !== capturedEpoch) return;
      if (!isPlaying()) return;
      void this.deps.api
        .reportProgress({
          ...this.nextEvent(session, getLatestPosMs()),
          paused: false,
        })
        .catch(() => undefined);
    }, HEARTBEAT_INTERVAL_MS);
  }

  stopHeartbeat(): void {
    if (this.heartbeatTimer !== null) {
      this.deps.clearInterval(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }
  }

  sendStopOnce(
    session: PlaybackSessionResponse | null,
    latestPosMs: number,
    hasError: boolean,
    isEnded: boolean,
    onStateChanged?: () => void,
  ): void {
    if (this.isStopped() || !session) return;
    this.stopKind = isEnded ? 'ended' : 'other';
    this.stopHeartbeat();
    this.clearSeekedProgressTimer();
    const event: PlaybackStopRequest = {
      ...this.nextEvent(session, latestPosMs),
      terminal_op_id: `${session.playback_id}:${this.eventSeq}`,
      reason: hasError ? 'error' : !this.presented ? 'aborted' : isEnded ? 'completed' : 'normal',
      duration_ms: session.duration_ms,
    };
    void this.commitStop(event, onStateChanged);
  }

  resetUnloadFlushed(): void {
    this.unloadFlushed = false;
  }

  flushOnUnload(session: PlaybackSessionResponse | null, latestPosMs: number): void {
    if (this.unloadFlushed || this.isStopped() || !session) return;
    this.unloadFlushed = true;
    this.deps.api.reportProgressKeepalive({
      ...this.nextEvent(session, latestPosMs),
      paused: true,
    });
  }

  syncBifForSession(session: PlaybackSessionResponse | null, onReset: () => void): void {
    const key = session ? `${session.asset_id}:${session.media_revision}` : '';
    if (this.bifFetchKey !== key) {
      this.disposeBifCache();
      onReset();
    }
  }

  ensureBifLoaded(
    session: PlaybackSessionResponse | null,
    mediaEpoch: number,
    getCurrentMediaEpoch: () => number,
    onBifReady: () => void,
  ): void {
    if (this.bifPrefetchTimer !== null) {
      this.deps.clearTimeout(this.bifPrefetchTimer);
      this.bifPrefetchTimer = null;
    }
    if (!session || !session.asset_id || !session.ticket) return;
    const key = `${session.asset_id}:${session.media_revision}`;
    if (this.bifFetchKey === key) return;
    this.bifFetchKey = key;

    let bifUrl: string;
    try {
      bifUrl = this.deps.api.getTrickplayBifUrl(session.asset_id, session.ticket);
    } catch {
      return;
    }

    const controller = new AbortController();
    this.bifAbort = controller;

    void (async () => {
      try {
        const resp = await this.deps.fetchFn(bifUrl, {
          signal: controller.signal,
          credentials: 'omit',
        });
        if (!resp.ok) return;
        const buf = await resp.arrayBuffer();
        if (controller.signal.aborted || getCurrentMediaEpoch() !== mediaEpoch) return;
        const archive = parseBif(buf);
        if (archive.frames.length === 0) return;
        this.bifCache?.dispose();
        this.bifCache = new BifThumbnailCache(archive);
        onBifReady();
      } catch {
        // Ignore network/abort/parse errors; scrubbing still works without thumbnails.
      }
    })();
  }

  scheduleBifPrefetch(
    hasSession: boolean,
    onPrefetch: () => void,
    getBufferState?: () => BifBufferState | null,
  ): void {
    if (!hasSession || this.bifFetchKey !== '') return;

    const readyToPrefetch = (): boolean => {
      const buf = getBufferState?.() ?? null;
      if (!buf) return false;
      const requiredSec =
        buf.remainingSec > 0 && Number.isFinite(buf.remainingSec)
          ? Math.min(BIF_PREFETCH_MIN_BUFFER_SEC, Math.max(0, buf.remainingSec - 1))
          : BIF_PREFETCH_MIN_BUFFER_SEC;
      return buf.aheadSec >= requiredSec;
    };

    if (readyToPrefetch()) {
      if (this.bifPrefetchTimer !== null) {
        this.deps.clearTimeout(this.bifPrefetchTimer);
        this.bifPrefetchTimer = null;
      }
      onPrefetch();
      return;
    }

    if (this.bifPrefetchTimer !== null) return;
    const poll = () => {
      this.bifPrefetchTimer = null;
      if (this.bifFetchKey !== '') return;
      if (!getBufferState || readyToPrefetch()) {
        onPrefetch();
        return;
      }
      this.bifPrefetchTimer = this.deps.setTimeout(poll, BIF_PREFETCH_POLL_MS);
    };
    this.bifPrefetchTimer = this.deps.setTimeout(poll, BIF_PREFETCH_POLL_MS);
  }

  disposeBifCache(): void {
    if (this.bifPrefetchTimer !== null) {
      this.deps.clearTimeout(this.bifPrefetchTimer);
      this.bifPrefetchTimer = null;
    }
    this.bifAbort?.abort();
    this.bifAbort = null;
    this.bifCache?.dispose();
    this.bifCache = null;
    this.bifFetchKey = '';
  }

  scheduleBuffering(onBuffering: () => void): void {
    if (this.bufferingTimer !== null) return;
    this.bufferingTimer = this.deps.setTimeout(() => {
      this.bufferingTimer = null;
      onBuffering();
    }, BUFFERING_DEBOUNCE_MS);
  }

  clearBufferingTimer(): void {
    if (this.bufferingTimer !== null) {
      this.deps.clearTimeout(this.bufferingTimer);
      this.bufferingTimer = null;
    }
  }

  clearTimers(): void {
    this.clearBufferingTimer();
    this.clearSeekedProgressTimer();
    if (this.bifPrefetchTimer !== null) {
      this.deps.clearTimeout(this.bifPrefetchTimer);
      this.bifPrefetchTimer = null;
    }
    this.stopHeartbeat();
  }

  private clearSeekedProgressTimer(): void {
    if (this.seekedProgressTimer !== null) {
      this.deps.clearTimeout(this.seekedProgressTimer);
      this.seekedProgressTimer = null;
    }
  }

  private nextEvent(session: PlaybackSessionResponse, latestPosMs: number) {
    return {
      item_id: session.item_id,
      asset_id: session.asset_id,
      tier: session.tier,
      playback_id: session.playback_id,
      intent_revision: session.intent_revision,
      plan_revision: session.plan_revision,
      event_seq: ++this.eventSeq,
      position_ms: latestPosMs,
      presented: this.presented,
    };
  }

  private async commitStop(
    event: PlaybackStopRequest,
    onStateChanged?: () => void,
  ): Promise<void> {
    for (let attempt = 0; attempt < 3; attempt++) {
      try {
        await this.deps.api.reportStop(event);
      } catch (err) {
        const status = (err as { status?: number } | null)?.status;
        if (attempt === 2 || (status && status < 500 && status !== 429)) return;
        await new Promise<void>((resolve) => this.deps.setTimeout(resolve, 250 * 2 ** attempt));
        continue;
      }
      onStateChanged?.();
      return;
    }
  }
}
