import assert from 'node:assert/strict';
import { test } from 'node:test';
import './worker-shim.mjs';
import 'fake-indexeddb/auto';
import { forceCloseDatabase } from 'fake-indexeddb';
import { createVora } from '@vora/sdk';
import { createUploader } from '@vora/sdk/upload';
import { hashFile } from '../dist/transfer.js';

const nonce = '000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f';
const expected = {
  index: '204dd259ccda98402574f73e148ca5503318b26587b0b877fa35b2cd43d97092',
  proof: 'f01a826e987cb6aed6cfe6fada531295c934a1b35a66fecf1380c38b57f7f5d0',
  tag: '5ada1a6f48efe2e1f65104e739de4c1b5eb48e8ea9abeac93da5266ccb144b2e',
};
const vector = Buffer.from('566f726120e99fb3e8a786e9a29120f09f93ba0074657374', 'hex');
const file = (name, data = vector) => new File([data], name, { lastModified: 1234 });

test('candidate index and proof match the cross-language vector', async () => {
  const input = file('vector');
  const progress = [];
  const workerURL = new URL(import.meta.resolve('@vora/sdk/hash-worker.js'));
  const proof = await hashFile(input, nonce, workerURL, new AbortController().signal, n => progress.push(n));
  assert.deepEqual(proof, expected);
  assert.equal(progress.at(-1), input.size);
});

const baseURL = 'https://example.test/media';
const defaults = { baseURL, pollIntervalMs: 1, headers: () => ({ Authorization: 'Bearer app-only' }) };
const api = (options = {}) => createVora({ ...defaults, ...options });
function backend(t, { instant = false, size = 5, kind = 'video' } = {}) {
  const server = {
    state: '', starts: 0, active: 0, peak: 0, deleted: 0,
    requests: [], deletions: [], signs: [], uploads: [], remote: new Map(), assets: 0,
  };
  let session;
  const snapshot = () => Response.json({
    ...session, state: server.state, nonce: server.state === 'challenge' ? nonce : '',
    retryable: server.state === 'failed',
    assetId: server.state === 'done' ? 'asset' : undefined,
  });
  t.mock.method(globalThis, 'fetch', async (value, init) => {
    const url = new URL(value);
    const method = init.method;
    if (url.host === 'oss.test') {
      assert.equal(method, 'PUT');
      assert.equal(init.credentials, 'omit');
      assert.equal(init.redirect, 'error');
      assert.equal(init.referrerPolicy, 'no-referrer');
      assert.equal(init.headers.get('Authorization'), null);
      assert.equal(init.headers.get('Host'), null);
      assert.equal(init.headers.get('Content-Length'), null);
      assert.equal(init.headers.get('x-oss-test'), 'signed');
      assert.equal(url.pathname, '/apps/team-a/original/0123456789abcdef0123456789abcdef');
      const number = Number(url.searchParams.get('partNumber'));
      server.active++;
      server.peak = Math.max(server.peak, server.active);
      server.uploads.push(number);
      try {
        await new Promise(resolve => setTimeout(resolve, 4));
        init.signal.throwIfAborted();
        const response = await server.reject?.(number, init.signal);
        if (response) return response;
        const etag = '"etag-' + number + '"';
        server.remote.set(number, { number, etag, size: init.body.size });
        return new Response(null, { headers: { ETag: etag } });
      } finally {
        server.active--;
      }
    }
    assert.equal(init.headers.get('Authorization'), 'Bearer app-only');
    assert.equal(init.credentials, 'same-origin');
    const body = init.body && JSON.parse(init.body);
    if (url.pathname === '/media/uploads' && method === 'POST') {
      assert.match(body.requestId, /^[a-f0-9]{32}$/);
      const existing = server.requests.find(r => r.requestId === body.requestId);
      if (existing) assert.deepEqual(body, existing);
      else {
        server.starts++;
        server.state = body.skipProof ? 'uploading' : 'challenge';
        session = { id: body.name, partSize: size, size: body.size, expiresAt: server.expiresAt ?? new Date(Date.now() + 3600000).toISOString() };
      }
      server.requests.push(body);
      return (await server.onStart?.(init.signal)) ?? snapshot();
    }
    if (method === 'DELETE') {
      server.deleted++;
      server.deletions.push(url.pathname);
      if (server.onCancel) return server.onCancel();
      return new Response(null, { status: 204 });
    }
    if (url.pathname.endsWith('/proof')) {
      assert.deepEqual(body, expected);
      server.state = 'proving';
      if (server.onProof) return server.onProof(body);
      return snapshot();
    }
    if (url.pathname.endsWith('/parts') && method === 'GET') return Response.json([...server.remote.values()]);
    if (url.pathname.endsWith('/parts') && method === 'POST') {
      assert.ok(body.numbers.length <= 16);
      server.signs.push(...body.numbers);
      await server.onSign?.(body.numbers, init.signal);
      return Response.json(body.numbers.map(number => ({
        number, url: 'https://oss.test/apps/team-a/original/0123456789abcdef0123456789abcdef?partNumber=' + number + '&signature=PRIVATE',
        headers: { 'x-oss-test': 'signed', Host: 'oss.test', 'Content-Length': '1234' },
      })).reverse());
    }
    if (url.pathname.endsWith('/complete')) {
      server.complete = body.parts;
      server.state = 'verifying';
      if (server.onComplete) return server.onComplete(body);
      return snapshot();
    }
    if (url.pathname.endsWith('/retry')) {
      assert.equal(server.state, 'failed');
      server.state = 'verifying';
      return snapshot();
    }
    if (url.pathname === '/media/assets/asset') {
      if (server.onAsset) return server.onAsset();
      return Response.json({ id: 'asset', kind, state: ++server.assets === 1 ? 'processing' : server.finalState ?? 'ready' });
    }
    if (server.onStatus) return server.onStatus();
    if (server.state === 'proving') server.state = instant ? 'done' : 'uploading';
    if (server.state === 'verifying') server.state = server.unavailable ? 'failed' : 'done';
    return snapshot();
  });
  return server;
}

