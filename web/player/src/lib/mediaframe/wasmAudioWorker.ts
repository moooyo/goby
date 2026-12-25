// Dedicated Web Worker that lazily loads the trimmed LGPL FFmpeg WASM audio
// decoder (Vite-hashed goby_audio.mjs + goby_audio.wasm) on first use and
// transcodes GBRA v1 TrueHD/MLP/DTS/AC-3/E-AC-3 packets directly into standard
// ISO-BMFF CMAF fLaC init + media segments for MSE (both whole-segment and
// progressive chunk streaming when exported by the WASM module).

import defaultWasmModuleUrl from '../../assets/wasm/goby_audio.mjs?url';
import defaultWasmBinaryUrl from '../../assets/wasm/goby_audio.wasm?url';

export interface GobyAudioWasmModule {
  HEAPU8: Uint8Array;
  HEAPF32?: Float32Array;
  _malloc(size: number): number;
  _free(ptr: number): void;
  _goby_audio_create(): number;
  _goby_audio_reset(ctx: number): void;
  _goby_audio_destroy(ctx: number): void;
  _goby_audio_init_ptr(ctx: number): number;
  _goby_audio_init_len(ctx: number): number;
  _goby_audio_media_ptr(ctx: number): number;
  _goby_audio_media_len(ctx: number): number;
  _goby_audio_build_flac_init(
    ctx: number,
    sampleRate: number,
    channels: number,
    bitsPerSample: number,
    streaminfoPtr: number,
    streaminfoLen: number,
  ): number;
  _goby_audio_transcode_gbra(
    ctx: number,
    gbraPtr: number,
    gbraLen: number,
    sequenceNumber: number,
    targetChannels: number,
    resetState: number,
    flushEof: number,
    needInit: number,
  ): number;
  // Optional incremental streaming exports (available in 24-bit/streaming WASM builds).
  _goby_audio_stream_begin?(
    ctx: number,
    sequenceNumber: number,
    targetChannels: number,
    resetState: number,
    needInit: number,
  ): number;
  _goby_audio_feed_gbra_chunk?(
    ctx: number,
    chunkPtr: number,
    chunkLen: number,
    emitThresholdFrames: number,
  ): number;
  _goby_audio_stream_finish?(ctx: number, flushEof: number): number;
  // Optional direct Float32 planar PCM decode exports (bypasses FLAC + MSE completely).
  _goby_audio_decode_gbra_pcm?(
    ctx: number,
    gbraPtr: number,
    gbraLen: number,
    codecId: number,
    maxChannels: number,
    targetSampleRate: number,
  ): number;
  _goby_audio_pcm_stream_reset?(
    ctx: number,
    codecId: number,
    maxChannels: number,
    targetSampleRate: number,
    resetState: number,
  ): number;
  _goby_audio_feed_gbra_pcm_chunk?(ctx: number, chunkPtr: number, chunkLen: number): number;
  _goby_audio_pcm_stream_flush?(ctx: number, flushEof: number): number;
  _goby_audio_pcm_ptr?(ctx: number): number;
  _goby_audio_pcm_channel_ptr?(ctx: number, channel: number): number;
  _goby_audio_pcm_frames?(ctx: number): number;
  _goby_audio_pcm_channels?(ctx: number): number;
  _goby_audio_pcm_sample_rate?(ctx: number): number;
  _goby_audio_pcm_first_pts_ms?(ctx: number): number;
}

export interface WasmAudioPcmPayload {
  readonly channels: Float32Array[];
  readonly frames: number;
  readonly sampleRate: number;
  readonly firstPtsMs: number;
}

