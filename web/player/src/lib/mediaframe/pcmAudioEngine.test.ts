import assert from 'node:assert/strict';
import test from 'node:test';
import type { NativeStreamManifestDTO } from '@goby/shared/nativeSdk';
import {
  PCM_ANTI_CLICK_FADE_FRAMES,
  PCM_DRIFT_SNAP_THRESHOLD_SEC,
  PCM_RING_DEFAULT_CAPACITY_SEC,
  PCM_WORKLET_PROCESSOR_NAME,
  PcmRingBuffer,
  createPcmWorkletProcessorCtor,
  type PcmWorkletCommand,
} from './audioWorkletProcessor.ts';
import {
  PCM_RAF_SYNC_INTERVAL_MS,
  PcmAudioEngine,
  type PcmAudioContextLike,
  type PcmAudioSegment,
  type PcmGainNodeLike,
  type PcmWorkletNodeLike,
} from './pcmAudioEngine.ts';
import {
  BYPASS_AUDIO_PRESET,
  NIGHT_AUDIO_PRESET,
  type BiquadFilterNodeLike,
  type DynamicsCompressorNodeLike,
} from '../audioEnhancer.ts';
import { mapAudioCodecToGbraId, WasmAudioWorkerClient } from './wasmAudioClient.ts';
import { NativeMediaFramePlayer, type DetectedMseEngine } from './msePlayer.ts';

function approx(actual: number, expected: number, eps = 1e-5, msg?: string): void {
  assert.ok(
    Math.abs(actual - expected) <= eps,
    msg ?? `expected ${actual} ≈ ${expected} (±${eps})`,
  );
}

async function waitFor(predicate: () => boolean, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 5));
  }
  assert.fail(`waitFor timed out after ${timeoutMs}ms`);
}

// ---------------------------------------------------------------------------
// 1. PcmRingBuffer unit tests
// ---------------------------------------------------------------------------

test('PcmRingBuffer handles planar multi-channel push/pull across circular wraparound', () => {
  const ring = new PcmRingBuffer(6, 256, 48_000);
  const makePlanar = (frames: number, offset: number): Float32Array[] =>
    Array.from({ length: 6 }, (_, ch) => {
      const arr = new Float32Array(frames);
      for (let i = 0; i < frames; i += 1) {
        arr[i] = ch * 1000 + offset + i;
      }
      return arr;
    });

  // Push 200 frames, pull 128 -> readPos=128, writePos=200, available=72.
  assert.equal(ring.push(makePlanar(200, 0), 1.0, 48_000), 200);
  assert.equal(ring.getAvailableFrames(), 200);
  approx(ring.getReadPtsSec(), 1.0);
  approx(ring.getWritePtsSec(), 1.0 + 200 / 48_000);

  const out1 = Array.from({ length: 6 }, () => new Float32Array(128));
  assert.equal(ring.pull(out1, 128), 128);
  for (let ch = 0; ch < 6; ch += 1) {
    assert.equal(out1[ch]![0], ch * 1000);
    assert.equal(out1[ch]![127], ch * 1000 + 127);
  }
  assert.equal(ring.getAvailableFrames(), 72);

  // Push 160 more frames -> wraps writePos past 256 (56 at tail, 104 at head).
  assert.equal(ring.push(makePlanar(160, 200)), 160);
  assert.equal(ring.getAvailableFrames(), 232);

  // Pull 128 frames spanning wraparound boundary (readPos 128..255).
  const out2 = Array.from({ length: 6 }, () => new Float32Array(128));
  assert.equal(ring.pull(out2, 128), 128);
  for (let ch = 0; ch < 6; ch += 1) {
    assert.equal(out2[ch]![0], ch * 1000 + 128);
    assert.equal(out2[ch]![71], ch * 1000 + 199);
    assert.equal(out2[ch]![72], ch * 1000 + 200);
    assert.equal(out2[ch]![127], ch * 1000 + 255);
  }

  // Pull remaining 104 frames + 24 zero-padded underrun frames.
  const out3 = Array.from({ length: 6 }, () => new Float32Array(128));
  assert.equal(ring.pull(out3, 128), 104);
  for (let ch = 0; ch < 6; ch += 1) {
    assert.equal(out3[ch]![0], ch * 1000 + 256);
    assert.equal(out3[ch]![103], ch * 1000 + 359);
    assert.equal(out3[ch]![104], 0);
    assert.equal(out3[ch]![127], 0);
  }
  assert.equal(ring.getAvailableFrames(), 0);
  approx(ring.getReadPtsSec(), 1.0 + 360 / 48_000);
});

test('PcmRingBuffer aligns PTS across contiguous segments, small gaps, small overlaps, and large jumps', () => {
  const sr = 1000; // 1 frame = 1ms for exact arithmetic
  const ring = new PcmRingBuffer(2, 2000, sr);

  const tone = (frames: number, val: number) => [
    new Float32Array(frames).fill(val),
    new Float32Array(frames).fill(-val),
  ];

  // Initial segment: [10.000s, 10.100s)
  ring.push(tone(100, 0.5), 10.0, sr);
  approx(ring.getReadPtsSec(), 10.0);
  approx(ring.getWritePtsSec(), 10.1);

  // Small 20ms forward gap -> segment starts at 10.120s: ring zero-pads 20 frames.
  ring.push(tone(50, 0.8), 10.12, sr);
  assert.equal(ring.getAvailableFrames(), 170);
  approx(ring.getWritePtsSec(), 10.17);

  // Small 10ms overlap -> segment starts at 10.160s: trims first 10 frames, writes 40.
  ring.push(tone(50, 0.25), 10.16, sr);
  assert.equal(ring.getAvailableFrames(), 210);
  approx(ring.getWritePtsSec(), 10.21);

  // Verify the 20ms gap contains zeros and post-gap contains 0.8 then 0.25.
  const out = [new Float32Array(210), new Float32Array(210)];
  assert.equal(ring.pull(out, 210), 210);
  approx(out[0]![99]!, 0.5);
  assert.equal(out[0]![100], 0);
  assert.equal(out[0]![119], 0);
  approx(out[0]![120]!, 0.8);
  approx(out[0]![169]!, 0.8);
  approx(out[0]![170]!, 0.25);

  // Large discontinuity (>0.5s): re-anchors cleanly and arms 64-sample fade.
  ring.push(tone(100, 0.9), 25.0, sr);
  approx(ring.getReadPtsSec(), 25.0);
  assert.equal(ring.getAvailableFrames(), 100);
  assert.equal(ring.getPendingFadeFrames(), PCM_ANTI_CLICK_FADE_FRAMES);
});

test('PcmRingBuffer snaps forward drift (>40ms) with 64-sample anti-click crossfade and ignores <=40ms drift', () => {
  const sr = 48_000;
  const ring = new PcmRingBuffer(2, sr * 2, sr);

  // Push 1 second of constant +0.4 followed by 1 second of constant -0.6.
  const seg1 = [new Float32Array(sr).fill(0.4), new Float32Array(sr).fill(0.4)];
  const seg2 = [new Float32Array(sr).fill(-0.6), new Float32Array(sr).fill(-0.6)];
  ring.push(seg1, 0, sr);
  ring.push(seg2, 1.0, sr);

  // Pull one quantum so lastOutputSamples = +0.4.
  const q0 = [new Float32Array(128), new Float32Array(128)];
  ring.pull(q0, 128);
  approx(q0[0]![127]!, 0.4);

  // Drift of +30ms (<= 40ms threshold) MUST NOT snap.
  const noSnap = ring.syncToTime(ring.getReadPtsSec() + 0.03, PCM_DRIFT_SNAP_THRESHOLD_SEC);
  assert.equal(noSnap.snapped, false);

  // Drift of +1.1s (> 40ms) MUST snap forward into seg2 (-0.6) and arm 64-sample crossfade!
  const snap = ring.syncToTime(1.1, PCM_DRIFT_SNAP_THRESHOLD_SEC);
  assert.equal(snap.snapped, true);
  approx(ring.getReadPtsSec(), 1.1, 1e-4);
  assert.equal(ring.getPendingFadeFrames(), PCM_ANTI_CLICK_FADE_FRAMES);

  const q1 = [new Float32Array(128), new Float32Array(128)];
  ring.pull(q1, 128);
  // Sample 0 starts at prior sample value (+0.4), sample 32 is exact midpoint (-0.1),
  // and sample 64+ is full target waveform (-0.6).
  approx(q1[0]![0]!, 0.4, 1e-4);
  approx(q1[0]![32]!, 0.4 * 0.5 + -0.6 * 0.5, 1e-4);
  approx(q1[0]![64]!, -0.6, 1e-4);
  approx(q1[0]![127]!, -0.6, 1e-4);
  assert.equal(ring.getPendingFadeFrames(), 0);
});

test('PcmRingBuffer snaps backward drift (>40ms ahead of video) via lead silence without dropping samples', () => {
  const sr = 1000;
  const ring = new PcmRingBuffer(2, 2000, sr);
  const seg = [new Float32Array(300).fill(0.75), new Float32Array(300).fill(-0.75)];
  ring.push(seg, 5.1, sr);

  // Video is at 5.0s while ring is at 5.1s -> audio is 100ms ahead (>40ms).
  const snap = ring.syncToTime(5.0, PCM_DRIFT_SNAP_THRESHOLD_SEC);
  assert.equal(snap.snapped, true);
  assert.equal(ring.getLeadSilenceFrames(), 100);
  approx(ring.getReadPtsSec(), 5.0);

  // Subsequent sync at 5.0s sees ~0ms drift and does not re-snap.
  const stable = ring.syncToTime(5.0, PCM_DRIFT_SNAP_THRESHOLD_SEC);
  assert.equal(stable.snapped, false);

  // Pull 100 frames -> pure lead silence, all 300 real frames preserved!
  const silenceOut = [new Float32Array(100), new Float32Array(100)];
  assert.equal(ring.pull(silenceOut, 100), 0);
  assert.equal(silenceOut[0]![0], 0);
  assert.equal(silenceOut[0]![99], 0);
  assert.equal(ring.getLeadSilenceFrames(), 0);
  assert.equal(ring.getAvailableFrames(), 300);
  approx(ring.getReadPtsSec(), 5.1);

  // Next pull outputs real audio starting at 5.1s!
  const audioOut = [new Float32Array(128), new Float32Array(128)];
  assert.equal(ring.pull(audioOut, 128), 128);
  approx(audioOut[0]![127]!, 0.75);
});

test('PcmRingBuffer instant flush() clears ring immediately and overflow clamping preserves tail PTS', () => {
  const sr = 1000;
  const ring = new PcmRingBuffer(2, 200, sr);

  // Push 150 frames at PTS 0.0, then 100 frames at PTS 0.15 -> overflows by 50 frames.
  const a = [new Float32Array(150).fill(1), new Float32Array(150).fill(1)];
  const b = [new Float32Array(100).fill(2), new Float32Array(100).fill(2)];
  ring.push(a, 0.0, sr);
  ring.push(b, 0.15, sr);
  assert.equal(ring.getAvailableFrames(), 200);
  approx(ring.getReadPtsSec(), 0.05);
  approx(ring.getWritePtsSec(), 0.25);

  // Single push larger than capacity (350 > 200) keeps only the final 200 frames.
  const hugeL = new Float32Array(350);
  const hugeR = new Float32Array(350);
  for (let i = 0; i < 350; i += 1) {
    hugeL[i] = i;
    hugeR[i] = -i;
  }
  ring.push([hugeL, hugeR], 0.25, sr);
  assert.equal(ring.getAvailableFrames(), 200);
  approx(ring.getReadPtsSec(), 0.4);
  approx(ring.getWritePtsSec(), 0.6);

  // Instant flush clears everything to target seek time and arms fade.
  ring.flush(42.5);
  assert.equal(ring.getAvailableFrames(), 0);
  assert.equal(ring.hasData(), false);
  approx(ring.getReadPtsSec(), 42.5);
  assert.equal(ring.getPendingFadeFrames(), PCM_ANTI_CLICK_FADE_FRAMES);
});

