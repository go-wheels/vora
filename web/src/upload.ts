import { assetPath, createAPI, idPath, retry, sleep, VoraError, type API, type VoraOptions } from './core.js';
import { checkpoint, exclusive } from './checkpoint.js';
import { checkSaved, hashFile, mismatch, transfer, type Session } from './transfer.js';
import type { Asset } from './assets.js';

export { VoraError, type VoraOptions } from './core.js';
export type { Asset, MediaKind } from './assets.js';

export interface UploadOptions {
  skipProof?: boolean;
  /** Pass false to cancel the matching unfinished session before starting a new one. */
  resume?: boolean;
}

export interface UploadProgress {
  phase: 'hashing' | 'uploading' | 'verifying' | 'processing' | 'paused' | 'ready';
  loaded: number;
  total: number;
}

type Listener = (progress: UploadProgress) => void;
type Reservation = { id: string } | { requestId: string };
export interface UploadTask {
  readonly result: Promise<Asset>;
  /** Set after ingest, including when transcoding later fails. */
  readonly assetId: string | undefined;
  /** A failed task still has an unfinished reservation that cancel() can release. */
  readonly canDiscard: boolean;
  on(event: 'progress', fn: Listener): () => void;
  pause(): void;
  resume(): void;
  /** Stop this task without canceling the remote upload or deleting its checkpoint. */
  detach(): void;
  /** Cancel the active upload or explicitly abandon this task's failed reservation. */
  cancel(): Promise<void>;
}

class Task implements UploadTask {
  readonly result: Promise<Asset>;
  private readonly store: ReturnType<typeof checkpoint>;
  private readonly key: string;
  private readonly listeners = new Set<Listener>();
  private readonly skip: boolean;
  private stopped?: VoraError;
  private remaining?: Reservation;
  private cleanupError?: unknown;
  private controller = new AbortController();
  private finished = false;
  private paused?: Promise<void>;
  private wake?: () => void;
  private session?: Session;
  private requestId?: string;
  private pending?: Reservation;
  private checked?: string;
  private index?: string;
  private loaded = 0;

  constructor(
    private api: API, private options: VoraOptions, private concurrency: number,
    private file: File, private upload: UploadOptions,
  ) {
    this.skip = !!upload.skipProof;
    this.key = JSON.stringify([api.baseURL, options.resumeScope ?? '', file.name, file.size, file.lastModified, this.skip]);
    this.store = checkpoint(this.key);
    this.result = exclusive(this.key, async () => {
      try {
        return await this.run();
      } catch (error) {
        await this.handleFailure(error);
        throw error;
      }
    }).finally(() => {
      this.finished = true;
      this.listeners.clear();
      this.store.parts.clear();
    });
  }

  on(_event: 'progress', fn: Listener) {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  }

  get assetId() {
    return this.session?.assetId;
  }

  get canDiscard() {
    return this.finished && !!this.remaining;
  }

  private report(phase: UploadProgress['phase'], loaded: number) {
    this.loaded = loaded;
    for (const fn of this.listeners) {
      fn({ phase, loaded, total: this.file.size });
    }
  }

  pause() {
    if (this.finished || this.stopped || this.paused) return;
    this.paused = new Promise(resolve => { this.wake = resolve; });
    this.controller.abort();
    this.report('paused', this.loaded);
  }

  resume() {
    this.wake?.();
    this.wake = undefined;
    this.paused = undefined;
  }

  private stop(error: VoraError) {
    if (this.finished || this.stopped) return;
    this.stopped = error;
    this.controller.abort();
    this.resume();
  }

  detach() {
    this.stop(new VoraError('detached', 'Upload detached.'));
  }

  async cancel() {
    if (!this.finished) {
      this.stop(new VoraError('canceled', 'Upload canceled.'));
      await this.result.catch(() => {});
      if (this.cleanupError) throw this.cleanupError;
    }
    // A failure may have preceded cancel() by a single microtask. Reacquire
    // the lock and only release the reservation captured by this task.
    const target = this.remaining;
    if (target) await exclusive(this.key, () => this.discard(target));
  }

