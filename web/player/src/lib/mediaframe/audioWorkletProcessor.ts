// Pure-TypeScript planar multi-channel PCM circular buffer and AudioWorkletProcessor
// (`goby-pcm-ring-processor`) for direct Float32Array WASM audio playback.
//
// Loaded via Vite's same-origin `'self'` module bundle (`?worker&url`) rather than
// a `blob:` URL so it complies strictly with Goby's `script-src 'self' 'wasm-unsafe-eval'`
// Content-Security-Policy (AudioWorklet.addModule enforces `script-src`, not `worker-src`).

export const PCM_WORKLET_PROCESSOR_NAME = 'goby-pcm-ring-processor';
export const PCM_RING_DEFAULT_CAPACITY_SEC = 12;
export const PCM_DRIFT_SNAP_THRESHOLD_SEC = 0.04;
export const PCM_ANTI_CLICK_FADE_FRAMES = 64;
const PTS_CONTIGUOUS_TOLERANCE_SEC = 0.002;
const PTS_MAX_PAD_OR_TRIM_SEC = 0.5;
const MAX_LEAD_SILENCE_SEC = 2.0;

export type PcmWorkletCommand =
  | {
      readonly kind: 'push';
      readonly channels: Float32Array[];
      readonly frames: number;
      readonly ptsSec: number;
      readonly sampleRate: number;
    }
  | {
      readonly kind: 'flush';
      readonly targetTimeSec: number;
    }
  | {
      readonly kind: 'sync';
      readonly videoTimeSec: number;
      readonly playing: boolean;
      readonly playbackRate: number;
    };

export interface PcmSyncOutcome {
  readonly snapped: boolean;
  readonly driftSec: number;
}

/**
 * Lock-free-style planar multi-channel circular buffer storing contiguous
 * `Float32Array` planes with exact frame-indexed PTS tracking, >40 ms A/V drift
 * snapping (skip or zero-pad), overflow clamping, and 64-sample anti-click crossfading.
 */
export class PcmRingBuffer {
  private channels: number;
  private sampleRate: number;
  private capacityFrames: number;
  private buffers: Float32Array[];

  private readPos = 0;
  private writePos = 0;
  private availableFrames = 0;

  private hasTimeline = false;
  private anchorPtsSec = 0;
  private framesConsumedSinceAnchor = 0;
  private leadSilenceFrames = 0;

  private fadeRemaining = 0;
  private fadeStartSamples: Float32Array;
  private lastOutputSamples: Float32Array;
  private ratePhase = 0;

  constructor(
    channels = 2,
    capacityFrames?: number,
    sampleRate = 48_000,
  ) {
    this.channels = Math.max(1, Math.min(8, Math.floor(channels)));
    this.sampleRate = sampleRate > 0 && Number.isFinite(sampleRate) ? Math.floor(sampleRate) : 48_000;
    const defaultCap = Math.max(128, Math.round(this.sampleRate * PCM_RING_DEFAULT_CAPACITY_SEC));
    this.capacityFrames =
      capacityFrames !== undefined && capacityFrames > 0
        ? Math.floor(capacityFrames)
        : defaultCap;
    this.buffers = Array.from({ length: this.channels }, () => new Float32Array(this.capacityFrames));
    this.fadeStartSamples = new Float32Array(this.channels);
    this.lastOutputSamples = new Float32Array(this.channels);
  }

  getChannels(): number {
    return this.channels;
  }

  getSampleRate(): number {
    return this.sampleRate;
  }

  getCapacityFrames(): number {
    return this.capacityFrames;
  }

  getAvailableFrames(): number {
    return this.availableFrames;
  }

  getLeadSilenceFrames(): number {
    return this.leadSilenceFrames;
  }

  getPendingFadeFrames(): number {
    return this.fadeRemaining;
  }

  hasData(): boolean {
    return this.hasTimeline && (this.availableFrames > 0 || this.leadSilenceFrames > 0);
  }