// ---------------------------------------------------------------------------
// 2. WasmAudioWorkerClient.decodePcm + directPcmSupported capability gating
// ---------------------------------------------------------------------------

test('WasmAudioWorkerClient detects directPcmSupported from prewarm, decodes planar PCM, and honors AbortSignal & fallback gating', async () => {
  const prevWorker = (globalThis as { Worker?: unknown }).Worker;
  const posted: Array<{
    readonly msg: Record<string, unknown>;
    readonly transfer?: Transferable[];
  }> = [];
  let activeWorker: { onmessage: ((ev: MessageEvent) => void) | null } | null = null;

  class MockAudioWorker {
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    constructor() {
      activeWorker = this;
    }
    postMessage(msg: Record<string, unknown>, transfer?: Transferable[]): void {
      posted.push({ msg, transfer });
    }
    terminate(): void {}
  }

  (globalThis as { Worker?: unknown }).Worker = MockAudioWorker;
  try {
    // Case A: WASM module reports directPcmSupported = true.
    const client = new WasmAudioWorkerClient('/assets/goby_audio.mjs', '/assets/goby_audio.wasm');
    assert.equal(client.directPcmSupported, false);
    assert.equal(client.isPrewarmSettled(), false);

    client.prewarm();
    const waitP = client.waitForPrewarm(500);
    const prewarmReq = posted.find((p) => p.msg.kind === 'prewarm')!;
    assert.ok(prewarmReq);

    activeWorker!.onmessage!({
      data: {
        id: prewarmReq.msg.id,
        ok: true,
        supportsStreaming: true,
        directPcmSupported: true,
      },
    } as MessageEvent);
    await waitP;
    assert.equal(client.isPrewarmSettled(), true);
    assert.equal(client.directPcmSupported, true);

    // Decode planar PCM segment.
    const ac = new AbortController();
    const pcmPromise = client.decodePcm(
      new Uint8Array([0x47, 0x42, 0x52, 0x41, 1, 4]),
      'truehd',
      6,
      48_000,
      ac.signal,
      { reset: true, transferInput: true },
    );
    const pcmReq = posted[posted.length - 1]!;
    assert.equal(pcmReq.msg.kind, 'decode-pcm');
    assert.equal(pcmReq.msg.codecId, 4);
    assert.equal(pcmReq.msg.maxChannels, 6);
    assert.equal(pcmReq.msg.targetSampleRate, 48_000);
    assert.equal(pcmReq.msg.reset, true);
    assert.equal(pcmReq.transfer?.length, 1);

    const chL = new Float32Array([0.1, 0.2, 0.3, 0.4]);
    const chR = new Float32Array([-0.1, -0.2, -0.3, -0.4]);
    activeWorker!.onmessage!({
      data: {
        id: pcmReq.msg.id,
        ok: true,
        directPcmSupported: true,
        pcm: {
          channels: [chL, chR],
          frames: 4,
          sampleRate: 48_000,
          firstPtsMs: 4000,
        },
      },
    } as MessageEvent);

    const pcmRes = await pcmPromise;
    assert.equal(pcmRes.frames, 4);
    assert.equal(pcmRes.sampleRate, 48_000);
    assert.equal(pcmRes.firstPtsMs, 4000);
    assert.equal(pcmRes.channels.length, 2);
    approx(pcmRes.channels[0]![2]!, 0.3);
    approx(pcmRes.channels[1]![3]!, -0.4);

    // Honor in-flight AbortSignal.
    const abortCtrl = new AbortController();
    const abortedPromise = client.decodePcm(
      new Uint8Array([1, 2, 3]),
      'ac-3',
      2,
      48_000,
      abortCtrl.signal,
    );
    abortCtrl.abort();
    await assert.rejects(
      abortedPromise,
      (err: unknown) => err instanceof Error && err.name === 'AbortError',
    );

    // Honor pre-aborted AbortSignal without posting to worker.
    const prevCount = posted.length;
    await assert.rejects(
      client.decodePcm(new Uint8Array([1, 2]), 'dts', 2, 48_000, abortCtrl.signal),
      (err: unknown) => err instanceof Error && err.name === 'AbortError',
    );
    assert.equal(posted.length, prevCount);
    client.destroy();

    // Case B: Older WASM build without _goby_audio_decode_gbra_pcm -> fallback gating.
    posted.length = 0;
    const legacyClient = new WasmAudioWorkerClient('/assets/old.mjs', '/assets/old.wasm');
    legacyClient.prewarm();
    const legacyWait = legacyClient.waitForPrewarm(500);
    const legacyPrewarm = posted[0]!;
    activeWorker!.onmessage!({
      data: {
        id: legacyPrewarm.msg.id,
        ok: true,
        supportsStreaming: true,
        directPcmSupported: false,
      },
    } as MessageEvent);
    await legacyWait;
    assert.equal(legacyClient.isPrewarmSettled(), true);
    assert.equal(legacyClient.directPcmSupported, false);
    legacyClient.destroy();

    // Verify codec string -> GBRA wire ID mapping.
    assert.equal(mapAudioCodecToGbraId('ac-3'), 1);
    assert.equal(mapAudioCodecToGbraId('ec-3'), 2);
    assert.equal(mapAudioCodecToGbraId('dtsh'), 3);
    assert.equal(mapAudioCodecToGbraId('truehd'), 4);
    assert.equal(mapAudioCodecToGbraId('mlp'), 5);
    assert.equal(mapAudioCodecToGbraId('fLaC'), 0);
  } finally {
    if (prevWorker === undefined) {
      delete (globalThis as { Worker?: unknown }).Worker;
    } else {
      (globalThis as { Worker?: unknown }).Worker = prevWorker;
    }
  }
});

// ---------------------------------------------------------------------------
// 3. PcmAudioEngine lifecycle + video sync + backpressure
// ---------------------------------------------------------------------------

class SimpleMockVideo {
  currentTime = 0;
  paused = true;
  ended = false;
  readyState = 4;
  volume = 0.8;
  muted = false;
  playbackRate = 1.0;
  src = '';
  srcObject: unknown = null;
  disableRemotePlayback = false;
  private listeners = new Map<string, Set<() => void>>();

  addEventListener(ev: string, fn: () => void): void {
    let set = this.listeners.get(ev);
    if (!set) {
      set = new Set();
      this.listeners.set(ev, set);
    }
    set.add(fn);
  }

  removeEventListener(ev: string, fn: () => void): void {
    this.listeners.get(ev)?.delete(fn);
  }

  dispatch(ev: string): void {
    for (const fn of [...(this.listeners.get(ev) ?? [])]) {
      fn();
    }
  }

  listenerCount(ev: string): number {
    return this.listeners.get(ev)?.size ?? 0;
  }
}

function createMockPcmEngineHarness(): {
  readonly engine: PcmAudioEngine;
  readonly commands: PcmWorkletCommand[];
  readonly transfers: Array<Transferable[] | undefined>;
  readonly state: {
    moduleUrl: string | null;
    processorName: string | null;
    gainValue: number;
    resumed: number;
    closed: number;
  };
} {
  const commands: PcmWorkletCommand[] = [];
  const transfers: Array<Transferable[] | undefined> = [];
  const state = {
    moduleUrl: null as string | null,
    processorName: null as string | null,
    gainValue: 1,
    resumed: 0,
    closed: 0,
  };

  const mockGain: PcmGainNodeLike = {
    gain: {
      get value() {
        return state.gainValue;
      },
      set value(v: number) {
        state.gainValue = v;
      },
    },
    connect() {},
    disconnect() {},
  };

  const mockCtx: PcmAudioContextLike = {
    sampleRate: 48_000,
    state: 'suspended',
    destination: { maxChannelCount: 6 },
    audioWorklet: {
      async addModule(url: string) {
        state.moduleUrl = url;
      },
    },
    createGain: () => mockGain,
    async resume() {
      state.resumed += 1;
    },
    async close() {
      state.closed += 1;
    },
  };

  const mockNode: PcmWorkletNodeLike = {
    port: {
      postMessage(msg, transfer) {
        commands.push(msg);
        transfers.push(transfer);
      },
    },
    connect() {},
    disconnect() {},
  };

  const engine = new PcmAudioEngine({
    createAudioContext: () => mockCtx,
    createWorkletNode: (_ctx, name) => {
      state.processorName = name;
      return mockNode;
    },
    resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
  });

  return { engine, commands, transfers, state };
}

test('PcmAudioEngine syncs volume/play/pause/ratechange/flush, transfers planar Float32 buffers, and enforces backpressure', async () => {
  const video = new SimpleMockVideo();
  const { engine, commands, transfers, state } = createMockPcmEngineHarness();

  await engine.init(video as unknown as HTMLVideoElement, 48_000, 6);
  assert.equal(state.moduleUrl, '/assets/audioWorkletProcessor.js');
  assert.equal(state.processorName, PCM_WORKLET_PROCESSOR_NAME);
  assert.equal(engine.getSampleRate(), 48_000);
  assert.equal(engine.getChannels(), 6);
  approx(state.gainValue, 0.8);

  // Mute / volume sync
  video.muted = true;
  video.dispatch('volumechange');
  assert.equal(state.gainValue, 0);
  video.muted = false;
  video.volume = 0.5;
  video.dispatch('volumechange');
  approx(state.gainValue, 0.5);

  // Play resumes AudioContext and sends playing sync
  video.paused = false;
  video.currentTime = 1.25;
  video.dispatch('play');
  assert.equal(state.resumed, 1);
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 1.25,
    playing: true,
    playbackRate: 1,
  });

  // Push two 4-second planar segments (8s total > 7s backpressure threshold)
  const seg0: PcmAudioSegment = {
    channels: [new Float32Array(192_000), new Float32Array(192_000)],
    frames: 192_000,
    sampleRate: 48_000,
    ptsSec: 0,
  };
  const seg1: PcmAudioSegment = {
    channels: [new Float32Array(192_000), new Float32Array(192_000)],
    frames: 192_000,
    sampleRate: 48_000,
    ptsSec: 4,
  };
  engine.appendPcmSegment(seg0);
  engine.appendPcmSegment(seg1);
  approx(engine.bufferedEndSec(), 8.0);
  assert.equal(transfers[transfers.length - 1]?.length, 2);

  // Backpressure pauses at 8.0 - 0.5 = 7.5s ahead (>= 7.0s) and wakes when playback reaches 5.0s (3.0s ahead < 3.5s)
  video.currentTime = 0.5;
  let woke = false;
  const ac = new AbortController();
  const waitP = engine.waitForBudget(() => false, ac.signal).then(() => {
    woke = true;
  });
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(woke, false);

  video.currentTime = 5.0;
  video.dispatch('timeupdate');
  await waitP;
  assert.equal(woke, true);

  // Flush resets buffered ranges immediately
  engine.flush(20.0);
  assert.equal(engine.bufferedEndSec(), 0);
  assert.equal(engine.getBufferedTimeRanges().length, 0);
  assert.deepEqual(commands[commands.length - 1], { kind: 'flush', targetTimeSec: 20.0 });

  // Dispose detaches all video listeners and closes AudioContext
  engine.dispose();
  assert.equal(state.closed, 1);
  assert.equal(video.listenerCount('play'), 0);
  assert.equal(video.listenerCount('volumechange'), 0);
});

