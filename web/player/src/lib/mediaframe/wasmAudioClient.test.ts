import assert from 'node:assert/strict';
import test from 'node:test';
import type { GobyAudioWasmModule } from './wasmAudioWorker.ts';
import {
  WasmAudioWorkerClient,
  acquireSharedWasmAudioDecoder,
  releaseSharedWasmAudioDecoder,
} from './wasmAudioClient.ts';

// Two valid 48kHz stereo 192kbps AC-3 frames (768 bytes each, 1536 samples/frame = 3072 samples total).
const AC3_SAMPLE_B64 =
  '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';

function readFourCC(buf: Uint8Array, off: number): string {
  return String.fromCharCode(buf[off]!, buf[off + 1]!, buf[off + 2]!, buf[off + 3]!);
}

function findFourCC(buf: Uint8Array, tag: string): number {
  for (let i = 4; i <= buf.byteLength - 4; i += 1) {
    if (readFourCC(buf, i) === tag) {
      return i - 4;
    }
  }
  return -1;
}

function buildGbraSegment(opts: {
  codecTag: number;
  srcChannels: number;
  sampleRate: number;
  timescale: number;
  baseDecodeTime: bigint;
  packets: readonly Uint8Array[];
}): Uint8Array {
  let payloadBytes = 0;
  for (const p of opts.packets) {
    payloadBytes += 8 + p.byteLength;
  }
  const out = new Uint8Array(32 + payloadBytes);
  const view = new DataView(out.buffer);
  out.set([0x47, 0x42, 0x52, 0x41, 1, opts.codecTag], 0); // "GBRA", v1, codec_tag
  view.setUint16(6, opts.srcChannels, false);
  view.setUint32(8, opts.sampleRate, false);
  view.setUint32(12, opts.timescale, false);
  view.setBigUint64(16, opts.baseDecodeTime, false);
  view.setUint32(24, opts.packets.length, false);
  view.setUint32(28, 0, false); // cfg_len
  let pos = 32;
  for (const pkt of opts.packets) {
    view.setUint32(pos, 1536, false); // duration placeholder
    view.setUint32(pos + 4, pkt.byteLength, false);
    out.set(pkt, pos + 8);
    pos += 8 + pkt.byteLength;
  }
  return out;
}

async function loadRealWasmModule(): Promise<GobyAudioWasmModule> {
  const factoryUrl = new URL('../../assets/wasm/goby_audio.mjs', import.meta.url);
  const factory = (await import(factoryUrl.href)) as {
    default: () => Promise<GobyAudioWasmModule>;
  };
  return factory.default();
}

test('acquireSharedWasmAudioDecoder reuses pooled client only when both moduleUrl and binaryUrl match', () => {
  const first = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v1.wasm');
  assert.equal(first.moduleUrl, '/assets/goby_audio.mjs');
  assert.equal(first.binaryUrl, '/assets/goby_audio-v1.wasm');
  releaseSharedWasmAudioDecoder(first);

  // Same moduleUrl, different binaryUrl -> MUST NOT reuse pooled client.
  const diffBin = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v2.wasm');
  assert.notEqual(diffBin, first);
  assert.equal(diffBin.binaryUrl, '/assets/goby_audio-v2.wasm');
  diffBin.destroy();

  // Different moduleUrl, same binaryUrl -> MUST NOT reuse pooled client.
  const diffMod = acquireSharedWasmAudioDecoder('/assets/goby_audio-v2.mjs', '/assets/goby_audio-v1.wasm');
  assert.notEqual(diffMod, first);
  diffMod.destroy();

  // Matching both moduleUrl and binaryUrl -> reuses the pooled client.
  const reused = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v1.wasm');
  assert.equal(reused, first);
  reused.destroy();

  // Destroyed client released back to pool is never reused.
  releaseSharedWasmAudioDecoder(reused);
  const fresh = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v1.wasm');
  assert.notEqual(fresh, reused);
  fresh.destroy();
});