  /**
   * Exact PTS (in seconds) of the next frame that `pull()` will output.
   */
  getReadPtsSec(): number {
    if (!this.hasTimeline) {
      return this.anchorPtsSec;
    }
    return (
      this.anchorPtsSec +
      (this.framesConsumedSinceAnchor - this.leadSilenceFrames) / this.sampleRate
    );
  }

  /**
   * Exact PTS (in seconds) of the tail (buffered end) of the ring buffer.
   */
  getWritePtsSec(): number {
    if (!this.hasTimeline) {
      return this.anchorPtsSec;
    }
    return (
      this.anchorPtsSec +
      (this.framesConsumedSinceAnchor + this.availableFrames) / this.sampleRate
    );
  }

  /**
   * Arms a 64-sample anti-click crossfade from the last emitted sample values
   * into the next rendered audio samples.
   */
  armAntiClickFade(): void {
    this.fadeStartSamples.set(this.lastOutputSamples);
    this.fadeRemaining = PCM_ANTI_CLICK_FADE_FRAMES;
  }

  /**
   * Immediately clears all buffered PCM frames and resets the read/write cursors
   * to `targetTimeSec`, arming a 64-sample anti-click fade for the resumed audio.
   */
  flush(targetTimeSec = 0): void {
    this.readPos = 0;
    this.writePos = 0;
    this.availableFrames = 0;
    this.leadSilenceFrames = 0;
    this.anchorPtsSec =
      Number.isFinite(targetTimeSec) && targetTimeSec >= 0 ? targetTimeSec : 0;
    this.framesConsumedSinceAnchor = 0;
    this.hasTimeline = false;
    this.ratePhase = 0;
    this.armAntiClickFade();
  }

  /**
   * Pushes planar Float32 audio frames into the circular buffer.
   * Aligns incoming `ptsSec` cleanly (zero-padding small forward gaps, trimming
   * small overlaps, resetting on large discontinuities) and clamps overflow by
   * evicting the oldest unread frames while keeping PTS exact.
   */
  push(
    channelData: readonly Float32Array[],
    ptsSec?: number,
    sampleRate?: number,
  ): number {
    if (channelData.length === 0) return 0;
    const totalInFrames = channelData[0]?.length ?? 0;
    if (totalInFrames <= 0) return 0;

    if (
      sampleRate !== undefined &&
      sampleRate > 0 &&
      Number.isFinite(sampleRate) &&
      Math.floor(sampleRate) !== this.sampleRate
    ) {
      this.sampleRate = Math.floor(sampleRate);
    }

    let srcOffset = 0;
    let framesToWrite = totalInFrames;

    if (!this.hasTimeline) {
      this.anchorPtsSec =
        ptsSec !== undefined && Number.isFinite(ptsSec) ? Math.max(0, ptsSec) : this.anchorPtsSec;
      this.framesConsumedSinceAnchor = 0;
      this.leadSilenceFrames = 0;
      this.hasTimeline = true;
    } else if (ptsSec !== undefined && Number.isFinite(ptsSec)) {
      const expectedWritePts = this.getWritePtsSec();
      const gapSec = ptsSec - expectedWritePts;
      if (Math.abs(gapSec) > PTS_MAX_PAD_OR_TRIM_SEC) {
        // Large timeline jump: re-anchor cleanly on the incoming segment.
        this.readPos = 0;
        this.writePos = 0;
        this.availableFrames = 0;
        this.leadSilenceFrames = 0;
        this.anchorPtsSec = Math.max(0, ptsSec);
        this.framesConsumedSinceAnchor = 0;
        this.ratePhase = 0;
        this.armAntiClickFade();
      } else if (gapSec > PTS_CONTIGUOUS_TOLERANCE_SEC) {
        const padFrames = Math.round(gapSec * this.sampleRate);
        if (padFrames > 0) {
          this.writeSilenceInternal(padFrames);
        }
      } else if (gapSec < -PTS_CONTIGUOUS_TOLERANCE_SEC) {
        const overlapFrames = Math.round(-gapSec * this.sampleRate);
        if (overlapFrames >= framesToWrite) {
          return 0;
        }
        srcOffset += overlapFrames;
        framesToWrite -= overlapFrames;
      }
    }

    // Clamp single-push overflow larger than full ring capacity by keeping the
    // most recent `capacityFrames` frames and advancing PTS correspondingly.
    if (framesToWrite > this.capacityFrames) {
      const dropFromIncoming = framesToWrite - this.capacityFrames;
      srcOffset += dropFromIncoming;
      framesToWrite = this.capacityFrames;
      const droppedTotal = this.availableFrames + dropFromIncoming;
      this.readPos = 0;
      this.writePos = 0;
      this.availableFrames = 0;
      this.framesConsumedSinceAnchor += droppedTotal;
      this.armAntiClickFade();
    } else if (this.availableFrames + framesToWrite > this.capacityFrames) {
      // Evict oldest unread frames to make room without losing PTS accuracy.
      const overflow = this.availableFrames + framesToWrite - this.capacityFrames;
      this.readPos = (this.readPos + overflow) % this.capacityFrames;
      this.availableFrames -= overflow;
      this.framesConsumedSinceAnchor += overflow;
      this.armAntiClickFade();
    }

    const firstPart = Math.min(framesToWrite, this.capacityFrames - this.writePos);
    const secondPart = framesToWrite - firstPart;

    for (let c = 0; c < this.channels; c += 1) {
      const dst = this.buffers[c]!;
      const src = channelData[c] ?? (channelData.length === 1 ? channelData[0] : undefined);
      if (src) {
        dst.set(src.subarray(srcOffset, srcOffset + firstPart), this.writePos);
        if (secondPart > 0) {
          dst.set(src.subarray(srcOffset + firstPart, srcOffset + framesToWrite), 0);
        }
      } else {
        dst.fill(0, this.writePos, this.writePos + firstPart);
        if (secondPart > 0) {
          dst.fill(0, 0, secondPart);
        }
      }
    }

    this.writePos = (this.writePos + framesToWrite) % this.capacityFrames;
    this.availableFrames += framesToWrite;
    return framesToWrite;
  }