test('PcmAudioEngine external-clock mode syncs play/pause/rate/volume and advances backpressure past 8s without a video element', async () => {
  const { engine, commands, state } = createMockPcmEngineHarness();

  await engine.initExternalClock(48_000, 2, {
    clockSec: 0,
    playing: false,
    playbackRate: 1.0,
    volume: 0.7,
    muted: false,
  });
  assert.equal(engine.isExternalClockMode(), true);
  approx(state.gainValue, 0.7);
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 0,
    playing: false,
    playbackRate: 1,
  });

  // Direct GainNode volume & mute control.
  engine.setVolume(0.4, true);
  assert.equal(state.gainValue, 0);
  engine.setVolume(0.4, false);
  approx(state.gainValue, 0.4);

  // External play() resumes AudioContext and sends playing sync.
  engine.setExternalPlaybackState({ playing: true, clockSec: 0.5, playbackRate: 1.0 });
  assert.equal(state.resumed, 1);
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 0.5,
    playing: true,
    playbackRate: 1,
  });

  // Push two 4s segments -> 8.0s buffered end (>= 7.0s bufferAheadSec at clockSec=0.5).
  const makeSeg = (ptsSec: number): PcmAudioSegment => ({
    channels: [new Float32Array(192_000), new Float32Array(192_000)],
    frames: 192_000,
    sampleRate: 48_000,
    ptsSec,
  });
  engine.appendPcmSegment(makeSeg(0));
  engine.appendPcmSegment(makeSeg(4));
  approx(engine.getBufferedAheadSec(), 7.5);

  let woke = false;
  const ac = new AbortController();
  const waitP = engine.waitForBudget(() => false, ac.signal).then(() => {
    woke = true;
  });
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(woke, false);

  // Advance external clock to 5.0s -> buffered ahead drops to 3.0s (< 3.5s) and unblocks!
  engine.setExternalPlaybackState({ playing: true, clockSec: 5.0, playbackRate: 1.25 });
  await waitP;
  assert.equal(woke, true);
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 5.0,
    playing: true,
    playbackRate: 1.25,
  });

  // Push a third segment [8..12s] and advance clock past 8s -> getBufferedAheadSec() uses externalClockSec (no 8s deadlock).
  engine.appendPcmSegment(makeSeg(8));
  engine.setExternalPlaybackState({ playing: true, clockSec: 9.0, playbackRate: 1.25 });
  approx(engine.getBufferedAheadSec(), 3.0);
  await engine.waitForBudget(() => false, ac.signal);

  // Pause posts playing: false sync.
  engine.setExternalPlaybackState({ playing: false, clockSec: 9.0 });
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 9.0,
    playing: false,
    playbackRate: 1.25,
  });

  engine.dispose();
  assert.equal(state.closed, 1);
});

// ---------------------------------------------------------------------------
// 4. NativeMediaFramePlayer direct-PCM fast path vs FLAC-in-MSE fallback
// ---------------------------------------------------------------------------

class MiniMockSourceBuffer {
  readonly mimeType: string;
  mode = 'segments';
  updating = false;
  timestampOffset = 0;
  appendWindowStart = 0;
  appendWindowEnd = Number.POSITIVE_INFINITY;
  appendedChunks: Uint8Array[] = [];
  private listeners = new Map<string, Set<() => void>>();
  private ranges: Array<[number, number]> = [];

  constructor(mimeType: string) {
    this.mimeType = mimeType;
  }

  get buffered(): TimeRanges {
    const r = this.ranges;
    return {
      get length() {
        return r.length;
      },
      start(i: number) {
        return r[i]![0];
      },
      end(i: number) {
        return r[i]![1];
      },
    };
  }

  addEventListener(ev: string, fn: () => void): void {
    let s = this.listeners.get(ev);
    if (!s) {
      s = new Set();
      this.listeners.set(ev, s);
    }
    s.add(fn);
  }

  removeEventListener(ev: string, fn: () => void): void {
    this.listeners.get(ev)?.delete(fn);
  }

  appendBuffer(data: ArrayBuffer): void {
    this.updating = true;
    const u8 = new Uint8Array(data.slice(0));
    this.appendedChunks.push(u8);
    if (this.appendedChunks.length > 1) {
      const idx = this.appendedChunks.length - 2;
      this.ranges = [[0, (idx + 1) * 4]];
    }
    queueMicrotask(() => {
      this.updating = false;
      for (const fn of [...(this.listeners.get('updateend') ?? [])]) fn();
    });
  }

  remove(start: number, end: number): void {
    this.updating = true;
    if (start <= 0 && end >= 100) this.ranges = [];
    queueMicrotask(() => {
      this.updating = false;
      for (const fn of [...(this.listeners.get('updateend') ?? [])]) fn();
    });
  }

  abort(): void {}
}

class MiniMockMediaSource {
  static isTypeSupported = () => true;
  readyState: ReadyState = 'closed';
  duration = NaN;
  ended = false;
  sourceBuffers: MiniMockSourceBuffer[] = [];
  private listeners = new Map<string, Set<() => void>>();

  addEventListener(ev: string, fn: () => void): void {
    let s = this.listeners.get(ev);
    if (!s) {
      s = new Set();
      this.listeners.set(ev, s);
    }
    s.add(fn);
  }

  removeEventListener(ev: string, fn: () => void): void {
    this.listeners.get(ev)?.delete(fn);
  }

  addSourceBuffer(mime: string): SourceBuffer {
    const sb = new MiniMockSourceBuffer(mime);
    this.sourceBuffers.push(sb);
    return sb as unknown as SourceBuffer;
  }

  endOfStream(): void {
    this.ended = true;
    this.readyState = 'ended';
  }

  triggerSourceOpen(): void {
    this.readyState = 'open';
    for (const fn of [...(this.listeners.get('sourceopen') ?? [])]) fn();
  }
}

test('NativeMediaFramePlayer uses direct-PCM AudioWorklet path (video-only MSE SourceBuffer) and flushes immediately on seek', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-direct-pcm';
  URL.revokeObjectURL = () => {};

  let activeMs: MiniMockMediaSource | null = null;
  const engine: DetectedMseEngine = {
    kind: 'standard',
    ctor: class extends MiniMockMediaSource {
      constructor() {
        super();
        activeMs = this;
      }
    } as unknown as typeof MediaSource,
  };

  const video = new SimpleMockVideo();
  const pcmHarness = createMockPcmEngineHarness();
  let transcodeCalled = 0;
  const decodePcmCalls: Array<{ codec: string | number; sr: number; reset?: boolean }> = [];
  let wasmResets = 0;

  // Minimal valid-length synthetic CMAF init + moof+mdat fragment
  const makeBox = (tag: string, size = 16): Uint8Array => {
    const b = new Uint8Array(size);
    new DataView(b.buffer).setUint32(0, size, false);
    for (let i = 0; i < 4; i += 1) b[4 + i] = tag.charCodeAt(i);
    return b;
  };
  const fakeVideoInit = (() => {
    const a = makeBox('ftyp', 16);
    const b = makeBox('moov', 16);
    const out = new Uint8Array(32);
    out.set(a, 0);
    out.set(b, 16);
    return out;
  })();
  const fakeVideoSeg = (() => {
    const a = makeBox('moof', 16);
    const b = makeBox('mdat', 16);
    const out = new Uint8Array(32);
    out.set(a, 0);
    out.set(b, 16);
    return out;
  })();

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    if (url.includes('/video/init.mp4')) {
      return new Response(fakeVideoInit, { status: 200 });
    }
    if (url.includes('/video/seg/')) {
      const m = /\/seg\/(\d+)\.m4s/.exec(url);
      const idx = m ? Number(m[1]) : 0;
      return new Response(fakeVideoSeg, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': String(idx), 'X-Goby-Seg-Count': '2' },
      });
    }
    if (url.includes('/raw-audio/')) {
      const m = /\/seg\/(\d+)\.gbra/.exec(url);
      const seekM = /from_ms=(\d+)/.exec(url);
      const idx = m ? Number(m[1]) : seekM ? 1 : 0;
      return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, 1, 4, idx]), {
        status: 200,
        headers: { 'X-Goby-Seg-Index': String(idx), 'X-Goby-Seg-Count': '2' },
      });
    }
    return new Response(null, { status: 404 });
  }) as typeof fetch;

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/1/video/init.mp4',
        segment_url_template: '/media/v1/assets/1/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/assets/1/raw-audio/seg/{index}.gbra',
        seek_url_template: '/media/v1/assets/1/raw-audio/seg/at.gbra?from_ms={ms}',
        wasm_raw: true,
        channels: 6,
      },
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        pcmAudioEngineFactory: () => pcmHarness.engine,
        wasmAudioDecoder: {
          directPcmSupported: true,
          async transcode() {
            transcodeCalled += 1;
            return {};
          },
          async decodePcm(gbra, codec, maxChannels, targetSampleRate, _signal, opts) {
            decodePcmCalls.push({ codec, sr: targetSampleRate, reset: opts?.reset });
            const segIdx = gbra[6] ?? 0;
            const frames = 96_000; // 2s @ 48kHz
            const channels = Array.from({ length: maxChannels }, () => new Float32Array(frames));
            return {
              channels,
              frames,
              sampleRate: targetSampleRate,
              firstPtsMs: segIdx * 4000,
            };
          },
          reset() {
            wasmResets += 1;
          },
          destroy() {},
        },
      },
      engine,
    );

    player.attach();
    activeMs!.triggerSourceOpen();

    await waitFor(() => activeMs!.ended, 3000);

    // MSE MUST have ONLY the video SourceBuffer — zero MSE audio SourceBuffer!
    assert.equal(activeMs!.sourceBuffers.length, 1);
    assert.ok(activeMs!.sourceBuffers[0]!.mimeType.startsWith('video/mp4'));
    assert.equal(transcodeCalled, 0, 'FLAC transcode must be bypassed completely');
    assert.equal(decodePcmCalls.length, 2);
    assert.equal(decodePcmCalls[0]!.reset, true);
    assert.equal(decodePcmCalls[1]!.reset, false);

    const pushCmds = pcmHarness.commands.filter((c) => c.kind === 'push');
    assert.equal(pushCmds.length, 2);

    // Trigger unbuffered seek (7.5s is past PCM buffered end 6.0s) ->
    // MUST immediately flush PcmAudioEngine and reset WASM decoder!
    video.currentTime = 7.5;
    video.dispatch('seeking');
    await waitFor(
      () => pcmHarness.commands.some((c) => c.kind === 'flush' && c.targetTimeSec === 7.5),
      2000,
    );
    assert.ok(wasmResets >= 1);

    player.destroy();
    assert.equal(pcmHarness.state.closed, 1);
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('NativeMediaFramePlayer falls back seamlessly to FLAC-in-MSE when AudioWorklet init fails', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-pcm-fallback';
  URL.revokeObjectURL = () => {};

  let activeMs: MiniMockMediaSource | null = null;
  const engine: DetectedMseEngine = {
    kind: 'standard',
    ctor: class extends MiniMockMediaSource {
      constructor() {
        super();
        activeMs = this;
      }
    } as unknown as typeof MediaSource,
  };

  const video = new SimpleMockVideo();
  let transcodeCalls = 0;

  const makeBox = (tag: string): Uint8Array => {
    const b = new Uint8Array(16);
    new DataView(b.buffer).setUint32(0, 16, false);
    for (let i = 0; i < 4; i += 1) b[4 + i] = tag.charCodeAt(i);
    return b;
  };
  const fakeInit = new Uint8Array(32);
  fakeInit.set(makeBox('ftyp'), 0);
  fakeInit.set(makeBox('moov'), 16);
  const fakeMedia = new Uint8Array(32);
  fakeMedia.set(makeBox('moof'), 0);
  fakeMedia.set(makeBox('mdat'), 16);

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    if (url.includes('/init.mp4')) return new Response(fakeInit, { status: 200 });
    return new Response(url.includes('.gbra') ? new Uint8Array([0x47, 0x42, 0x52, 0x41]) : fakeMedia, {
      status: 200,
      headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' },
    });
  }) as typeof fetch;

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 4000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/2/video/init.mp4',
        segment_url_template: '/media/v1/assets/2/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/assets/2/raw-audio/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        pcmAudioEngineFactory: () =>
          new PcmAudioEngine({
            createAudioContext: () => {
              throw new Error('AudioWorklet blocked');
            },
          }),
        wasmAudioDecoder: {
          directPcmSupported: true,
          async transcode(_gbra, opts) {
            transcodeCalls += 1;
            return {
              initSegment: opts.needInit ? fakeInit : undefined,
              mediaSegment: fakeMedia,
            };
          },
          async decodePcm() {
            throw new Error('should not run decodePcm after fallback');
          },
          reset() {},
          destroy() {},
        },
      },
      engine,
    );

    player.attach();
    activeMs!.triggerSourceOpen();
    await waitFor(() => activeMs!.ended, 3000);

    // Fell back cleanly to 2 MSE SourceBuffers (video + FLAC audio).
    assert.equal(activeMs!.sourceBuffers.length, 2);
    assert.equal(transcodeCalls, 1);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

