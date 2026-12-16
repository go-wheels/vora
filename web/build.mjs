import { copyFile } from 'node:fs/promises';
import { build } from 'esbuild';

// Worker imports must work without an import map. The demo's hls.js is not shipped in npm.
await build({
  entryPoints: ['src/hash-worker.ts'],
  outfile: 'dist/hash-worker.js',
  bundle: true, format: 'esm', target: 'es2022', minify: true,
});
await copyFile('../LICENSE', 'dist/LICENSE');
await copyFile('node_modules/@noble/hashes/LICENSE', 'dist/noble-LICENSE');
await copyFile('node_modules/hls.js/dist/hls.min.mjs', 'dist/demo-hls.mjs');
await copyFile('node_modules/hls.js/LICENSE', 'dist/demo-hls-LICENSE');