  /**
   * Synchronizes the ring buffer's read cursor to `videoTimeSec`.
   * If `|videoTimeSec - ringPts| > driftThresholdSec` (default 40 ms):
   * - Audio behind video (`videoTimeSec > ringPts`): skips forward cleanly.
   * - Audio ahead of video (`ringPts > videoTimeSec`): inserts exact lead silence
   *   frames so audio waits for video without dropping samples.
   * Arms a 64-sample anti-click crossfade whenever a snap occurs.
   */
  syncToTime(
    videoTimeSec: number,
    driftThresholdSec = PCM_DRIFT_SNAP_THRESHOLD_SEC,
  ): PcmSyncOutcome {
    if (!this.hasTimeline || !Number.isFinite(videoTimeSec)) {
      return { snapped: false, driftSec: 0 };
    }
    if (this.availableFrames === 0 && this.leadSilenceFrames === 0) {
      return { snapped: false, driftSec: 0 };
    }

    const ringPts = this.getReadPtsSec();
    const driftSec = videoTimeSec - ringPts;
    if (Math.abs(driftSec) <= driftThresholdSec) {
      return { snapped: false, driftSec };
    }

    if (driftSec > 0) {
      // Audio is behind video: consume lead silence first, then skip unread frames.
      let framesToSkip = Math.round(driftSec * this.sampleRate);
      if (this.leadSilenceFrames > 0) {
        const consumeLead = Math.min(framesToSkip, this.leadSilenceFrames);
        this.leadSilenceFrames -= consumeLead;
        framesToSkip -= consumeLead;
      }
      if (framesToSkip > 0 && this.availableFrames > 0) {
        const actualSkip = Math.min(framesToSkip, this.availableFrames);
        this.readPos = (this.readPos + actualSkip) % this.capacityFrames;
        this.availableFrames -= actualSkip;
        this.framesConsumedSinceAnchor += actualSkip;
      }
      this.ratePhase = 0;
      this.armAntiClickFade();
      return { snapped: true, driftSec };
    }

    // Audio is ahead of video: delay playback by inserting lead silence frames.
    const maxLeadFrames = Math.round(MAX_LEAD_SILENCE_SEC * this.sampleRate);
    const neededLead = Math.round(-driftSec * this.sampleRate);
    this.leadSilenceFrames = Math.min(maxLeadFrames, this.leadSilenceFrames + neededLead);
    this.ratePhase = 0;
    this.armAntiClickFade();
    return { snapped: true, driftSec };
  }

