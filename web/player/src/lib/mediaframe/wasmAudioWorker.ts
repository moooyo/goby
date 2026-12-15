// Dedicated Web Worker that lazily loads the trimmed LGPL FFmpeg WASM audio
// decoder (Vite-hashed goby_audio.mjs + goby_audio.wasm) on first use, decodes
// GBRA v1 TrueHD/MLP/DTS/AC-3/E-AC-3 packets into 16-bit lossless FLAC frames,
// and muxes them into standard CMAF fLaC init + media segments for MSE.

import defaultWasmModuleUrl from '../../assets/wasm/goby_audio.mjs?url';
import defaultWasmBinaryUrl from '../../assets/wasm/goby_audio.wasm?url';
import {
  buildFlacInitSegment,
  buildFlacMediaSegment,
  parseGbfoResult,
} from './flacCmafMuxer.ts';

interface GobyAudioWasmModule {
  HEAPU8: Uint8Array;
  _malloc(size: number): number;
  _free(ptr: number): void;
  _goby_audio_create(): number;
  _goby_audio_reset(ctx: number): void;
  _goby_audio_destroy(ctx: number): void;
  _goby_audio_output_ptr(ctx: number): number;
  _goby_audio_transcode_gbra(
    ctx: number,
    gbraPtr: number,
    gbraLen: number,
    targetChannels: number,
    resetState: number,
    flushEof: number,
  ): number;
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
    }
  | {
      readonly id: number;
      readonly ok: false;
      readonly error: string;
    };

let modPromise: Promise<GobyAudioWasmModule> | null = null;
let modInstance: GobyAudioWasmModule | null = null;
let audioCtxPtr = 0;
let scratchPtr = 0;
let scratchCap = 0;
let latestEpoch = 0;
let serialQueue: Promise<void> = Promise.resolve();

function ensureScratchBuffer(mod: GobyAudioWasmModule, neededBytes: number): number {
  if (scratchPtr && scratchCap >= neededBytes) {
    return scratchPtr;
  }
  if (scratchPtr) {
    mod._free(scratchPtr);
    scratchPtr = 0;
    scratchCap = 0;
  }
  const allocSize = Math.max(neededBytes, 64 * 1024);
  const ptr = mod._malloc(allocSize);
  if (!ptr) {
    throw new Error('WASM malloc failed for GBRA segment');
  }
  scratchPtr = ptr;
  scratchCap = allocSize;
  return ptr;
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
    })();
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
    ).then(() => ({
      resp: { id: req.id, ok: true },
      transfer: [],
    }));
  }
  if (req.kind === 'reset') {
    if (modInstance && audioCtxPtr) {
      modInstance._goby_audio_reset(audioCtxPtr);
    }
    return Promise.resolve({ resp: { id: req.id, ok: true }, transfer: [] });
  }
  if (req.kind === 'destroy') {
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
      req.targetChannels,
      req.reset ? 1 : 0,
      req.flushEof ? 1 : 0,
    );
    if (outLen < 0) {
      throw new Error(`WASM audio transcode failed (code ${outLen})`);
    }
    const outPtr = mod._goby_audio_output_ptr(audioCtxPtr);
    if (!outPtr || outLen === 0) {
      return { resp: { id: req.id, ok: true }, transfer: [] };
    }

    // Parse directly from a zero-copy subarray view; buildFlacInitSegment and
    // buildFlacMediaSegment synchronously copy bytes into fresh output buffers
    // before any subsequent WASM call can grow or mutate linear memory.
    const gbfoView = mod.HEAPU8.subarray(outPtr, outPtr + outLen);
    const parsed = parseGbfoResult(gbfoView);

    const transfer: Transferable[] = [];
    let initBuf: ArrayBuffer | undefined;
    if (req.needInit && parsed.frames.length > 0) {
      const initSeg = buildFlacInitSegment(
        parsed.sampleRate,
        parsed.channels,
        parsed.bitsPerSample,
        parsed.streaminfo,
      );
      initBuf = initSeg.buffer as ArrayBuffer;
      transfer.push(initBuf);
    }

    let mediaBuf: ArrayBuffer | undefined;
    if (parsed.frames.length > 0) {
      const mediaSeg = buildFlacMediaSegment(
        req.sequenceNumber,
        parsed.baseSamplePts,
        parsed.frames,
      );
      mediaBuf = mediaSeg.buffer as ArrayBuffer;
      transfer.push(mediaBuf);
    }

    return {
      resp: {
        id: req.id,
        ok: true,
        initSegment: initBuf,
        mediaSegment: mediaBuf,
      },
      transfer,
    };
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
        workerSelf.postMessage({ id: req.id, ok: false, error: msg } satisfies WasmAudioWorkerResponse);
      });
  };
}
