// Vite-bundled JASSUB runtime loader. Kept separate from JassubAssRendererAdapter
// so pure-Node unit tests can exercise the adapter without Vite ?url/?worker queries.

import type JASSUB from 'jassub';
import workerUrl from 'jassub/dist/worker/worker.js?worker&url';
import wasmUrl from 'jassub/dist/wasm/jassub-worker.wasm?url';
import modernWasmUrl from 'jassub/dist/wasm/jassub-worker-modern.wasm?url';
import wasmWorkerUrl from 'jassub/dist/wasm/jassub-worker.js?url';
import modernWasmWorkerUrl from 'jassub/dist/wasm/jassub-worker-modern.js?url';
import defaultFontUrl from 'jassub/dist/default.woff2?url';

export interface JassubRendererProxy {
  setTrack(content: string): Promise<void> | void;
  freeTrack(): Promise<void> | void;
  addFonts(fontOrUrls: Array<Uint8Array | string>): Promise<boolean>;
}

export interface JassubManualRenderData {
  readonly mediaTime: number;
  readonly expectedDisplayTime: number;
  readonly width: number;
  readonly height: number;
}

export interface JassubInstanceLike {
  readonly ready: Promise<void>;
  readonly renderer?: JassubRendererProxy;
  readonly _worker?: Worker;
  readonly _canvas?: HTMLCanvasElement;
  timeOffset?: number;
  resize(forceRepaint?: boolean, renderWidth?: number, renderHeight?: number): Promise<void>;
  manualRender?(data: JassubManualRenderData, repaint?: boolean): Promise<void>;
  destroy(): Promise<void>;
}

export interface JassubConstructorOptions {
  readonly video: HTMLVideoElement;
  readonly canvas?: HTMLCanvasElement;
  readonly subContent: string;
  readonly timeOffset?: number;
  readonly prescaleFactor?: number;
  readonly maxRenderHeight?: number;
  readonly workerUrl: string;
  readonly wasmUrl: string;
  readonly modernWasmUrl: string;
  readonly wasmWorkerUrl: string;
  readonly modernWasmWorkerUrl: string;
  readonly fonts?: Array<Uint8Array | string>;
  readonly availableFonts: Record<string, Uint8Array | string>;
  readonly defaultFont: string;
  readonly queryFonts: 'local' | false;
  readonly libassMemoryLimit: number;
  readonly libassGlyphLimit: number;
}

export interface JassubRuntimeBundle {
  readonly createInstance: (options: JassubConstructorOptions) => JassubInstanceLike;
  readonly assets: {
    readonly workerUrl: string;
    readonly wasmUrl: string;
    readonly modernWasmUrl: string;
    readonly wasmWorkerUrl: string;
    readonly modernWasmWorkerUrl: string;
    readonly defaultFontUrl: string;
  };
}

let cachedBundle: Promise<JassubRuntimeBundle> | null = null;

export function loadJassubRuntime(): Promise<JassubRuntimeBundle> {
  if (!cachedBundle) {
    cachedBundle = import('jassub').then((mod) => {
      const JassubCtor = mod.default as typeof JASSUB;
      return {
        createInstance: (options: JassubConstructorOptions): JassubInstanceLike =>
          new JassubCtor(options) as unknown as JassubInstanceLike,
        assets: {
          workerUrl,
          wasmUrl,
          modernWasmUrl,
          wasmWorkerUrl,
          modernWasmWorkerUrl,
          defaultFontUrl,
        },
      };
    });
    cachedBundle.catch(() => {
      cachedBundle = null;
    });
  }
  return cachedBundle;
}