test('lost creation acknowledgement retries with one reservation', async t => {
  const server = backend(t);
  server.onStart = () => {
    server.onStart = undefined;
    throw new TypeError('response lost after commit');
  };
  const task = api().upload(file('create-retry'), { skipProof: true });
  assert.equal((await task.result).id, task.assetId);
  assert.equal(server.requests.length, 2);
  assert.equal(server.starts, 1);
});

test('pausing during a lost acknowledgement preserves the key without IndexedDB', async t => {
  const server = backend(t);
  t.mock.method(IDBObjectStore.prototype, 'put', () => { throw new DOMException('Storage full', 'QuotaExceededError'); });
  server.onStart = () => {
    server.onStart = undefined;
    task.pause();
    setImmediate(() => task.resume());
    throw new TypeError('response lost when pausing');
  };
  const task = api().upload(file('create-pause'), { skipProof: true });
  assert.equal((await task.result).state, 'ready');
  assert.equal(server.requests.length, 2);
  assert.equal(server.starts, 1);
});

for (const resume of [true, false]) {
  test('reload recovers an unacknowledged creation, resume=' + resume, async t => {
    const server = backend(t);
    const input = file('pending-' + resume);
    server.onStart = () => new Response('{');
    await assert.rejects(api().upload(input, { skipProof: true }).result, { code: 'invalid_response' });
    server.onStart = undefined;
    // Opening another connection runs the same housekeeping as a page reload.
    const { checkpoint } = await import('../dist/checkpoint.js?reload=' + resume);
    await checkpoint('other').get();
    const next = api().upload(input, { skipProof: true, resume });
    assert.equal((await next.result).state, 'ready');
    assert.equal(server.starts, resume ? 1 : 2);
    assert.equal(server.deleted, resume ? 0 : 1);
    assert.equal(server.requests.length, 2);
    if (resume) assert.deepEqual(server.requests[0], server.requests[1]);
    else {
      assert.deepEqual(server.deletions, ['/media/upload-requests/' + server.requests[0].requestId]);
      assert.notEqual(server.requests[0].requestId, server.requests[1].requestId);
    }
  });
}

test('a pending key can expire before the browser receives its session ID', async t => {
  const server = backend(t);
  const upload = () => api().upload(file('pending-expired'), { skipProof: true }).result;
  server.onStart = () => new Response('{');
  await assert.rejects(upload(), { code: 'invalid_response' });
  server.onStart = () => {
    server.onStart = undefined;
    return Response.json({ code: 'expired' }, { status: 410 });
  };
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 2);
  assert.equal(server.requests.length, 3);
});

test('failed transcode exposes the ingested asset for an explicit retry', async t => {
  const server = backend(t);
  server.finalState = 'failed';
  const task = api().upload(file('transcode-error'), { skipProof: true });
  assert.equal(task.assetId, undefined);
  await assert.rejects(task.result, { code: 'asset_failed' });
  assert.equal(task.assetId, 'asset');
  assert.equal(server.starts, 1);
  assert.equal(task.canDiscard, false);
  await task.cancel();
  assert.equal(server.deleted, 0);
});

