// Pure-TypeScript planar multi-channel PCM circular buffer and AudioWorkletProcessor
// (`goby-pcm-ring-processor`) for direct Float32Array WASM audio playback.
//
// Loaded via Vite's same-origin `'self'` module bundle (`?worker&url`) rather than
// a `blob:` URL so it complies strictly with Goby's `script-src 'self' 'wasm-unsafe-eval'`
// Content-Security-Policy (AudioWorklet.addModule enforces `script-src`, not `worker-src`).

export const PCM_WORKLET_PROCESSOR_NAME = 'goby-pcm-ring-processor';
export const PCM_RING_DEFAULT_CAPACITY_SEC = 18;
export const PCM_DRIFT_SNAP_THRESHOLD_SEC = 0.04;
export const PCM_ANTI_CLICK_FADE_FRAMES = 64;
const PTS_CONTIGUOUS_TOLERANCE_SEC = 0.002;
const PTS_MAX_PAD_OR_TRIM_SEC = 0.5;
const MAX_LEAD_SILENCE_SEC = 2.0;
const WSOLA_WINDOW_SEC = 0.02; // ~20ms Hann window (960 samples @ 48 kHz)
const WSOLA_SEARCH_SEC = 0.005; // ~5ms similarity search half-window (240 samples @ 48 kHz)
const WSOLA_RATE_TOLERANCE = 0.005;

function cubicHermite4(y0: number, y1: number, y2: number, y3: number, t: number): number {
  const c0 = y1;
  const c1 = 0.5 * (y2 - y0);
  const c2 = y0 - 2.5 * y1 + 2.0 * y2 - 0.5 * y3;
  const c3 = 0.5 * (y3 - y0) + 1.5 * (y1 - y2);
  return ((c3 * t + c2) * t + c1) * t + c0;
}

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
    }
  | {
      readonly kind: 'dispose';
    };

export interface PcmSyncOutcome {
  readonly snapped: boolean;
  readonly driftSec: number;
}

/**
 * Lock-free-style planar multi-channel circular buffer storing contiguous
 * `Float32Array` planes with exact frame-indexed PTS tracking, >40 ms A/V drift
 * snapping (skip or zero-pad), overflow clamping, 64-sample anti-click crossfading,
 * arbitrary sample-rate cubic Hermite resampling, and zero-allocation WSOLA
 * pitch-preserving time-stretching for non-1.0x playback rates.
 */
export class PcmRingBuffer {
  private channels: number;
  private sampleRate: number;
  private outputSampleRate: number;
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

  // Sample-rate resampling state (when input sampleRate != outputSampleRate).
  private srPhase = 0;
  private srPrevSamples: Float32Array;

  // Pre-allocated WSOLA time-stretching state (zero allocations in process() loop).
  private wsolaHalfW = 0;
  private wsolaWindowLen = 0;
  private wsolaDeltaMax = 0;
  private wsolaHann: Float32Array = new Float32Array(0);
  private wsolaReady: Float32Array[] = [];
  private wsolaOverlap: Float32Array[] = [];
  private wsolaRef: Float32Array = new Float32Array(0);
  private wsolaInitialized = false;
  private wsolaReadyPos = 0;
  private wsolaReadyLen = 0;
  private wsolaAnalysisPos = 0;
  private wsolaLastRate = 1.0;
  private wsolaSrPhase = 0;

  constructor(
    channels = 2,
    capacityFrames?: number,
    sampleRate = 48_000,
    outputSampleRate?: number,
  ) {
    this.channels = Math.max(1, Math.min(8, Math.floor(channels)));
    this.sampleRate =
      sampleRate > 0 && Number.isFinite(sampleRate) ? Math.floor(sampleRate) : 48_000;
    this.outputSampleRate =
      outputSampleRate !== undefined && outputSampleRate > 0 && Number.isFinite(outputSampleRate)
        ? Math.floor(outputSampleRate)
        : this.sampleRate;
    const defaultCap = Math.max(128, Math.round(this.sampleRate * PCM_RING_DEFAULT_CAPACITY_SEC));
    this.capacityFrames =
      capacityFrames !== undefined && capacityFrames > 0
        ? Math.floor(capacityFrames)
        : defaultCap;
    this.buffers = Array.from({ length: this.channels }, () => new Float32Array(this.capacityFrames));
    this.fadeStartSamples = new Float32Array(this.channels);
    this.lastOutputSamples = new Float32Array(this.channels);
    this.srPrevSamples = new Float32Array(this.channels);
    this.configureWsolaForSampleRate(this.sampleRate);
  }