// ---------------------------------------------------------------------------
// 5. Sample-rate resampling (44.1kHz / 96kHz -> 48kHz) & WSOLA pitch preservation
// ---------------------------------------------------------------------------

function makeSineWave(freqHz: number, sampleRate: number, durationSec: number): Float32Array {
  const frames = Math.round(sampleRate * durationSec);
  const out = new Float32Array(frames);
  const omega = (2 * Math.PI * freqHz) / sampleRate;
  for (let i = 0; i < frames; i += 1) {
    out[i] = Math.sin(omega * i);
  }
  return out;
}

function estimateFrequencyHz(samples: Float32Array, sampleRate: number): number {
  // Trim initial/final 5% transient edges and measure positive-going zero crossings
  // with linear fractional interpolation for sub-sample frequency precision.
  const start = Math.floor(samples.length * 0.08);
  const end = Math.floor(samples.length * 0.92);
  let firstCrossing = -1;
  let lastCrossing = -1;
  let crossings = 0;
  for (let i = start + 1; i < end; i += 1) {
    const prev = samples[i - 1]!;
    const curr = samples[i]!;
    if (prev <= 0 && curr > 0) {
      const frac = -prev / (curr - prev);
      const pos = i - 1 + frac;
      if (firstCrossing < 0) firstCrossing = pos;
      lastCrossing = pos;
      crossings += 1;
    }
  }
  assert.ok(crossings >= 10, `expected >= 10 zero crossings, got ${crossings}`);
  const periods = crossings - 1;
  const elapsedSec = (lastCrossing - firstCrossing) / sampleRate;
  return periods / elapsedSec;
}

function computeRms(samples: Float32Array): number {
  const start = Math.floor(samples.length * 0.1);
  const end = Math.floor(samples.length * 0.9);
  let sumSq = 0;
  for (let i = start; i < end; i += 1) {
    const s = samples[i]!;
    sumSq += s * s;
  }
  return Math.sqrt(sumSq / Math.max(1, end - start));
}

test('PcmRingBuffer resamples 44.1 kHz and 96 kHz input onto 48 kHz worklet with exact pitch and clock advancement', () => {
  // 44.1 kHz -> 48 kHz: without resampling, 440 Hz would play at ~479 Hz (+8.8% sharp).
  const ring44 = new PcmRingBuffer(2, 96_000, 48_000, 48_000);
  const sine44 = makeSineWave(440, 44_100, 1.0);
  ring44.push([sine44, sine44], 0, 44_100);
  assert.equal(ring44.getSampleRate(), 44_100);
  assert.equal(ring44.getOutputSampleRate(), 48_000);

  const outFrames44 = 38_400; // 0.8s @ 48 kHz
  const rendered44 = new Float32Array(outFrames44);
  const qL = new Float32Array(128);
  const qR = new Float32Array(128);
  for (let off = 0; off < outFrames44; off += 128) {
    ring44.pullWithRate([qL, qR], 1.0, 128);
    rendered44.set(qL, off);
  }
  const freq44 = estimateFrequencyHz(rendered44, 48_000);
  approx(freq44, 440, 1.5, `44.1 kHz -> 48 kHz pitch shifted: got ${freq44} Hz`);
  approx(ring44.getReadPtsSec(), 0.8, 0.002, `44.1 kHz clock drift: got ${ring44.getReadPtsSec()}`);
  approx(computeRms(rendered44), Math.SQRT1_2, 0.03);

  // 96 kHz -> 48 kHz: without resampling, 440 Hz would play at 220 Hz (-1 octave).
  const ring96 = new PcmRingBuffer(2, 192_000, 48_000, 48_000);
  const sine96 = makeSineWave(440, 96_000, 1.0);
  ring96.push([sine96, sine96], 2.0, 96_000);

  const outFrames96 = 188 * 128; // 24,064 samples (~0.5013s @ 48 kHz)
  const rendered96 = new Float32Array(outFrames96);
  for (let off = 0; off < outFrames96; off += 128) {
    ring96.pullWithRate([qL, qR], 1.0, 128);
    rendered96.set(qL, off);
  }
  const freq96 = estimateFrequencyHz(rendered96, 48_000);
  approx(freq96, 440, 1.5, `96 kHz -> 48 kHz pitch shifted: got ${freq96} Hz`);
  approx(
    ring96.getReadPtsSec(),
    2.0 + outFrames96 / 48_000,
    0.002,
    `96 kHz clock drift: got ${ring96.getReadPtsSec()}`,
  );
});

test('PcmRingBuffer WSOLA preserves fundamental pitch at 1.5x and 2.0x playbackRate while advancing timeline accurately', () => {
  const outFrames = 188 * 128; // 24,064 samples (~0.5013s wall-clock @ 48 kHz)
  const wallSec = outFrames / 48_000;
  for (const rate of [1.5, 2.0]) {
    const ring = new PcmRingBuffer(2, 192_000, 48_000, 48_000);
    const sine = makeSineWave(440, 48_000, 2.0);
    ring.push([sine, sine], 10.0, 48_000);

    const rendered = new Float32Array(outFrames);
    const qL = new Float32Array(128);
    const qR = new Float32Array(128);
    for (let off = 0; off < outFrames; off += 128) {
      ring.pullWithRate([qL, qR], rate, 128);
      rendered.set(qL, off);
    }

    const expectedPts = 10.0 + wallSec * rate;
    approx(
      ring.getReadPtsSec(),
      expectedPts,
      0.005,
      `WSOLA @ ${rate}x timeline mismatch: got ${ring.getReadPtsSec()}, expected ${expectedPts}`,
    );

    const freq = estimateFrequencyHz(rendered, 48_000);
    approx(
      freq,
      440,
      4.0,
      `WSOLA @ ${rate}x did not preserve 440 Hz fundamental: got ${freq} Hz`,
    );
    approx(
      computeRms(rendered),
      Math.SQRT1_2,
      0.08,
      `WSOLA @ ${rate}x amplitude degraded`,
    );
  }

  // Combined 44.1 kHz input at 1.5x playbackRate on a 48 kHz worklet.
  const ringCombo = new PcmRingBuffer(2, 192_000, 48_000, 48_000);
  const sine44 = makeSineWave(440, 44_100, 2.0);
  ringCombo.push([sine44, sine44], 0, 44_100);
  const rendered = new Float32Array(outFrames);
  const qL = new Float32Array(128);
  const qR = new Float32Array(128);
  for (let off = 0; off < outFrames; off += 128) {
    ringCombo.pullWithRate([qL, qR], 1.5, 128);
    rendered.set(qL, off);
  }
  approx(ringCombo.getReadPtsSec(), wallSec * 1.5, 0.01);
  approx(estimateFrequencyHz(rendered, 48_000), 440, 5.0);
});

// ---------------------------------------------------------------------------
// 6. Night Mode DSP bus on PcmAudioEngine
// ---------------------------------------------------------------------------

test('PcmAudioEngine.setNightMode lazily wires vocal EQ + DynamicsCompressor + MakeupGain and true-bypasses when off', async () => {
  const edges: Array<{ from: string; to: string }> = [];
  const created = { filters: 0, compressors: 0, gains: 0 };

  const makeParam = (initial = 0) => ({
    value: initial,
    setTargetAtTime(v: number) {
      this.value = v;
    },
  });

  const voiceEq: BiquadFilterNodeLike & { readonly tag: string } = {
    tag: 'voiceEq',
    type: 'lowpass',
    frequency: makeParam(350),
    Q: makeParam(1),
    gain: makeParam(0),
    connect(dest) {
      edges.push({ from: 'voiceEq', to: (dest as { tag?: string }).tag ?? 'unknown' });
    },
    disconnect() {},
  };

  const compressor: DynamicsCompressorNodeLike & { readonly tag: string } = {
    tag: 'compressor',
    threshold: makeParam(0),
    knee: makeParam(0),
    ratio: makeParam(1),
    attack: makeParam(0.003),
    release: makeParam(0.25),
    connect(dest) {
      edges.push({ from: 'compressor', to: (dest as { tag?: string }).tag ?? 'unknown' });
    },
    disconnect() {},
  };

  const gains: Array<PcmGainNodeLike & { readonly tag: string }> = [];
  const mockCtx: PcmAudioContextLike = {
    sampleRate: 48_000,
    state: 'running',
    currentTime: 1.0,
    destination: { maxChannelCount: 2, tag: 'destination' } as unknown as {
      maxChannelCount: number;
    },
    audioWorklet: {
      async addModule() {},
    },
    createGain() {
      created.gains += 1;
      const tag = created.gains === 1 ? 'masterGain' : 'nightMakeup';
      const g: PcmGainNodeLike & { readonly tag: string } = {
        tag,
        gain: makeParam(1),
        connect(dest) {
          edges.push({ from: tag, to: (dest as { tag?: string }).tag ?? 'unknown' });
        },
        disconnect() {},
      };
      gains.push(g);
      return g;
    },
    createBiquadFilter() {
      created.filters += 1;
      return voiceEq;
    },
    createDynamicsCompressor() {
      created.compressors += 1;
      return compressor;
    },
    async resume() {},
    async close() {},
  };

  const workletNode: PcmWorkletNodeLike = {
    port: { postMessage() {} },
    connect(dest) {
      edges.push({ from: 'worklet', to: (dest as { tag?: string }).tag ?? 'unknown' });
    },
    disconnect() {},
  };

  const engine = new PcmAudioEngine({
    createAudioContext: () => mockCtx,
    createWorkletNode: () => workletNode,
    resolveWorkletModuleUrl: async () => '/assets/worklet.js',
  });

  const video = new SimpleMockVideo();
  await engine.init(video as unknown as HTMLVideoElement, 48_000, 2);

  // Night Mode off by default: zero filter/compressor nodes allocated, worklet -> masterGain.
  assert.equal(engine.isNightModeEnabled(), false);
  assert.equal(created.filters, 0);
  assert.equal(created.compressors, 0);
  assert.deepEqual(edges, [
    { from: 'worklet', to: 'masterGain' },
    { from: 'masterGain', to: 'destination' },
  ]);

  // Enable Night Mode: lazily builds voiceEq -> compressor -> nightMakeup -> masterGain.
  edges.length = 0;
  assert.equal(engine.setNightMode(true), true);
  assert.equal(engine.isNightModeEnabled(), true);
  assert.equal(created.filters, 1);
  assert.equal(created.compressors, 1);
  assert.equal(voiceEq.type, 'peaking');
  approx(voiceEq.frequency.value, NIGHT_AUDIO_PRESET.voiceFreqHz);
  approx(voiceEq.gain.value, NIGHT_AUDIO_PRESET.voiceGainDb);
  approx(compressor.threshold.value, NIGHT_AUDIO_PRESET.compThresholdDb);
  approx(compressor.ratio.value, NIGHT_AUDIO_PRESET.compRatio);
  approx(gains[1]!.gain.value, NIGHT_AUDIO_PRESET.makeupGain);
  assert.deepEqual(edges, [
    { from: 'voiceEq', to: 'compressor' },
    { from: 'compressor', to: 'nightMakeup' },
    { from: 'nightMakeup', to: 'masterGain' },
    { from: 'worklet', to: 'voiceEq' },
  ]);

  // Disable Night Mode: true-bypasses worklet -> masterGain and resets DSP params.
  edges.length = 0;
  assert.equal(engine.setNightMode(false), true);
  assert.equal(engine.isNightModeEnabled(), false);
  assert.deepEqual(edges, [{ from: 'worklet', to: 'masterGain' }]);
  approx(voiceEq.gain.value, BYPASS_AUDIO_PRESET.voiceGainDb);
  approx(compressor.ratio.value, BYPASS_AUDIO_PRESET.compRatio);
  approx(gains[1]!.gain.value, BYPASS_AUDIO_PRESET.makeupGain);

  engine.dispose();
});