test('asset authorization failure preserves progress but a confirmed purge retires the checkpoint', async t => {
  const server = backend(t);
  const upload = () => api().upload(file('purged-after-ingest'), { skipProof: true }).result;
  server.onAsset = () => Response.json({ code: 'forbidden' }, { status: 403 });
  await assert.rejects(upload(), { code: 'forbidden' });
  server.onAsset = () => Response.json({ code: 'not_found' }, { status: 404 });
  await assert.rejects(upload(), { code: 'not_found' });
  assert.equal(server.starts, 1);
  server.remote.clear();
  server.onAsset = undefined;
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 2);
});

test('stalled OSS PUT is aborted and retried with a fresh signature', async t => {
  const server = backend(t);
  const timer = new AbortController();
  const original = AbortSignal.timeout;
  t.mock.method(AbortSignal, 'timeout', ms => {
    if (ms === 4567 && !timer.signal.aborted) return timer.signal;
    return original(ms);
  });
  server.reject = (_, signal) => {
    server.reject = undefined;
    timer.abort();
    signal.throwIfAborted();
  };
  const task = api({ partTimeoutMs: 4567, concurrency: 1 }).upload(file('stalled'), { skipProof: true });
  assert.equal((await task.result).state, 'ready');
  assert.deepEqual(server.uploads, [1, 1, 2, 3, 4, 5]);
  assert.equal(server.signs.filter(n => n === 1).length, 2);
  assert.equal(server.starts, 1);
});

test('reselect retries a retained verification without another PUT', async t => {
  const server = backend(t);
  server.unavailable = true;
  await assert.rejects(api().upload(file('resume-verification')).result, { code: 'failed' });
  server.unavailable = false;
  assert.equal((await api().upload(file('resume-verification')).result).state,'ready');
  assert.equal(server.starts, 1);
  assert.equal(server.uploads.length, 5);
});

test('a fresh upload releases the previous reservation before starting', async t => {
  const server = backend(t);
  const input = file('replace');
  const client = api({ concurrency: 1 });
  server.reject = n => n === 2 && new Response(null, { status: 400 });
  await assert.rejects(client.upload(input, { skipProof: true }).result, { code: 'oss_error' });
  server.reject = undefined;
  server.onCancel = () => {
    server.remote.clear();
    return new Response(null, { status: 204 });
  };
  let released;
  server.onStart = () => { released = server.deleted; };
  const task = client.upload(input, { skipProof: true, resume: false });
  assert.equal((await task.result).state, 'ready');
  assert.equal(released, 1);
  assert.equal(server.starts, 2);
});

test('failed replacement keeps the checkpoint and does not reserve twice', async t => {
  const server = backend(t);
  const input = file('replace-denied');
  const client = api({ concurrency: 1 });
  const upload = resume => client.upload(input, { skipProof: true, resume }).result;
  server.reject = n => n === 2 && new Response(null, { status: 400 });
  await assert.rejects(upload(), { code: 'oss_error' });
  server.reject = undefined;
  server.onCancel = () => Response.json({ code: 'denied' }, { status: 403 });
  await assert.rejects(upload(false), { code: 'denied' });
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 1);
  assert.deepEqual(server.uploads, [1, 2, 2, 3, 4, 5]);
});

test('local expiry does not discard a server-committed upload on reload', async t => {
  const server = backend(t);
  const upload = () => api().upload(file('committed'), { skipProof: true }).result;
  server.expiresAt = new Date(Date.now() - 60_000).toISOString();
  server.onComplete = () => new Response(null, { status: 400 });
  await assert.rejects(upload(), { code: 'http_error' });
  server.state = 'done';
  server.onComplete = undefined;
  // A new page performs database housekeeping before opening the checkpoint.
  const { checkpoint } = await import('../dist/checkpoint.js?new-page');
  await checkpoint('other').get();
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 1);
  assert.equal(server.uploads.length, 5);
});

test('server expiration retires a checkpoint even before its local deadline', async t => {
  const server = backend(t);
  const upload = () => api().upload(file('expired'), { skipProof: true }).result;
  server.reject = () => new Response(null, { status: 400 });
  await assert.rejects(upload(), { code: 'oss_error' });
  server.reject = undefined;
  server.onStatus = () => {
    server.onStatus = undefined;
    return Response.json({ code: 'expired' }, { status: 410 });
  };
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 2);
});

