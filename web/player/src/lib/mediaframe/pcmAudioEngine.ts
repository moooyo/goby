// AudioWorklet-backed planar Float32 PCM playback engine synced to an HTMLVideoElement.
// Bypasses the 5-hop WASM FLAC encode -> ISO-BMFF mux -> MSE SourceBuffer -> browser
// fMP4 demux -> browser FLAC decode pipeline for TrueHD/MLP/DTS/AC-3/E-AC-3 tracks.

import {
  applyNightAudioPreset,
  type BiquadFilterNodeLike,
  type DynamicsCompressorNodeLike,
} from '../audioEnhancer.ts';
import {
  PCM_RING_DEFAULT_CAPACITY_SEC,
  PCM_WORKLET_PROCESSOR_NAME,
  type PcmWorkletCommand,
} from './audioWorkletProcessor.ts';

export const PCM_BUFFER_AHEAD_SEC = 7.0;
export const PCM_RESUME_BUFFER_AHEAD_SEC = 3.5;
export const PCM_RAF_SYNC_INTERVAL_MS = 66; // ~15Hz steady-state worklet sync cadence

export interface PcmAudioSegment {
  readonly channels: Float32Array[];
  readonly frames: number;
  readonly sampleRate: number;
  readonly ptsSec: number;
}

export interface PcmExternalClockOptions {
  readonly clockSec?: number;
  readonly playing?: boolean;
  readonly playbackRate?: number;
  readonly volume?: number;
  readonly muted?: boolean;
}

export interface PcmExternalPlaybackState {
  readonly playing: boolean;
  readonly clockSec: number;
  readonly playbackRate?: number;
}

export interface PcmMessagePortLike {
  postMessage(message: PcmWorkletCommand, transfer?: Transferable[]): void;
}

export interface PcmWorkletNodeLike {
  readonly port: PcmMessagePortLike;
  connect(dest: unknown): unknown;
  disconnect?(): void;
}

export interface PcmGainNodeLike {
  readonly gain: {
    value: number;
    setTargetAtTime?(target: number, startTime: number, timeConstant: number): unknown;
  };
  connect(dest: unknown): unknown;
  disconnect?(): void;
}

export interface PcmAudioContextLike {
  readonly sampleRate: number;
  readonly state: string;
  readonly currentTime?: number;
  readonly destination: {
    readonly maxChannelCount?: number;
    channelCount?: number;
    channelCountMode?: ChannelCountMode;
  };
  readonly audioWorklet: {
    addModule(moduleUrl: string): Promise<void>;
  };
  createGain(): PcmGainNodeLike;
  createBiquadFilter?(): BiquadFilterNodeLike;
  createDynamicsCompressor?(): DynamicsCompressorNodeLike;
  addEventListener?(type: string, listener: () => void): void;
  removeEventListener?(type: string, listener: () => void): void;
  resume(): Promise<void>;
  close(): Promise<void>;
}

export interface PcmAudioEngineDeps {
  readonly createAudioContext?: (sampleRate: number) => PcmAudioContextLike;
  readonly createWorkletNode?: (
    ctx: PcmAudioContextLike,
    name: string,
    options: {
      numberOfInputs: number;
      numberOfOutputs: number;
      outputChannelCount: number[];
      processorOptions: {
        channels: number;
        sampleRate: number;
        capacityFrames: number;
      };
    },
  ) => PcmWorkletNodeLike;
  readonly resolveWorkletModuleUrl?: () => Promise<string>;
  readonly bufferAheadSec?: number;
  readonly resumeBufferAheadSec?: number;
  readonly nowMs?: () => number;
}

function createSyntheticTimeRanges(startSec: number, endSec: number): TimeRanges {
  const valid = Number.isFinite(startSec) && Number.isFinite(endSec) && endSec > startSec;
  return {
    get length(): number {
      return valid ? 1 : 0;
    },
    start(index: number): number {
      if (!valid || index !== 0) {
        throw new RangeError('TimeRanges index out of bounds');
      }
      return startSec;
    },
    end(index: number): number {
      if (!valid || index !== 0) {
        throw new RangeError('TimeRanges index out of bounds');
      }
      return endSec;
    },
  };
}

function isContextResumable(state: string): boolean {
  return state === 'suspended' || state === 'interrupted';
}

