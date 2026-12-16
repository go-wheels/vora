import assert from 'node:assert/strict';
import { test } from 'node:test';
import { registerHooks } from 'node:module';
import { setImmediate } from 'node:timers/promises';
import { VoraError } from '@vora/sdk';
import { createAssets } from '@vora/sdk/assets';
import { createPlayer } from '@vora/sdk/player';

const options = { baseURL: 'https://app.test/media/' };

test('asset routes preserve IDs, slot and search terms', async t => {
  const requests = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    requests.push([url, init.method, init.body && JSON.parse(init.body)]);
    return new Response(null, { status: 204 });
  });
  const assets = createAssets(options);
  const ref = { type: 'entry', id: '134', slot: 'preview' };
  await assets.list({ q: 'clip #4', state: 'ready', limit: 10, offset: 0 });
  await assets.bind('a/2', ref);
  await assets.offline('a/2');
  await assets.update('a/2', { name: '新名称' });
  await assets.purge('a/2');
  const path = 'https://app.test/media/assets';
  assert.deepEqual(requests, [
    [path + '?q=clip+%234&state=ready&limit=10&offset=0', 'GET', undefined],
    [path + '/a%2F2/bind', 'POST', ref],
    [path + '/a%2F2/offline', 'POST', undefined],
    [path + '/a%2F2', 'PATCH', { name: '新名称' }],
    [path + '/a%2F2', 'DELETE', undefined],
  ]);
});

test('browse starts with an empty cursor and preserves filters and opaque positions', async t => {
  const urls = [];
  t.mock.method(globalThis, 'fetch', async url => {
    urls.push(url);
    return Response.json(urls.length === 1 ? { items: [], nextCursor: 'a+b/c' } : { items: [] });
  });
  const api = createAssets(options);
  const filter = { kind: 'video', q: '#1' };
  const first = await api.browse(filter);
  const last = await api.browse({ ...filter, cursor: first.nextCursor });
  assert.equal(last.nextCursor, undefined);
  assert.deepEqual(urls, [
    'https://app.test/media/assets?kind=video&q=%231&cursor=',
    'https://app.test/media/assets?kind=video&q=%231&cursor=a%2Bb%2Fc',
  ]);
});

test('mixed pagination modes fail before making a request', async t => {
  const assets = createAssets(options);
  const mock = t.mock.method(globalThis, 'fetch', async () => Response.json({ items: [] }));
  await assert.rejects(assets.list({ cursor: '' }), { code: 'invalid_query' });
  await assert.rejects(assets.browse({ offset: 0 }), { code: 'invalid_query' });
  assert.equal(mock.mock.callCount(), 0);
});

test('usage and reference reads respect caller cancellation', async t => {
  const assets = createAssets(options);
  const mock = t.mock.method(globalThis, 'fetch', async () => Response.json({}));
  const reason = new Error('view closed');
  const signal = AbortSignal.abort(reason);
  await assert.rejects(assets.usage(signal), err => err === reason);
  await assert.rejects(assets.refs('episode', signal), err => err === reason);
  assert.equal(mock.mock.callCount(), 0);
});

test('audio listing filters by kind and preserves source metadata', async t => {
  const asset = {
    id: 'episode', kind: 'audio', state: 'ready', mime: 'audio/flac',
    duration: 78.25, sampleRate: 44100, channels: 2, width: 0, height: 0,
  };
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    assert.equal(url, 'https://app.test/media/assets?kind=audio&state=ready&limit=8');
    assert.equal(init.method, 'GET');
    return Response.json({ items: [asset], total: 1 });
  });
  const page = await createAssets(options).list({ kind: 'audio', state: 'ready', limit: 8 });
  assert.deepEqual(page.items, [asset]);
});

test('invalid or ambiguous API URLs are rejected without exposing credentials', () => {
  for (const baseURL of ['https://PRIVATE@bad host', 'https://app.test/media?', 'https://app.test/media#']) {
    assert.throws(() => createAssets({ baseURL }), err => err instanceof VoraError && !err.message.includes('PRIVATE'));
  }
});