  /**
   * Pulls `frameCount` planar frames (typically one 128-sample Web Audio render
   * quantum) into `outputs`, applying lead silence, underrun zero-padding, and
   * any active 64-sample anti-click crossfade. Returns the number of real PCM
   * frames read from the ring (excluding silence padding).
   */
  pull(outputs: readonly Float32Array[], frameCount?: number): number {
    if (outputs.length === 0) return 0;
    const count = frameCount ?? outputs[0]?.length ?? 128;
    if (count <= 0) return 0;

    let outOffset = 0;
    if (this.leadSilenceFrames > 0) {
      const silenceCount = Math.min(count, this.leadSilenceFrames);
      for (let c = 0; c < outputs.length; c += 1) {
        outputs[c]!.fill(0, 0, silenceCount);
      }
      this.leadSilenceFrames -= silenceCount;
      outOffset += silenceCount;
      if (this.leadSilenceFrames === 0 && outOffset < count) {
        // Transitioning from lead silence back into real audio: arm fade-in.
        this.fadeStartSamples.fill(0);
        this.fadeRemaining = PCM_ANTI_CLICK_FADE_FRAMES;
      }
    }

    const remaining = count - outOffset;
    const toRead = remaining > 0 ? Math.min(remaining, this.availableFrames) : 0;

    if (toRead > 0) {
      const firstPart = Math.min(toRead, this.capacityFrames - this.readPos);
      const secondPart = toRead - firstPart;

      for (let c = 0; c < outputs.length; c += 1) {
        const out = outputs[c]!;
        const src = this.buffers[c] ?? (this.channels === 1 ? this.buffers[0] : undefined);
        if (src) {
          out.set(src.subarray(this.readPos, this.readPos + firstPart), outOffset);
          if (secondPart > 0) {
            out.set(src.subarray(0, secondPart), outOffset + firstPart);
          }
        } else {
          out.fill(0, outOffset, outOffset + toRead);
        }
      }

      this.readPos = (this.readPos + toRead) % this.capacityFrames;
      this.availableFrames -= toRead;
      this.framesConsumedSinceAnchor += toRead;
      outOffset += toRead;
    }

    if (outOffset < count) {
      for (let c = 0; c < outputs.length; c += 1) {
        outputs[c]!.fill(0, outOffset, count);
      }
    }

    this.applyAntiClickFade(outputs, count);
    this.recordLastOutputSamples(outputs, count);
    return toRead;
  }