async function defaultResolveWorkletModuleUrl(): Promise<string> {
  // Uses Vite's same-origin `'self'` compiled bundle URL (never `blob:`),
  // complying strictly with Goby's `script-src 'self' 'wasm-unsafe-eval'` CSP.
  const mod = (await import('./audioWorkletProcessor.ts?worker&url')) as {
    default: string;
  };
  return mod.default;
}

/**
 * Manages an `AudioContext` + `AudioWorkletNode` (`goby-pcm-ring-processor`) +
 * optional Night Mode DSP chain + `GainNode` synced either to a `<video>` element
 * or to an external playback clock.
 */
export class PcmAudioEngine {
  private readonly deps: PcmAudioEngineDeps;
  private readonly bufferAheadSec: number;
  private readonly resumeBufferAheadSec: number;

  private video: HTMLVideoElement | null = null;
  private audioCtx: PcmAudioContextLike | null = null;
  private workletNode: PcmWorkletNodeLike | null = null;
  private gainNode: PcmGainNodeLike | null = null;
  private nightVoiceEq: BiquadFilterNodeLike | null = null;
  private nightCompressor: DynamicsCompressorNodeLike | null = null;
  private nightMakeup: PcmGainNodeLike | null = null;
  private nightModeEnabled = false;
  private nightChainWired = false;

  private externalClockMode = false;
  private externalClockSec = 0;
  private externalPlaybackRate = 1.0;
  private externalVolume = 1.0;
  private externalMuted = false;

  private sampleRate = 48_000;
  private channels = 2;
  private maxChannels = 2;
  private initialized = false;
  private disposed = false;
  private playing = false;
  private syncTimerId: ReturnType<typeof setInterval> | null = null;
  private lastSyncAtMs = Number.NEGATIVE_INFINITY;

  private bufferedStartSec = 0;
  private bufferedEndSecVal = 0;
  private hasBufferedData = false;
  private pausedForForwardBuffer = false;
  private backpressureWake: Array<() => void> = [];

  constructor(deps: PcmAudioEngineDeps = {}) {
    this.deps = deps;
    this.bufferAheadSec = deps.bufferAheadSec ?? PCM_BUFFER_AHEAD_SEC;
    this.resumeBufferAheadSec = deps.resumeBufferAheadSec ?? PCM_RESUME_BUFFER_AHEAD_SEC;
  }

  /**
   * Returns true when the current runtime provides `AudioContext` + `AudioWorkletNode`.
   */
  static isSupported(): boolean {
    if (typeof window === 'undefined') return false;
    type AudioCtorLike = (new (...args: never[]) => unknown) & {
      prototype?: Record<string, unknown>;
    };
    const win = window as unknown as {
      AudioContext?: AudioCtorLike;
      webkitAudioContext?: AudioCtorLike;
      AudioWorkletNode?: unknown;
    };
    const Ctor = win.AudioContext ?? win.webkitAudioContext;
    if (typeof Ctor !== 'function' || typeof win.AudioWorkletNode !== 'function') {
      return false;
    }
    return Boolean(Ctor.prototype && 'audioWorklet' in Ctor.prototype);
  }

  getSampleRate(): number {
    return this.sampleRate;
  }

  getChannels(): number {
    return this.channels;
  }

  getMaxChannels(): number {
    return this.maxChannels;
  }

  /**
   * Synchronously swaps the AudioWorkletNode onto a wider ring buffer when
   * hot-switching from a lower-channel track (e.g. stereo) to a surround track
   * (e.g. 5.1) up to `maxChannels`, preserving Night Mode wiring and clock state.
   */
  reconfigureChannels(requestedChannels: number, targetTimeSec?: number): boolean {
    if (this.disposed || !this.initialized || !this.audioCtx || !this.gainNode) {
      return false;
    }
    const targetCh = Math.max(
      1,
      Math.min(this.maxChannels, Math.floor(requestedChannels || 2)),
    );
    if (targetCh <= this.channels) {
      return false;
    }
    const capacityFrames = Math.max(
      128,
      Math.round(this.sampleRate * PCM_RING_DEFAULT_CAPACITY_SEC),
    );
    let nextNode: PcmWorkletNodeLike;
    try {
      nextNode = this.createWorkletNode(this.audioCtx, PCM_WORKLET_PROCESSOR_NAME, {
        numberOfInputs: 0,
        numberOfOutputs: 1,
        outputChannelCount: [targetCh],
        processorOptions: {
          channels: targetCh,
          sampleRate: this.sampleRate,
          capacityFrames,
        },
      });
    } catch {
      return false;
    }

    const prevNode = this.workletNode;
    if (prevNode) {
      try {
        prevNode.port.postMessage({ kind: 'dispose' });
        prevNode.disconnect?.();
      } catch {
        // Ignore teardown errors on the superseded node.
      }
    }

    this.workletNode = nextNode;
    this.channels = targetCh;
    this.applyDestinationChannelCount(this.audioCtx, targetCh);
    if (this.nightChainWired && this.nightVoiceEq) {
      nextNode.connect(this.nightVoiceEq);
    } else {
      nextNode.connect(this.gainNode);
      if (this.nightModeEnabled) {
        this.applyNightModeGraph(true);
      }
    }

    const flushTarget =
      targetTimeSec !== undefined && Number.isFinite(targetTimeSec)
        ? Math.max(0, targetTimeSec)
        : this.externalClockMode
          ? this.externalClockSec
          : Math.max(0, this.video?.currentTime ?? 0);
    this.flush(flushTarget);
    this.postSync(this.playing);
    return true;
  }