test('real WASM goby_audio_build_flac_init writes valid CMAF fLaC/dfLa init and 0 samplerate for >65535Hz', async () => {
  const mod = await loadRealWasmModule();
  const ctx = mod._goby_audio_create();
  assert.ok(ctx !== 0);

  const streaminfo = new Uint8Array(34).fill(0x22);
  const siPtr = mod._malloc(34);
  assert.ok(siPtr !== 0);

  try {
    mod.HEAPU8.set(streaminfo, siPtr);

    // 96kHz 5.1 24-bit: AudioSampleEntry 16.16 samplerate MUST be 0.
    const len96k = mod._goby_audio_build_flac_init(ctx, 96_000, 6, 24, siPtr, 34);
    assert.equal(len96k, 611);
    const ptr96k = mod._goby_audio_init_ptr(ctx);
    const init96k = mod.HEAPU8.slice(ptr96k, ptr96k + len96k);
    const view96 = new DataView(init96k.buffer);
    const ftypLen = view96.getUint32(0, false);
    assert.equal(readFourCC(init96k, 4), 'ftyp');
    assert.equal(readFourCC(init96k, ftypLen + 4), 'moov');
    assert.equal(ftypLen + view96.getUint32(ftypLen, false), init96k.byteLength);

    const flacOff96 = findFourCC(init96k, 'fLaC');
    assert.ok(flacOff96 > 0, 'expected fLaC AudioSampleEntry box');
    assert.equal(view96.getUint16(flacOff96 + 8 + 16, false), 6);
    assert.equal(view96.getUint16(flacOff96 + 8 + 18, false), 24);
    assert.equal(view96.getUint32(flacOff96 + 8 + 24, false), 0);

    const dflaOff96 = findFourCC(init96k, 'dfLa');
    assert.ok(dflaOff96 > flacOff96, 'expected dfLa box inside fLaC');
    assert.equal(view96.getUint32(dflaOff96 + 12, false), 0x80000022);
    assert.deepEqual(init96k.subarray(dflaOff96 + 16, dflaOff96 + 50), streaminfo);

    // 48kHz stereo 16-bit: AudioSampleEntry encodes 48000 << 16 in 16.16 fixed point.
    const len48k = mod._goby_audio_build_flac_init(ctx, 48_000, 2, 16, siPtr, 34);
    assert.equal(len48k, 611);
    const init48k = mod.HEAPU8.slice(ptr96k, ptr96k + len48k);
    const view48 = new DataView(init48k.buffer);
    const flacOff48 = findFourCC(init48k, 'fLaC');
    assert.ok(flacOff48 > 0);
    assert.equal(view48.getUint32(flacOff48 + 8 + 24, false), (48_000 << 16) >>> 0);
  } finally {
    mod._free(siPtr);
    mod._goby_audio_destroy(ctx);
  }
});