// ---------------------------------------------------------------------------
// 7. Streaming WASM Direct PCM (WasmAudioWorkerClient.decodePcmStream + pump)
// ---------------------------------------------------------------------------

test('WasmAudioWorkerClient.decodePcmStream streams HTTP chunks incrementally and NativeMediaFramePlayer feeds PcmAudioEngine chunk-by-chunk', async () => {
  const prevWorker = (globalThis as { Worker?: unknown }).Worker;
  const posted: Array<{ readonly msg: Record<string, unknown> }> = [];
  let activeWorker: { onmessage: ((ev: MessageEvent) => void) | null } | null = null;

  class StreamingMockWorker {
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    private chunkIdx = 0;
    constructor() {
      activeWorker = this;
    }
    postMessage(msg: Record<string, unknown>): void {
      posted.push({ msg });
      const id = msg.id as number;
      const kind = msg.kind as string;
      queueMicrotask(() => {
        if (kind === 'prewarm') {
          this.onmessage?.({
            data: {
              id,
              ok: true,
              supportsStreaming: true,
              directPcmSupported: true,
              streamingPcmSupported: true,
            },
          } as MessageEvent);
        } else if (kind === 'pcm-stream-begin') {
          this.chunkIdx = 0;
          this.onmessage?.({
            data: { id, ok: true, directPcmSupported: true, streamingPcmSupported: true },
          } as MessageEvent);
        } else if (kind === 'pcm-stream-feed') {
          const ptsMs = this.chunkIdx * 500;
          this.chunkIdx += 1;
          this.onmessage?.({
            data: {
              id,
              ok: true,
              pcm: {
                channels: [new Float32Array(24_000).fill(0.25), new Float32Array(24_000).fill(-0.25)],
                frames: 24_000,
                sampleRate: 48_000,
                firstPtsMs: ptsMs,
              },
            },
          } as MessageEvent);
        } else if (kind === 'pcm-stream-flush') {
          this.onmessage?.({
            data: {
              id,
              ok: true,
              pcm: { channels: [], frames: 0, sampleRate: 48_000, firstPtsMs: 0 },
            },
          } as MessageEvent);
        }
      });
    }
    terminate(): void {}
  }

  (globalThis as { Worker?: unknown }).Worker = StreamingMockWorker;
  try {
    const client = new WasmAudioWorkerClient('/assets/goby_audio.mjs', '/assets/goby_audio.wasm');
    client.prewarm();
    await client.waitForPrewarm(500);
    assert.ok(activeWorker);
    assert.equal(client.directPcmSupported, true);
    assert.equal(client.streamingPcmSupported, true);

    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new Uint8Array([0x47, 0x42, 0x52, 0x41]));
        controller.enqueue(new Uint8Array([1, 2, 3, 4]));
        controller.enqueue(new Uint8Array([5, 6, 7, 8]));
        controller.close();
      },
    });

    const receivedPts: number[] = [];
    let countedBytes = 0;
    const ac = new AbortController();
    const res = await client.decodePcmStream(body, {
      codec: 'ac-3',
      maxChannels: 2,
      targetSampleRate: 48_000,
      reset: true,
      flushEof: true,
      signal: ac.signal,
      onBytes: (n) => {
        countedBytes += n;
      },
      onPcmChunk: (chunk) => {
        receivedPts.push(chunk.firstPtsMs);
      },
    });

    assert.equal(res.totalBytes, 12);
    assert.equal(countedBytes, 12);
    assert.equal(res.emittedChunks, 3);
    assert.deepEqual(receivedPts, [0, 500, 1000]);
    assert.deepEqual(
      posted.map((p) => p.msg.kind),
      ['prewarm', 'pcm-stream-begin', 'pcm-stream-feed', 'pcm-stream-feed', 'pcm-stream-feed', 'pcm-stream-flush'],
    );
    client.destroy();
  } finally {
    if (prevWorker === undefined) {
      delete (globalThis as { Worker?: unknown }).Worker;
    } else {
      (globalThis as { Worker?: unknown }).Worker = prevWorker;
    }
  }
});

test('NativeMediaFramePlayer uses streaming PCM + inlined init_mp4_b64 (zero GET init.mp4) and forwards setNightMode to PcmAudioEngine', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-streaming-pcm';
  URL.revokeObjectURL = () => {};

  let activeMs: MiniMockMediaSource | null = null;
  const engine: DetectedMseEngine = {
    kind: 'standard',
    ctor: class extends MiniMockMediaSource {
      constructor() {
        super();
        activeMs = this;
      }
    } as unknown as typeof MediaSource,
  };

  const makeBox = (tag: string, size = 16): Uint8Array => {
    const b = new Uint8Array(size);
    new DataView(b.buffer).setUint32(0, size, false);
    for (let i = 0; i < 4; i += 1) b[4 + i] = tag.charCodeAt(i);
    return b;
  };
  const fakeVideoInit = new Uint8Array(32);
  fakeVideoInit.set(makeBox('ftyp'), 0);
  fakeVideoInit.set(makeBox('moov'), 16);
  const fakeVideoInitB64 = Buffer.from(fakeVideoInit).toString('base64');
  const fakeVideoSeg = new Uint8Array(32);
  fakeVideoSeg.set(makeBox('moof'), 0);
  fakeVideoSeg.set(makeBox('mdat'), 16);

  const fetchedUrls: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    fetchedUrls.push(url);
    if (url.includes('init.mp4')) {
      assert.fail(`unexpected GET init.mp4 during prefetch or pump: ${url}`);
    }
    if (url.includes('/video/seg/')) {
      return new Response(fakeVideoSeg, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' },
      });
    }
    if (url.includes('/raw-audio/')) {
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(new Uint8Array([0x47, 0x42, 0x52, 0x41, 1, 1]));
          controller.enqueue(new Uint8Array([10, 20, 30, 40]));
          controller.close();
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' },
      });
    }
    return new Response(null, { status: 404 });
  }) as typeof fetch;

  const video = new SimpleMockVideo();
  const pcmHarness = createMockPcmEngineHarness();
  let streamDecodeCalls = 0;

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 4000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/3/video/init.mp4',
        init_mp4_b64: fakeVideoInitB64,
        segment_url_template: '/media/v1/assets/3/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/assets/3/raw-audio/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        nightMode: true,
        pcmAudioEngineFactory: () => pcmHarness.engine,
        wasmAudioDecoder: {
          directPcmSupported: true,
          streamingPcmSupported: true,
          async transcode() {
            throw new Error('should not call FLAC transcode');
          },
          async decodePcm() {
            throw new Error('should prefer decodePcmStream over whole-segment decodePcm');
          },
          async decodePcmStream(body, opts) {
            streamDecodeCalls += 1;
            const reader = body.getReader();
            let totalBytes = 0;
            let emittedChunks = 0;
            while (true) {
              const { done, value } = await reader.read();
              if (done) break;
              totalBytes += value.byteLength;
              opts.onBytes?.(value.byteLength);
              opts.onPcmChunk({
                channels: [new Float32Array(24_000), new Float32Array(24_000)],
                frames: 24_000,
                sampleRate: opts.targetSampleRate,
                firstPtsMs: emittedChunks * 500,
              });
              emittedChunks += 1;
            }
            return { totalBytes, emittedChunks };
          },
          reset() {},
          destroy() {},
        },
      },
      engine,
    );

    player.attach();
    activeMs!.triggerSourceOpen();
    await waitFor(() => activeMs!.ended, 3000);

    // Zero GET init.mp4 requests (inlined init_mp4_b64 was used directly)!
    assert.ok(!fetchedUrls.some((u) => u.includes('init.mp4')));
    assert.deepEqual(activeMs!.sourceBuffers[0]!.appendedChunks[0], fakeVideoInit);

    // Incremental streaming PCM delivered both chunks directly to AudioWorklet!
    assert.equal(streamDecodeCalls, 1);
    const pushCmds = pcmHarness.commands.filter((c) => c.kind === 'push');
    assert.equal(pushCmds.length, 2);
    assert.equal(pcmHarness.engine.isNightModeEnabled(), true);

    player.setNightMode(false);
    assert.equal(pcmHarness.engine.isNightModeEnabled(), false);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

// ---------------------------------------------------------------------------
// 8. Surround reconfigure, mid-seek rAF stop, and WSOLA/resampler edge cases
// ---------------------------------------------------------------------------

test('PcmAudioEngine stops sync timer on seeking, never uses rAF, and waits for readyState >= 2 before syncing playback', async () => {
  const prevRaf = globalThis.requestAnimationFrame;
  const prevSetInterval = globalThis.setInterval;
  const prevClearInterval = globalThis.clearInterval;
  let rafCalls = 0;
  const activeTimers = new Map<number, { fn: () => void; ms: number }>();
  let nextTimerId = 1;
  const clearedIds: number[] = [];

  globalThis.requestAnimationFrame = (() => {
    rafCalls += 1;
    return 1;
  }) as typeof requestAnimationFrame;
  globalThis.setInterval = ((cb: () => void, ms?: number) => {
    const id = nextTimerId++;
    activeTimers.set(id, { fn: cb, ms: ms ?? 0 });
    return id as unknown as ReturnType<typeof setInterval>;
  }) as typeof setInterval;
  globalThis.clearInterval = ((id: ReturnType<typeof setInterval>) => {
    const numId = id as unknown as number;
    clearedIds.push(numId);
    activeTimers.delete(numId);
  }) as typeof clearInterval;

  try {
    const video = new SimpleMockVideo() as SimpleMockVideo & { seeking: boolean };
    video.seeking = false;
    video.readyState = 1; // HAVE_METADATA (< HAVE_CURRENT_DATA)
    const { engine, commands } = createMockPcmEngineHarness();

    await engine.init(video as unknown as HTMLVideoElement, 48_000, 2);
    commands.length = 0;

    // 'play' before HAVE_CURRENT_DATA must NOT start AudioWorklet playback yet.
    video.paused = false;
    video.dispatch('play');
    assert.equal(commands.filter((c) => c.kind === 'sync' && c.playing).length, 0);
    assert.equal(activeTimers.size, 0);

    // Once readyState >= 2 and 'canplay' fires, audio sync & low-frequency interval start cleanly.
    video.readyState = 3;
    video.dispatch('canplay');
    assert.equal(commands.filter((c) => c.kind === 'sync' && c.playing).length, 1);
    assert.equal(activeTimers.size, 1);
    assert.equal([...activeTimers.values()][0]!.ms, PCM_RAF_SYNC_INTERVAL_MS);

    // Firing 'seeking' MUST set playing=false, clear sync timer, and post playing:false.
    video.seeking = true;
    video.dispatch('seeking');
    assert.equal(activeTimers.size, 0);
    assert.equal(clearedIds.length, 1);
    const lastAfterSeek = commands[commands.length - 1];
    assert.equal(lastAfterSeek?.kind, 'sync');
    assert.equal(lastAfterSeek.kind === 'sync' && lastAfterSeek.playing, false);

    // While seeking, 'canplay'/'play' must not prematurely resume audio.
    video.dispatch('canplay');
    assert.equal(activeTimers.size, 0);

    // Once seek completes (seeking=false) and 'playing' fires, audio resumes cleanly.
    video.seeking = false;
    video.dispatch('playing');
    const lastAfterResume = commands[commands.length - 1];
    assert.equal(lastAfterResume?.kind, 'sync');
    assert.equal(lastAfterResume.kind === 'sync' && lastAfterResume.playing, true);
    assert.equal(activeTimers.size, 1);
    assert.equal(rafCalls, 0, 'PcmAudioEngine must never wake the main thread via requestAnimationFrame');

    engine.dispose();
    assert.equal(activeTimers.size, 0);
  } finally {
    globalThis.requestAnimationFrame = prevRaf;
    globalThis.setInterval = prevSetInterval;
    globalThis.clearInterval = prevClearInterval;
  }
});