  getChannels(): number {
    return this.channels;
  }

  getSampleRate(): number {
    return this.sampleRate;
  }

  getOutputSampleRate(): number {
    return this.outputSampleRate;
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
    return (
      this.hasTimeline &&
      (this.availableFrames > 0 ||
        this.leadSilenceFrames > 0 ||
        this.wsolaReadyPos < this.wsolaReadyLen)
    );
  }

  /**
   * Exact PTS (in seconds) of the next frame that `pull()` / `pullWithRate()` will output.
   */
  getReadPtsSec(): number {
    if (!this.hasTimeline) {
      return this.anchorPtsSec;
    }
    if (this.wsolaInitialized) {
      const remainingReady = Math.max(
        0,
        this.wsolaReadyLen - (this.wsolaReadyPos + this.wsolaSrPhase),
      );
      const effectiveConsumed =
        this.framesConsumedSinceAnchor +
        this.wsolaAnalysisPos -
        remainingReady * this.wsolaLastRate;
      return this.anchorPtsSec + (effectiveConsumed - this.leadSilenceFrames) / this.sampleRate;
    }
    return (
      this.anchorPtsSec +
      (this.framesConsumedSinceAnchor + this.srPhase - this.leadSilenceFrames) / this.sampleRate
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
    this.srPhase = 0;
    this.srPrevSamples.fill(0);
    this.resetWsolaState();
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
      const prevSr = this.sampleRate;
      const nextSr = Math.floor(sampleRate);
      const hadBufferedFrames =
        this.hasTimeline &&
        (this.availableFrames > 0 || this.wsolaReadyPos < this.wsolaReadyLen);
      const prevReadPts = this.hasTimeline ? this.getReadPtsSec() : this.anchorPtsSec;
      const nextCapacity = Math.max(128, Math.round((this.capacityFrames / prevSr) * nextSr));

      // Discard old-rate samples cleanly so they are never played at the new rate's pitch
      // or mixed into expectedWritePts calculations.
      this.readPos = 0;
      this.writePos = 0;
      this.availableFrames = 0;
      this.leadSilenceFrames = 0;
      this.anchorPtsSec = prevReadPts;
      this.framesConsumedSinceAnchor = 0;
      this.hasTimeline = false;
      this.srPhase = 0;
      this.srPrevSamples.fill(0);
      this.resetWsolaState();
      if (hadBufferedFrames) {
        this.armAntiClickFade();
      }

      this.sampleRate = nextSr;
      if (nextCapacity !== this.capacityFrames) {
        this.capacityFrames = nextCapacity;
        this.buffers = Array.from(
          { length: this.channels },
          () => new Float32Array(this.capacityFrames),
        );
      } else {
        for (let c = 0; c < this.channels; c += 1) {
          this.buffers[c]!.fill(0);
        }
      }
      this.configureWsolaForSampleRate(nextSr);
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
        this.srPhase = 0;
        this.srPrevSamples.fill(0);
        this.resetWsolaState();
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
      this.srPhase = 0;
      this.resetWsolaState();
      this.armAntiClickFade();
    } else if (this.availableFrames + framesToWrite > this.capacityFrames) {
      // Evict oldest unread frames to make room without losing PTS accuracy.
      const overflow = this.availableFrames + framesToWrite - this.capacityFrames;
      this.readPos = (this.readPos + overflow) % this.capacityFrames;
      this.availableFrames -= overflow;
      this.framesConsumedSinceAnchor += overflow;
      this.srPhase = 0;
      this.resetWsolaState();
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
    if (
      this.availableFrames === 0 &&
      this.leadSilenceFrames === 0 &&
      this.wsolaReadyPos >= this.wsolaReadyLen
    ) {
      return { snapped: false, driftSec: 0 };
    }

    const ringPts = this.getReadPtsSec();
    const driftSec = videoTimeSec - ringPts;
    if (Math.abs(driftSec) <= driftThresholdSec) {
      return { snapped: false, driftSec };
    }

    if (this.wsolaInitialized) {
      this.commitWsolaPositionAndReset();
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
        this.advanceRingInternal(actualSkip);
      }
      this.srPhase = 0;
      this.armAntiClickFade();
      return { snapped: true, driftSec };
    }

    // Audio is ahead of video: delay playback by inserting lead silence frames.
    const maxLeadFrames = Math.round(MAX_LEAD_SILENCE_SEC * this.sampleRate);
    const neededLead = Math.round(-driftSec * this.sampleRate);
    this.leadSilenceFrames = Math.min(maxLeadFrames, this.leadSilenceFrames + neededLead);
    this.srPhase = 0;
    this.armAntiClickFade();
    return { snapped: true, driftSec };
  }