export type WasmAudioWorkerRequest =
  | {
      readonly id: number;
      readonly kind: 'transcode';
      readonly epoch?: number;
      readonly gbra: ArrayBuffer;
      readonly sequenceNumber: number;
      readonly targetChannels: number;
      readonly reset: boolean;
      readonly flushEof: boolean;
      readonly needInit: boolean;
      readonly wasmModuleUrl?: string;
      readonly wasmBinaryUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'decode-pcm';
      readonly epoch?: number;
      readonly gbra: ArrayBuffer;
      readonly codecId: number;
      readonly maxChannels: number;
      readonly targetSampleRate: number;
      readonly reset?: boolean;
      readonly wasmModuleUrl?: string;
      readonly wasmBinaryUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'pcm-stream-begin';
      readonly epoch?: number;
      readonly codecId: number;
      readonly maxChannels: number;
      readonly targetSampleRate: number;
      readonly reset?: boolean;
      readonly wasmModuleUrl?: string;
      readonly wasmBinaryUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'pcm-stream-feed';
      readonly epoch?: number;
      readonly chunk: ArrayBuffer;
    }
  | {
      readonly id: number;
      readonly kind: 'pcm-stream-flush';
      readonly epoch?: number;
      readonly flushEof: boolean;
    }
  | {
      readonly id: number;
      readonly kind: 'stream-begin';
      readonly epoch?: number;
      readonly sequenceNumber: number;
      readonly targetChannels: number;
      readonly reset: boolean;
      readonly needInit: boolean;
      readonly wasmModuleUrl?: string;
      readonly wasmBinaryUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'stream-feed';
      readonly epoch?: number;
      readonly chunk: ArrayBuffer;
      readonly emitThresholdFrames?: number;
    }
  | {
      readonly id: number;
      readonly kind: 'stream-finish';
      readonly epoch?: number;
      readonly flushEof: boolean;
    }
  | {
      readonly id: number;
      readonly kind: 'prewarm';
      readonly wasmModuleUrl?: string;
      readonly wasmBinaryUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'reset';
      readonly epoch?: number;
    }
  | {
      readonly id: number;
      readonly kind: 'destroy';
    };

export type WasmAudioWorkerResponse =
  | {
      readonly id: number;
      readonly ok: true;
      readonly initSegment?: ArrayBuffer;
      readonly mediaSegment?: ArrayBuffer;
      readonly pcm?: WasmAudioPcmPayload;
      readonly supportsStreaming?: boolean;
      readonly directPcmSupported?: boolean;
      readonly streamingPcmSupported?: boolean;
    }
  | {
      readonly id: number;
      readonly ok: false;
      readonly error: string;
      readonly initFailed?: boolean;
    };

interface FallbackStreamState {
  readonly sequenceNumber: number;
  readonly targetChannels: number;
  readonly reset: boolean;
  readonly needInit: boolean;
  readonly chunks: Uint8Array[];
  totalBytes: number;
}

interface FallbackPcmStreamState {
  readonly codecId: number;
  readonly maxChannels: number;
  readonly targetSampleRate: number;
  readonly reset: boolean;
  readonly chunks: Uint8Array[];
  totalBytes: number;
}

const DEFAULT_STREAM_EMIT_FRAMES = 16; // ~384ms at 48kHz (1152 samples/frame)

let modPromise: Promise<GobyAudioWasmModule> | null = null;
let modInstance: GobyAudioWasmModule | null = null;
let audioCtxPtr = 0;
let scratchPtr = 0;
let scratchCap = 0;
let latestEpoch = 0;
let serialQueue: Promise<void> = Promise.resolve();
let nativeStreamActive = false;
let fallbackStream: FallbackStreamState | null = null;
let nativePcmStreamActive = false;
let fallbackPcmStream: FallbackPcmStreamState | null = null;

function hasNativeStreaming(mod: GobyAudioWasmModule): boolean {
  return (
    typeof mod._goby_audio_stream_begin === 'function' &&
    typeof mod._goby_audio_feed_gbra_chunk === 'function' &&
    typeof mod._goby_audio_stream_finish === 'function'
  );
}

function hasDirectPcm(mod: GobyAudioWasmModule): boolean {
  return (
    typeof mod._goby_audio_decode_gbra_pcm === 'function' &&
    typeof mod._goby_audio_pcm_ptr === 'function' &&
    typeof mod._goby_audio_pcm_frames === 'function' &&
    typeof mod._goby_audio_pcm_channels === 'function' &&
    typeof mod._goby_audio_pcm_sample_rate === 'function' &&
    typeof mod._goby_audio_pcm_first_pts_ms === 'function'
  );
}

