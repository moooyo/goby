import { readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { gzipSync } from 'node:zlib';
import { defineConfig, type Plugin, type ResolvedConfig } from 'vite';
import react from '@vitejs/plugin-react';

const webDir = fileURLToPath(new URL('.', import.meta.url));
const sharedDir = fileURLToPath(new URL('./shared', import.meta.url));
const playerHtmlPath = resolve(webDir, 'player/index.html');
const adminHtmlPath = resolve(webDir, 'admin/index.html');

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
          if (statSync(full).size === 0) {
            continue;
          }
          const raw = readFileSync(full);
          const gz = gzipSync(raw, { level: 9 });
          if (gz.length > 0) {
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
    alias: [
      { find: /^@goby\/shared$/, replacement: `${sharedDir}/index.ts` },
      { find: '@goby/shared', replacement: sharedDir },
    ],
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
});