test('invalid auth headers cannot expose credentials through SDK errors', async t => {
  const mock = t.mock.method(globalThis, 'fetch', async () => assert.fail('unexpected request'));
  const headers = async () => ({ Authorization: 'Bearer PRIVATE\nVALUE' });
  await assert.rejects(createAssets({ ...options, headers }).list(), error =>
    error instanceof VoraError && error.code === 'invalid_headers' && !error.message.includes('PRIVATE'));
  assert.equal(mock.mock.callCount(), 0);
});

test('the request deadline bounds stalled credential lookup without dispatch', async t => {
  const deadline = new AbortController();
  let configured;
  t.mock.method(AbortSignal, 'timeout', ms => { configured = ms; return deadline.signal; });
  const mock = t.mock.method(globalThis, 'fetch', async () => assert.fail('unexpected request'));
  const token = Promise.withResolvers();
  const assets = createAssets({ ...options, requestTimeoutMs: 4567, headers: () => token.promise });
  const pending = assets.reuse('a');
  deadline.abort();
  await assert.rejects(pending, { code: 'timeout' });
  token.resolve({ Authorization: 'Bearer new' });
  await setImmediate();
  assert.equal(configured, 4567);
  assert.equal(mock.mock.callCount(), 0);
});

test('a stalled response body can time out without replaying an asset mutation', async t => {
  const deadline = new AbortController();
  t.mock.method(AbortSignal, 'timeout', () => deadline.signal);
  const mock = t.mock.method(globalThis, 'fetch', async (_, { signal }) => new Response(new ReadableStream({
    start(c) { signal.addEventListener('abort', () => c.error(signal.reason), { once: true }); },
  })));
  const pending = createAssets(options).reuse('a');
  deadline.abort();
  await assert.rejects(pending, { code: 'timeout' });
  assert.equal(mock.mock.callCount(), 1);
});

test('invalid timer intervals and non-JSON metadata fail locally', async t => {
  for (const invalid of [{ requestTimeoutMs: 0 }, { partTimeoutMs: NaN }, { pollIntervalMs: 2 ** 31 }]) {
    assert.throws(() => createAssets({ ...options, ...invalid }), { code: 'bad_interval' });
  }
  const mock = t.mock.method(globalThis, 'fetch', async () => assert.fail('unexpected request'));
  await assert.rejects(createAssets(options).update('a', { metadata: { key: 3n } }), { code: 'invalid_request' });
  assert.equal(mock.mock.callCount(), 0);
});

test('deletion conflicts expose the business references on VoraError', async t => {
  const references = [{ type: 'lesson', id: '234', slot: 'intro' }];
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json({ code: 'in_use', message: 'Still in use', references }, { status: 409 }));
  await assert.rejects(createAssets(options).purge('x'), error => {
    assert.ok(error instanceof VoraError);
    assert.equal(error.code, 'in_use');
    assert.equal(error.status, 409);
    assert.deepEqual(error.references, references);
    return true;
  });
});

test('download preserves the signed name and shared CDN prefix verbatim', async t => {
  const name = Buffer.from('课程 100%.pdf').toString('hex');
  const url = 'https://cdn.test/apps/team-a/v1/k/1800001800/' + 'a'.repeat(64) + '/original/' + 'b'.repeat(32) + '/' + name;
  t.mock.method(globalThis, 'fetch', async (endpoint, request) => {
    assert.equal(endpoint, 'https://app.test/media/assets/doc/download');
    assert.equal(request.method, 'POST');
    return Response.json({ url, expiresAt: new Date(Date.now() + 1800000) });
  });
  assert.equal((await createAssets(options).download('doc')).url, url);
});

