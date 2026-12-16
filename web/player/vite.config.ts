import { fileURLToPath } from 'node:url';
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';

const apiTarget = process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096';
const sharedDir = fileURLToPath(new URL('../shared', import.meta.url));

/**
 * Rewrites jassub's fallback `new URL('./wasm/jassub-worker.{wasm,js}', import.meta.url)`
 * references to the modern SIMD build so Vite does not emit the unused ~2.1 MB legacy
 * non-SIMD WASM bundle into `dist/assets/`.
 */
function dropLegacyJassubWasm(): Plugin {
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

export default defineConfig({
  plugins: [dropLegacyJassubWasm(), react()],
  base: '/',
  resolve: {
    alias: [
      { find: /^@goby\/shared$/, replacement: `${sharedDir}/index.ts` },
      { find: '@goby/shared', replacement: sharedDir },
    ],
  },
  optimizeDeps: { exclude: ['jassub'] },
  build: {
    outDir: 'dist',
    assetsInlineLimit: 0,
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            {
              name: 'react-vendor',
              test: /node_modules[\\/](react|react-dom|scheduler)[\\/]/,
            },
          ],
        },
      },
    },
  },
  server: {
    port: 5174,
    strictPort: true,
    fs: {
      allow: ['..'],
    },
    proxy: {
      '/api/v1': { target: apiTarget },
      '/media/v1': { target: apiTarget },
    },
  },
});
