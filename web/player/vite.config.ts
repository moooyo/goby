import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { dropLegacyJassubWasm } from '../shared/vitePlugins.ts';

const apiTarget = process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096';
const sharedDir = fileURLToPath(new URL('../shared', import.meta.url));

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
