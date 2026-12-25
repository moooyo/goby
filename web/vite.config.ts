import { readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { gzipSync } from 'node:zlib';
import { defineConfig, type Plugin, type ResolvedConfig } from 'vite';
import react from '@vitejs/plugin-react';
import {
  createSharedAliases,
  createSharedRolldownOutput,
  dropLegacyJassubWasm,
} from './shared/vitePlugins.ts';

const webDir = fileURLToPath(new URL('.', import.meta.url));
const sharedDir = fileURLToPath(new URL('./shared', import.meta.url));
const playerHtmlPath = resolve(webDir, 'player/index.html');
const adminHtmlPath = resolve(webDir, 'admin/index.html');
const MIN_PRECOMPRESS_BYTES = 1024;

const COMPRESSIBLE_EXTS = new Set([
  '.js',
  '.mjs',
  '.css',
  '.html',
  '.svg',
  '.json',
  '.wasm',
]);

/**
 * Adapts the workspace-local player/index.html and admin/index.html entry points
 * for the unified multi-entry build so both SPAs share one /assets/ chunk and font
 * graph while emitting dist/index.html (/) and dist/admin/index.html (/admin/).
 */
function unifiedSpaEntries(): Plugin {
  return {
    name: 'goby-unified-spa-entries',
    transformIndexHtml: {
      order: 'pre',
      handler(html, ctx) {
        const filename = ctx.filename ? resolve(ctx.filename) : '';
        if (filename === playerHtmlPath || ctx.path === '/player/index.html') {
          return html
            .replaceAll('src="/src/', 'src="/player/src/')
            .replaceAll('href="/src/', 'href="/player/src/');
        }
        if (filename === adminHtmlPath || ctx.path === '/admin/index.html') {
          return html
            .replaceAll('src="/src/', 'src="/admin/src/')
            .replaceAll('href="/src/', 'href="/admin/src/');
        }
        return html;
      },
    },
    generateBundle: {
      order: 'post',
      handler(_options, bundle) {
        const playerHtml = bundle['player/index.html'];
        if (playerHtml && playerHtml.type === 'asset') {
          delete bundle['player/index.html'];
          this.emitFile({
            type: 'asset',
            fileName: 'index.html',
            source: playerHtml.source,
          });
        }
      },
    },
  };
}

/**
 * Pre-compresses static compressible assets at build time with level-9 gzip so
 * internal/webui serves verbatim .gz siblings with zero startup or runtime CPU.
 */
function precompressGzipAssets(): Plugin {
  let outDir = resolve(webDir, 'dist');
  return {
    name: 'goby-precompress-gzip',
    apply: 'build',
    configResolved(config: ResolvedConfig) {
      outDir = resolve(config.root, config.build.outDir);
    },
    closeBundle() {
      const walk = (dir: string): void => {
        for (const entry of readdirSync(dir, { withFileTypes: true })) {
          const full = join(dir, entry.name);
          if (entry.isDirectory()) {
            walk(full);
            continue;
          }
          if (!entry.isFile() || entry.name.endsWith('.gz')) {
            continue;
          }
          if (!COMPRESSIBLE_EXTS.has(extname(entry.name).toLowerCase())) {
            continue;
          }
          if (statSync(full).size < MIN_PRECOMPRESS_BYTES) {
            continue;
          }
          const raw = readFileSync(full);
          const gz = gzipSync(raw, { level: 9 });
          if (gz.length > 0 && gz.length < raw.length) {
            writeFileSync(`${full}.gz`, gz);
          }
        }
      };
      walk(outDir);
    },
  };
}

export default defineConfig({
  root: webDir,
  base: '/',
  plugins: [
    unifiedSpaEntries(),
    dropLegacyJassubWasm(),
    react(),
    precompressGzipAssets(),
  ],
  resolve: {
    alias: createSharedAliases(sharedDir),
  },
  optimizeDeps: { exclude: ['jassub'] },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    assetsInlineLimit: 0,
    rolldownOptions: {
      input: {
        player: playerHtmlPath,
        admin: adminHtmlPath,
      },
      output: createSharedRolldownOutput(),
    },
  },
});