test('Direct-PCM stereo -> 5.1 hot-switch upgrades PcmAudioEngine ring channels to preserve surround and never exceeds ring channels', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-pcm-surround';
  URL.revokeObjectURL = () => undefined;

  const createdNodes: Array<{ channels: number; connectedTo: string[]; disconnected: boolean }> = [];
  const decodeChannelRequests: number[] = [];

  class SimpleMockSB extends EventTarget {
    mode: AppendMode = 'segments';
    updating = false;
    buffered = { length: 0, start: () => 0, end: () => 0 } as unknown as TimeRanges;
    appendBuffer(): void {
      this.updating = true;
      queueMicrotask(() => {
        this.updating = false;
        this.dispatchEvent(new Event('updateend'));
      });
    }
    remove(): void {
      this.updating = true;
      queueMicrotask(() => {
        this.updating = false;
        this.dispatchEvent(new Event('updateend'));
      });
    }
    abort(): void {}
  }

  let activeMs: (EventTarget & {
    readyState: ReadyState;
    duration: number;
    ended: boolean;
    triggerSourceOpen(): void;
  }) | null = null;

  const engine: DetectedMseEngine = {
    kind: 'standard',
    ctor: class extends EventTarget {
      static isTypeSupported(): boolean {
        return true;
      }
      readyState: ReadyState = 'closed';
      duration = Number.NaN;
      ended = false;
      constructor() {
        super();
        activeMs = this;
      }
      addSourceBuffer(): SourceBuffer {
        return new SimpleMockSB() as unknown as SourceBuffer;
      }
      endOfStream(): void {
        this.ended = true;
        this.readyState = 'ended';
      }
      triggerSourceOpen(): void {
        this.readyState = 'open';
        this.dispatchEvent(new Event('sourceopen'));
      }
    } as unknown as typeof MediaSource,
  };

  const makeBox = (tag: string): Uint8Array => {
    const b = new Uint8Array(16);
    new DataView(b.buffer).setUint32(0, 16, false);
    for (let i = 0; i < 4; i += 1) b[4 + i] = tag.charCodeAt(i);
    return b;
  };
  const fakeInit = new Uint8Array(32);
  fakeInit.set(makeBox('ftyp'), 0);
  fakeInit.set(makeBox('moov'), 16);
  const fakeMedia = new Uint8Array(32);
  fakeMedia.set(makeBox('moof'), 0);
  fakeMedia.set(makeBox('mdat'), 16);

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes('/init.mp4')) return new Response(fakeInit, { status: 200 });
    return new Response(
      url.includes('.gbra') ? new Uint8Array([0x47, 0x42, 0x52, 0x41]) : fakeMedia,
      {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' },
      },
    );
  }) as typeof fetch;

  let pcmEngine!: PcmAudioEngine;
  try {
    const video = new SimpleMockVideo();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 4000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/10/video/init.mp4',
        segment_url_template: '/media/v1/assets/10/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/assets/10/audio-stereo/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      audio_tracks: [
        {
          index: 1,
          codec: 'fLaC',
          channels: 2,
          is_default: true,
          init_url: '',
          segment_url_template: '/media/v1/assets/10/audio-stereo/seg/{index}.gbra',
          wasm_raw: true,
        },
        {
          index: 2,
          codec: 'fLaC',
          channels: 6,
          is_default: false,
          init_url: '',
          segment_url_template: '/media/v1/assets/10/audio-51/seg/{index}.gbra',
          wasm_raw: true,
        },
      ],
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        pcmAudioEngineFactory: () => {
          const gainNode: PcmGainNodeLike & { readonly tag: string } = {
            tag: 'masterGain',
            gain: { value: 1 },
            connect() {},
            disconnect() {},
          };
          const mockCtx: PcmAudioContextLike = {
            sampleRate: 48_000,
            state: 'running',
            destination: { maxChannelCount: 6 },
            audioWorklet: { async addModule() {} },
            createGain: () => gainNode,
            async resume() {},
            async close() {},
          };
          pcmEngine = new PcmAudioEngine({
            createAudioContext: () => mockCtx,
            createWorkletNode: (_ctx, _name, opts) => {
              const record = {
                channels: opts.processorOptions.channels,
                connectedTo: [] as string[],
                disconnected: false,
              };
              createdNodes.push(record);
              return {
                port: { postMessage() {} },
                connect(dest) {
                  record.connectedTo.push((dest as { tag?: string }).tag ?? 'dest');
                },
                disconnect() {
                  record.disconnected = true;
                },
              };
            },
            resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
          });
          return pcmEngine;
        },
        wasmAudioDecoder: {
          directPcmSupported: true,
          async transcode() {
            throw new Error('unused');
          },
          async decodePcm(_gbra, _codec, maxCh, sr) {
            decodeChannelRequests.push(maxCh);
            return {
              channels: Array.from({ length: maxCh }, () => new Float32Array(480)),
              frames: 480,
              sampleRate: sr,
              firstPtsMs: 0,
            };
          },
          reset() {},
          destroy() {},
        },
      },
      engine,
    );

    player.attach();
    activeMs!.triggerSourceOpen();
    await waitFor(() => decodeChannelRequests.length >= 1, 2000);
    assert.equal(pcmEngine.getChannels(), 2);
    assert.equal(decodeChannelRequests[0], 2);
    assert.equal(createdNodes.length, 1);
    assert.equal(createdNodes[0]!.channels, 2);

    // Hot-switch from stereo (2ch) to 5.1 (6ch) on 6ch-capable hardware:
    // ring must reconfigure to 6ch and WASM must decode all 6 discrete channels!
    assert.equal(player.selectAudioTrack(2), true);
    await waitFor(() => decodeChannelRequests.length >= 2, 2000);
    assert.equal(pcmEngine.getChannels(), 6);
    assert.equal(decodeChannelRequests[1], 6);
    assert.equal(createdNodes.length, 2);
    assert.equal(createdNodes[0]!.disconnected, true);
    assert.equal(createdNodes[1]!.channels, 6);
    assert.deepEqual(createdNodes[1]!.connectedTo, ['masterGain']);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('PcmRingBuffer fixes writeSilenceInternal overflow WSOLA reset, pullWsola resampled sample-0 alignment, and pullResampled underrun phase', () => {
  // 1. pullResampled underrun (srRatio = 2.0, 96kHz -> 48kHz, 1 frame remaining) subtracts step (1), not advance (2).
  const resampledRing = new PcmRingBuffer(1, 1024, 96_000, 48_000);
  resampledRing.push([new Float32Array([0.5])], 10.0, 96_000);
  const outUnderrun = [new Float32Array(4)];
  const consumed = resampledRing.pull(outUnderrun, 4);
  assert.equal(consumed, 1);
  approx(outUnderrun[0]![0]!, 0.5, 1e-4);
  assert.equal(outUnderrun[0]![1], 0);
  // Exact timeline PTS must advance by srRatio=2 input samples (10.0 + 2/96000), NOT 10.0 + 1/96000!
  approx(resampledRing.getReadPtsSec(), 10.0 + 2 / 96_000, 1e-8);

  // Pushing the next contiguous chunk at 10.0 + 1/96000 must start sampling at index 1 (skipping already-passed sample 0).
  resampledRing.push([new Float32Array([0.1, 0.9, 0.2, 0.8])], 10.0 + 1 / 96_000, 96_000);
  const outNext = [new Float32Array(2)];
  resampledRing.pull(outNext, 2);
  approx(outNext[0]![0]!, 0.9, 1e-4, 'resampler must stay phase-locked across underrun boundary');

  // 2. pullWsola resampled branch (44.1kHz @ 1.5x -> 48kHz) must output ready[0] at sample 0 (no 0/off-by-one lag).
  const wsolaRing = new PcmRingBuffer(1, 44_100 * 2, 44_100, 48_000);
  const dc = new Float32Array(44_100).fill(0.75);
  wsolaRing.push([dc], 0, 44_100);
  const outWsola = [new Float32Array(128)];
  wsolaRing.pullWithRate(outWsola, 1.5, 128);
  approx(outWsola[0]![0]!, 0.75, 1e-5, 'sample 0 at frac=0 must equal ready[0], not wsolaSrPrev=0');
  for (let i = 0; i < 128; i += 1) {
    approx(outWsola[0]![i]!, 0.75, 1e-4);
  }

  // 3. writeSilenceInternal overflow must reset active WSOLA state + srPhase and arm anti-click fade.
  const sr = 1000;
  const smallRing = new PcmRingBuffer(1, 200, sr, sr);
  // Fill 180 frames at [0.000, 0.180) and enter WSOLA mode at 1.5x.
  smallRing.push([new Float32Array(180).fill(0.6)], 0, sr);
  const q = [new Float32Array(10)];
  smallRing.pullWithRate(q, 1.5, 10);
  // Now push a segment with a 150ms forward PTS gap (within 0.5s tolerance) so writeSilenceInternal
  // pads 150 frames and overflows the 200-frame ring!
  smallRing.push([new Float32Array(20).fill(0.3)], smallRing.getWritePtsSec() + 0.15, sr);
  assert.equal(smallRing.getPendingFadeFrames(), PCM_ANTI_CLICK_FADE_FRAMES);
  // PTS must stay exact and monotonic: writePts - availableFrames/sr === readPts.
  approx(
    smallRing.getWritePtsSec() - smallRing.getAvailableFrames() / sr,
    smallRing.getReadPtsSec(),
    1e-6,
  );
});

test('PcmAudioEngine drives steady-state sync via ~15Hz timer while keeping state transitions immediate', async () => {
  const prevRaf = globalThis.requestAnimationFrame;
  const prevSetInterval = globalThis.setInterval;
  const prevClearInterval = globalThis.clearInterval;
  let rafCalls = 0;
  let nextTimerId = 1;
  const activeTimers = new Map<number, () => void>();
  globalThis.requestAnimationFrame = (() => {
    rafCalls += 1;
    return 1;
  }) as typeof requestAnimationFrame;
  globalThis.setInterval = ((cb: () => void) => {
    const id = nextTimerId++;
    activeTimers.set(id, cb);
    return id as unknown as ReturnType<typeof setInterval>;
  }) as typeof setInterval;
  globalThis.clearInterval = ((id: ReturnType<typeof setInterval>) => {
    activeTimers.delete(id as unknown as number);
  }) as typeof clearInterval;

  let nowMs = 1000;
  const commands: PcmWorkletCommand[] = [];
  const engine = new PcmAudioEngine({
    nowMs: () => nowMs,
    createAudioContext: () => ({
      sampleRate: 48_000,
      state: 'running',
      destination: { maxChannelCount: 2 },
      audioWorklet: { async addModule() {} },
      createGain: () => ({ gain: { value: 1 }, connect() {}, disconnect() {} }),
      async resume() {},
      async close() {},
    }),
    createWorkletNode: () => ({
      port: {
        postMessage(msg) {
          commands.push(msg);
        },
      },
      connect() {},
      disconnect() {},
    }),
    resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
  });

  const video = new SimpleMockVideo();
  video.readyState = 4;
  video.paused = false;

  try {
    await engine.init(video as unknown as HTMLVideoElement, 48_000, 2);
    const syncCount = () => commands.filter((c) => c.kind === 'sync').length;
    assert.equal(syncCount(), 1, 'initial play sync is sent immediately');
    assert.equal(rafCalls, 0, 'must not register requestAnimationFrame loop');
    assert.equal(activeTimers.size, 1);

    // Timer firing earlier than 66ms after a recent sync does not spam IPC.
    nowMs += 30;
    video.currentTime += 0.03;
    for (const cb of [...activeTimers.values()]) cb();
    assert.equal(syncCount(), 1, 'sub-66ms timer ticks must not spam AudioWorklet sync IPC');

    // Advancing past 66ms fires exactly one steady-state sync.
    nowMs += PCM_RAF_SYNC_INTERVAL_MS - 30;
    video.currentTime += 0.036;
    for (const cb of [...activeTimers.values()]) cb();
    assert.equal(syncCount(), 2, 'timer sync fires once >=66ms elapsed');

    // Immediate transitions (ratechange, pause) bypass interval throttle even 5ms later.
    nowMs += 5;
    video.playbackRate = 1.5;
    video.dispatch('ratechange');
    assert.equal(syncCount(), 3, 'ratechange posts immediate sync');

    nowMs += 5;
    video.paused = true;
    video.dispatch('pause');
    assert.equal(syncCount(), 4, 'pause posts immediate sync');
    assert.equal(activeTimers.size, 0, 'pause clears steady-state sync timer');
  } finally {
    engine.dispose();
    globalThis.requestAnimationFrame = prevRaf;
    globalThis.setInterval = prevSetInterval;
    globalThis.clearInterval = prevClearInterval;
  }
});

