// Lazy Web Audio API Night Mode / Dialogue Boost chain for HTMLVideoElement.
// Attaches only when the user enables Night Mode (zero overhead when off) and
// smoothly toggles between vocal-boost + dynamic range compression and unity bypass.

export type AudioEnhanceMode = 'off' | 'night';

export interface NightAudioPreset {
  readonly voiceFreqHz: number;
  readonly voiceQ: number;
  readonly voiceGainDb: number;
  readonly compThresholdDb: number;
  readonly compKneeDb: number;
  readonly compRatio: number;
  readonly compAttackSec: number;
  readonly compReleaseSec: number;
  readonly makeupGain: number;
}

export const NIGHT_AUDIO_PRESET: NightAudioPreset = {
  voiceFreqHz: 2600,
  voiceQ: 0.9,
  voiceGainDb: 4.5,
  compThresholdDb: -26,
  compKneeDb: 24,
  compRatio: 6,
  compAttackSec: 0.008,
  compReleaseSec: 0.22,
  makeupGain: 1.45,
};

export const BYPASS_AUDIO_PRESET: NightAudioPreset = {
  voiceFreqHz: 2600,
  voiceQ: 0.9,
  voiceGainDb: 0,
  compThresholdDb: 0,
  compKneeDb: 0,
  compRatio: 1,
  compAttackSec: 0.003,
  compReleaseSec: 0.25,
  makeupGain: 1.0,
};

export function presetForAudioMode(mode: AudioEnhanceMode): NightAudioPreset {
  return mode === 'night' ? NIGHT_AUDIO_PRESET : BYPASS_AUDIO_PRESET;
}

export interface AudioParamLike {
  value: number;
  setTargetAtTime?(target: number, startTime: number, timeConstant: number): unknown;
}

export interface AudioNodeLike {
  connect(dest: AudioNodeLike): unknown;
  disconnect?(): void;
}

export interface BiquadFilterNodeLike extends AudioNodeLike {
  type: BiquadFilterType;
  frequency: AudioParamLike;
  Q: AudioParamLike;
  gain: AudioParamLike;
}

export interface DynamicsCompressorNodeLike extends AudioNodeLike {
  threshold: AudioParamLike;
  knee: AudioParamLike;
  ratio: AudioParamLike;
  attack: AudioParamLike;
  release: AudioParamLike;
}

export interface GainNodeLike extends AudioNodeLike {
  gain: AudioParamLike;
}

export interface AudioContextLike {
  state: string;
  currentTime?: number;
  destination: AudioNodeLike;
  addEventListener?(type: string, listener: () => void): void;
  removeEventListener?(type: string, listener: () => void): void;
  resume(): Promise<void>;
  close(): Promise<void>;
  createMediaElementSource(el: HTMLMediaElement): AudioNodeLike;
  createBiquadFilter(): BiquadFilterNodeLike;
  createDynamicsCompressor(): DynamicsCompressorNodeLike;
  createGain(): GainNodeLike;
}

const PARAM_RAMP_TIME_CONSTANT_SEC = 0.015;

export function setAudioParamSmooth(
  param: AudioParamLike,
  value: number,
  currentTime?: number,
): void {
  if (
    typeof param.setTargetAtTime === 'function' &&
    typeof currentTime === 'number' &&
    Number.isFinite(currentTime)
  ) {
    param.setTargetAtTime(value, currentTime, PARAM_RAMP_TIME_CONSTANT_SEC);
  } else {
    param.value = value;
  }
}

export interface NightAudioChainNodes {
  readonly voiceEq?: BiquadFilterNodeLike | null;
  readonly compressor?: DynamicsCompressorNodeLike | null;
  readonly makeup?: GainNodeLike | null;
}

/**
 * Applies either the vocal-boost + dynamic-range-compression Night Mode preset
 * or unity bypass values smoothly onto a `{ voiceEq, compressor, makeup }` chain.
 */
export function applyNightAudioPreset(
  nodes: NightAudioChainNodes,
  mode: AudioEnhanceMode,
  currentTime?: number,
): void {
  const p = presetForAudioMode(mode);
  if (nodes.voiceEq) {
    setAudioParamSmooth(nodes.voiceEq.frequency, p.voiceFreqHz, currentTime);
    setAudioParamSmooth(nodes.voiceEq.Q, p.voiceQ, currentTime);
    setAudioParamSmooth(nodes.voiceEq.gain, p.voiceGainDb, currentTime);
  }
  if (nodes.compressor) {
    setAudioParamSmooth(nodes.compressor.threshold, p.compThresholdDb, currentTime);
    setAudioParamSmooth(nodes.compressor.knee, p.compKneeDb, currentTime);
    setAudioParamSmooth(nodes.compressor.ratio, p.compRatio, currentTime);
    setAudioParamSmooth(nodes.compressor.attack, p.compAttackSec, currentTime);
    setAudioParamSmooth(nodes.compressor.release, p.compReleaseSec, currentTime);
  }
  if (nodes.makeup) {
    setAudioParamSmooth(nodes.makeup.gain, p.makeupGain, currentTime);
  }
}