  /**
   * Pulls `frameCount` frames at a non-unity playback rate via linear interpolation,
   * falling back to the zero-overhead `pull()` fast path when `playbackRate === 1`.
   */
  pullWithRate(
    outputs: readonly Float32Array[],
    playbackRate: number,
    frameCount?: number,
  ): number {
    if (!Number.isFinite(playbackRate) || Math.abs(playbackRate - 1) <= 1e-4) {
      this.ratePhase = 0;
      return this.pull(outputs, frameCount);
    }
    if (outputs.length === 0) return 0;
    const count = frameCount ?? outputs[0]?.length ?? 128;
    if (count <= 0) return 0;

    const rate = Math.max(0.25, Math.min(4.0, playbackRate));
    let outOffset = 0;

    if (this.leadSilenceFrames > 0) {
      const leadOutFrames = Math.min(count, Math.ceil(this.leadSilenceFrames / rate));
      for (let c = 0; c < outputs.length; c += 1) {
        outputs[c]!.fill(0, 0, leadOutFrames);
      }
      const consumedLead = Math.min(this.leadSilenceFrames, Math.round(leadOutFrames * rate));
      this.leadSilenceFrames -= consumedLead;
      outOffset += leadOutFrames;
    }

    let consumedInput = 0;
    for (let i = outOffset; i < count; i += 1) {
      const intIdx = Math.floor(this.ratePhase);
      if (intIdx >= this.availableFrames) {
        for (let c = 0; c < outputs.length; c += 1) {
          outputs[c]!.fill(0, i, count);
        }
        break;
      }
      const frac = this.ratePhase - intIdx;
      const idx0 = (this.readPos + intIdx) % this.capacityFrames;
      const idx1 =
        intIdx + 1 < this.availableFrames
          ? (this.readPos + intIdx + 1) % this.capacityFrames
          : idx0;
      for (let c = 0; c < outputs.length; c += 1) {
        const src = this.buffers[c] ?? (this.channels === 1 ? this.buffers[0] : undefined);
        if (src) {
          const s0 = src[idx0]!;
          const s1 = src[idx1]!;
          outputs[c]![i] = s0 + (s1 - s0) * frac;
        } else {
          outputs[c]![i] = 0;
        }
      }
      this.ratePhase += rate;
      const advance = Math.floor(this.ratePhase);
      if (advance > 0) {
        const step = Math.min(advance, this.availableFrames);
        this.readPos = (this.readPos + step) % this.capacityFrames;
        this.availableFrames -= step;
        this.framesConsumedSinceAnchor += step;
        consumedInput += step;
        this.ratePhase -= advance;
      }
    }

    this.applyAntiClickFade(outputs, count);
    this.recordLastOutputSamples(outputs, count);
    return consumedInput;
  }

  /**
   * Renders silence while fading out smoothly from the previous quantum's tail
   * so pausing playback never produces an audible click.
   */
  pullSilence(outputs: readonly Float32Array[], frameCount?: number): void {
    if (outputs.length === 0) return;
    const count = frameCount ?? outputs[0]?.length ?? 128;
    if (count <= 0) return;

    let anyNonZero = false;
    for (let c = 0; c < this.channels; c += 1) {
      if (this.lastOutputSamples[c] !== 0) {
        anyNonZero = true;
        break;
      }
    }
    for (let c = 0; c < outputs.length; c += 1) {
      outputs[c]!.fill(0, 0, count);
    }
    if (anyNonZero) {
      this.armAntiClickFade();
      this.applyAntiClickFade(outputs, count);
    }
    this.recordLastOutputSamples(outputs, count);
  }

  private writeSilenceInternal(padFrames: number): void {
    const framesToPad = Math.min(padFrames, this.capacityFrames);
    if (this.availableFrames + framesToPad > this.capacityFrames) {
      const overflow = this.availableFrames + framesToPad - this.capacityFrames;
      this.readPos = (this.readPos + overflow) % this.capacityFrames;
      this.availableFrames -= overflow;
      this.framesConsumedSinceAnchor += overflow;
    }
    const firstPart = Math.min(framesToPad, this.capacityFrames - this.writePos);
    const secondPart = framesToPad - firstPart;
    for (let c = 0; c < this.channels; c += 1) {
      const dst = this.buffers[c]!;
      dst.fill(0, this.writePos, this.writePos + firstPart);
      if (secondPart > 0) {
        dst.fill(0, 0, secondPart);
      }
    }
    this.writePos = (this.writePos + framesToPad) % this.capacityFrames;
    this.availableFrames += framesToPad;
  }

  private applyAntiClickFade(outputs: readonly Float32Array[], count: number): void {
    if (this.fadeRemaining <= 0) return;
    const rampLen = PCM_ANTI_CLICK_FADE_FRAMES;
    const applyLen = Math.min(count, this.fadeRemaining);
    const startIdx = rampLen - this.fadeRemaining;
    for (let c = 0; c < outputs.length; c += 1) {
      const out = outputs[c]!;
      const prev = c < this.fadeStartSamples.length ? this.fadeStartSamples[c]! : 0;
      for (let i = 0; i < applyLen; i += 1) {
        const gain = (startIdx + i) / rampLen;
        out[i] = prev * (1 - gain) + out[i]! * gain;
      }
    }
    this.fadeRemaining -= applyLen;
  }