test('PcmAudioEngine recovers from in-buffer seeking->seeked and non-downgrading stalled->timeupdate without permanent silence', async () => {
  const video = new SimpleMockVideo() as SimpleMockVideo & { seeking: boolean };
  video.seeking = false;
  video.readyState = 4;
  video.paused = false;
  video.currentTime = 10.0;
  const { engine, commands, state } = createMockPcmEngineHarness();

  await engine.init(video as unknown as HTMLVideoElement, 48_000, 2);
  commands.length = 0;

  // Scenario 1: In-buffer seek fires seeking -> seeked with readyState staying 4 (no 'canplay'/'playing').
  video.seeking = true;
  video.currentTime = 12.0;
  video.dispatch('seeking');
  const afterSeeking = commands[commands.length - 1];
  assert.deepEqual(afterSeeking, {
    kind: 'sync',
    videoTimeSec: 12.0,
    playing: false,
    playbackRate: 1,
  });

  video.seeking = false;
  const resumedBeforeSeeked = state.resumed;
  video.dispatch('seeked');
  assert.equal(state.resumed, resumedBeforeSeeked + 1);
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 12.0,
    playing: true,
    playbackRate: 1,
  });

  // Scenario 2: Non-downgrading 'stalled' pauses worklet without subsequent 'playing'; next 'timeupdate' recovers.
  video.dispatch('stalled');
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 12.0,
    playing: false,
    playbackRate: 1,
  });

  video.currentTime = 12.25;
  video.dispatch('timeupdate');
  assert.deepEqual(commands[commands.length - 1], {
    kind: 'sync',
    videoTimeSec: 12.25,
    playing: true,
    playbackRate: 1,
  });

  // Dispose posts { kind: 'dispose' } and detaches 'seeked' listener.
  engine.dispose();
  assert.deepEqual(commands[commands.length - 1], { kind: 'dispose' });
  assert.equal(video.listenerCount('seeked'), 0);
});

test('GobyPcmRingWorkletProcessor handles dispose by clearing buffers and returning false from process(), and reconfigureChannels disposes old node', async () => {
  // 1. Direct worklet processor verification.
  class FakeWorkletBase {
    readonly port = {
      onmessage: null as ((ev: MessageEvent<PcmWorkletCommand>) => void) | null,
    } as unknown as MessagePort;
    process(): boolean {
      return true;
    }
  }
  const ProcessorCtor = createPcmWorkletProcessorCtor(
    FakeWorkletBase as unknown as Parameters<typeof createPcmWorkletProcessorCtor>[0],
  );
  const proc = new ProcessorCtor({
    processorOptions: { channels: 2, sampleRate: 48_000, capacityFrames: 4800 },
  });

  // Push non-zero audio and start playback -> process() outputs audio and returns true.
  proc.port.onmessage!({
    data: {
      kind: 'push',
      channels: [new Float32Array(256).fill(0.5), new Float32Array(256).fill(-0.5)],
      frames: 256,
      ptsSec: 0,
      sampleRate: 48_000,
    },
  } as MessageEvent<PcmWorkletCommand>);
  proc.port.onmessage!({
    data: { kind: 'sync', videoTimeSec: 0, playing: true, playbackRate: 1 },
  } as MessageEvent<PcmWorkletCommand>);

  const activeOut = [new Float32Array(128), new Float32Array(128)];
  assert.equal(proc.process([], [activeOut], {}), true);
  approx(activeOut[0]![127]!, 0.5);

  // Send dispose -> process() zeroes output and returns false so Web Audio can GC the processor.
  proc.port.onmessage!({ data: { kind: 'dispose' } } as MessageEvent<PcmWorkletCommand>);
  assert.equal(proc.port.onmessage, null);
  const disposedOut = [new Float32Array(128).fill(1), new Float32Array(128).fill(1)];
  assert.equal(proc.process([], [disposedOut], {}), false);
  assert.equal(disposedOut[0]![0], 0);
  assert.equal(disposedOut[1]![127], 0);

  // 2. PcmAudioEngine.reconfigureChannels posts { kind: 'dispose' } to superseded node before disconnect.
  const nodeEvents: Array<{ nodeIdx: number; event: string }> = [];
  let nodeCount = 0;
  const engine = new PcmAudioEngine({
    createAudioContext: () => ({
      sampleRate: 48_000,
      state: 'running',
      destination: { maxChannelCount: 6 },
      audioWorklet: { async addModule() {} },
      createGain: () => ({ gain: { value: 1 }, connect() {}, disconnect() {} }),
      async resume() {},
      async close() {},
    }),
    createWorkletNode: () => {
      const idx = nodeCount++;
      return {
        port: {
          postMessage(msg) {
            nodeEvents.push({ nodeIdx: idx, event: `msg:${msg.kind}` });
          },
        },
        connect() {},
        disconnect() {
          nodeEvents.push({ nodeIdx: idx, event: 'disconnect' });
        },
      };
    },
    resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
  });

  const video = new SimpleMockVideo();
  await engine.init(video as unknown as HTMLVideoElement, 48_000, 2);
  nodeEvents.length = 0;

  assert.equal(engine.reconfigureChannels(6, 5.0), true);
  assert.deepEqual(
    nodeEvents.filter((e) => e.nodeIdx === 0),
    [
      { nodeIdx: 0, event: 'msg:dispose' },
      { nodeIdx: 0, event: 'disconnect' },
    ],
  );

  engine.dispose();
  assert.deepEqual(
    nodeEvents.filter((e) => e.nodeIdx === 1).slice(-2),
    [
      { nodeIdx: 1, event: 'msg:dispose' },
      { nodeIdx: 1, event: 'disconnect' },
    ],
  );
});

test('PcmAudioEngine configures genuine 5.1/7.1 destination.channelCount on init & reconfigureChannels and catches destination rejection safely', async () => {
  assert.equal(PCM_RING_DEFAULT_CAPACITY_SEC, 18);

  const destination: { maxChannelCount: number; channelCount?: number } = {
    maxChannelCount: 8,
    channelCount: 2,
  };
  const engine = new PcmAudioEngine({
    createAudioContext: () => ({
      sampleRate: 48_000,
      state: 'running',
      destination,
      audioWorklet: { async addModule() {} },
      createGain: () => ({ gain: { value: 1 }, connect() {}, disconnect() {} }),
      async resume() {},
      async close() {},
    }),
    createWorkletNode: () => ({
      port: { postMessage() {} },
      connect() {},
      disconnect() {},
    }),
    resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
  });

  const video = new SimpleMockVideo();
  await engine.init(video as unknown as HTMLVideoElement, 48_000, 6);
  assert.equal(engine.getChannels(), 6);
  assert.equal(destination.channelCount, 6, '5.1 track must set destination.channelCount=6');

  assert.equal(engine.reconfigureChannels(8, 2.0), true);
  assert.equal(engine.getChannels(), 8);
  assert.equal(destination.channelCount, 8, '7.1 upgrade must set destination.channelCount=8');
  engine.dispose();

  // Destination rejecting >2 channels must not crash init().
  const throwingDestination = {
    maxChannelCount: 6,
    set channelCount(_val: number) {
      throw new DOMException('NotSupportedError', 'NotSupportedError');
    },
  };
  const safeEngine = new PcmAudioEngine({
    createAudioContext: () => ({
      sampleRate: 48_000,
      state: 'running',
      destination: throwingDestination,
      audioWorklet: { async addModule() {} },
      createGain: () => ({ gain: { value: 1 }, connect() {}, disconnect() {} }),
      async resume() {},
      async close() {},
    }),
    createWorkletNode: () => ({
      port: { postMessage() {} },
      connect() {},
      disconnect() {},
    }),
    resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
  });
  await safeEngine.init(video as unknown as HTMLVideoElement, 48_000, 6);
  assert.equal(safeEngine.getChannels(), 6);
  safeEngine.dispose();
});

test('PcmAudioEngine resumes AudioContext on unmute, statechange interruption, and timeupdate, removes statechange listener on dispose, syncs bufferedStartSec on seeked, and cleans aborted waitForBudget waiters', async () => {
  const ctxListeners = new Map<string, Set<() => void>>();
  let ctxState = 'suspended';
  let resumeCalls = 0;

  const engine = new PcmAudioEngine({
    createAudioContext: () => ({
      sampleRate: 48_000,
      get state() {
        return ctxState;
      },
      destination: { maxChannelCount: 2 },
      audioWorklet: { async addModule() {} },
      createGain: () => ({ gain: { value: 1 }, connect() {}, disconnect() {} }),
      addEventListener(type, fn) {
        if (!ctxListeners.has(type)) ctxListeners.set(type, new Set());
        ctxListeners.get(type)!.add(fn);
      },
      removeEventListener(type, fn) {
        ctxListeners.get(type)?.delete(fn);
      },
      async resume() {
        resumeCalls += 1;
        ctxState = 'running';
      },
      async close() {},
    }),
    createWorkletNode: () => ({
      port: { postMessage() {} },
      connect() {},
      disconnect() {},
    }),
    resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
  });

  const video = new SimpleMockVideo();
  video.paused = false;
  video.muted = true;
  video.readyState = 4;
  await engine.init(video as unknown as HTMLVideoElement, 48_000, 2);
  try {
    const initialResumes = resumeCalls;

    // 1. Unmute while playing triggers resumeContextIfNeeded().
    ctxState = 'suspended';
    video.muted = false;
    video.dispatch('volumechange');
    assert.equal(resumeCalls, initialResumes + 1);

    // 2. OS interruption ('interrupted' / 'suspended') triggers statechange recovery while active.
    ctxState = 'interrupted';
    for (const fn of ctxListeners.get('statechange') ?? []) fn();
    assert.equal(resumeCalls, initialResumes + 2);
    assert.equal(ctxState, 'running');

    // 3. timeupdate while playing and ctx.state !== 'running' also recovers.
    ctxState = 'suspended';
    video.dispatch('timeupdate');
    assert.equal(resumeCalls, initialResumes + 3);

    // 4. Forward buffered seek to 15s immediately advances bufferedStartSec to 15s on seeked
    //    (no 0.1s lag) so a quick backward scrub to 12s knows [10s, 15s) was discarded!
    engine.appendPcmSegment({
      channels: [new Float32Array(48_000 * 8), new Float32Array(48_000 * 8)],
      frames: 48_000 * 8,
      sampleRate: 48_000,
      ptsSec: 10.0,
    });
    video.currentTime = 15.0;
    video.dispatch('seeked');
    const br = engine.getBufferedTimeRanges();
    assert.equal(br.length, 1);
    assert.equal(br.start(0), 15.0);
    assert.equal(br.end(0), 18.0);

    // 5. Aborting waitForBudget removes the waiter closure cleanly (no leak).
    engine.appendPcmSegment({
      channels: [new Float32Array(48_000 * 6), new Float32Array(48_000 * 6)],
      frames: 48_000 * 6,
      sampleRate: 48_000,
      ptsSec: 18.0,
    });
    const ac1 = new AbortController();
    const wait1 = engine.waitForBudget(() => false, ac1.signal);
    await Promise.resolve();
    ac1.abort();
    await wait1;
    const wakeArr = (engine as unknown as { backpressureWake: Array<() => void> }).backpressureWake;
    assert.equal(wakeArr.length, 0, 'aborted waitForBudget waiter must be removed from backpressureWake');
  } finally {
    // 6. dispose() removes statechange listener from AudioContext.
    engine.dispose();
  }
  assert.equal(ctxListeners.get('statechange')?.size ?? 0, 0);
});

