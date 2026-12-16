import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { frontendContributions } from './build/frontend-contributions.ts';

const sharedDir = fileURLToPath(new URL('../shared', import.meta.url));

export default defineConfig(({ command }) => ({
  plugins: [react(), frontendContributions()],
  base: command === 'build' ? '/admin/' : '/',
  resolve: {
    alias: [
      { find: /^@goby\/shared$/, replacement: `${sharedDir}/index.ts` },
      { find: '@goby/shared', replacement: sharedDir },
    ],
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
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
    fs: {
      allow: ['..'],
    },
    proxy: {
      '/admin/v1': {
        target: process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096',
      },
      '/api/v1': {
        target: process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096',
      },
      '/healthz': {
        target: process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096',
      },
    },
  },
}));
