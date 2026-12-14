// Dedicated Web Worker that lazily loads the trimmed LGPL FFmpeg WASM audio
// decoder (/wasm/goby_audio.mjs + /wasm/goby_audio.wasm) on first use, decodes
// GBRA v1 TrueHD/MLP/DTS/AC-3/E-AC-3 packets into 16-bit lossless FLAC frames,
// and muxes them into standard CMAF fLaC init + media segments for MSE.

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
      readonly gbra: ArrayBuffer;
      readonly sequenceNumber: number;
      readonly targetChannels: number;
      readonly reset: boolean;
      readonly flushEof: boolean;
      readonly needInit: boolean;
      readonly wasmModuleUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'prewarm';
      readonly wasmModuleUrl?: string;
    }
  | {
      readonly id: number;
      readonly kind: 'reset';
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

async function ensureModule(moduleUrl = '/wasm/goby_audio.mjs'): Promise<GobyAudioWasmModule> {
  if (modInstance) return modInstance;
  if (!modPromise) {
    modPromise = (async () => {
      const factoryMod = (await import(/* @vite-ignore */ moduleUrl)) as {
        default: (opts?: Record<string, unknown>) => Promise<GobyAudioWasmModule>;
      };
      const mod = await factoryMod.default({
        locateFile: (file: string) => {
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
    return ensureModule(req.wasmModuleUrl ?? '/wasm/goby_audio.mjs').then(() => ({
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
    if (modInstance && audioCtxPtr) {
      modInstance._goby_audio_destroy(audioCtxPtr);
      audioCtxPtr = 0;
    }
    return Promise.resolve({ resp: { id: req.id, ok: true }, transfer: [] });
  }

  return (async () => {
    const mod = await ensureModule(req.wasmModuleUrl ?? '/wasm/goby_audio.mjs');
    const input = new Uint8Array(req.gbra);
    const inPtr = mod._malloc(input.byteLength);
    if (!inPtr) {
      throw new Error('WASM malloc failed for GBRA segment');
    }
    let outLen = 0;
    try {
      mod.HEAPU8.set(input, inPtr);
      outLen = mod._goby_audio_transcode_gbra(
        audioCtxPtr,
        inPtr,
        input.byteLength,
        req.targetChannels,
        req.reset ? 1 : 0,
        req.flushEof ? 1 : 0,
      );
    } finally {
      mod._free(inPtr);
    }
    if (outLen < 0) {
      throw new Error(`WASM audio transcode failed (code ${outLen})`);
    }
    const outPtr = mod._goby_audio_output_ptr(audioCtxPtr);
    if (!outPtr || outLen === 0) {
      return { resp: { id: req.id, ok: true }, transfer: [] };
    }

    // Copy out of WASM linear memory before any subsequent growth invalidates views.
    const gbfoBytes = mod.HEAPU8.slice(outPtr, outPtr + outLen);
    const parsed = parseGbfoResult(gbfoBytes);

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

// Worker global message dispatch.
if (typeof self !== 'undefined' && typeof (self as unknown as Worker).postMessage === 'function') {
  const workerSelf = self as unknown as Worker;
  workerSelf.onmessage = (ev: MessageEvent<WasmAudioWorkerRequest>) => {
    const req = ev.data;
    handleRequest(req)
      .then(({ resp, transfer }) => {
        workerSelf.postMessage(resp, transfer);
      })
      .catch((err: unknown) => {
        const msg = err instanceof Error ? err.message : String(err);
        workerSelf.postMessage({ id: req.id, ok: false, error: msg } satisfies WasmAudioWorkerResponse);
      });
  };
}