test('instant audio proof polls to ready without issuing any part URLs', async t => {
  const server = backend(t, { instant: true, kind: 'audio' });
  const task = api().upload(file('instant'));
  const phases = new Set();
  task.on('progress', p => phases.add(p.phase));
  const asset = await task.result;
  assert.equal(asset.state, 'ready');
  assert.equal(asset.kind, 'audio');
  assert.deepEqual(server.signs, []);
  assert.deepEqual([...phases], ['hashing', 'verifying', 'processing', 'ready']);
});

test('replays proof and completion after losing a response without uploading twice', async t => {
  const server = backend(t);
  let submitted;
  server.onProof = () => {
    server.onProof = undefined;
    throw new TypeError('Connection closed after proof');
  };
  server.onComplete = body => {
    submitted = body.parts;
    server.onComplete = undefined;
    return new Response(null, { status: 503 });
  };
  assert.equal((await api().upload(file('replay')).result).state, 'ready');
  assert.equal(server.starts, 1);
  assert.deepEqual(server.uploads, [1, 2, 3, 4, 5]);
  assert.deepEqual(server.complete, submitted);
});

test('regular upload signs at most 16, runs 4 PUTs, re-signs 403 and sorts ETags', async t => {
  const server = backend(t, { size: 1 });
  let expired = true;
  server.reject = n => {
    if (expired && n === 1) {
      expired = false;
      return new Response(null, { status: 403 });
    }
  };
  const upload = createUploader(defaults);
  const task = upload(file('regular'));
  assert.equal((await task.result).id, 'asset');
  assert.equal(server.peak, 4);
  assert.equal(server.signs.filter(n => n === 1).length, 2);
  assert.deepEqual(server.complete, Array.from(vector, (_, i) => ({ number: i + 1, etag: 'etag-' + (i + 1), size: 1 })));
});

test('a slow PUT does not block the next signing batch', async t => {
  const server = backend(t, { size: 1 });
  const first = Promise.withResolvers();
  const timeout = setTimeout(first.resolve, 1500);
  t.after(() => clearTimeout(timeout));
  let overlapped = false;
  server.reject = number => {
    if (number === 1) return first.promise;
    if (number === 17) {
      overlapped = !server.remote.has(1);
      first.resolve();
    }
  };
  const task = api().upload(file('slow-first-part'), { skipProof: true });
  assert.equal((await task.result).state, 'ready');
  assert.equal(overlapped, true);
  assert.equal(server.peak, 4);
  assert.deepEqual(server.signs, Array.from(vector, (_, i) => i + 1));
  assert.deepEqual(server.complete.map(p => p.number), server.signs);
});

test('a failed PUT aborts the next pending signature request before resume', async t => {
  const server = backend(t, { size: 1 });
  const first = Promise.withResolvers();
  const signing = Promise.withResolvers();
  const upload = () => api().upload(file('cross-batch-failure'), { skipProof: true }).result;
  const timeout = setTimeout(() => { first.resolve(); signing.resolve(); }, 1500);
  t.after(() => clearTimeout(timeout));
  let aborted = false;
  server.reject = async number => {
    if (number !== 1) return;
    await first.promise;
    return new Response(null, { status: 400 });
  };
  server.onSign = ([n], signal) => {
    if (n !== 17) return;
    signal.addEventListener('abort', () => { aborted = true; signing.resolve(); }, { once: true });
    first.resolve();
    return signing.promise;
  };
  await assert.rejects(upload(), { code: 'oss_error' });
  assert.equal(aborted, true);
  assert.equal(server.active, 0);
  assert.equal(server.complete, undefined);
  server.reject = server.onSign = undefined;
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 1);
});

for (const skipProof of [false, true]) {
  test('reload checks file identity and reconciles local state with OSS, skipProof=' + skipProof, async t => {
    const name = 'reload-' + skipProof;
    const server = backend(t);
    server.reject = n => n === 3 && new Response(null, { status: 400 });
    const client = api({ concurrency: 1 });
    await assert.rejects(client.upload(file(name), { skipProof }).result, { code: 'oss_error' });
    assert.ok((await indexedDB.databases()).some(db => db.name === 'vora-upload'));
    const altered = Buffer.from(vector);
    altered[0]++;
    const wrong = api().upload(file(name, altered), { skipProof });
    await assert.rejects(wrong.result, { code: 'file_mismatch' });
    assert.equal(wrong.canDiscard, false);
    await wrong.cancel();
    assert.equal(server.deleted, 0);
    server.reject = undefined;
    server.remote.delete(2);
    server.remote.set(4, { number: 4, etag: 'untracked', size: 5 });
    server.uploads.length = 0;
    await api().upload(file(name), { skipProof }).result;
    assert.equal(server.starts, 1);
    // Parallel digests may start PUTs in any order. Only the manifest is ordered.
    assert.deepEqual(server.uploads.toSorted((a, b) => a - b), skipProof ? [2, 3, 4, 5] : [2, 3, 5]);
    assert.deepEqual(server.complete.map(p => p.number), [1, 2, 3, 4, 5]);
  });
}