test('rejects non-HTTPS tickets and surfaces structured host errors', async t => {
  const assets = createAssets(options);
  const mock = t.mock.method(globalThis, 'fetch', async () =>
    Response.json({ url: 'http://cdn.test/file?key=PRIVATE', expiresAt: new Date(Date.now() + 10000) }));
  await assert.rejects(assets.download('x'), e => e.code === 'unsafe_url' && !e.message.includes('PRIVATE'));
  mock.mock.mockImplementation(async () => Response.json({ code: 'denied', message: 'No access' }, { status: 403 }));
  await assert.rejects(assets.play('x'), e => e instanceof VoraError && e.code === 'denied' && e.status === 403);
});

class MediaElement extends EventTarget {
  constructor(kind) {
    super();
    this.tagName = kind.toUpperCase();
  }
  paused = true;
  currentTime = 0;
  playbackRate = 1;
  crossOrigin = null;
  canPlayType() { return 'probably'; }
  set src(value) { this.url = value; this.currentTime = 0; this.paused = true; this.playbackRate = 1; }
  removeAttribute(name) { if (name === 'src') this.url = undefined; }
  load() {}
  async play() { this.paused = false; this.dispatchEvent(new Event('play')); }
}

// A native player can defer fetching metadata until play() for each source.
class DeferredElement extends MediaElement {
  constructor(kind, preload) {
    super(kind);
    this.preloadAttribute = preload;
  }
  get preload() { return this.preloadAttribute ?? 'none'; }
  set preload(value) { this.preloadAttribute = value; }
  set src(url) { super.src = url; this.requested = false; }
  play() { this.requested = true; return super.play(); }
  metadata() {
    if (this.requested) this.dispatchEvent(new Event('loadedmetadata'));
  }
}

function playlist(n) {
  return 'https://cdn.test/apps/team-a/v1/k/1800003600/' + String(n).repeat(64) + '/vod/' + 'a'.repeat(32) + '/master.m3u8';
}

function ticket(n) {
  return Response.json({ url: playlist(n), expiresAt: new Date(Date.now() + 3600000) });
}

function interruptedBody(status = 200) {
  return new Response(new ReadableStream({
    start(controller) { controller.error(new TypeError('Response stream interrupted')); },
  }), { status });
}

test('a distant ticket expiry cannot overflow the renewal timer', async t => {
  const schedule = t.mock.method(globalThis, 'setTimeout', () => 1);
  t.mock.method(globalThis, 'fetch', async () => Response.json({
    url: playlist(1), expiresAt: new Date(Date.now() + 30 * 86_400_000),
  }));
  const player = await createPlayer(options)(new MediaElement('audio'), 'episode');
  t.after(player.destroy);
  assert.equal(schedule.mock.calls.at(-1).arguments[1], 2_147_483_647);
});

for (const paused of [false, true]) {
  test(`an early renewal timer survives clock rounding while ${paused ? 'paused' : 'playing'}`, async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] });
    let now = Date.now();
    t.mock.method(Date, 'now', () => now);
    let calls = 0;
    t.mock.method(globalThis, 'fetch', async () => ticket(++calls));
    const element = new MediaElement('video');
    const player = await createPlayer(options)(element, 'clip');
    t.after(player.destroy);
    if (!paused) await element.play();

    // The browser fires the timer while Date.now() is still one millisecond behind.
    now += 3_539_999;
    t.mock.timers.tick(3_540_000);
    await setImmediate();
    if (paused) {
      assert.equal(calls, 1);
      await element.play();
      await setImmediate();
    }
    assert.equal(calls, 2);
    assert.equal(element.url, playlist(2));
    element.dispatchEvent(new Event('loadedmetadata'));
    assert.equal(element.paused, false);
    assert.equal(calls, 2);
  });
}

