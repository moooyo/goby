import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

const apiTarget = process.env.GOBY_DEV_API ?? 'http://127.0.0.1:8096';

export default defineConfig({
  plugins: [react()],
  base: '/',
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