test('pause aborts work and resume reconciles parts', async t => {
  const server = backend(t);
  const task = api({ concurrency: 1 }).upload(file('pause'), { skipProof: true });
  let paused = false;
  task.on('progress', p => {
    if (!paused && p.phase === 'uploading' && p.loaded) {
      paused = true;
      task.pause();
      setTimeout(() => task.resume(), 5);
    }
  });
  assert.equal((await task.result).state, 'ready');
  assert.equal(paused, true);
  assert.deepEqual(server.uploads, [1, 2, 3, 4, 5]);
});

test('an immediate second pause wins before a resumed task can issue requests', async t => {
  const server = backend(t);
  const paused = Promise.withResolvers();
  const task = api({ concurrency: 1 }).upload(file('double-pause'), { skipProof: true });
  const unsubscribe = task.on('progress', ({ phase }) => {
    if (phase === 'uploading') {
      unsubscribe();
      task.pause();
      paused.resolve();
    }
  });
  await paused.promise;
  await new Promise(setImmediate);
  const requests = fetch.mock.callCount();
  task.resume();
  task.pause();
  await new Promise(setImmediate);
  const duringPause = fetch.mock.callCount() - requests;
  task.resume();
  assert.equal((await task.result).state, 'ready');
  assert.equal(duringPause, 0);
  assert.equal(server.starts, 1);
});

test('pausing with a full IndexedDB quota retains acknowledged parts in the active task', async t => {
  const server = backend(t);
  const put = IDBObjectStore.prototype.put;
  t.mock.method(IDBObjectStore.prototype, 'put', function (...args) {
    if (this.name === 'parts') throw new DOMException('Storage full', 'QuotaExceededError');
    return put.apply(this, args);
  });
  const hashes = t.mock.method(crypto.subtle, 'digest');
  const task = api({ concurrency: 1 }).upload(file('quota'), { skipProof: true });
  let paused = false;
  task.on('progress', p => {
    if (!paused && p.phase === 'uploading' && p.loaded === 10) {
      paused = true;
      task.pause();
      server.remote.delete(2); // Always reconcile the in-memory records with OSS.
      task.resume();
    }
  });
  assert.equal((await task.result).state, 'ready');
  assert.equal(paused, true);
  assert.deepEqual(server.uploads, [1, 2, 2, 3, 4, 5]);
  assert.equal(hashes.mock.callCount(), 5);
});

test('failed checkpoint creation does not leave orphan part records', async t => {
  const server = backend(t);
  const put = IDBObjectStore.prototype.put;
  let writes = 0;
  t.mock.method(IDBObjectStore.prototype, 'put', function (...args) {
    if (this.name === 'sessions') throw new DOMException('Storage full', 'QuotaExceededError');
    writes++;
    return put.apply(this, args);
  });
  server.reject = n => n === 3 && new Response(null, { status: 400 });
  const task = api({ concurrency: 1 }).upload(file('no-session'), { skipProof: true });
  await assert.rejects(task.result, { code: 'oss_error' });
  assert.equal(server.remote.size, 2);
  assert.equal(writes, 0);
});

test('reload reads one checkpoint snapshot and hashes each part once even on ETag drift', async t => {
  const server = backend(t);
  const input = file('one-read');
  const upload = () => api({ concurrency: 1 }).upload(input, { skipProof: true }).result;
  server.reject = n => n === 3 && new Response(null, { status: 400 });
  await assert.rejects(upload(), { code: 'oss_error' });
  server.reject = undefined;
  server.uploads.length = 0;
  server.remote.get(2).etag = 'changed';
  const reads = t.mock.method(IDBObjectStore.prototype, 'getAll');
  const hashes = t.mock.method(crypto.subtle, 'digest');
  assert.equal((await upload()).state, 'ready');
  assert.deepEqual(server.uploads, [2, 3, 4, 5]);
  assert.equal(reads.mock.callCount(), 1);
  assert.equal(hashes.mock.callCount(), 5);
});