  getAudioContext(): PcmAudioContextLike | null {
    return this.audioCtx;
  }

  getOutputNode(): PcmGainNodeLike | null {
    return this.gainNode;
  }

  isExternalClockMode(): boolean {
    return this.externalClockMode;
  }

  isNightModeEnabled(): boolean {
    return this.nightModeEnabled;
  }

  /**
   * Lazily inserts or true-bypasses the Night Mode / Dialogue Boost chain
   * (`voiceEq -> compressor -> makeup`) between `workletNode` and `gainNode`.
   * Zero DSP nodes are allocated until Night Mode is enabled.
   */
  setNightMode(enabled: boolean): boolean {
    if (this.disposed) return false;
    this.nightModeEnabled = Boolean(enabled);
    if (!this.audioCtx || !this.workletNode || !this.gainNode) {
      return true;
    }
    return this.applyNightModeGraph(this.nightModeEnabled);
  }

  async init(
    videoEl: HTMLVideoElement,
    sampleRate = 48_000,
    channels = 2,
  ): Promise<void> {
    if (this.disposed) {
      throw new Error('PcmAudioEngine has been disposed');
    }
    if (this.initialized) return;

    const ready = await this.initAudioGraph(sampleRate, channels);
    if (!ready) return;

    this.externalClockMode = false;
    this.video = videoEl;
    this.initialized = true;

    this.syncVolume();
    this.bindVideoEvents(videoEl);

    const isCurrentlyPlaying = !videoEl.paused && !videoEl.ended && videoEl.readyState >= 2;
    this.playing = isCurrentlyPlaying;
    this.postSync(isCurrentlyPlaying);
    if (isCurrentlyPlaying) {
      this.resumeContextIfNeeded();
      this.startSyncTimer();
    }
  }

  /**
   * Initializes the engine without binding to an `HTMLVideoElement`.
   * Playback state, clock progression, and volume/mute are driven explicitly via
   * `setExternalPlaybackState()` and `setVolume()`.
   */
  async initExternalClock(
    sampleRate = 48_000,
    channels = 2,
    opts: PcmExternalClockOptions = {},
  ): Promise<void> {
    if (this.disposed) {
      throw new Error('PcmAudioEngine has been disposed');
    }
    if (this.initialized) return;

    const ready = await this.initAudioGraph(sampleRate, channels);
    if (!ready) return;

    this.externalClockMode = true;
    this.video = null;
    if (opts.clockSec !== undefined && Number.isFinite(opts.clockSec)) {
      this.externalClockSec = Math.max(0, opts.clockSec);
    }
    if (
      opts.playbackRate !== undefined &&
      Number.isFinite(opts.playbackRate) &&
      opts.playbackRate > 0
    ) {
      this.externalPlaybackRate = opts.playbackRate;
    }
    if (opts.volume !== undefined && Number.isFinite(opts.volume)) {
      this.externalVolume = Math.max(0, Math.min(1, opts.volume));
    }
    if (opts.muted !== undefined) {
      this.externalMuted = Boolean(opts.muted);
    }
    if (opts.playing !== undefined) {
      this.playing = Boolean(opts.playing);
    }
    this.initialized = true;

    this.applyGain(this.externalVolume, this.externalMuted);
    this.postSync(this.playing);
    if (this.playing) {
      this.resumeContextIfNeeded();
    }
  }