function hasStreamingPcm(mod: GobyAudioWasmModule): boolean {
  return (
    hasDirectPcm(mod) &&
    typeof mod._goby_audio_pcm_stream_reset === 'function' &&
    typeof mod._goby_audio_feed_gbra_pcm_chunk === 'function' &&
    typeof mod._goby_audio_pcm_stream_flush === 'function'
  );
}

function extractPcmOutput(
  mod: GobyAudioWasmModule,
  id: number,
  extra?: { readonly directPcmSupported?: boolean; readonly streamingPcmSupported?: boolean },
): { resp: WasmAudioWorkerResponse; transfer: Transferable[] } {
  const frames = mod._goby_audio_pcm_frames!(audioCtxPtr);
  const numChannels = mod._goby_audio_pcm_channels!(audioCtxPtr);
  const sampleRate = mod._goby_audio_pcm_sample_rate!(audioCtxPtr);
  const firstPtsMs = mod._goby_audio_pcm_first_pts_ms!(audioCtxPtr);
  const pcmPtr = mod._goby_audio_pcm_ptr!(audioCtxPtr);

  const channels: Float32Array[] = [];
  const transfer: Transferable[] = [];
  if (frames > 0 && numChannels > 0 && pcmPtr) {
    const heapF32 = mod.HEAPF32 ?? new Float32Array(mod.HEAPU8.buffer);
    const hasChannelPtr = typeof mod._goby_audio_pcm_channel_ptr === 'function';
    const baseFloatIdx = pcmPtr >>> 2;
    for (let c = 0; c < numChannels; c += 1) {
      const chPtr = hasChannelPtr ? mod._goby_audio_pcm_channel_ptr!(audioCtxPtr, c) : 0;
      const start = chPtr ? chPtr >>> 2 : baseFloatIdx + c * frames;
      const plane = heapF32.slice(start, start + frames);
      channels.push(plane);
      transfer.push(plane.buffer as ArrayBuffer);
    }
  }

  return {
    resp: {
      id,
      ok: true,
      ...extra,
      pcm: {
        channels,
        frames,
        sampleRate,
        firstPtsMs,
      },
    },
    transfer,
  };
}

const MIN_SCRATCH_BYTES = 64 * 1024;

function nextPowerOfTwoCapacity(neededBytes: number): number {
  const target = Math.max(neededBytes, MIN_SCRATCH_BYTES);
  if (target <= 0x4000_0000) {
    let cap = MIN_SCRATCH_BYTES;
    while (cap < target) {
      cap <<= 1;
    }
    return cap;
  }
  return 2 ** Math.ceil(Math.log2(target));
}

function ensureScratchBuffer(mod: GobyAudioWasmModule, neededBytes: number): number {
  if (scratchPtr && scratchCap >= neededBytes) {
    return scratchPtr;
  }
  if (scratchPtr) {
    mod._free(scratchPtr);
    scratchPtr = 0;
    scratchCap = 0;
  }
  const allocSize = nextPowerOfTwoCapacity(neededBytes);
  const ptr = mod._malloc(allocSize);
  if (!ptr) {
    throw new Error('WASM malloc failed for GBRA segment');
  }
  scratchPtr = ptr;
  scratchCap = allocSize;
  return ptr;
}

function extractEmittedOutputs(
  mod: GobyAudioWasmModule,
  id: number,
  includeInit: boolean,
): { resp: WasmAudioWorkerResponse; transfer: Transferable[] } {
  const transfer: Transferable[] = [];
  let initBuf: ArrayBuffer | undefined;
  if (includeInit) {
    const initPtr = mod._goby_audio_init_ptr(audioCtxPtr);
    const initLen = mod._goby_audio_init_len(audioCtxPtr);
    if (initPtr && initLen > 0) {
      initBuf = mod.HEAPU8.slice(initPtr, initPtr + initLen).buffer as ArrayBuffer;
      transfer.push(initBuf);
    }
  }

  let mediaBuf: ArrayBuffer | undefined;
  const mediaPtr = mod._goby_audio_media_ptr(audioCtxPtr);
  const mediaLen = mod._goby_audio_media_len(audioCtxPtr);
  if (mediaPtr && mediaLen > 0) {
    mediaBuf = mod.HEAPU8.slice(mediaPtr, mediaPtr + mediaLen).buffer as ArrayBuffer;
    transfer.push(mediaBuf);
  }

  return {
    resp: {
      id,
      ok: true,
      initSegment: initBuf,
      mediaSegment: mediaBuf,
    },
    transfer,
  };
}