test('an interrupted audio renewal keeps playing until the new ticket arrives', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: Date.now() });
  let calls = 0;
  t.mock.method(globalThis, 'fetch', async () => ++calls === 2 ? interruptedBody() : ticket(calls));
  const element = new MediaElement('audio');
  let failure;
  const handle = await createPlayer(options)(element, 'episode', { onError: err => { failure = err; } });
  t.after(handle.destroy);
  element.currentTime = 32;
  element.playbackRate = 1.25;
  await element.play();
  t.mock.timers.tick(3540000);
  await setImmediate();
  assert.equal(calls, 2);
  assert.equal(failure, undefined);
  assert.equal(element.url, playlist(1));
  assert.equal(element.paused, false);
  t.mock.timers.tick(500);
  await setImmediate();
  assert.equal(calls, 3);
  assert.equal(element.url, playlist(3));
  element.dispatchEvent(new Event('loadedmetadata'));
  assert.equal(element.currentTime, 32);
  assert.equal(element.playbackRate, 1.25);
  assert.equal(element.paused, false);
});

test('HTTP denials, invalid JSON and business writes are not retried on body errors', async t => {
  const assets = createAssets(options);
  const mock = t.mock.method(globalThis, 'fetch', async () => interruptedBody(403));
  await assert.rejects(assets.list(), { code: 'http_error', status: 403 });
  mock.mock.mockImplementation(async () => new Response('{'));
  await assert.rejects(assets.list(), { code: 'invalid_response' });
  mock.mock.mockImplementation(async () => interruptedBody());
  await assert.rejects(assets.reuse('episode'), { code: 'network_error' });
  assert.equal(mock.mock.callCount(), 3);
});

function mockHls(t, shim) {
  const hook = registerHooks({
    resolve(name, ctx, next) {
      if (name === 'hls.js') return { url: 'data:text/javascript,' + encodeURIComponent(shim), shortCircuit: true };
      return next(name, ctx);
    },
  });
  t.after(() => hook.deregister());
}

test('component teardown does not wait for the hls.js chunk to finish loading', async t => {
  const loading = Promise.withResolvers();
  const release = Promise.withResolvers();
  globalThis.testImport = { loading, release };
  mockHls(t, 'globalThis.testImport.loading.resolve(); await globalThis.testImport.release.promise; export default class Hls {}');
  t.after(() => { release.resolve(); delete globalThis.testImport; });
  const controller = new AbortController();
  const video = new MediaElement('video');
  video.canPlayType = () => '';
  video.src = 'https://app.test/original.mp4';
  t.mock.method(globalThis, 'fetch', async () => ticket(1));
  const pending = createPlayer(options)(video, 'x', { signal: controller.signal });
  await loading.promise;
  controller.abort();
  const result = await Promise.race([pending.catch(error => error.code), setImmediate('waiting')]);
  release.resolve();
  assert.equal(result, 'canceled');
  await setImmediate();
  assert.equal(video.url, 'https://app.test/original.mp4');
});

test('a synchronous fatal hls.js attachment error rejects and releases the player', async t => {
  mockHls(t, `export default class Hls {
    static isSupported() { return true }
    static Events = { ERROR: 'error' }
    on(_, notify) { this.notify = notify }
    loadSource(url) { this.url = url }
    attachMedia(element) {
      this.element = element
      element.src = this.url
      this.notify('error', { fatal: true })
    }
    destroy() { this.element.stopped = true }
  }`);
  const controller = new AbortController();
  t.after(() => controller.abort());
  const element = new MediaElement('video');
  element.canPlayType = () => '';
  t.mock.method(globalThis, 'fetch', async () => ticket(1));
  await assert.rejects(createPlayer(options)(element, 'x', { signal: controller.signal }), { code: 'playback_failed' });
  assert.equal(element.stopped, true);
  assert.equal(element.url, undefined);
  assert.equal(element.crossOrigin, null);
});

test('caller abort while reading a ticket preserves the abort reason', async t => {
  const controller = new AbortController();
  const reason = new Error('component detached');
  let stream;
  const body = new ReadableStream({ start(c) { stream = c; } });
  t.mock.method(globalThis, 'fetch', async () => new Response(body));
  const pending = createAssets(options).play('episode', controller.signal);
  await setImmediate();
  controller.abort(reason);
  stream.error(new TypeError('Response stream interrupted'));
  await assert.rejects(pending, error => error === reason);
});

