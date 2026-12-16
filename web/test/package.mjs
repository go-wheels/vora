// Exercise the published entry points without resolving modules from the source tree.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

const dir = await mkdtemp(join(tmpdir(), 'vora-consumer-'));
const npm = (cwd, ...args) => execFileSync(process.execPath, [process.env.npm_execpath, ...args], { cwd, encoding: 'utf8' });
try {
  const [pkg] = JSON.parse(npm(process.cwd(), 'pack', '--ignore-scripts', '--json', '--pack-destination', dir));
  const modules = ['assets', 'checkpoint', 'core', 'hash-worker', 'index', 'player', 'transfer', 'upload'];
  assert.deepEqual(pkg.files.map(f => f.path).sort(), [
    'package.json', 'README.md', 'dist/LICENSE', 'dist/noble-LICENSE',
    ...modules.flatMap(name => [`dist/${name}.js`, `dist/${name}.d.ts`]),
  ].sort());

  await writeFile(join(dir, 'package.json'), '{"private":true,"type":"module"}');
  // Reuse the locked hls.js installation. Never run a dependency's install scripts.
  npm(dir, 'install', '--offline', '--install-links', '--ignore-scripts', '--no-save', '--no-audit', '--no-fund',
    join(dir, pkg.filename), resolve('node_modules/hls.js'));
  const installed = join(dir, 'node_modules/@vora/sdk');
  const manifest = JSON.parse(await readFile(join(installed, 'package.json'), 'utf8'));
  assert.equal(manifest.license, 'MIT');
  assert.deepEqual(Object.keys(manifest.dependencies), ['hls.js']);
  assert.deepEqual(await readFile(join(installed, 'dist/LICENSE')), await readFile('../LICENSE'));
  assert.deepEqual(await readFile(join(installed, 'dist/noble-LICENSE')), await readFile('node_modules/@noble/hashes/LICENSE'));
  await writeFile(join(dir, 'consumer.ts'), `
    import { createVora, type Vora } from '@vora/sdk';
    import { createUploader } from '@vora/sdk/upload';
    import { createAssets } from '@vora/sdk/assets';
    import { createPlayer } from '@vora/sdk/player';
    import '@vora/sdk/hash-worker.js';
    const options = { baseURL: 'https://app.example/media' };
    const sdk: Vora = createVora(options);
    const parts: Vora = { upload: createUploader(options), assets: createAssets(options), attach: createPlayer(options) };
    if (!sdk.upload || !parts.attach || typeof globalThis.onmessage !== 'function') throw Error('SDK entry points');
  `);
  execFileSync(process.execPath, [resolve('node_modules/typescript/bin/tsc'), '--strict', '--module', 'NodeNext',
    '--target', 'ES2022', 'consumer.ts'], { cwd: dir, stdio: 'inherit' });
  execFileSync(process.execPath, ['consumer.js'], { cwd: dir, stdio: 'inherit' });
  console.log(`Verified ${pkg.filename} contents, installation, types and ESM entry points`);
} finally {
  await rm(dir, { recursive: true, force: true });
}