  /**
   * Updates external-clock playback state (`playing`, `clockSec`, optional `playbackRate`),
   * posts a `sync` command to the AudioWorklet, resumes `AudioContext` if playing,
   * and advances buffer/backpressure tracking.
   */
  setExternalPlaybackState(state: PcmExternalPlaybackState): void {
    if (this.disposed) return;
    this.playing = Boolean(state.playing);
    if (Number.isFinite(state.clockSec)) {
      this.externalClockSec = Math.max(0, state.clockSec);
    }
    if (
      state.playbackRate !== undefined &&
      Number.isFinite(state.playbackRate) &&
      state.playbackRate > 0
    ) {
      this.externalPlaybackRate = state.playbackRate;
    }
    if (this.playing) {
      this.resumeContextIfNeeded();
    }
    this.postSync(this.playing);
    this.onTimeUpdate(this.externalClockSec);
  }

  /**
   * Sets output volume (`[0, 1]`) and optional mute state directly on the `GainNode`.
   */
  setVolume(volume: number, muted?: boolean): void {
    if (this.disposed) return;
    if (Number.isFinite(volume)) {
      this.externalVolume = Math.max(0, Math.min(1, volume));
    }
    if (muted !== undefined) {
      this.externalMuted = Boolean(muted);
    }
    this.applyGain(this.externalVolume, this.externalMuted);
  }

  /**
   * Transfers planar `Float32Array[]` PCM frames directly to the AudioWorklet ring buffer.
   */
  appendPcmSegment(segment: PcmAudioSegment): void {
    if (this.disposed || !this.workletNode) return;
    if (segment.frames <= 0 || segment.channels.length === 0) return;

    const sr =
      segment.sampleRate > 0 && Number.isFinite(segment.sampleRate)
        ? segment.sampleRate
        : this.sampleRate;
    const ptsSec = Number.isFinite(segment.ptsSec) ? Math.max(0, segment.ptsSec) : 0;
    const segDurSec = segment.frames / sr;
    const segEndSec = ptsSec + segDurSec;

    if (!this.hasBufferedData) {
      this.bufferedStartSec = ptsSec;
      this.bufferedEndSecVal = segEndSec;
      this.hasBufferedData = true;
    } else {
      if (ptsSec < this.bufferedStartSec) {
        this.bufferedStartSec = ptsSec;
      }
      if (segEndSec > this.bufferedEndSecVal) {
        this.bufferedEndSecVal = segEndSec;
      }
      const minStart = this.bufferedEndSecVal - PCM_RING_DEFAULT_CAPACITY_SEC;
      if (this.bufferedStartSec < minStart) {
        this.bufferedStartSec = Math.max(0, minStart);
      }
    }

    const transfer: Transferable[] = [];
    const seen = new Set<ArrayBufferLike>();
    for (const ch of segment.channels) {
      if (ch.buffer instanceof ArrayBuffer && !seen.has(ch.buffer)) {
        seen.add(ch.buffer);
        transfer.push(ch.buffer);
      }
    }

    this.workletNode.port.postMessage(
      {
        kind: 'push',
        channels: segment.channels,
        frames: segment.frames,
        ptsSec,
        sampleRate: sr,
      },
      transfer,
    );
  }

  /**
   * Immediately flushes the AudioWorklet ring buffer to `targetTimeSec` for instant
   * seek repositioning with zero FLAC re-encode or MSE SourceBuffer removal stall.
   */
  flush(targetTimeSec: number): void {
    const clampedTarget = Number.isFinite(targetTimeSec) ? Math.max(0, targetTimeSec) : 0;
    if (this.externalClockMode) {
      this.externalClockSec = clampedTarget;
    }
    this.bufferedStartSec = clampedTarget;
    this.bufferedEndSecVal = clampedTarget;
    this.hasBufferedData = false;
    this.pausedForForwardBuffer = false;
    this.lastSyncAtMs = Number.NEGATIVE_INFINITY;
    if (!this.disposed && this.workletNode) {
      this.workletNode.port.postMessage({
        kind: 'flush',
        targetTimeSec: clampedTarget,
      });
    }
    this.wakeBackpressure();
  }

  bufferedEndSec(): number {
    return this.hasBufferedData ? this.bufferedEndSecVal : 0;
  }