test('an unexpected IndexedDB disconnect does not abandon a resumable upload', async t => {
  const server = backend(t);
  const input = file('interrupted-storage');
  const upload = () => api({ concurrency: 1 }).upload(input, { skipProof: true }).result;
  const transactions = t.mock.method(IDBDatabase.prototype, 'transaction');
  server.reject = n => n === 3 && new Response(null, { status: 400 });
  await assert.rejects(upload(), { code: 'oss_error' });
  forceCloseDatabase(transactions.mock.calls.at(-1).this);
  server.reject = undefined;
  server.uploads.length = 0;
  assert.equal((await upload()).state, 'ready');
  assert.equal(server.starts, 1);
  assert.deepEqual(server.uploads, [3, 4, 5]);
});

test('resuming after a principal switch cannot create a session as a different account', async t => {
  const server = backend(t);
  const task = api().upload(file('switched'), { skipProof: true });
  task.on('progress', p => {
    if (p.phase !== 'uploading') return;
    task.pause();
    server.onStatus = () => Response.json({ code: 'not_found' }, { status: 404 });
    task.resume();
  });
  await assert.rejects(task.result, { code: 'not_found' });
  assert.equal(server.starts, 1);
  assert.deepEqual(server.uploads, []);
  server.onStatus = undefined;
  await api({ resumeScope: 'new-user' }).upload(file('switched'), { skipProof: true }).result;
  assert.equal(server.starts, 2);
});

test('parallel writers cannot modify a checkpoint while another caller cancels it', async t => {
  const server = backend(t);
  const input = file('shared');
  const upload = () => api().upload(input, { skipProof: true });
  const first = upload();
  const pending = Promise.withResolvers();
  const started = Promise.withResolvers();
  server.onCancel = () => {
    started.resolve();
    return pending.promise;
  };
  first.on('progress', p => {
    if (p.phase === 'uploading') void first.cancel();
  });
  const rejected = assert.rejects(first.result, { code: 'canceled' });
  await started.promise;
  await assert.rejects(upload().result, { code: 'upload_busy' });
  assert.equal(server.starts, 1);
  pending.resolve(new Response(null, { status: 204 }));
  await rejected;
  await upload().result;
  assert.equal(server.starts, 2);
});

test('a lock held by another tab prevents writing the same checkpoint', async t => {
  const server = backend(t);
  const input = file('another-tab');
  const key = JSON.stringify([baseURL, 'tenant-a', input.name, input.size, input.lastModified, true]);
  await navigator.locks.request('vora-upload:' + key, async () => {
    await assert.rejects(api({ resumeScope: 'tenant-a' }).upload(input, { skipProof: true }).result,
      { code: 'upload_busy' });
  });
  assert.equal(server.starts, 0);
  assert.equal((await api({ resumeScope: 'tenant-a' }).upload(input, { skipProof: true }).result).state, 'ready');
});

test('cancel waits for a creation acknowledgement and releases the server reservation', async t => {
  const server = backend(t);
  const ack = Promise.withResolvers();
  const started = Promise.withResolvers();
  server.onStart = async signal => {
    started.resolve();
    await ack.promise;
    signal.throwIfAborted();
  };
  const task = api().upload(file('cancel-start'));
  await started.promise;
  const complete = Promise.all([task.cancel(), assert.rejects(task.result, { code: 'canceled' })]);
  ack.resolve();
  await complete;
  assert.equal(server.deleted, 1);
  assert.deepEqual(server.deletions, ['/media/uploads/cancel-start']);
  assert.equal(server.starts, 1);
  assert.equal(server.uploads.length, 0);
});

for (const pause of [false, true]) {
  test('cancel releases an unknown reservation after a lost reply, pause=' + pause, async t => {
    const server = backend(t);
    const input = file('unknown-' + pause);
    const started = Promise.withResolvers();
    const ack = Promise.withResolvers();
    server.onStart = () => { started.resolve(); return ack.promise; };
    const task = api().upload(input, { skipProof: true });
    const ended = assert.rejects(task.result, { code: 'canceled' });
    await started.promise;
    if (pause) task.pause();
    ack.reject(new TypeError('connection reset after commit'));
    if (pause) await new Promise(setImmediate);
    await Promise.all([task.cancel(), ended]);
    assert.deepEqual(server.deletions, ['/media/upload-requests/' + server.requests[0].requestId]);
    assert.equal(server.requests.length, 1);
    assert.equal(server.uploads.length, 0);
    server.onStart = undefined;
    await api().upload(input, { skipProof: true }).result;
    assert.equal(server.starts, 2);
  });
}