test('PcmRingBuffer mid-stream sample-rate switch flushes old-rate frames, resizes capacity proportionally, arms anti-click fade, and preserves pitch & PTS', () => {
  // Ring starts at 48 kHz with 2.0s capacity (96,000 frames) targeting a 48 kHz worklet.
  const ring = new PcmRingBuffer(2, 96_000, 48_000, 48_000);
  const oldTone = makeSineWave(440, 48_000, 0.5);
  ring.push([oldTone, oldTone], 10.0, 48_000);
  assert.equal(ring.getAvailableFrames(), 24_000);
  approx(ring.getWritePtsSec(), 10.5);

  // Mid-stream switch to 44.1 kHz at PTS 10.5s: old 48 kHz frames must be flushed
  // instead of played at wrong pitch or corrupting expectedWritePts!
  const newTone = makeSineWave(440, 44_100, 0.5);
  ring.push([newTone, newTone], 10.5, 44_100);
  assert.equal(ring.getSampleRate(), 44_100);
  assert.equal(ring.getCapacityFrames(), 88_200, 'capacity must resize proportionally to 2.0s @ 44.1 kHz');
  assert.equal(ring.getAvailableFrames(), 22_050, 'old 48 kHz frames must be flushed');
  assert.equal(ring.getPendingFadeFrames(), PCM_ANTI_CLICK_FADE_FRAMES);
  approx(ring.getReadPtsSec(), 10.5, 1e-4);
  approx(ring.getWritePtsSec(), 11.0, 1e-4);

  // Subsequent 44.1 kHz segment at 11.0s appends contiguously with zero gap/overlap.
  const nextTone = makeSineWave(440, 44_100, 0.5);
  ring.push([nextTone, nextTone], 11.0, 44_100);
  assert.equal(ring.getAvailableFrames(), 44_100);
  approx(ring.getWritePtsSec(), 11.5, 1e-4);

  // Rendered output on 48 kHz worklet maintains exact 440 Hz pitch!
  const outFrames = 38_400; // 0.8s @ 48 kHz
  const rendered = new Float32Array(outFrames);
  const qL = new Float32Array(128);
  const qR = new Float32Array(128);
  for (let off = 0; off < outFrames; off += 128) {
    ring.pullWithRate([qL, qR], 1.0, 128);
    rendered.set(qL, off);
  }
  const freq = estimateFrequencyHz(rendered.subarray(256), 48_000);
  approx(freq, 440, 1.5, `expected 440 Hz after mid-stream SR switch, got ${freq} Hz`);
});

test('NativeMediaFramePlayer Direct-PCM: calls endOfStream when video finishes while audio is still buffered, jumps non-zero start PTS gap on PCM append, and skips video re-fetch on short rewind (OPT-1)', async () => {
  const origFetch = globalThis.fetch;
  const origCreateUrl = URL.createObjectURL;
  const origRevokeUrl = URL.revokeObjectURL;

  const videoFetches: string[] = [];
  const audioFetches: string[] = [];
  let endOfStreamCalls = 0;
  let releaseAudioSeg1!: () => void;
  let audioSeg1Started!: () => void;
  const audioSeg1StartedP = new Promise<void>((r) => {
    audioSeg1Started = r;
  });

  // Minimal fake MSE + Video harness for Direct-PCM integration.
  class FakeRanges implements TimeRanges {
    private readonly spans: Array<[number, number]>;
    constructor(spans: Array<[number, number]>) {
      this.spans = spans;
    }
    get length() {
      return this.spans.length;
    }
    start(i: number) {
      return this.spans[i]![0];
    }
    end(i: number) {
      return this.spans[i]![1];
    }
  }
  class FakeSB extends EventTarget {
    mode: AppendMode = 'segments';
    updating = false;
    timestampOffset = 0;
    appendWindowStart = 0;
    appendWindowEnd = Number.POSITIVE_INFINITY;
    spans: Array<[number, number]> = [];
    get buffered(): TimeRanges {
      return new FakeRanges(this.spans);
    }
    abort() {}
    remove() {
      this.updating = true;
      queueMicrotask(() => {
        this.updating = false;
        this.dispatchEvent(new Event('updateend'));
      });
    }
    appendBuffer(data: BufferSource) {
      const bytes =
        data instanceof ArrayBuffer
          ? new Uint8Array(data)
          : new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
      if (bytes.byteLength > 8) {
        // Non-init video segment covers [0.042, 20.0]
        this.spans = [[0.042, 20.0]];
      }
      this.updating = true;
      queueMicrotask(() => {
        this.updating = false;
        this.dispatchEvent(new Event('updateend'));
      });
    }
  }
  class FakeMS extends EventTarget {
    readyState: ReadyState = 'open';
    duration = NaN;
    static isTypeSupported() {
      return true;
    }
    addSourceBuffer() {
      return new FakeSB();
    }
    endOfStream() {
      endOfStreamCalls += 1;
      this.readyState = 'ended';
    }
  }
  const msHolder: { current: FakeMS | null } = { current: null };
  class TrackingMS extends FakeMS {
    constructor() {
      super();
      msHolder.current = this;
    }
  }

  URL.createObjectURL = () => 'blob:pcm-integration-test';
  URL.revokeObjectURL = () => {};

  const makeBox = (type: string, bodyLen: number): Uint8Array => {
    const out = new Uint8Array(8 + bodyLen);
    const dv = new DataView(out.buffer);
    dv.setUint32(0, out.byteLength, false);
    for (let i = 0; i < 4; i += 1) out[4 + i] = type.charCodeAt(i);
    return out;
  };
  const moof = makeBox('moof', 4);
  const mdat = makeBox('mdat', 8);
  const videoSeg = new Uint8Array(moof.length + mdat.length);
  videoSeg.set(moof, 0);
  videoSeg.set(mdat, moof.length);

  let audioSeg0Count = 0;
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    if (url.includes('/video/init.mp4')) {
      return new Response(new Uint8Array([0, 0, 0, 8, 0x66, 0x74, 0x79, 0x70]), { status: 200 });
    }
    if (url.includes('/video/seg/')) {
      videoFetches.push(url);
      return new Response(videoSeg, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1', 'X-Goby-Seg-End-MS': '20000' },
      });
    }
    audioFetches.push(url);
    if (url.includes('/raw-audio/seg/0.gbra') || url.includes('/raw-audio/at.gbra')) {
      audioSeg0Count += 1;
      const idx = url.includes('from_ms=5000') ? 5 : 0;
      return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]), {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '2', 'X-Goby-Seg-End-MS': '10000' },
      });
    }
    // Audio seg 1 stays pending so audio track is still pumping when video reaches EOS!
    audioSeg1Started();
    return await new Promise<Response>((res, rej) => {
      init?.signal?.addEventListener('abort', () => rej(new DOMException('Aborted', 'AbortError')));
      releaseAudioSeg1 = () =>
        res(
          new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, 1]), {
            status: 200,
            headers: { 'X-Goby-Seg-Index': '1', 'X-Goby-Seg-Count': '2', 'X-Goby-Seg-End-MS': '20000' },
          }),
        );
    });
  }) as typeof fetch;

  try {
    const video = new SimpleMockVideo();
    video.currentTime = 0;
    video.paused = false;
    video.readyState = 4;

    const manifest: NativeStreamManifestDTO = {
      duration_ms: 20_000,
      grid_duration_ms: 10_000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/video/init.mp4',
        segment_url_template: '/media/v1/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'ac-3',
        init_url: '',
        segment_url_template: '/media/v1/raw-audio/seg/{index}.gbra',
        seek_url_template: '/media/v1/raw-audio/at.gbra?from_ms={ms}',
        wasm_raw: true,
        channels: 6,
      },
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        rapidSeekDebounceMs: 0,
        wasmAudioDecoder: {
          directPcmSupported: true,
          async transcode() {
            throw new Error('unused');
          },
          async decodePcm(gbra) {
            const tag = gbra[4]!;
            const ptsMs = tag === 5 ? 5000 : tag === 1 ? 10_042 : 42;
            const frames = 48_000 * 4; // 4s per segment
            return {
              channels: Array.from({ length: 6 }, () => new Float32Array(frames)),
              frames,
              sampleRate: 48_000,
              firstPtsMs: ptsMs,
            };
          },
          reset() {},
          destroy() {},
        },
        pcmAudioEngineFactory: () =>
          new PcmAudioEngine({
            createAudioContext: () => ({
              sampleRate: 48_000,
              state: 'running',
              destination: { maxChannelCount: 6 },
              audioWorklet: { async addModule() {} },
              createGain: () => ({ gain: { value: 1 }, connect() {}, disconnect() {} }),
              async resume() {},
              async close() {},
            }),
            createWorkletNode: () => ({
              port: { postMessage() {} },
              connect() {},
              disconnect() {},
            }),
            resolveWorkletModuleUrl: async () => '/assets/audioWorkletProcessor.js',
          }),
      },
      { kind: 'standard', ctor: TrackingMS as unknown as typeof MediaSource } as DetectedMseEngine,
    );

    try {
      player.attach();
      assert.ok(msHolder.current);
      msHolder.current.dispatchEvent(new Event('sourceopen'));

      await audioSeg1StartedP;
      await waitFor(() => endOfStreamCalls === 1);

      // 1. P0: Video reached EOS while Direct-PCM audio seg 1 was still in-flight -> endOfStream() fired immediately!
      assert.equal(endOfStreamCalls, 1);
      // 2. P1: Non-zero 42ms start PTS was jumped when Direct-PCM audio seg 0 appended!
      assert.ok(video.currentTime > 0.04 && video.currentTime < 0.1, `expected gap jump from 0 to ~0.052, got ${video.currentTime}`);
      assert.equal(videoFetches.length, 1);

      // 3. OPT-1: Short seek to 5.0s where video is buffered [0.042, 20.0] and Direct-PCM audio [0.042, 4.042] misses:
      //    ONLY audio re-fetches, video MUST NOT re-fetch!
      const audioFetchesBeforeSeek = audioSeg0Count;
      video.currentTime = 5.0;
      video.dispatch('seeking');
      await waitFor(() => audioSeg0Count > audioFetchesBeforeSeek);
      assert.equal(videoFetches.length, 1, 'video MUST NOT re-fetch on Direct-PCM-only short seek');
      assert.ok(
        audioFetches.some((u) => u.includes('from_ms=5000')),
        `expected audio seek fetch at 5000ms, got ${JSON.stringify(audioFetches)}`,
      );
    } finally {
      releaseAudioSeg1?.();
      player.destroy();
    }
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateUrl;
    URL.revokeObjectURL = origRevokeUrl;
  }
});