  getBufferedAheadSec(currentTimeSec?: number): number {
    if (!this.hasBufferedData) return 0;
    const now =
      currentTimeSec ??
      (this.externalClockMode ? this.externalClockSec : (this.video?.currentTime ?? 0));
    if (now < this.bufferedStartSec - 0.5 || now > this.bufferedEndSecVal) {
      return 0;
    }
    return Math.max(0, this.bufferedEndSecVal - now);
  }

  getBufferedTimeRanges(): TimeRanges {
    if (!this.hasBufferedData || this.bufferedEndSecVal <= this.bufferedStartSec) {
      return createSyntheticTimeRanges(0, 0);
    }
    return createSyntheticTimeRanges(this.bufferedStartSec, this.bufferedEndSecVal);
  }

  onTimeUpdate(nowSec: number): void {
    if (this.disposed) return;
    const clampedNow = Number.isFinite(nowSec) ? Math.max(0, nowSec) : 0;
    if (this.externalClockMode) {
      this.externalClockSec = clampedNow;
    }
    if (this.hasBufferedData && clampedNow > this.bufferedStartSec) {
      // Advance tracked ring head as audio plays past older frames.
      const playedStart = Math.min(
        this.bufferedEndSecVal,
        Math.max(this.bufferedStartSec, clampedNow - 0.1),
      );
      if (playedStart > this.bufferedStartSec) {
        this.bufferedStartSec = playedStart;
      }
    }
    if (this.getBufferedAheadSec(clampedNow) < this.resumeBufferAheadSec) {
      this.pausedForForwardBuffer = false;
      this.wakeBackpressure();
    }
  }