for (const kind of ['audio', 'video']) {
  test(`native ${kind} resumes after renewal when metadata waits for play()`, async t => {
    let now = Date.now();
    let calls = 0;
    t.mock.method(Date, 'now', () => now);
    t.mock.method(globalThis, 'fetch', async () => ticket(++calls));
    const attribute = kind === 'audio' ? 'none' : null;
    const element = new DeferredElement(kind, attribute);
    const player = await createPlayer(options)(element, kind);
    t.after(player.destroy);
    assert.equal(element.requested, false);
    element.currentTime = 36.6;
    element.playbackRate = 1.5;
    now += 3550000;
    await element.play();
    await setImmediate();
    assert.equal(element.url, playlist(2));
    element.metadata();
    assert.equal(element.currentTime, 36.6);
    assert.equal(element.playbackRate, 1.5);
    assert.equal(element.paused, false);
    player.destroy();
    assert.equal(element.preloadAttribute, attribute);
  });

  test(`native ${kind} renews before expiry and restores time and speed, then tears down`, async t => {
    let now = Date.now();
    let calls = 0;
    t.mock.method(Date, 'now', () => now);
    t.mock.method(globalThis, 'fetch', async (endpoint, request) => {
      assert.equal(endpoint, 'https://app.test/media/assets/' + kind + '/play');
      assert.equal(request.method, 'POST');
      return ticket(++calls);
    });
    const element = new MediaElement(kind);
    const handle = await createPlayer(options)(element, kind);
    t.after(handle.destroy);
    assert.equal(element.crossOrigin, 'anonymous');
    element.currentTime = 37.4;
    element.playbackRate = 1.5;
    now += 3550000;
    await element.play();
    await setImmediate();
    assert.equal(element.url, playlist(2));
    element.dispatchEvent(new Event('loadedmetadata'));
    assert.equal(element.currentTime, 37.4);
    assert.equal(element.playbackRate, 1.5);
    assert.equal(element.paused, false);
    handle.destroy();
    assert.equal(element.crossOrigin, null);
    assert.equal(element.url, undefined);
    now += 3600000;
    await element.play();
    assert.equal(calls, 2);
  });

  test(`hls.js loads on demand for ${kind} and a denied renewal clears the source`, async t => {
    const shim = 'export default class Hls {' +
      'static isSupported(){return true} static Events={ERROR:"error"}; on(){} ' +
      'attachMedia(element){this.element=element;element.src=this.url} loadSource(url){this.url=url}' +
      'destroy(){this.element.stopped=true}}';
    mockHls(t, shim);
    let now = Date.now();
    t.mock.method(Date, 'now', () => now);
    const mock = t.mock.method(globalThis, 'fetch', async () => ticket(1));
    const element = new MediaElement(kind);
    element.canPlayType = () => '';
    let error;
    const player = await createPlayer(options)(element, kind, { onError: e => { error = e; } });
    t.after(player.destroy);
    assert.equal(element.url, playlist(1));
    now += 3600000;
    mock.mock.mockImplementation(async () => Response.json({ code: 'offline', message: 'Unavailable' }, { status: 403 }));
    await element.play();
    await setImmediate();
    assert.equal(element.url, undefined);
    assert.equal(element.stopped, true);
    assert.equal(error.code, 'offline');
  });
}