test('real WASM goby_audio_transcode_gbra emits spec-compliant FLAC CMAF ftyp+moov and moof+mdat directly', async () => {
  const mod = await loadRealWasmModule();
  const ctx = mod._goby_audio_create();
  assert.ok(ctx !== 0);

  const rawAc3 = Uint8Array.from(Buffer.from(AC3_SAMPLE_B64, 'base64'));
  assert.equal(rawAc3.byteLength, 1536);
  const frame0 = rawAc3.subarray(0, 768);
  const frame1 = rawAc3.subarray(768, 1536);

  // Segment 1 at baseDecodeTime = 192000 (4.0s at 48kHz), needInit = 1, sequenceNumber = 1
  const gbra1 = buildGbraSegment({
    codecTag: 1, // AC-3
    srcChannels: 2,
    sampleRate: 48_000,
    timescale: 48_000,
    baseDecodeTime: 192_000n,
    packets: [frame0, frame1],
  });
  // Segment 2 continuing seamlessly, needInit = 0, flushEof = 1, sequenceNumber = 2
  const gbra2 = buildGbraSegment({
    codecTag: 1,
    srcChannels: 2,
    sampleRate: 48_000,
    timescale: 48_000,
    baseDecodeTime: 195_072n,
    packets: [frame0, frame1],
  });
  // Removed dead codec tag 6 (FLAC) must fail cleanly with -4 (no decoder).
  const gbraDeadTag = buildGbraSegment({
    codecTag: 6,
    srcChannels: 2,
    sampleRate: 48_000,
    timescale: 48_000,
    baseDecodeTime: 0n,
    packets: [frame0],
  });

  const inPtr = mod._malloc(Math.max(gbra1.byteLength, gbra2.byteLength));
  assert.ok(inPtr !== 0);

  try {
    mod.HEAPU8.set(gbra1, inPtr);
    const mediaLen1 = mod._goby_audio_transcode_gbra(ctx, inPtr, gbra1.byteLength, 1, 2, 1, 0, 1);
    assert.ok(mediaLen1 > 0, `expected positive media segment bytes, got ${mediaLen1}`);

    // Verify init segment (ftyp + moov)
    const initLen1 = mod._goby_audio_init_len(ctx);
    assert.equal(initLen1, 611);
    const initPtr1 = mod._goby_audio_init_ptr(ctx);
    const init1 = mod.HEAPU8.slice(initPtr1, initPtr1 + initLen1);
    const initView = new DataView(init1.buffer);
    const ftypLen = initView.getUint32(0, false);
    assert.equal(readFourCC(init1, 4), 'ftyp');
    assert.equal(readFourCC(init1, ftypLen + 4), 'moov');
    assert.equal(ftypLen + initView.getUint32(ftypLen, false), init1.byteLength);
    assert.ok(findFourCC(init1, 'fLaC') > 0);
    assert.ok(findFourCC(init1, 'dfLa') > 0);
    assert.ok(findFourCC(init1, 'mvex') > 0);

    // Verify media segment 1 (moof + mdat)
    assert.equal(mod._goby_audio_media_len(ctx), mediaLen1);
    const mediaPtr1 = mod._goby_audio_media_ptr(ctx);
    const seg1 = mod.HEAPU8.slice(mediaPtr1, mediaPtr1 + mediaLen1);
    const seg1View = new DataView(seg1.buffer);
    const moof1Len = seg1View.getUint32(0, false);
    assert.equal(readFourCC(seg1, 4), 'moof');
    assert.equal(readFourCC(seg1, moof1Len + 4), 'mdat');
    assert.equal(moof1Len + seg1View.getUint32(moof1Len, false), seg1.byteLength);

    // Inspect mfhd, tfhd, tfdt v1, trun
    const mfhdOff = findFourCC(seg1, 'mfhd');
    assert.equal(seg1View.getUint32(mfhdOff + 12, false), 1);

    const tfhdOff = findFourCC(seg1, 'tfhd');
    assert.equal(seg1View.getUint32(tfhdOff + 8, false), 0x00020000);
    assert.equal(seg1View.getUint32(tfhdOff + 12, false), 1);

    const tfdtOff = findFourCC(seg1, 'tfdt');
    assert.equal(seg1View.getUint32(tfdtOff + 8, false), 0x01000000); // v1
    assert.equal(seg1View.getBigUint64(tfdtOff + 12, false), 192_000n);

    const trunOff = findFourCC(seg1, 'trun');
    assert.equal(seg1View.getUint32(trunOff + 8, false), 0x00000301);
    const sampleCount1 = seg1View.getUint32(trunOff + 12, false);
    assert.ok(sampleCount1 >= 2, `expected >=2 FLAC frames from 3072 samples, got ${sampleCount1}`);
    const dataOffset1 = seg1View.getUint32(trunOff + 16, false);
    assert.equal(dataOffset1, moof1Len + 8);

    // Sum sample durations & sizes and verify first FLAC frame starts with sync code 0xFFF8
    let totalDur1 = 0n;
    let totalSize1 = 0;
    for (let i = 0; i < sampleCount1; i += 1) {
      totalDur1 += BigInt(seg1View.getUint32(trunOff + 20 + i * 8, false));
      totalSize1 += seg1View.getUint32(trunOff + 24 + i * 8, false);
    }
    assert.equal(totalSize1, seg1.byteLength - (moof1Len + 8));
    assert.equal(seg1[moof1Len + 8], 0xff);
    assert.equal((seg1[moof1Len + 9]! & 0xfc), 0xf8);

    // Segment 2 (needInit = 0, flushEof = 1) reuses swr_buf and advances tfdt continuously
    mod.HEAPU8.set(gbra2, inPtr);
    const mediaLen2 = mod._goby_audio_transcode_gbra(ctx, inPtr, gbra2.byteLength, 2, 2, 0, 1, 0);
    assert.ok(mediaLen2 > 0);
    assert.equal(mod._goby_audio_init_len(ctx), 0);
    const mediaPtr2 = mod._goby_audio_media_ptr(ctx);
    const seg2 = mod.HEAPU8.slice(mediaPtr2, mediaPtr2 + mediaLen2);
    const seg2View = new DataView(seg2.buffer);
    const mfhd2Off = findFourCC(seg2, 'mfhd');
    assert.equal(seg2View.getUint32(mfhd2Off + 12, false), 2);
    const tfdt2Off = findFourCC(seg2, 'tfdt');
    assert.equal(seg2View.getBigUint64(tfdt2Off + 12, false), 192_000n + totalDur1);

    // Verify EOF flush drains decoder + swr + FIFO + FLAC encoder with zero dropped samples
    // (2 segments * 2 AC-3 frames * 1536 samples/frame = 6144 samples total).
    const trun2Off = findFourCC(seg2, 'trun');
    const sampleCount2 = seg2View.getUint32(trun2Off + 12, false);
    const moof2Len = seg2View.getUint32(0, false);
    let totalDur2 = 0n;
    let totalSize2 = 0;
    for (let i = 0; i < sampleCount2; i += 1) {
      totalDur2 += BigInt(seg2View.getUint32(trun2Off + 20 + i * 8, false));
      totalSize2 += seg2View.getUint32(trun2Off + 24 + i * 8, false);
    }
    assert.equal(totalSize2, seg2.byteLength - (moof2Len + 8));
    assert.equal(totalDur1 + totalDur2, 6144n, 'EOF flush must preserve all 6144 trailing samples');

    // Dead codec tag 6 is rejected cleanly
    mod.HEAPU8.set(gbraDeadTag, inPtr);
    const errCode = mod._goby_audio_transcode_gbra(ctx, inPtr, gbraDeadTag.byteLength, 3, 2, 1, 0, 1);
    assert.equal(errCode, -4);
  } finally {
    mod._free(inPtr);
    mod._goby_audio_destroy(ctx);
  }
});