test('canceling an older pending reservation preserves its key on cleanup failure', async t => {
  const server = backend(t);
  const input = file('unknown-cleanup-failed');
  server.onStart = () => new Response('{');
  await assert.rejects(api().upload(input).result, { code: 'invalid_response' });
  server.onStart = undefined;
  server.onCancel = () => Response.json({ code: 'route_missing' }, { status: 404 });
  const auth = Promise.withResolvers();
  let called = false;
  const task = api({ headers: () => {
    if (called) return defaults.headers();
    called = true;
    auth.resolve();
    return new Promise(() => {});
  } }).upload(input);
  await auth.promise;
  await Promise.all([assert.rejects(task.result, { code: 'canceled' }),
    assert.rejects(task.cancel(), { code: 'route_missing' })]);
  assert.deepEqual(server.deletions, ['/media/upload-requests/' + server.requests[0].requestId]);
  assert.equal((await api().upload(input).result).state, 'ready');
  assert.equal(server.starts, 1);
  assert.equal(server.requests.length, 2);
});

test('cancel while reading a restored session releases its existing reservation', async t => {
  const server = backend(t);
  const input = file('restore-cancel');
  const upload = () => api().upload(input, { skipProof: true });
  server.reject = () => new Response(null, { status: 400 });
  await assert.rejects(upload().result, { code: 'oss_error' });
  const reading = Promise.withResolvers();
  const response = Promise.withResolvers();
  server.onStatus = () => { reading.resolve(); return response.promise; };
  const task = upload();
  await reading.promise;
  const canceled = Promise.all([task.cancel(), assert.rejects(task.result, { code: 'canceled' })]);
  response.resolve(Response.json({ state: 'uploading' }));
  await canceled;
  assert.deepEqual(server.deletions, ['/media/uploads/restore-cancel']);
  server.onStatus = server.reject = undefined;
  assert.equal((await upload().result).state, 'ready');
  assert.equal(server.starts, 2);
});

test('cancel during a definitive creation refusal does not issue an extra DELETE', async t => {
  const server = backend(t);
  const started = Promise.withResolvers();
  const ack = Promise.withResolvers();
  server.onStart = () => { started.resolve(); return ack.promise; };
  const task = api().upload(file('denied-start'));
  await started.promise;
  const complete = Promise.all([task.cancel(), assert.rejects(task.result, { code: 'canceled' })]);
  ack.resolve(Response.json({ code: 'forbidden' }, { status: 403 }));
  await complete;
  assert.equal(server.deleted, 0);
});

test('cancel before dispatch releases the checkpoint without waiting for a shared token refresh', async t => {
  const server = backend(t);
  const token = Promise.withResolvers();
  const started = Promise.withResolvers();
  const input = file('pending-auth');
  const task = api({ headers: signal => { started.resolve(signal); return token.promise; } })
    .upload(input, { skipProof: true });
  const signal = await started.promise;
  const cancel = Promise.all([task.cancel(), assert.rejects(task.result, { code: 'canceled' })]);
  let expired = false;
  const timeout = setTimeout(() => { expired = true; token.resolve(defaults.headers()); }, 1000);
  t.after(() => clearTimeout(timeout));
  await cancel;
  assert.equal(expired, false);
  assert.equal(signal.aborted, true);
  assert.equal(server.starts, 0);
  assert.equal(server.deleted, 0);
  assert.equal((await api().upload(input, { skipProof: true }).result).state, 'ready');
  token.resolve(defaults.headers());
  assert.equal(server.starts, 1);
});

test('changed ETag forces a re-upload even when the local fingerprint still matches', async t => {
  const server = backend(t);
  const upload = () => api({ concurrency: 1 }).upload(file('drift')).result;
  server.reject = n => n === 3 && new Response(null, { status: 400 });
  await assert.rejects(upload(), { code: 'oss_error' });
  server.remote.get(1).etag = 'unexpected';
  server.reject = undefined;
  server.uploads.length = 0;
  await upload();
  assert.deepEqual(server.uploads, [1, 3, 4, 5]);
});

test('cancel while paused deletes the session and rejects result only once', async t => {
  const server = backend(t);
  const task = api().upload(file('cancel'), { skipProof: true });
  const stopped = new Promise(resolve => task.on('progress', p => {
    if (p.phase === 'uploading') { task.pause(); resolve(); }
  }));
  await stopped;
  await Promise.all([task.cancel(), assert.rejects(task.result, { code: 'canceled' })]);
  assert.equal(server.deleted, 1);
  assert.deepEqual(server.uploads, []);
});

