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
  destination: AudioNodeLike;
  resume(): Promise<void>;
  close(): Promise<void>;
  createMediaElementSource(el: HTMLMediaElement): AudioNodeLike;
  createBiquadFilter(): BiquadFilterNodeLike;
  createDynamicsCompressor(): DynamicsCompressorNodeLike;
  createGain(): GainNodeLike;
}

export class VideoAudioEnhancer {
  private ctx: AudioContextLike | null = null;
  private source: AudioNodeLike | null = null;
  private voiceEq: BiquadFilterNodeLike | null = null;
  private compressor: DynamicsCompressorNodeLike | null = null;
  private makeup: GainNodeLike | null = null;
  private mode: AudioEnhanceMode = 'off';
  private readonly createContext: () => AudioContextLike | null;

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
        this.source = source;
        this.voiceEq = voiceEq;
        this.compressor = compressor;
        this.makeup = makeup;
      } catch {
        void ctx.close().catch(() => undefined);
        return false;
      }
    }

    const p = presetForAudioMode(mode);
    if (this.voiceEq) {
      this.voiceEq.frequency.value = p.voiceFreqHz;
      this.voiceEq.Q.value = p.voiceQ;
      this.voiceEq.gain.value = p.voiceGainDb;
    }
    if (this.compressor) {
      this.compressor.threshold.value = p.compThresholdDb;
      this.compressor.knee.value = p.compKneeDb;
      this.compressor.ratio.value = p.compRatio;
      this.compressor.attack.value = p.compAttackSec;
      this.compressor.release.value = p.compReleaseSec;
    }
    if (this.makeup) {
      this.makeup.gain.value = p.makeupGain;
    }
    if (this.ctx && this.ctx.state === 'suspended') {
      void this.ctx.resume().catch(() => undefined);
    }
    return true;
  }

  destroy(): void {
    try {
      this.source?.disconnect?.();
      this.voiceEq?.disconnect?.();
      this.compressor?.disconnect?.();
      this.makeup?.disconnect?.();
    } catch {
      // Ignore teardown disconnect errors.
    }
    if (this.ctx) {
      void this.ctx.close().catch(() => undefined);
    }
    this.ctx = null;
    this.source = null;
    this.voiceEq = null;
    this.compressor = null;
    this.makeup = null;
    this.mode = 'off';
  }
}