test('WasmAudioWorkerClient.reset() rejects and clears pending transcode promises with AbortError', async () => {
  const prevWorker = (globalThis as { Worker?: unknown }).Worker;
  const posted: Array<{ readonly id: number; readonly kind: string; readonly epoch?: number }> = [];
  let activeWorker: { onmessage: ((ev: MessageEvent) => void) | null } | null = null;

  class MockAudioWorker {
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    constructor() {
      activeWorker = this;
    }
    postMessage(msg: { readonly id: number; readonly kind: string; readonly epoch?: number }): void {
      posted.push(msg);
    }
    terminate(): void {}
  }

  (globalThis as { Worker?: unknown }).Worker = MockAudioWorker;
  const client = new WasmAudioWorkerClient('/assets/goby_audio.mjs', '/assets/goby_audio.wasm');
  try {
    const p1 = client.transcode(new Uint8Array([1, 2, 3, 4]), {
      sequenceNumber: 1,
      targetChannels: 2,
      reset: true,
      flushEof: false,
      needInit: true,
    });
    const p2 = client.transcode(new Uint8Array([5, 6, 7, 8]), {
      sequenceNumber: 2,
      targetChannels: 2,
      reset: false,
      flushEof: false,
      needInit: false,
    });

    // Rapid seek triggers reset() before worker replies to p1/p2.
    client.reset();

    await assert.rejects(p1, (err: unknown) => err instanceof Error && err.name === 'AbortError');
    await assert.rejects(p2, (err: unknown) => err instanceof Error && err.name === 'AbortError');
    assert.ok(posted.some((m) => m.kind === 'reset' && m.epoch === 1));

    // Client remains healthy and accepts subsequent transcodes in the new epoch.
    assert.equal(client.isHealthy(), true);
    const p3 = client.transcode(new Uint8Array([9, 10]), {
      sequenceNumber: 3,
      targetChannels: 2,
      reset: true,
      flushEof: true,
      needInit: true,
    });
    const req3 = posted[posted.length - 1]!;
    assert.equal(req3.kind, 'transcode');
    assert.equal(req3.epoch, 1);

    activeWorker!.onmessage!({
      data: { id: req3.id, ok: true, mediaSegment: new Uint8Array([0xaa, 0xbb]).buffer },
    } as MessageEvent);
    const res3 = await p3;
    assert.deepEqual(Array.from(res3.mediaSegment ?? []), [0xaa, 0xbb]);
  } finally {
    client.destroy();
    if (prevWorker === undefined) {
      delete (globalThis as { Worker?: unknown }).Worker;
    } else {
      (globalThis as { Worker?: unknown }).Worker = prevWorker;
    }
  }
});