test('overlapping source reloads restore the original position once and respect a later pause', async t => {
  let now = Date.now();
  let calls = 0;
  t.mock.method(Date, 'now', () => now);
  t.mock.method(globalThis, 'fetch', async () => ticket(++calls));
  const element = new DeferredElement('audio', 'none');
  const player = await createPlayer(options)(element, 'audio');
  t.after(player.destroy);
  element.currentTime = 42;
  element.playbackRate = 1.25;
  now += 3550000;
  await element.play();
  await setImmediate();
  // Another ticket is issued before the previous source delivered metadata.
  now += 3550000;
  element.dispatchEvent(new Event('error'));
  await setImmediate();
  assert.equal(element.url, playlist(3));
  element.paused = true;
  element.dispatchEvent(new Event('pause'));
  element.metadata();
  assert.equal(element.currentTime, 42);
  assert.equal(element.playbackRate, 1.25);
  assert.equal(element.paused, true);
  element.currentTime = 49;
  element.metadata();
  assert.equal(element.currentTime, 49);
});

test('pausing during authorization does not force a deferred native source to play', async t => {
  let now = Date.now();
  const renewal = Promise.withResolvers();
  t.mock.method(Date, 'now', () => now);
  const mock = t.mock.method(globalThis, 'fetch', async () => ticket(1));
  const element = new DeferredElement('audio', 'none');
  const player = await createPlayer(options)(element, 'audio');
  t.after(player.destroy);
  mock.mock.mockImplementation(() => renewal.promise);
  element.currentTime = 21;
  now += 3550000;
  await element.play();
  element.paused = true;
  renewal.resolve(ticket(2));
  await setImmediate();
  assert.equal(element.url, playlist(2));
  assert.equal(element.requested, false);
  assert.equal(element.paused, true);
  await element.play();
  element.metadata();
  assert.equal(element.currentTime, 21);
});

test('component teardown cancels a pending authorization before video attachment', async t => {
  const inFlight = Promise.withResolvers();
  const controller = new AbortController();
  const video = new MediaElement('video');
  t.mock.method(globalThis, 'fetch', async () => inFlight.promise);
  const loading = createPlayer(options)(video, 'x', { signal: controller.signal });
  controller.abort();
  inFlight.resolve(ticket(1));
  await assert.rejects(loading, { code: 'canceled' });
  assert.equal(video.url, undefined);
  assert.equal(video.crossOrigin, null);
});

test('a failed first authorization leaves a host-managed media source untouched', async t => {
  const audio = new MediaElement('audio');
  audio.src = 'https://app.test/intro.mp3';
  audio.crossOrigin = 'use-credentials';
  const load = t.mock.method(audio, 'load');
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json({ code: 'denied' }, { status: 403 }));
  await assert.rejects(createPlayer(options)(audio, 'denied'), { code: 'denied' });
  assert.equal(audio.url, 'https://app.test/intro.mp3');
  assert.equal(audio.crossOrigin, 'use-credentials');
  assert.equal(load.mock.callCount(), 0);
});

test('a late authorization cannot replace or clear a newer video', async t => {
  const inFlight = Promise.withResolvers();
  const video = new MediaElement('video');
  const attach = createPlayer(options);
  t.mock.method(globalThis, 'fetch', async url =>
    url.includes('/first/') ? inFlight.promise : ticket(2));
  const first = attach(video, 'first');
  const second = await attach(video, 'second');
  t.after(second.destroy);
  inFlight.resolve(ticket(1));
  await assert.rejects(first, { code: 'canceled' });
  assert.equal(video.url, playlist(2));
  assert.equal(video.crossOrigin, 'anonymous');
});

test('component teardown detaches immediately while the header provider is pending', async t => {
  const controller = new AbortController();
  const token = Promise.withResolvers();
  const video = new MediaElement('video');
  video.src = 'https://app.test/intro.mp4';
  const mock = t.mock.method(globalThis, 'fetch', async () => ticket(1));
  const attach = createPlayer({ ...options, headers: () => token.promise });
  const pending = attach(video, 'episode', { signal: controller.signal });
  controller.abort();
  const result = await Promise.race([pending.catch(error => error.code), setImmediate('waiting')]);
  token.reject(new Error('Late token refresh failure'));
  assert.equal(result, 'canceled');
  assert.equal(mock.mock.callCount(), 0);
  assert.equal(video.url, 'https://app.test/intro.mp4');
});
