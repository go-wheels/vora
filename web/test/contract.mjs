// Run via VORA_TEST_SDK=1 go test -run TestSDKContract . from the project root.
import assert from 'node:assert/strict';
import './worker-shim.mjs';
import 'fake-indexeddb/auto';
import { createVora, VoraError } from '@vora/sdk';

const baseURL = process.argv[2];
const client = space => createVora({
  baseURL,
  headers: { Authorization: 'Bearer ' + space },
  resumeScope: space,
  pollIntervalMs: 10,
});
const file = new File([Buffer.alloc(307201, 0x56)], '会议录音.wav');
const first = client('one');
const second = client('two');
const a = await first.upload(file).result;
assert.equal(a.kind, 'audio');
assert.equal(a.state, 'ready');
assert.equal(a.name, file.name);
assert.equal((await first.assets.usage()).reservedBytes, 0);
assert.equal((await first.assets.list()).total, 1);

await assert.rejects(second.assets.get(a.id), e => e instanceof VoraError && e.status === 404);
const b = await second.upload(file).result;
assert.notEqual(b.id, a.id);
const { items } = await second.assets.browse({ kind: 'audio' });
assert.deepEqual(items.map(item => item.id), [b.id]);
await first.assets.update(a.id, { name: 'private.wav', metadata: { speaker: 'one' } });
const ref = { type: 'article', id: '42', slot: 'audio' };
await first.assets.bind(a.id, ref);
await assert.rejects(first.assets.trash(a.id), e => e.code === 'in_use' && e.references[0]?.id === ref.id);
await first.assets.unbind(a.id, ref);
await first.assets.trash(a.id);
await first.assets.purge(a.id);

// A browser failure after session creation must not strand the entire quota.
const broken = createVora({
  baseURL, headers: { Authorization: 'Bearer one' }, resumeScope: 'one',
  workerURL: new URL('./missing-worker.mjs', import.meta.url),
});
const failed = broken.upload(file);
await assert.rejects(failed.result, { code: 'hash_failed' });
assert.equal(failed.canDiscard, true);
assert.equal((await first.assets.usage()).reservedBytes, file.size);
await failed.cancel();
assert.equal((await first.assets.usage()).reservedBytes, 0);

assert.deepEqual((await second.assets.get(b.id)).metadata, {});
assert.equal((await second.assets.get(b.id)).name, file.name);
assert.match((await second.assets.play(b.id)).url, /\/master\.m3u8$/);
assert.match((await second.assets.download(b.id)).url, /\/original\//);