test('WasmAudioWorkerClient.transcodeStream aborts pending stream-begin, stream-feed, and stream-finish on AbortSignal', async () => {
  const prevWorker = (globalThis as { Worker?: unknown }).Worker;
  const posted: Array<{ readonly id: number; readonly kind: string }> = [];
  let activeWorker: { onmessage: ((ev: MessageEvent) => void) | null } | null = null;

  class HangingMockWorker {
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    constructor() {
      activeWorker = this;
    }
    postMessage(msg: { readonly id: number; readonly kind: string }): void {
      posted.push(msg);
    }
    terminate(): void {}
  }

  (globalThis as { Worker?: unknown }).Worker = HangingMockWorker;
  const client = new WasmAudioWorkerClient('/assets/goby_audio.mjs', '/assets/goby_audio.wasm');
  try {
    // 1. Abort during stream-begin.
    const ac1 = new AbortController();
    const body1 = new ReadableStream<Uint8Array>({
      start(c) {
        c.enqueue(new Uint8Array([1, 2, 3, 4]));
        c.close();
      },
    });
    const p1 = client.transcodeStream(body1, {
      sequenceNumber: 1,
      targetChannels: 2,
      reset: true,
      flushEof: false,
      needInit: true,
      signal: ac1.signal,
      onFragment: () => undefined,
    });
    assert.equal(posted[0]?.kind, 'stream-begin');
    ac1.abort();
    await assert.rejects(p1, (err: unknown) => err instanceof Error && err.name === 'AbortError');

    // 2. Abort during stream-feed.
    const ac2 = new AbortController();
    const body2 = new ReadableStream<Uint8Array>({
      start(c) {
        c.enqueue(new Uint8Array([5, 6, 7, 8]));
        c.close();
      },
    });
    const p2 = client.transcodeStream(body2, {
      sequenceNumber: 2,
      targetChannels: 2,
      reset: false,
      flushEof: true,
      needInit: false,
      signal: ac2.signal,
      onFragment: () => undefined,
    });
    const beginReq2 = posted[posted.length - 1]!;
    assert.equal(beginReq2.kind, 'stream-begin');
    activeWorker!.onmessage!({ data: { id: beginReq2.id, ok: true } } as MessageEvent);
    await new Promise((r) => setTimeout(r, 5));
    const feedReq2 = posted[posted.length - 1]!;
    assert.equal(feedReq2.kind, 'stream-feed');
    ac2.abort();
    await assert.rejects(p2, (err: unknown) => err instanceof Error && err.name === 'AbortError');

    // 3. Abort during stream-finish.
    const ac3 = new AbortController();
    const body3 = new ReadableStream<Uint8Array>({
      start(c) {
        c.enqueue(new Uint8Array([9, 10]));
        c.close();
      },
    });
    const p3 = client.transcodeStream(body3, {
      sequenceNumber: 3,
      targetChannels: 2,
      reset: false,
      flushEof: true,
      needInit: false,
      signal: ac3.signal,
      onFragment: () => undefined,
    });
    const beginReq3 = posted[posted.length - 1]!;
    activeWorker!.onmessage!({ data: { id: beginReq3.id, ok: true } } as MessageEvent);
    await new Promise((r) => setTimeout(r, 5));
    const feedReq3 = posted[posted.length - 1]!;
    assert.equal(feedReq3.kind, 'stream-feed');
    activeWorker!.onmessage!({ data: { id: feedReq3.id, ok: true } } as MessageEvent);
    await new Promise((r) => setTimeout(r, 5));
    const finishReq3 = posted[posted.length - 1]!;
    assert.equal(finishReq3.kind, 'stream-finish');
    ac3.abort();
    await assert.rejects(p3, (err: unknown) => err instanceof Error && err.name === 'AbortError');
  } finally {
    client.destroy();
    if (prevWorker === undefined) {
      delete (globalThis as { Worker?: unknown }).Worker;
    } else {
      (globalThis as { Worker?: unknown }).Worker = prevWorker;
    }
  }
});