  private recordLastOutputSamples(outputs: readonly Float32Array[], count: number): void {
    const lastIdx = count - 1;
    for (let c = 0; c < this.channels; c += 1) {
      const out = outputs[c];
      this.lastOutputSamples[c] = out ? out[lastIdx]! : 0;
    }
  }
}

// Minimal ambient declarations for AudioWorkletGlobalScope so this file typechecks
// cleanly under standard DOM + ES2022 TypeScript libs without adding dependencies.
interface AudioWorkletProcessorBase {
  readonly port: MessagePort;
  process(
    inputs: Float32Array[][],
    outputs: Float32Array[][],
    parameters: Record<string, Float32Array>,
  ): boolean;
}

interface AudioWorkletProcessorCtor {
  new (options?: {
    processorOptions?: {
      channels?: number;
      sampleRate?: number;
      capacityFrames?: number;
    };
  }): AudioWorkletProcessorBase;
}

declare const AudioWorkletProcessor: AudioWorkletProcessorCtor | undefined;
declare const registerProcessor:
  | ((name: string, processorCtor: AudioWorkletProcessorCtor) => void)
  | undefined;
declare const sampleRate: number | undefined;

if (typeof AudioWorkletProcessor === 'function' && typeof registerProcessor === 'function') {
  class GobyPcmRingWorkletProcessor extends AudioWorkletProcessor {
    private readonly ring: PcmRingBuffer;
    private readonly workletSampleRate: number;
    private playing = false;
    private playbackRate = 1.0;
    private videoTimeSec = 0;
    private hasVideoClock = false;

    constructor(options?: {
      processorOptions?: {
        channels?: number;
        sampleRate?: number;
        capacityFrames?: number;
      };
    }) {
      super(options);
      const opts = options?.processorOptions;
      const sr =
        opts?.sampleRate && opts.sampleRate > 0
          ? opts.sampleRate
          : typeof sampleRate === 'number' && sampleRate > 0
            ? sampleRate
            : 48_000;
      const ch = opts?.channels && opts.channels > 0 ? opts.channels : 2;
      this.workletSampleRate = sr;
      this.ring = new PcmRingBuffer(ch, opts?.capacityFrames, sr);

      this.port.onmessage = (ev: MessageEvent<PcmWorkletCommand>) => {
        const msg = ev.data;
        if (!msg || typeof msg !== 'object') return;
        switch (msg.kind) {
          case 'push': {
            this.ring.push(msg.channels, msg.ptsSec, msg.sampleRate);
            return;
          }
          case 'flush': {
            this.ring.flush(msg.targetTimeSec);
            this.videoTimeSec = Math.max(0, msg.targetTimeSec);
            this.hasVideoClock = true;
            return;
          }
          case 'sync': {
            const wasPlaying = this.playing;
            this.playing = Boolean(msg.playing);
            this.playbackRate =
              Number.isFinite(msg.playbackRate) && msg.playbackRate > 0
                ? msg.playbackRate
                : 1.0;
            if (Number.isFinite(msg.videoTimeSec)) {
              this.videoTimeSec = Math.max(0, msg.videoTimeSec);
              this.hasVideoClock = true;
            }
            if (!wasPlaying && this.playing) {
              this.ring.armAntiClickFade();
            }
            return;
          }
        }
      };
    }

    override process(_inputs: Float32Array[][], outputs: Float32Array[][]): boolean {
      const out = outputs[0];
      if (!out || out.length === 0) {
        return true;
      }
      const frameCount = out[0]?.length ?? 128;
      if (!this.playing) {
        this.ring.pullSilence(out, frameCount);
        return true;
      }

      if (this.hasVideoClock) {
        this.ring.syncToTime(this.videoTimeSec, PCM_DRIFT_SNAP_THRESHOLD_SEC);
      }

      this.ring.pullWithRate(out, this.playbackRate, frameCount);

      if (this.hasVideoClock) {
        this.videoTimeSec += (frameCount / this.workletSampleRate) * this.playbackRate;
      }
      return true;
    }
  }

  registerProcessor(PCM_WORKLET_PROCESSOR_NAME, GobyPcmRingWorkletProcessor);
}