function isContextResumable(state: string): boolean {
  // Handle both standard 'suspended' and iOS/Safari 'interrupted' AudioContext states.
  return state === 'suspended' || state === 'interrupted';
}

export class VideoAudioEnhancer {
  private ctx: AudioContextLike | null = null;
  private videoEl: HTMLMediaElement | null = null;
  private source: AudioNodeLike | null = null;
  private voiceEq: BiquadFilterNodeLike | null = null;
  private compressor: DynamicsCompressorNodeLike | null = null;
  private makeup: GainNodeLike | null = null;
  private isBypassWired = false;
  private mode: AudioEnhanceMode = 'off';
  private readonly createContext: () => AudioContextLike | null;

  private readonly onVideoPlay = (): void => {
    if (this.ctx && isContextResumable(this.ctx.state)) {
      void this.ctx.resume().catch(() => undefined);
    }
  };

  private readonly onContextStateChange = (): void => {
    if (!this.ctx || !isContextResumable(this.ctx.state)) return;
    if (this.videoEl && !this.videoEl.paused && !this.videoEl.ended) {
      void this.ctx.resume().catch(() => undefined);
    }
  };

  constructor(createContext?: () => AudioContextLike | null) {
    this.createContext =
      createContext ??
      (() => {
        if (typeof window === 'undefined') return null;
        const win = window as unknown as {
          AudioContext?: new () => AudioContextLike;
          webkitAudioContext?: new () => AudioContextLike;
        };
        const Ctor = win.AudioContext ?? win.webkitAudioContext;
        return Ctor ? new Ctor() : null;
      });
  }

  getMode(): AudioEnhanceMode {
    return this.mode;
  }

  apply(video: HTMLMediaElement | null, mode: AudioEnhanceMode): boolean {
    this.mode = mode;
    if (mode === 'off' && !this.ctx) {
      // Never construct AudioContext until user actually turns Night Mode on.
      return true;
    }
    if (!this.ctx) {
      if (!video) return false;
      const ctx = this.createContext();
      if (!ctx) return false;
      try {
        const source = ctx.createMediaElementSource(video);
        const voiceEq = ctx.createBiquadFilter();
        voiceEq.type = 'peaking';
        const compressor = ctx.createDynamicsCompressor();
        const makeup = ctx.createGain();
        source.connect(voiceEq);
        voiceEq.connect(compressor);
        compressor.connect(makeup);
        makeup.connect(ctx.destination);
        this.ctx = ctx;
        this.videoEl = video;
        this.source = source;
        this.voiceEq = voiceEq;
        this.compressor = compressor;
        this.makeup = makeup;
        this.isBypassWired = false;
        if (typeof video.addEventListener === 'function') {
          video.addEventListener('play', this.onVideoPlay);
        }
        ctx.addEventListener?.('statechange', this.onContextStateChange);
      } catch {
        void ctx.close().catch(() => undefined);
        return false;
      }
    }

    // True bypass when 'off': wire source directly to destination so DynamicsCompressorNode's
    // ~6ms lookahead latency and per-block DSP CPU cost are eliminated when disabled.
    if (this.ctx && this.source && this.voiceEq) {
      if (mode === 'off' && !this.isBypassWired) {
        try {
          this.source.disconnect?.();
          this.source.connect(this.ctx.destination);
          this.isBypassWired = true;
        } catch {
          // Keep existing wiring if disconnect is unsupported.
        }
      } else if (mode === 'night' && this.isBypassWired) {
        try {
          this.source.disconnect?.();
          this.source.connect(this.voiceEq);
          this.isBypassWired = false;
        } catch {
          // Keep existing wiring if disconnect is unsupported.
        }
      }
    }

    applyNightAudioPreset(
      {
        voiceEq: this.voiceEq,
        compressor: this.compressor,
        makeup: this.makeup,
      },
      mode,
      this.ctx?.currentTime,
    );
    if (this.ctx && isContextResumable(this.ctx.state)) {
      void this.ctx.resume().catch(() => undefined);
    }
    return true;
  }

  destroy(): void {
    if (this.videoEl && typeof this.videoEl.removeEventListener === 'function') {
      this.videoEl.removeEventListener('play', this.onVideoPlay);
    }
    try {
      this.source?.disconnect?.();
      this.voiceEq?.disconnect?.();
      this.compressor?.disconnect?.();
      this.makeup?.disconnect?.();
    } catch {
      // Ignore teardown disconnect errors.
    }
    if (this.ctx) {
      this.ctx.removeEventListener?.('statechange', this.onContextStateChange);
      void this.ctx.close().catch(() => undefined);
    }
    this.ctx = null;
    this.videoEl = null;
    this.source = null;
    this.voiceEq = null;
    this.compressor = null;
    this.makeup = null;
    this.isBypassWired = false;
    this.mode = 'off';
  }
}