  /**
   * Pulls `frameCount` planar frames (typically one 128-sample Web Audio render
   * quantum) into `outputs` at unity playbackRate, applying sample-rate resampling
   * whenever `sampleRate !== outputSampleRate`, lead silence, underrun zero-padding,
   * and any active 64-sample anti-click crossfade. Returns the number of input PCM
   * frames consumed from the ring (excluding silence padding).
   */
  pull(outputs: readonly Float32Array[], frameCount?: number): number {
    if (outputs.length === 0) return 0;
    const count = frameCount ?? outputs[0]?.length ?? 128;
    if (count <= 0) return 0;

    if (this.wsolaInitialized) {
      this.commitWsolaPositionAndReset();
      this.armAntiClickFade();
    }

    const srRatio = this.sampleRate / this.outputSampleRate;
    if (Math.abs(srRatio - 1.0) > 1e-4) {
      return this.pullResampled(outputs, srRatio, count);
    }

    this.srPhase = 0;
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

      const lastSrcIdx = (this.readPos + toRead - 1) % this.capacityFrames;
      for (let c = 0; c < this.channels; c += 1) {
        this.srPrevSamples[c] = this.buffers[c]![lastSrcIdx]!;
      }

      this.advanceRingInternal(toRead);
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
   * Pulls `frameCount` frames at the requested `playbackRate`.
   * - Unity rate (`|playbackRate - 1.0| <= 0.005`): delegates to `pull()` (zero-overhead
   *   1:1 copy when `sampleRate === outputSampleRate`, or cubic Hermite resampling when
   *   input/output sample rates differ).
   * - Non-unity rate (`|playbackRate - 1.0| > 0.005`): uses pitch-preserving WSOLA
   *   (Waveform Similarity Overlap-Add) time-stretching, composed cleanly with
   *   sample-rate conversion when `sampleRate !== outputSampleRate`.
   */
  pullWithRate(
    outputs: readonly Float32Array[],
    playbackRate: number,
    frameCount?: number,
  ): number {
    if (!Number.isFinite(playbackRate) || Math.abs(playbackRate - 1.0) <= WSOLA_RATE_TOLERANCE) {
      return this.pull(outputs, frameCount);
    }
    if (outputs.length === 0) return 0;
    const count = frameCount ?? outputs[0]?.length ?? 128;
    if (count <= 0) return 0;

    const rate = Math.max(0.25, Math.min(4.0, playbackRate));
    const srRatio = this.sampleRate / this.outputSampleRate;
    return this.pullWsola(outputs, rate, srRatio, count);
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

  private configureWsolaForSampleRate(sr: number): void {
    const halfW = Math.max(16, Math.round((sr * WSOLA_WINDOW_SEC) / 2));
    const windowLen = halfW * 2;
    const deltaMax = Math.max(8, Math.round(sr * WSOLA_SEARCH_SEC));
    if (halfW === this.wsolaHalfW && this.wsolaReady.length === this.channels) {
      this.wsolaDeltaMax = deltaMax;
      return;
    }
    this.wsolaHalfW = halfW;
    this.wsolaWindowLen = windowLen;
    this.wsolaDeltaMax = deltaMax;
    this.wsolaHann = new Float32Array(windowLen);
    for (let i = 0; i < windowLen; i += 1) {
      this.wsolaHann[i] = 0.5 * (1.0 - Math.cos((2.0 * Math.PI * i) / windowLen));
    }
    this.wsolaReady = Array.from({ length: this.channels }, () => new Float32Array(halfW));
    this.wsolaOverlap = Array.from({ length: this.channels }, () => new Float32Array(halfW));
    this.wsolaRef = new Float32Array(halfW);
    this.resetWsolaState();
  }

  private resetWsolaState(): void {
    this.wsolaInitialized = false;
    this.wsolaReadyPos = 0;
    this.wsolaReadyLen = 0;
    this.wsolaAnalysisPos = 0;
    this.wsolaLastRate = 1.0;
    this.wsolaSrPhase = 0;
  }

  private commitWsolaPositionAndReset(): void {
    if (!this.wsolaInitialized) return;
    const remainingReady = Math.max(
      0,
      this.wsolaReadyLen - (this.wsolaReadyPos + this.wsolaSrPhase),
    );
    const offset = Math.round(this.wsolaAnalysisPos - remainingReady * this.wsolaLastRate);
    if (offset > 0 && this.availableFrames > 0) {
      const step = Math.min(offset, this.availableFrames);
      const lastIdx = (this.readPos + step - 1) % this.capacityFrames;
      for (let c = 0; c < this.channels; c += 1) {
        this.srPrevSamples[c] = this.buffers[c]![lastIdx]!;
      }
      this.advanceRingInternal(step);
    }
    this.resetWsolaState();
  }

  private advanceRingInternal(frames: number): void {
    if (frames <= 0) return;
    const step = Math.min(frames, this.availableFrames);
    this.readPos = (this.readPos + step) % this.capacityFrames;
    this.availableFrames -= step;
    this.framesConsumedSinceAnchor += step;
  }

  private readRingMono(offsetFromReadPos: number): number {
    const idx = (this.readPos + offsetFromReadPos) % this.capacityFrames;
    if (this.channels === 1) {
      return this.buffers[0]![idx]!;
    }
    if (this.channels === 2) {
      return 0.5 * (this.buffers[0]![idx]! + this.buffers[1]![idx]!);
    }
    let sum = 0;
    for (let c = 0; c < this.channels; c += 1) {
      sum += this.buffers[c]![idx]!;
    }
    return sum / this.channels;
  }

  private pullResampled(
    outputs: readonly Float32Array[],
    srRatio: number,
    count: number,
  ): number {
    let outOffset = 0;
    if (this.leadSilenceFrames > 0) {
      const leadOutFrames = Math.min(count, Math.ceil(this.leadSilenceFrames / srRatio));
      for (let c = 0; c < outputs.length; c += 1) {
        outputs[c]!.fill(0, 0, leadOutFrames);
      }
      const consumedLead = Math.min(this.leadSilenceFrames, Math.round(leadOutFrames * srRatio));
      this.leadSilenceFrames -= consumedLead;
      outOffset += leadOutFrames;
      if (this.leadSilenceFrames === 0 && outOffset < count) {
        this.fadeStartSamples.fill(0);
        this.fadeRemaining = PCM_ANTI_CLICK_FADE_FRAMES;
      }
    }

    let consumedInput = 0;
    const cap = this.capacityFrames;
    for (let i = outOffset; i < count; i += 1) {
      const intIdx = Math.floor(this.srPhase);
      if (intIdx >= this.availableFrames) {
        for (let c = 0; c < outputs.length; c += 1) {
          outputs[c]!.fill(0, i, count);
        }
        break;
      }
      const frac = this.srPhase - intIdx;
      const idx1 = (this.readPos + intIdx) % cap;
      const idx0 = intIdx > 0 ? (this.readPos + intIdx - 1) % cap : -1;
      const idx2 = intIdx + 1 < this.availableFrames ? (this.readPos + intIdx + 1) % cap : idx1;
      const idx3 = intIdx + 2 < this.availableFrames ? (this.readPos + intIdx + 2) % cap : idx2;

      for (let c = 0; c < outputs.length; c += 1) {
        const srcCh = c < this.channels ? c : this.channels === 1 ? 0 : -1;
        if (srcCh >= 0) {
          const src = this.buffers[srcCh]!;
          const y0 = idx0 >= 0 ? src[idx0]! : this.srPrevSamples[srcCh]!;
          const y1 = src[idx1]!;
          const y2 = src[idx2]!;
          const y3 = src[idx3]!;
          outputs[c]![i] = cubicHermite4(y0, y1, y2, y3, frac);
        } else {
          outputs[c]![i] = 0;
        }
      }

      this.srPhase += srRatio;
      const advance = Math.floor(this.srPhase);
      if (advance > 0) {
        const step = Math.min(advance, this.availableFrames);
        const prevIdx = (this.readPos + step - 1) % cap;
        for (let c = 0; c < this.channels; c += 1) {
          this.srPrevSamples[c] = this.buffers[c]![prevIdx]!;
        }
        this.advanceRingInternal(step);
        consumedInput += step;
        this.srPhase -= step;
      }
    }

    this.applyAntiClickFade(outputs, count);
    this.recordLastOutputSamples(outputs, count);
    return consumedInput;
  }

  private synthesizeWsolaGrain(rate: number): boolean {
    const Hs = this.wsolaHalfW;
    const W = this.wsolaWindowLen;
    const deltaMax = this.wsolaDeltaMax;
    const cap = this.capacityFrames;
    const hann = this.wsolaHann;

    if (!this.wsolaInitialized) {
      if (this.availableFrames < W) {
        return false;
      }
      for (let c = 0; c < this.channels; c += 1) {
        const src = this.buffers[c]!;
        const ready = this.wsolaReady[c]!;
        const overlap = this.wsolaOverlap[c]!;
        for (let j = 0; j < Hs; j += 1) {
          ready[j] = src[(this.readPos + j) % cap]!;
          overlap[j] = src[(this.readPos + Hs + j) % cap]! * hann[Hs + j]!;
        }
      }
      for (let j = 0; j < Hs; j += 1) {
        this.wsolaRef[j] = this.readRingMono(Hs + j);
      }
      this.wsolaInitialized = true;
      this.wsolaReadyPos = 0;
      this.wsolaReadyLen = Hs;
      this.wsolaSrPhase = 0;
      this.wsolaLastRate = rate;
      this.wsolaAnalysisPos = rate * Hs;

      const consume = Math.max(
        0,
        Math.min(this.availableFrames, Math.floor(this.wsolaAnalysisPos) - deltaMax),
      );
      if (consume > 0) {
        this.advanceRingInternal(consume);
        this.wsolaAnalysisPos -= consume;
      }
      return true;
    }

    const nominal = Math.round(this.wsolaAnalysisPos);
    if (nominal + W > this.availableFrames) {
      return false;
    }
    const searchMin = Math.max(0, nominal - deltaMax);
    const searchMax = Math.min(nominal + deltaMax, this.availableFrames - W);

    // Compute reference energy to skip search on pure silence.
    const ref = this.wsolaRef;
    let refEnergy = 0;
    for (let j = 0; j < Hs; j += 2) {
      const rv = ref[j]!;
      refEnergy += rv * rv;
    }

    let bestStart = Math.max(searchMin, Math.min(searchMax, nominal));
    if (refEnergy >= 1e-10 && searchMax > searchMin) {
      let bestScore = -Infinity;
      let bestCoarse = bestStart;

      // Coarse normalized cross-correlation search (stride 4 on lag, stride 2 on samples).
      const coarseStep = 4;
      for (let s = searchMin; s <= searchMax; s += coarseStep) {
        let dot = 0;
        let candEnergy = 0;
        for (let j = 0; j < Hs; j += 2) {
          const cv = this.readRingMono(s + j);
          dot += ref[j]! * cv;
          candEnergy += cv * cv;
        }
        const score = dot / Math.sqrt(candEnergy + 1e-12);
        if (score > bestScore) {
          bestScore = score;
          bestCoarse = s;
        }
      }

      // Fine sample-accurate refinement around best coarse lag.
      const fineMin = Math.max(searchMin, bestCoarse - coarseStep);
      const fineMax = Math.min(searchMax, bestCoarse + coarseStep);
      bestScore = -Infinity;
      for (let s = fineMin; s <= fineMax; s += 1) {
        let dot = 0;
        let candEnergy = 0;
        for (let j = 0; j < Hs; j += 2) {
          const cv = this.readRingMono(s + j);
          dot += ref[j]! * cv;
          candEnergy += cv * cv;
        }
        const score = dot / Math.sqrt(candEnergy + 1e-12);
        if (score > bestScore) {
          bestScore = score;
          bestStart = s;
        }
      }
    }

    // Overlap-add chosen grain with previous falling Hann tail.
    for (let c = 0; c < this.channels; c += 1) {
      const src = this.buffers[c]!;
      const ready = this.wsolaReady[c]!;
      const overlap = this.wsolaOverlap[c]!;
      for (let j = 0; j < Hs; j += 1) {
        const sFirst = src[(this.readPos + bestStart + j) % cap]!;
        const sSecond = src[(this.readPos + bestStart + Hs + j) % cap]!;
        ready[j] = overlap[j]! + sFirst * hann[j]!;
        overlap[j] = sSecond * hann[Hs + j]!;
      }
    }
    for (let j = 0; j < Hs; j += 1) {
      this.wsolaRef[j] = this.readRingMono(bestStart + Hs + j);
    }

    this.wsolaReadyPos = 0;
    this.wsolaReadyLen = Hs;
    this.wsolaLastRate = rate;
    this.wsolaAnalysisPos += rate * Hs;

    const consume = Math.max(
      0,
      Math.min(this.availableFrames, Math.floor(this.wsolaAnalysisPos) - deltaMax),
    );
    if (consume > 0) {
      this.advanceRingInternal(consume);
      this.wsolaAnalysisPos -= consume;
    }
    return true;
  }

  private pullWsola(
    outputs: readonly Float32Array[],
    rate: number,
    srRatio: number,
    count: number,
  ): number {
    let outOffset = 0;
    const effectiveRate = rate * srRatio;
    if (this.leadSilenceFrames > 0) {
      const leadOutFrames = Math.min(count, Math.ceil(this.leadSilenceFrames / effectiveRate));
      for (let c = 0; c < outputs.length; c += 1) {
        outputs[c]!.fill(0, 0, leadOutFrames);
      }
      const consumedLead = Math.min(
        this.leadSilenceFrames,
        Math.round(leadOutFrames * effectiveRate),
      );
      this.leadSilenceFrames -= consumedLead;
      outOffset += leadOutFrames;
      if (this.leadSilenceFrames === 0 && outOffset < count) {
        this.fadeStartSamples.fill(0);
        this.fadeRemaining = PCM_ANTI_CLICK_FADE_FRAMES;
      }
    }

    const consumedBefore = this.framesConsumedSinceAnchor;

    if (Math.abs(srRatio - 1.0) <= 1e-4) {
      // Fast path: input sample rate matches worklet rate, copy WSOLA grains 1:1.
      this.wsolaSrPhase = 0;
      while (outOffset < count) {
        if (this.wsolaReadyPos >= this.wsolaReadyLen) {
          if (!this.synthesizeWsolaGrain(rate)) {
            for (let c = 0; c < outputs.length; c += 1) {
              outputs[c]!.fill(0, outOffset, count);
            }
            break;
          }
        }
        const take = Math.min(count - outOffset, this.wsolaReadyLen - this.wsolaReadyPos);
        for (let c = 0; c < outputs.length; c += 1) {
          const out = outputs[c]!;
          const src =
            this.wsolaReady[c] ?? (this.channels === 1 ? this.wsolaReady[0] : undefined);
          if (src) {
            out.set(src.subarray(this.wsolaReadyPos, this.wsolaReadyPos + take), outOffset);
          } else {
            out.fill(0, outOffset, outOffset + take);
          }
        }
        this.wsolaReadyPos += take;
        outOffset += take;
      }
    } else {
      // Combined WSOLA time-stretching + sample-rate conversion (e.g. 44.1 kHz @ 1.5x on 48 kHz).
      for (let i = outOffset; i < count; i += 1) {
        while (this.wsolaReadyPos >= this.wsolaReadyLen) {
          const overflow = this.wsolaReadyLen > 0 ? this.wsolaReadyPos - this.wsolaReadyLen : 0;
          if (!this.synthesizeWsolaGrain(rate)) {
            for (let c = 0; c < outputs.length; c += 1) {
              outputs[c]!.fill(0, i, count);
            }
            i = count;
            break;
          }
          this.wsolaReadyPos = Math.min(overflow, this.wsolaReadyLen);
        }
        if (i >= count) break;

        const idx = this.wsolaReadyPos;
        const frac = this.wsolaSrPhase;
        for (let c = 0; c < outputs.length; c += 1) {
          const srcCh = c < this.channels ? c : this.channels === 1 ? 0 : -1;
          if (srcCh >= 0) {
            const ready = this.wsolaReady[srcCh]!;
            const s0 = ready[idx]!;
            // hann[0] === 0 so next grain's ready[0] is guaranteed to equal overlap[0].
            const s1 =
              idx + 1 < this.wsolaReadyLen
                ? ready[idx + 1]!
                : this.wsolaOverlap[srcCh]![0]!;
            outputs[c]![i] = s0 + (s1 - s0) * frac;
          } else {
            outputs[c]![i] = 0;
          }
        }

        this.wsolaSrPhase += srRatio;
        const adv = Math.floor(this.wsolaSrPhase);
        if (adv > 0) {
          this.wsolaReadyPos += adv;
          this.wsolaSrPhase -= adv;
        }
      }
    }

    this.applyAntiClickFade(outputs, count);
    this.recordLastOutputSamples(outputs, count);
    return this.framesConsumedSinceAnchor - consumedBefore;
  }

  private writeSilenceInternal(padFrames: number): void {
    const framesToPad = Math.min(padFrames, this.capacityFrames);
    if (this.availableFrames + framesToPad > this.capacityFrames) {
      const overflow = this.availableFrames + framesToPad - this.capacityFrames;
      this.readPos = (this.readPos + overflow) % this.capacityFrames;
      this.availableFrames -= overflow;
      this.framesConsumedSinceAnchor += overflow;
      this.srPhase = 0;
      this.resetWsolaState();
      this.armAntiClickFade();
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

export function createPcmWorkletProcessorCtor(
  Base: AudioWorkletProcessorCtor,
): AudioWorkletProcessorCtor {
  return class GobyPcmRingWorkletProcessor extends Base {
    private readonly ring: PcmRingBuffer;
    private readonly workletSampleRate: number;
    private playing = false;
    private disposed = false;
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
      this.ring = new PcmRingBuffer(ch, opts?.capacityFrames, sr, sr);

      this.port.onmessage = (ev: MessageEvent<PcmWorkletCommand>) => {
        const msg = ev.data;
        if (!msg || typeof msg !== 'object') return;
        if (this.disposed) return;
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
          case 'dispose': {
            this.disposed = true;
            this.playing = false;
            this.ring.flush(0);
            this.port.onmessage = null;
            return;
          }
        }
      };
    }

    override process(_inputs: Float32Array[][], outputs: Float32Array[][]): boolean {
      if (this.disposed) {
        const out = outputs[0];
        if (out) {
          for (let c = 0; c < out.length; c += 1) {
            out[c]?.fill(0);
          }
        }
        return false;
      }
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
  };
}

if (typeof AudioWorkletProcessor === 'function' && typeof registerProcessor === 'function') {
  registerProcessor(
    PCM_WORKLET_PROCESSOR_NAME,
    createPcmWorkletProcessorCtor(AudioWorkletProcessor),
  );
}
