import type Hls from 'hls.js';
import { createAPI, createTicketRequest, VoraError, waitFor, type VoraOptions } from './core.js';

export { VoraError, type VoraOptions } from './core.js';

export interface PlayerOptions {
  onError?: (error: VoraError) => void;
  /** Cancel initial authorization, renewals and playback on component unmount. */
  signal?: AbortSignal;
}
export interface Player {
  destroy(): void;
}

const players = new WeakMap<HTMLMediaElement, Player>();

export function createPlayer(options: VoraOptions) {
  const play = createTicketRequest(createAPI(options), 'play');
  return async function attach(element: HTMLMediaElement, assetId: string, config: PlayerOptions = {}): Promise<Player> {
    if (config.signal?.aborted) throw new VoraError('canceled', 'Player detached.');
    players.get(element)?.destroy();
    const lifetime = new AbortController();
    const { signal } = lifetime;
    let originalCrossOrigin: string | null | undefined;
    let hls: Hls | undefined;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let refreshing = false;
    let renewAt = Infinity;
    let restore: { time: number; speed: number; play: boolean } | undefined;

    function destroy() {
      if (signal.aborted) return;
      lifetime.abort();
      clearTimeout(timer);
      hls?.destroy();
      // The host still owns the source until the initial authorization succeeds.
      if (originalCrossOrigin !== undefined) {
        element.removeAttribute('src');
        element.crossOrigin = originalCrossOrigin;
        element.load();
      }
      players.delete(element);
    }
    const handle = { destroy };
    players.set(element, handle);
    config.signal?.addEventListener('abort', destroy, { once: true, signal });

    function fail(reason: unknown) {
      if (signal.aborted) return;
      const error = reason instanceof VoraError ? reason : new VoraError('playback_failed', 'HLS playback failed.');
      destroy();
      if (config.onError) config.onError(error);
      else element.dispatchEvent(new CustomEvent('voraerror', { detail: error }));
    }

    function sourceError() {
      if (signal.aborted || refreshing) return;
      if (Date.now() >= renewAt) void refresh().catch(fail);
      else fail(new VoraError('playback_failed', 'HLS playback failed.'));
    }
    function onPlay() {
      if (element.paused) return;
      if (restore) restore.play = false;
      if (Date.now() >= renewAt) void refresh().catch(fail);
    }
    function resume() {
      void element.play().catch(() => { /* A browser may require a new gesture. */ });
    }
    function onMetadata() {
      if (!restore) return;
      const state = restore;
      restore = undefined;
      element.currentTime = state.time;
      element.playbackRate = state.speed;
      if (state.play && element.paused) resume();
    }

    async function refresh() {
      if (signal.aborted || refreshing) return;
      refreshing = true;
      try {
        const ticket = await play(assetId, signal);
        signal.throwIfAborted();
        const native = !!element.canPlayType('application/vnd.apple.mpegurl') &&
          (navigator.vendor === 'Apple Computer, Inc.' || !('MediaSource' in globalThis));
        const Engine = native ? undefined : (await waitFor(import('hls.js'), signal)).default;
        signal.throwIfAborted();
        if (Engine && !Engine.isSupported()) throw new VoraError('unsupported_hls', 'This browser cannot play HLS.');

        const renewing = renewAt !== Infinity;
        // A second reload before metadata arrives must not snapshot the reset
        // position and rate of the intermediate source.
        const time = renewing ? restore?.time ?? element.currentTime : 0;
        const playing = renewing && (restore?.play || (!element.paused && !element.ended));
        const playNow = native && playing && element.preload === 'none';
        if (renewing) {
          restore = { time, speed: restore?.speed ?? element.playbackRate, play: playing && !playNow };
        } else originalCrossOrigin = element.crossOrigin;
        hls?.destroy();
        element.crossOrigin = 'anonymous';
        if (Engine) {
          const current = hls = new Engine({ startPosition: time });
          // A new engine can fail synchronously during attachment, while
          // sourceError still ignores errors from the previous source.
          let failed = false;
          let onFatal = () => { failed = true; };
          current.on(Engine.Events.ERROR, (_, details) => {
            if (hls === current && details.fatal) onFatal();
          });
          current.loadSource(ticket.url);
          if (!failed) current.attachMedia(element);
          if (failed) throw new VoraError('playback_failed', 'HLS playback failed.');
          onFatal = sourceError;
        } else {
          element.src = ticket.url;
        }
        const now = Date.now();
        const remaining = Date.parse(ticket.expiresAt) - now;
        const lead = Math.min(60_000, remaining / 5);
        // Avoid setTimeout overflow if the device clock is far behind.
        const delay = Math.min(2_147_483_647, Math.max(1, remaining - lead));
        renewAt = now + delay;
        clearTimeout(timer);
        timer = setTimeout(() => {
          // Timer precision can differ from Date.now(). Keep renewal due
          // even if the timer fires early and playback is currently paused.
          renewAt = 0;
          onPlay();
        }, delay);
        // With preload=none the native player may wait for play() before
        // requesting metadata. Leave the host's preload attribute untouched.
        if (playNow) resume();
      } finally {
        refreshing = false;
      }
    }

    element.addEventListener('play', onPlay, { signal });
    element.addEventListener('loadedmetadata', onMetadata, { signal });
    element.addEventListener('error', sourceError, { signal });
    try {
      await refresh();
      signal.throwIfAborted();
      return handle;
    } catch (err) {
      const canceled = signal.aborted;
      destroy();
      if (canceled) throw new VoraError('canceled', 'Player detached.');
      if (err instanceof VoraError) throw err;
      throw new VoraError('player_error', 'Could not initialize playback.');
    }
  };
}