test('WasmAudioWorkerClient marks itself unhealthy on prewarm/init failure so releaseSharedWasmAudioDecoder discards broken workers', async () => {
  const prevWorker = (globalThis as { Worker?: unknown }).Worker;
  let terminateCalls = 0;
  let activeWorker: { onmessage: ((ev: MessageEvent) => void) | null } | null = null;
  const posted: Array<{ readonly id: number; readonly kind: string }> = [];

  class FailingInitMockWorker {
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    constructor() {
      activeWorker = this;
    }
    postMessage(msg: { readonly id: number; readonly kind: string }): void {
      posted.push(msg);
    }
    terminate(): void {
      terminateCalls += 1;
    }
  }

  (globalThis as { Worker?: unknown }).Worker = FailingInitMockWorker;
  try {
    // Case A: prewarm returns ok: false -> client marked unhealthy and destroyed on release.
    const c1 = acquireSharedWasmAudioDecoder('/assets/fail.mjs', '/assets/fail.wasm');
    c1.prewarm();
    const prewarmWait = c1.waitForPrewarm(500);
    const req1 = posted[posted.length - 1]!;
    assert.equal(req1.kind, 'prewarm');
    activeWorker!.onmessage!({
      data: { id: req1.id, ok: false, error: 'HTTP 503 fetching goby_audio.wasm', initFailed: true },
    } as MessageEvent);
    await prewarmWait;
    assert.equal(c1.isHealthy(), false);
    releaseSharedWasmAudioDecoder(c1);
    assert.equal(terminateCalls, 1, 'broken worker must be terminated instead of pooled');

    // Subsequent acquire creates a fresh healthy client instead of reusing the broken one.
    const c2 = acquireSharedWasmAudioDecoder('/assets/fail.mjs', '/assets/fail.wasm');
    assert.notEqual(c2, c1);
    assert.equal(c2.isHealthy(), true);

    // Case B: transcode fails with initFailed: true -> client marked unhealthy and discarded.
    const p = c2.transcode(new Uint8Array([1, 2, 3]), {
      sequenceNumber: 1,
      targetChannels: 2,
      reset: true,
      flushEof: false,
      needInit: true,
    });
    const req2 = posted[posted.length - 1]!;
    activeWorker!.onmessage!({
      data: { id: req2.id, ok: false, error: 'WASM compile failed', initFailed: true },
    } as MessageEvent);
    await assert.rejects(p, /WASM compile failed/);
    assert.equal(c2.isHealthy(), false);
    releaseSharedWasmAudioDecoder(c2);
    assert.equal(terminateCalls, 2);
  } finally {
    if (prevWorker === undefined) {
      delete (globalThis as { Worker?: unknown }).Worker;
    } else {
      (globalThis as { Worker?: unknown }).Worker = prevWorker;
    }
  }
});

