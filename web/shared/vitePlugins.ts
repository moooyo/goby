import type { Plugin } from 'vite';

/**
 * Rewrites jassub's fallback `new URL('./wasm/jassub-worker.{wasm,js}', import.meta.url)`
 * references to the modern SIMD build so Vite does not emit the unused ~2.1 MB legacy
 * non-SIMD WASM bundle into `dist/assets/`.
 */
export function dropLegacyJassubWasm(): Plugin {
  return {
    name: 'goby-drop-legacy-jassub-wasm',
    enforce: 'pre',
    transform(code, id) {
      if (!id.includes('jassub') || !id.endsWith('jassub.js')) {
        return null;
      }
      const next = code
        .replaceAll('./wasm/jassub-worker.wasm', './wasm/jassub-worker-modern.wasm')
        .replaceAll('./wasm/jassub-worker.js', './wasm/jassub-worker-modern.js');
      return next === code ? null : { code: next, map: null };
    },
  };
}