async function ensureModule(
  moduleUrl = defaultWasmModuleUrl,
  binaryUrl = defaultWasmBinaryUrl,
): Promise<GobyAudioWasmModule> {
  if (modInstance) return modInstance;
  if (!modPromise) {
    modPromise = (async () => {
      const factoryMod = (await import(/* @vite-ignore */ moduleUrl)) as {
        default: (opts?: Record<string, unknown>) => Promise<GobyAudioWasmModule>;
      };
      const mod = await factoryMod.default({
        locateFile: (file: string) => {
          if (file.endsWith('.wasm') && binaryUrl) {
            return binaryUrl;
          }
          const base = moduleUrl.slice(0, moduleUrl.lastIndexOf('/') + 1);
          return `${base}${file}`;
        },
      });
      audioCtxPtr = mod._goby_audio_create();
      if (!audioCtxPtr) {
        throw new Error('Failed to initialize goby_audio WASM context');
      }
      modInstance = mod;
      return mod;
    })().catch((err: unknown) => {
      modPromise = null;
      throw err;
    });
  }
  return modPromise;
}

function handleRequest(req: WasmAudioWorkerRequest): Promise<{
  resp: WasmAudioWorkerResponse;
  transfer: Transferable[];
}> {
  if (req.kind === 'prewarm') {
    return ensureModule(
      req.wasmModuleUrl ?? defaultWasmModuleUrl,
      req.wasmBinaryUrl ?? (req.wasmModuleUrl ? undefined : defaultWasmBinaryUrl),
    ).then((mod) => ({
      resp: {
        id: req.id,
        ok: true,
        supportsStreaming: hasNativeStreaming(mod),
        directPcmSupported: hasDirectPcm(mod),
        streamingPcmSupported: hasStreamingPcm(mod),
      },
      transfer: [],
    }));
  }
  if (req.kind === 'reset') {
    nativeStreamActive = false;
    fallbackStream = null;
    nativePcmStreamActive = false;
    fallbackPcmStream = null;
    if (modInstance && audioCtxPtr) {
      modInstance._goby_audio_reset(audioCtxPtr);
    }
    return Promise.resolve({ resp: { id: req.id, ok: true }, transfer: [] });
  }
  if (req.kind === 'destroy') {
    nativeStreamActive = false;
    fallbackStream = null;
    nativePcmStreamActive = false;
    fallbackPcmStream = null;
    if (modInstance) {
      if (scratchPtr) {
        modInstance._free(scratchPtr);
        scratchPtr = 0;
        scratchCap = 0;
      }
      if (audioCtxPtr) {
        modInstance._goby_audio_destroy(audioCtxPtr);
        audioCtxPtr = 0;
      }
    }
    return Promise.resolve({ resp: { id: req.id, ok: true }, transfer: [] });
  }

  // Drop superseded transcode requests queued before a seek/reset epoch bump.
  if (req.epoch !== undefined && req.epoch < latestEpoch) {
    return Promise.resolve({ resp: { id: req.id, ok: true }, transfer: [] });
  }

  if (req.kind === 'decode-pcm') {
    return (async () => {
      const mod = await ensureModule(
        req.wasmModuleUrl ?? defaultWasmModuleUrl,
        req.wasmBinaryUrl ?? (req.wasmModuleUrl ? undefined : defaultWasmBinaryUrl),
      );
      if (req.epoch !== undefined && req.epoch < latestEpoch) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      if (!hasDirectPcm(mod)) {
        throw new Error('WASM audio module does not export direct PCM decode');
      }
      if (req.reset) {
        mod._goby_audio_reset(audioCtxPtr);
      }
      const input = new Uint8Array(req.gbra);
      const inPtr = ensureScratchBuffer(mod, input.byteLength);
      mod.HEAPU8.set(input, inPtr);

      const rc = mod._goby_audio_decode_gbra_pcm!(
        audioCtxPtr,
        inPtr,
        input.byteLength,
        req.codecId,
        req.maxChannels,
        req.targetSampleRate,
      );
      if (rc < 0) {
        throw new Error(`WASM audio direct PCM decode failed (code ${rc})`);
      }

      return extractPcmOutput(mod, req.id, {
        directPcmSupported: true,
        streamingPcmSupported: hasStreamingPcm(mod),
      });
    })();
  }

  if (req.kind === 'pcm-stream-begin') {
    return (async () => {
      const mod = await ensureModule(
        req.wasmModuleUrl ?? defaultWasmModuleUrl,
        req.wasmBinaryUrl ?? (req.wasmModuleUrl ? undefined : defaultWasmBinaryUrl),
      );
      if (req.epoch !== undefined && req.epoch < latestEpoch) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      if (!hasDirectPcm(mod)) {
        throw new Error('WASM audio module does not export direct PCM decode');
      }
      nativePcmStreamActive = false;
      fallbackPcmStream = null;

      if (hasStreamingPcm(mod)) {
        const rc = mod._goby_audio_pcm_stream_reset!(
          audioCtxPtr,
          req.codecId,
          req.maxChannels,
          req.targetSampleRate,
          req.reset ? 1 : 0,
        );
        if (rc < 0) {
          throw new Error(`WASM audio PCM stream begin failed (code ${rc})`);
        }
        nativePcmStreamActive = true;
        return {
          resp: {
            id: req.id,
            ok: true,
            directPcmSupported: true,
            streamingPcmSupported: true,
          },
          transfer: [],
        };
      }

      fallbackPcmStream = {
        codecId: req.codecId,
        maxChannels: req.maxChannels,
        targetSampleRate: req.targetSampleRate,
        reset: Boolean(req.reset),
        chunks: [],
        totalBytes: 0,
      };
      return {
        resp: {
          id: req.id,
          ok: true,
          directPcmSupported: true,
          streamingPcmSupported: false,
        },
        transfer: [],
      };
    })();
  }

  if (req.kind === 'pcm-stream-feed') {
    return (async () => {
      const mod = modInstance;
      if (!mod || !audioCtxPtr) {
        throw new Error('WASM audio PCM stream fed before pcm-stream-begin');
      }
      const chunk = new Uint8Array(req.chunk);
      if (nativePcmStreamActive && hasStreamingPcm(mod)) {
        const inPtr = chunk.byteLength > 0 ? ensureScratchBuffer(mod, chunk.byteLength) : 0;
        if (chunk.byteLength > 0) {
          mod.HEAPU8.set(chunk, inPtr);
        }
        const outFrames = mod._goby_audio_feed_gbra_pcm_chunk!(
          audioCtxPtr,
          inPtr,
          chunk.byteLength,
        );
        if (outFrames < 0) {
          nativePcmStreamActive = false;
          throw new Error(`WASM audio PCM stream feed failed (code ${outFrames})`);
        }
        if (outFrames === 0) {
          return { resp: { id: req.id, ok: true }, transfer: [] };
        }
        return extractPcmOutput(mod, req.id);
      }

      if (!fallbackPcmStream) {
        throw new Error('WASM audio PCM stream is not active');
      }
      if (chunk.byteLength > 0) {
        fallbackPcmStream.chunks.push(chunk);
        fallbackPcmStream.totalBytes += chunk.byteLength;
      }
      return { resp: { id: req.id, ok: true }, transfer: [] };
    })();
  }

  if (req.kind === 'pcm-stream-flush') {
    return (async () => {
      const mod = modInstance;
      if (!mod || !audioCtxPtr) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      if (nativePcmStreamActive && hasStreamingPcm(mod)) {
        nativePcmStreamActive = false;
        const outFrames = mod._goby_audio_pcm_stream_flush!(
          audioCtxPtr,
          req.flushEof ? 1 : 0,
        );
        if (outFrames < 0) {
          throw new Error(`WASM audio PCM stream flush failed (code ${outFrames})`);
        }
        if (outFrames === 0) {
          return { resp: { id: req.id, ok: true }, transfer: [] };
        }
        return extractPcmOutput(mod, req.id);
      }

      const fb = fallbackPcmStream;
      fallbackPcmStream = null;
      if (!fb || fb.totalBytes === 0) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      if (fb.reset) {
        mod._goby_audio_reset(audioCtxPtr);
      }
      const inPtr = ensureScratchBuffer(mod, fb.totalBytes);
      let off = 0;
      for (const c of fb.chunks) {
        mod.HEAPU8.set(c, inPtr + off);
        off += c.byteLength;
      }
      const rc = mod._goby_audio_decode_gbra_pcm!(
        audioCtxPtr,
        inPtr,
        fb.totalBytes,
        fb.codecId,
        fb.maxChannels,
        fb.targetSampleRate,
      );
      if (rc < 0) {
        throw new Error(`WASM audio direct PCM decode failed (code ${rc})`);
      }
      return extractPcmOutput(mod, req.id);
    })();
  }

  if (req.kind === 'stream-begin') {
    return (async () => {
      const mod = await ensureModule(
        req.wasmModuleUrl ?? defaultWasmModuleUrl,
        req.wasmBinaryUrl ?? (req.wasmModuleUrl ? undefined : defaultWasmBinaryUrl),
      );
      if (req.epoch !== undefined && req.epoch < latestEpoch) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      fallbackStream = null;
      nativeStreamActive = false;

      if (hasNativeStreaming(mod)) {
        const rc = mod._goby_audio_stream_begin!(
          audioCtxPtr,
          req.sequenceNumber >>> 0,
          req.targetChannels,
          req.reset ? 1 : 0,
          req.needInit ? 1 : 0,
        );
        if (rc < 0) {
          throw new Error(`WASM audio stream begin failed (code ${rc})`);
        }
        nativeStreamActive = true;
        return { resp: { id: req.id, ok: true, supportsStreaming: true }, transfer: [] };
      }

      fallbackStream = {
        sequenceNumber: req.sequenceNumber >>> 0,
        targetChannels: req.targetChannels,
        reset: req.reset,
        needInit: req.needInit,
        chunks: [],
        totalBytes: 0,
      };
      return { resp: { id: req.id, ok: true, supportsStreaming: false }, transfer: [] };
    })();
  }

  if (req.kind === 'stream-feed') {
    return (async () => {
      const mod = modInstance;
      if (!mod || !audioCtxPtr) {
        throw new Error('WASM audio stream fed before stream-begin');
      }
      const chunk = new Uint8Array(req.chunk);
      if (nativeStreamActive && hasNativeStreaming(mod)) {
        const inPtr = chunk.byteLength > 0 ? ensureScratchBuffer(mod, chunk.byteLength) : 0;
        if (chunk.byteLength > 0) {
          mod.HEAPU8.set(chunk, inPtr);
        }
        const outLen = mod._goby_audio_feed_gbra_chunk!(
          audioCtxPtr,
          inPtr,
          chunk.byteLength,
          req.emitThresholdFrames ?? DEFAULT_STREAM_EMIT_FRAMES,
        );
        if (outLen < 0) {
          nativeStreamActive = false;
          throw new Error(`WASM audio stream feed failed (code ${outLen})`);
        }
        if (outLen === 0) {
          return { resp: { id: req.id, ok: true }, transfer: [] };
        }
        return extractEmittedOutputs(mod, req.id, true);
      }

      if (!fallbackStream) {
        throw new Error('WASM audio stream is not active');
      }
      if (chunk.byteLength > 0) {
        fallbackStream.chunks.push(chunk);
        fallbackStream.totalBytes += chunk.byteLength;
      }
      return { resp: { id: req.id, ok: true }, transfer: [] };
    })();
  }

  if (req.kind === 'stream-finish') {
    return (async () => {
      const mod = modInstance;
      if (!mod || !audioCtxPtr) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      if (nativeStreamActive && hasNativeStreaming(mod)) {
        nativeStreamActive = false;
        const outLen = mod._goby_audio_stream_finish!(audioCtxPtr, req.flushEof ? 1 : 0);
        if (outLen < 0) {
          throw new Error(`WASM audio stream finish failed (code ${outLen})`);
        }
        if (outLen === 0) {
          return { resp: { id: req.id, ok: true }, transfer: [] };
        }
        return extractEmittedOutputs(mod, req.id, true);
      }

      const fb = fallbackStream;
      fallbackStream = null;
      if (!fb || fb.totalBytes === 0) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      const inPtr = ensureScratchBuffer(mod, fb.totalBytes);
      let off = 0;
      for (const c of fb.chunks) {
        mod.HEAPU8.set(c, inPtr + off);
        off += c.byteLength;
      }
      const outLen = mod._goby_audio_transcode_gbra(
        audioCtxPtr,
        inPtr,
        fb.totalBytes,
        fb.sequenceNumber,
        fb.targetChannels,
        fb.reset ? 1 : 0,
        req.flushEof ? 1 : 0,
        fb.needInit ? 1 : 0,
      );
      if (outLen < 0) {
        throw new Error(`WASM audio transcode failed (code ${outLen})`);
      }
      if (outLen === 0) {
        return { resp: { id: req.id, ok: true }, transfer: [] };
      }
      return extractEmittedOutputs(mod, req.id, fb.needInit);
    })();
  }

  return (async () => {
    const mod = await ensureModule(
      req.wasmModuleUrl ?? defaultWasmModuleUrl,
      req.wasmBinaryUrl ?? (req.wasmModuleUrl ? undefined : defaultWasmBinaryUrl),
    );
    if (req.epoch !== undefined && req.epoch < latestEpoch) {
      return { resp: { id: req.id, ok: true }, transfer: [] };
    }
    const input = new Uint8Array(req.gbra);
    const inPtr = ensureScratchBuffer(mod, input.byteLength);
    mod.HEAPU8.set(input, inPtr);
    const outLen = mod._goby_audio_transcode_gbra(
      audioCtxPtr,
      inPtr,
      input.byteLength,
      req.sequenceNumber >>> 0,
      req.targetChannels,
      req.reset ? 1 : 0,
      req.flushEof ? 1 : 0,
      req.needInit ? 1 : 0,
    );
    if (outLen < 0) {
      throw new Error(`WASM audio transcode failed (code ${outLen})`);
    }
    if (outLen === 0) {
      return { resp: { id: req.id, ok: true }, transfer: [] };
    }

    return extractEmittedOutputs(mod, req.id, req.needInit);
  })();
}

// Worker global message dispatch — strictly serialized against the single shared
// WASM audioCtxPtr so rapid seeks/resets can never interleave transcode calls.
if (typeof self !== 'undefined' && typeof (self as unknown as Worker).postMessage === 'function') {
  const workerSelf = self as unknown as Worker;
  workerSelf.onmessage = (ev: MessageEvent<WasmAudioWorkerRequest>) => {
    const req = ev.data;
    if (req.kind === 'reset' && req.epoch !== undefined && req.epoch > latestEpoch) {
      latestEpoch = req.epoch;
    }
    serialQueue = serialQueue
      .then(() => handleRequest(req))
      .then(({ resp, transfer }) => {
        workerSelf.postMessage(resp, transfer);
      })
      .catch((err: unknown) => {
        const msg = err instanceof Error ? err.message : String(err);
        workerSelf.postMessage({
          id: req.id,
          ok: false,
          error: msg,
          ...(!modInstance ? { initFailed: true } : {}),
        } satisfies WasmAudioWorkerResponse);
      });
  };
}