  private async handleFailure(error: unknown) {
    const session = this.session;
    const target = session ?? this.pending;
    if (!target) {
      // A definitive refusal or an abort before dispatch reserves nothing.
      if (this.requestId) await this.store.remove();
      return;
    }
    if (session?.assetId || session?.state === 'canceled' ||
        (session?.state === 'failed' && !session.retryable)) return;
    if (this.stopped?.code === 'detached' || (error instanceof VoraError && error.code === 'file_mismatch')) return;

    this.remaining = target;
    if (this.stopped?.code === 'canceled') {
      try {
        await this.discard(target);
      } catch (err) {
        this.cleanupError = err;
      }
    }
  }

  private async discard(target: Reservation) {
    const path = 'id' in target
      ? '/uploads/' + idPath(target.id)
      : '/upload-requests/' + idPath(target.requestId);
    const signal = AbortSignal.timeout(15000);
    try {
      await retry(() => this.api.request<void>(path, 'DELETE', undefined, signal), signal);
    } catch (err) {
      // DELETE by request ID always returns 204 for absent or committed uploads.
      // A 404 there may mean the route is missing. Preserve the checkpoint.
      if (!('id' in target && err instanceof VoraError && (err.status === 404 || err.status === 410 ||
          (err.status === 409 && err.code === 'invalid_state')))) throw err;
    }
    this.remaining = undefined;
    this.pending = undefined;
    await this.store.remove('id' in target ? target.id : undefined);
  }

  private async run(): Promise<Asset> {
    if (!this.file.size) throw new VoraError('empty_file', 'Select a non-empty file.');
    for (;;) {
      // resume() and a second pause() may run before this continuation.
      while (this.paused) await this.paused;
      if (this.stopped) throw this.stopped;
      this.controller = new AbortController();
      const { signal } = this.controller;
      try {
        const value = await this.attempt(signal);
        signal.throwIfAborted();
        return value;
      } catch (err) {
        if (this.stopped) throw this.stopped;
        if (signal.aborted) continue;
        if (err instanceof VoraError) throw err;
        throw new VoraError('upload_error', 'Upload failed. Check browser storage and Worker support.');
      }
    }
  }

  private async create(requestId: string, signal: AbortSignal) {
    const { name, size } = this.file;
    const body = { requestId, name, size, skipProof: this.skip };
    // Once dispatched, wait for the ID even on cancellation so we can release
    // the reservation. A lost acknowledgement replays the same operation.
    const session = await retry(async () => {
      let sent = false;
      try {
        const created = await this.api.request<Session>('/uploads', 'POST', body, signal, () => { sent = true; });
        if (!created?.id) throw new VoraError('invalid_response', 'Missing upload session ID.');
        return created;
      } catch (err) {
        // A definitive refusal cannot reserve space. It also cannot resolve
        // the outcome of an earlier request whose reply was lost.
        const status = err instanceof VoraError ? err.status : undefined;
        if (sent && (!status || status === 408 || status >= 500)) this.pending = { requestId };
        throw err;
      }
    }, signal);
    this.pending = undefined;
    await this.store.save({ id: session.id, expiresAt: session.expiresAt });
    return session;
  }

  private async open(signal: AbortSignal) {
    // A paused task must never silently recreate the upload under a new
    // principal. Only explicitly reselecting the file may start a new session.
    if (this.session) {
      return this.api.request<Session>('/uploads/' + idPath(this.session.id), 'GET', undefined, signal);
    }
    // Pause may interrupt a retry or the checkpoint write itself.
    if (this.requestId) return this.create(this.requestId, signal);
    const old = await this.store.get();
    // Cancellation can interrupt the status lookup before we have a Session.
    this.pending = old;
    if (old && this.upload.resume === false) {
      // Release quota first. Never recreate an unknown session just to cancel it.
      signal.throwIfAborted();
      await this.discard(old);
    } else if (old) {
      // A refreshed page may not have learned the upload ID yet.
      try {
        const session = 'id' in old
          ? await this.api.request<Session>('/uploads/' + idPath(old.id), 'GET', undefined, signal)
          : await this.create(old.requestId, signal);
        this.pending = undefined;
        if (session.retryable || (session.state !== 'failed' && session.state !== 'canceled')) {
          this.index = 'id' in old ? old.index : undefined;
          if (this.skip || session.state === 'uploading') await this.store.restoreParts(session.id);
          return session;
        }
        await this.store.remove(session.id);
      } catch (err) {
        if (!(err instanceof VoraError && (err.status === 410 || ('id' in old && err.status === 404)))) throw err;
        this.pending = undefined;
        await this.store.remove('id' in old ? old.id : undefined);
      }
    }
    signal.throwIfAborted();
    this.requestId = crypto.randomUUID().replaceAll('-', '');
    await this.store.save({ requestId: this.requestId, expiresAt: new Date().toISOString() });
    return this.create(this.requestId, signal);
  }