test('detach releases the lock on a paused task and preserves confirmed parts', async t => {
  const server = backend(t);
  const input = file('detach-paused');
  const start = () => api({ concurrency: 1 }).upload(input, { skipProof: true });
  const first = start();
  const paused = Promise.withResolvers();
  first.on('progress', p => {
    if (p.phase === 'uploading' && p.loaded === 5) {
      first.pause();
      paused.resolve();
    }
  });
  await paused.promise;
  first.detach();
  await assert.rejects(first.result, { code: 'detached' });
  assert.equal(first.canDiscard, false);
  assert.equal((await start().result).state, 'ready');
  assert.equal(server.starts, 1);
  assert.equal(server.deleted, 0);
  assert.deepEqual(server.uploads, [1, 2, 3, 4, 5]);
});

test('detach during creation preserves a lost acknowledgement for the next task', async t => {
  const server = backend(t);
  const start = () => api().upload(file('detach-unknown'), { skipProof: true });
  const first = start();
  server.onStart = () => {
    first.detach();
    server.onStart = undefined;
    throw new TypeError('lost response');
  };
  await assert.rejects(first.result, { code: 'detached' });
  assert.equal((await start().result).state, 'ready');
  assert.equal(server.requests.length, 2);
  assert.equal(server.starts, 1);
  assert.equal(server.deleted, 0);
});

test('cancel after a Worker error releases the reservation even without IndexedDB', async t => {
  const server = backend(t);
  t.mock.method(IDBObjectStore.prototype, 'put', () => { throw new DOMException('Storage full', 'QuotaExceededError'); });
  t.mock.method(Worker.prototype, 'postMessage', () => { throw new Error('read failed'); });
  const task = api().upload(file('failed-hash'));
  await assert.rejects(task.result, { code: 'hash_failed' });
  assert.equal(task.canDiscard, true);
  assert.equal(server.deleted, 0);
  await task.cancel();
  assert.equal(task.canDiscard, false);
  await task.cancel();
  assert.deepEqual(server.deletions, ['/media/uploads/failed-hash']);
});

test('cancel after lost acknowledgement retries cleanup by the captured request ID', async t => {
  const server = backend(t);
  server.onStart = () => new Response('{');
  const task = api().upload(file('discard-request'));
  await assert.rejects(task.result, { code: 'invalid_response' });
  assert.equal(task.canDiscard, true);
  server.onCancel = () => Response.json({ code: 'forbidden' }, { status: 403 });
  await assert.rejects(task.cancel(), { code: 'forbidden' });
  assert.equal(task.canDiscard, true);
  server.onCancel = undefined;
  await task.cancel();
  assert.equal(task.canDiscard, false);
  const path = '/media/upload-requests/' + server.requests[0].requestId;
  assert.deepEqual(server.deletions, [path, path]);
  assert.equal(server.starts, 1);
});

test('discard after a transfer failure cannot interrupt a retry or remove a replacement', async t => {
  const server = backend(t);
  const input = file('failed-part');
  const start = (resume = true) => api({ concurrency: 1 }).upload(input, { skipProof: true, resume });
  server.reject = () => new Response(null, { status: 400 });
  const first = start();
  await assert.rejects(first.result, { code: 'oss_error' });
  assert.equal(first.canDiscard, true);
  const retry = start();
  await assert.rejects(first.cancel(), { code: 'upload_busy' });
  await assert.rejects(retry.result, { code: 'oss_error' });
  assert.equal(server.deleted, 0);
  server.onStart = () => Response.json({ id: 'new-session', state: 'uploading', size: input.size, partSize: 5 });
  const replacement = start(false);
  await assert.rejects(replacement.result, { code: 'oss_error' });
  await first.cancel();
  const { checkpoint } = await import('../dist/checkpoint.js');
  const key = JSON.stringify([baseURL, '', input.name, input.size, input.lastModified, true]);
  assert.equal((await checkpoint(key).get()).id, 'new-session');
  assert.deepEqual(server.deletions, ['/media/uploads/failed-part', '/media/uploads/failed-part']);
});

test('missing ETag does not leak signed URLs', async t => {
  const server = backend(t);
  server.reject = () => new Response();
  const task = api().upload(file('cors'), { skipProof: true });
  await assert.rejects(task.result, err => err.code === 'missing_etag' && !String(err).includes('PRIVATE'));
  assert.equal(server.complete, undefined);
});