  /**
   * Backpressure guard keeping the 18-second AudioWorklet ring buffer filled
   * comfortably ahead of playback without overflowing unread PCM frames.
   */
  async waitForBudget(
    isStale: () => boolean,
    signal: AbortSignal,
    getCurrentTimeSec?: () => number,
  ): Promise<void> {
    while (!this.disposed && !isStale() && !signal.aborted) {
      const ahead = this.getBufferedAheadSec(getCurrentTimeSec?.());
      if (ahead >= this.bufferAheadSec) {
        this.pausedForForwardBuffer = true;
      } else if (this.pausedForForwardBuffer && ahead < this.resumeBufferAheadSec) {
        this.pausedForForwardBuffer = false;
      }
      if (!this.pausedForForwardBuffer) {
        return;
      }
      await new Promise<void>((resolve) => {
        const wake = () => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        };
        const onAbort = () => {
          const idx = this.backpressureWake.indexOf(wake);
          if (idx !== -1) {
            this.backpressureWake.splice(idx, 1);
          }
          resolve();
        };
        signal.addEventListener('abort', onAbort, { once: true });
        this.backpressureWake.push(wake);
      });
    }
  }

  wakeBackpressure(): void {
    if (this.backpressureWake.length === 0) return;
    const cbs = this.backpressureWake.splice(0, this.backpressureWake.length);
    for (const cb of cbs) cb();
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.playing = false;
    this.stopSyncTimer();
    if (this.video) {
      this.unbindVideoEvents(this.video);
      this.video = null;
    }
    if (this.workletNode) {
      try {
        this.workletNode.port.postMessage({ kind: 'dispose' });
        this.workletNode.disconnect?.();
      } catch {
        // Ignore teardown errors.
      }
      this.workletNode = null;
    }
    if (this.nightVoiceEq) {
      try {
        this.nightVoiceEq.disconnect?.();
      } catch {
        // Ignore teardown errors.
      }
      this.nightVoiceEq = null;
    }
    if (this.nightCompressor) {
      try {
        this.nightCompressor.disconnect?.();
      } catch {
        // Ignore teardown errors.
      }
      this.nightCompressor = null;
    }
    if (this.nightMakeup) {
      try {
        this.nightMakeup.disconnect?.();
      } catch {
        // Ignore teardown errors.
      }
      this.nightMakeup = null;
    }
    this.nightChainWired = false;
    if (this.gainNode) {
      try {
        this.gainNode.disconnect?.();
      } catch {
        // Ignore teardown errors.
      }
      this.gainNode = null;
    }
    if (this.audioCtx) {
      this.audioCtx.removeEventListener?.('statechange', this.handleContextStateChange);
      void this.audioCtx.close().catch(() => undefined);
      this.audioCtx = null;
    }
    this.hasBufferedData = false;
    this.initialized = false;
    this.wakeBackpressure();
  }

  private async initAudioGraph(sampleRate: number, channels: number): Promise<boolean> {
    const requestedSr =
      Number.isFinite(sampleRate) && sampleRate > 0 ? Math.floor(sampleRate) : 48_000;
    const ctx = this.createContext(requestedSr);
    const actualSr =
      Number.isFinite(ctx.sampleRate) && ctx.sampleRate > 0
        ? Math.floor(ctx.sampleRate)
        : requestedSr;
    const hwMaxCh =
      typeof ctx.destination.maxChannelCount === 'number' &&
      ctx.destination.maxChannelCount > 0
        ? Math.min(8, Math.floor(ctx.destination.maxChannelCount))
        : 2;
    const clampedCh = Math.max(1, Math.min(hwMaxCh, Math.floor(channels || 2)));
    const capacityFrames = Math.max(128, Math.round(actualSr * PCM_RING_DEFAULT_CAPACITY_SEC));

    try {
      const moduleUrl = await (
        this.deps.resolveWorkletModuleUrl ?? defaultResolveWorkletModuleUrl
      )();
      if (this.disposed) {
        await ctx.close().catch(() => undefined);
        return false;
      }
      await ctx.audioWorklet.addModule(moduleUrl);
      if (this.disposed) {
        await ctx.close().catch(() => undefined);
        return false;
      }

      const workletOpts = {
        numberOfInputs: 0,
        numberOfOutputs: 1,
        outputChannelCount: [clampedCh],
        processorOptions: {
          channels: clampedCh,
          sampleRate: actualSr,
          capacityFrames,
        },
      };
      const node = this.createWorkletNode(ctx, PCM_WORKLET_PROCESSOR_NAME, workletOpts);
      const gain = ctx.createGain();
      this.applyDestinationChannelCount(ctx, clampedCh);
      node.connect(gain);
      gain.connect(ctx.destination);

      this.audioCtx = ctx;
      ctx.addEventListener?.('statechange', this.handleContextStateChange);
      this.workletNode = node;
      this.gainNode = gain;
      this.sampleRate = actualSr;
      this.channels = clampedCh;
      this.maxChannels = hwMaxCh;
      if (this.nightModeEnabled) {
        this.applyNightModeGraph(true);
      }
      return true;
    } catch (err) {
      await ctx.close().catch(() => undefined);
      throw err;
    }
  }

  private applyDestinationChannelCount(ctx: PcmAudioContextLike, channels: number): void {
    try {
      ctx.destination.channelCount = channels;
    } catch {
      // Ignore hardware or mock destinations that reject channelCount > 2.
    }
  }

  private applyNightModeGraph(enabled: boolean): boolean {
    const ctx = this.audioCtx;
    const worklet = this.workletNode;
    const gain = this.gainNode;
    if (!ctx || !worklet || !gain) return false;

    if (!enabled) {
      if (this.nightChainWired) {
        try {
          worklet.disconnect?.();
          worklet.connect(gain);
          this.nightChainWired = false;
        } catch {
          // Keep existing wiring if disconnect is unsupported.
        }
      }
      if (this.nightVoiceEq || this.nightCompressor || this.nightMakeup) {
        applyNightAudioPreset(
          {
            voiceEq: this.nightVoiceEq,
            compressor: this.nightCompressor,
            makeup: this.nightMakeup,
          },
          'off',
          ctx.currentTime,
        );
      }
      return true;
    }

    if (!this.nightVoiceEq || !this.nightCompressor || !this.nightMakeup) {
      if (
        typeof ctx.createBiquadFilter !== 'function' ||
        typeof ctx.createDynamicsCompressor !== 'function'
      ) {
        return false;
      }
      try {
        const voiceEq = ctx.createBiquadFilter();
        voiceEq.type = 'peaking';
        const compressor = ctx.createDynamicsCompressor();
        const makeup = ctx.createGain();
        voiceEq.connect(compressor);
        compressor.connect(makeup);
        makeup.connect(gain);
        this.nightVoiceEq = voiceEq;
        this.nightCompressor = compressor;
        this.nightMakeup = makeup;
      } catch {
        return false;
      }
    }

    if (!this.nightChainWired) {
      try {
        worklet.disconnect?.();
        worklet.connect(this.nightVoiceEq);
        this.nightChainWired = true;
      } catch {
        return false;
      }
    }

    applyNightAudioPreset(
      {
        voiceEq: this.nightVoiceEq,
        compressor: this.nightCompressor,
        makeup: this.nightMakeup,
      },
      'night',
      ctx.currentTime,
    );
    return true;
  }

  private createContext(sampleRate: number): PcmAudioContextLike {
    if (this.deps.createAudioContext) {
      return this.deps.createAudioContext(sampleRate);
    }
    const win = window as unknown as {
      AudioContext?: new (opts?: AudioContextOptions) => PcmAudioContextLike;
      webkitAudioContext?: new (opts?: AudioContextOptions) => PcmAudioContextLike;
    };
    const Ctor = win.AudioContext ?? win.webkitAudioContext;
    if (!Ctor) {
      throw new Error('AudioContext is not supported in this browser');
    }
    return new Ctor({ sampleRate, latencyHint: 'interactive' });
  }

  private createWorkletNode(
    ctx: PcmAudioContextLike,
    name: string,
    options: {
      numberOfInputs: number;
      numberOfOutputs: number;
      outputChannelCount: number[];
      processorOptions: {
        channels: number;
        sampleRate: number;
        capacityFrames: number;
      };
    },
  ): PcmWorkletNodeLike {
    if (this.deps.createWorkletNode) {
      return this.deps.createWorkletNode(ctx, name, options);
    }
    return new AudioWorkletNode(
      ctx as unknown as BaseAudioContext,
      name,
      options,
    ) as unknown as PcmWorkletNodeLike;
  }

  private resumeContextIfNeeded(): void {
    if (this.audioCtx && isContextResumable(this.audioCtx.state)) {
      void this.audioCtx.resume().catch(() => undefined);
    }
  }

  private applyGain(volume: number, muted: boolean): void {
    if (!this.gainNode) return;
    const rawVol = Number.isFinite(volume) ? volume : 1;
    const targetGain = muted ? 0 : Math.max(0, Math.min(1, rawVol));
    const now = this.audioCtx?.currentTime;
    if (
      typeof this.gainNode.gain.setTargetAtTime === 'function' &&
      typeof now === 'number' &&
      Number.isFinite(now)
    ) {
      this.gainNode.gain.setTargetAtTime(targetGain, now, 0.01);
    } else {
      this.gainNode.gain.value = targetGain;
    }
  }

  private syncVolume(): void {
    if (this.externalClockMode) {
      this.applyGain(this.externalVolume, this.externalMuted);
      return;
    }
    if (!this.video) return;
    this.applyGain(this.video.volume, this.video.muted);
  }

  private getNowMs(): number {
    if (this.deps.nowMs) return this.deps.nowMs();
    return typeof performance !== 'undefined' ? performance.now() : Date.now();
  }

  private postSync(isPlaying: boolean): void {
    if (this.disposed || !this.workletNode) return;
    this.lastSyncAtMs = this.getNowMs();
    if (this.externalClockMode) {
      this.workletNode.port.postMessage({
        kind: 'sync',
        videoTimeSec: this.externalClockSec,
        playing: isPlaying,
        playbackRate: this.externalPlaybackRate,
      });
      return;
    }
    if (!this.video) return;
    const rate =
      Number.isFinite(this.video.playbackRate) && this.video.playbackRate > 0
        ? this.video.playbackRate
        : 1.0;
    this.workletNode.port.postMessage({
      kind: 'sync',
      videoTimeSec: Math.max(0, this.video.currentTime || 0),
      playing: isPlaying,
      playbackRate: rate,
    });
  }

  private startSyncTimer(): void {
    if (this.syncTimerId !== null || this.disposed) return;
    this.syncTimerId = setInterval(() => {
      if (this.disposed || !this.playing || !this.video) {
        this.stopSyncTimer();
        return;
      }
      if (this.getNowMs() - this.lastSyncAtMs >= PCM_RAF_SYNC_INTERVAL_MS) {
        const nowSec = Math.max(0, this.video.currentTime || 0);
        this.postSync(true);
        this.onTimeUpdate(nowSec);
      }
    }, PCM_RAF_SYNC_INTERVAL_MS);
  }

  private stopSyncTimer(): void {
    if (this.syncTimerId !== null) {
      clearInterval(this.syncTimerId);
      this.syncTimerId = null;
    }
  }

  private syncActivePlayback(): void {
    if (this.disposed || !this.video) return;
    if (
      this.video.paused ||
      this.video.ended ||
      this.video.seeking ||
      this.video.readyState < 2
    ) {
      return;
    }
    this.playing = true;
    this.postSync(true);
    this.startSyncTimer();
  }

  private readonly handlePlay = (): void => {
    if (this.disposed || !this.video) return;
    this.resumeContextIfNeeded();
    this.syncActivePlayback();
  };

  private readonly handleCanPlay = (): void => {
    if (this.disposed || !this.video || this.video.paused) return;
    this.resumeContextIfNeeded();
    this.syncActivePlayback();
  };

  private readonly handlePauseOrStall = (): void => {
    if (this.disposed) return;
    this.playing = false;
    this.stopSyncTimer();
    this.postSync(false);
  };

  private readonly handleSeeking = (): void => {
    if (this.disposed || !this.video) return;
    this.playing = false;
    this.stopSyncTimer();
    this.postSync(false);
  };

  private readonly handleContextStateChange = (): void => {
    if (this.disposed || !this.audioCtx) return;
    if (!isContextResumable(this.audioCtx.state)) return;
    const isActive = this.externalClockMode
      ? this.playing
      : Boolean(
          this.video &&
            !this.video.paused &&
            !this.video.ended &&
            (this.playing || this.video.readyState >= 2),
        );
    if (isActive) {
      this.resumeContextIfNeeded();
    }
  };

  private readonly handleSeeked = (): void => {
    if (this.disposed || !this.video) return;
    const nowSec = Math.max(0, this.video.currentTime || 0);
    // Synchronize bufferedStartSec immediately to the seek target (without the
    // 0.1s playback lag) so a quick subsequent backward scrub knows the worklet
    // discarded [oldStart, nowSec) and triggers an audio re-fetch cleanly.
    if (this.hasBufferedData && nowSec > this.bufferedStartSec) {
      this.bufferedStartSec = Math.min(this.bufferedEndSecVal, nowSec);
    }
    this.resumeContextIfNeeded();
    this.syncActivePlayback();
    this.onTimeUpdate(nowSec);
  };

  private readonly handleRateChange = (): void => {
    if (this.disposed) return;
    this.postSync(this.playing);
  };

  private readonly handleVolumeChange = (): void => {
    if (this.disposed) return;
    this.syncVolume();
    if (this.video && !this.video.muted && !this.video.paused) {
      this.resumeContextIfNeeded();
    }
  };

  private readonly handleTimeUpdate = (): void => {
    if (this.disposed || !this.video) return;
    const nowSec = Math.max(0, this.video.currentTime || 0);
    if (
      !this.playing &&
      !this.video.paused &&
      !this.video.ended &&
      !this.video.seeking &&
      this.video.readyState >= 2
    ) {
      this.resumeContextIfNeeded();
      this.syncActivePlayback();
    } else {
      if (this.playing && this.audioCtx && this.audioCtx.state !== 'running') {
        this.resumeContextIfNeeded();
      }
      this.postSync(this.playing);
    }
    this.onTimeUpdate(nowSec);
  };

  private bindVideoEvents(video: HTMLVideoElement): void {
    video.addEventListener('play', this.handlePlay);
    video.addEventListener('playing', this.handlePlay);
    video.addEventListener('canplay', this.handleCanPlay);
    video.addEventListener('pause', this.handlePauseOrStall);
    video.addEventListener('waiting', this.handlePauseOrStall);
    video.addEventListener('stalled', this.handlePauseOrStall);
    video.addEventListener('ended', this.handlePauseOrStall);
    video.addEventListener('seeking', this.handleSeeking);
    video.addEventListener('seeked', this.handleSeeked);
    video.addEventListener('ratechange', this.handleRateChange);
    video.addEventListener('volumechange', this.handleVolumeChange);
    video.addEventListener('timeupdate', this.handleTimeUpdate);
  }

  private unbindVideoEvents(video: HTMLVideoElement): void {
    video.removeEventListener('play', this.handlePlay);
    video.removeEventListener('playing', this.handlePlay);
    video.removeEventListener('canplay', this.handleCanPlay);
    video.removeEventListener('pause', this.handlePauseOrStall);
    video.removeEventListener('waiting', this.handlePauseOrStall);
    video.removeEventListener('stalled', this.handlePauseOrStall);
    video.removeEventListener('ended', this.handlePauseOrStall);
    video.removeEventListener('seeking', this.handleSeeking);
    video.removeEventListener('seeked', this.handleSeeked);
    video.removeEventListener('ratechange', this.handleRateChange);
    video.removeEventListener('volumechange', this.handleVolumeChange);
    video.removeEventListener('timeupdate', this.handleTimeUpdate);
  }
}