  private async attempt(signal: AbortSignal) {
    let current = this.session = await this.open(signal);
    if (current.size !== this.file.size) mismatch();
    const path = '/uploads/' + idPath(current.id);
    const progress = (loaded: number) => this.report('hashing', loaded);
    if (current.state === 'challenge' || this.checked !== current.id) {
      signal.throwIfAborted();
      if (this.skip) {
        await checkSaved(this.file, current, this.store, signal, progress);
      } else {
        if (current.state === 'challenge' && !current.nonce) {
          throw new VoraError('invalid_challenge', 'Missing upload challenge.');
        }
        progress(0);
        const proof = await hashFile(this.file, current.nonce, this.options.workerURL, signal, progress);
        if (this.index && proof.index !== this.index) mismatch();
        if (current.state !== 'challenge' && !this.index) mismatch();
        this.index = proof.index;
        await this.store.save({ id: current.id, index: proof.index, expiresAt: current.expiresAt });
        if (current.state === 'challenge') {
          current = await retry(() => this.api.request<Session>(path + '/proof', 'POST', proof, signal), signal);
        }
      }
      this.checked = current.id;
    }

    if (current.state === 'failed' && current.retryable) {
      current = await retry(() => this.api.request<Session>(path + '/retry', 'POST', undefined, signal), signal);
    }
    for (;;) {
      signal.throwIfAborted();
      this.session = current;
      if (current.state === 'failed' || current.state === 'canceled') {
        if (current.retryable) {
          await this.store.save({ id: current.id, index: this.index, expiresAt: current.expiresAt });
        } else await this.store.remove(current.id);
        throw new VoraError(current.state, current.error || 'Upload failed.');
      }
      if (current.assetId) break;
      if (current.state === 'uploading') {
        current = await transfer(this.api, path, this.file, current, this.store, this.skip,
          this.concurrency, signal, loaded => this.report('uploading', loaded));
      } else if (current.state === 'proving' || current.state === 'verifying') {
        this.report('verifying', this.file.size);
        await sleep(this.api.pollInterval, signal);
        current = await this.api.request<Session>(path, 'GET', undefined, signal);
      } else {
        throw new VoraError('invalid_session', 'Unexpected upload session state.');
      }
    }

    const assetURL = assetPath(current.assetId);
    for (;;) {
      let asset: Asset;
      try {
        asset = await this.api.request<Asset>(assetURL, 'GET', undefined, signal);
      } catch (err) {
        // A purged asset can disappear before the completed upload record.
        // Let a future explicit file selection start over. Never create
        // another asset here or discard a checkpoint on a temporary denial.
        if (err instanceof VoraError && err.status === 404 && err.code === 'not_found') {
          await this.store.remove(current.id);
        }
        throw err;
      }
      if (asset.state !== 'processing') {
        await this.store.remove(current.id);
        if (asset.state !== 'ready') throw new VoraError('asset_' + asset.state, asset.error || 'Asset is unavailable.');
        this.report('ready', this.file.size);
        return asset;
      }
      this.report('processing', this.file.size);
      await sleep(this.api.pollInterval, signal);
    }
  }
}

export function createUploader(options: VoraOptions) {
  const api = createAPI(options);
  const concurrency = options.concurrency ?? 4;
  if (!Number.isInteger(concurrency) || concurrency < 1 || concurrency > 16) {
    throw new VoraError('invalid_concurrency', 'concurrency must be an integer from 1 to 16.');
  }
  return (file: File, upload: UploadOptions = {}): UploadTask => new Task(api, options, concurrency, file, upload);
}
