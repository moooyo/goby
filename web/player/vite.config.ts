import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import {
  createSharedAliases,
  createSharedRolldownOutput,
  dropLegacyJassubWasm,
} from '../shared/vitePlugins.ts';

const apiTarget = process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096';
const sharedDir = fileURLToPath(new URL('../shared', import.meta.url));

export default defineConfig({
  plugins: [dropLegacyJassubWasm(), react()],
  base: '/',
  resolve: {
    alias: createSharedAliases(sharedDir),
  },
  optimizeDeps: { exclude: ['jassub'] },
  build: {
    outDir: 'dist',
    assetsInlineLimit: 0,
    rolldownOptions: {
      output: createSharedRolldownOutput(),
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
