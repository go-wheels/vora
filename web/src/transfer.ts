import { deadline, retry, safeURL, VoraError, type API } from './core.js';
import { checkpoint, type SavedPart } from './checkpoint.js';

export interface Session {
  id: string;
  nonce?: string;
  partSize: number;
  size: number;
  state: 'challenge' | 'proving' | 'uploading' | 'verifying' | 'done' | 'failed' | 'canceled';
  assetId?: string;
  error?: string;
  retryable?: boolean;
  expiresAt: string;
}
type Part = Omit<SavedPart, 'digest'>;
type SignedPart = { number: number; url: string; headers: Record<string, string> };
type Proof = { index: string; proof?: string; tag?: string };
type Progress = (loaded: number) => void;
type Store = ReturnType<typeof checkpoint>;

export function hashFile(file: File, nonce: string | undefined, url: URL | string | undefined, signal: AbortSignal, progress: Progress) {
  return new Promise<Proof>((resolve, reject) => {
    signal.throwIfAborted();
    const worker = url ? new Worker(url, { type: 'module' }) :
      new Worker(new URL('./hash-worker.js', import.meta.url), { type: 'module' });
    const close = () => {
      worker.terminate();
      signal.removeEventListener('abort', abort);
    };
    const abort = () => { close(); reject(signal.reason); };
    const fail = () => { close(); reject(new VoraError('hash_failed', 'Could not read the upload in a Worker.')); };
    worker.onmessage = ({ data }) => {
      if (data.error) return fail();
      if (data.loaded !== undefined) return progress(data.loaded);
      close();
      resolve(data);
    };
    worker.onerror = fail;
    signal.addEventListener('abort', abort, { once: true });
    try { worker.postMessage({ file, nonce }); } catch { fail(); }
  });
}

function slice(file: File, size: number, number: number) {
  return file.slice((number - 1) * size, number * size);
}

async function digest(blob: Blob) {
  const bytes = await crypto.subtle.digest('SHA-256', await blob.arrayBuffer());
  return Array.from(new Uint8Array(bytes), n => n.toString(16).padStart(2, '0')).join('');
}

export function mismatch(): never {
  throw new VoraError('file_mismatch', 'This file differs from the checkpoint. Select the original file or use resume: false.');
}

export async function checkSaved(file: File, session: Session, store: Store, signal: AbortSignal, progress: Progress) {
  const count = Math.ceil(file.size / session.partSize);
  if (session.state !== 'uploading' && store.parts.size !== count) mismatch();
  let checked = 0;
  for (const part of store.parts.values()) {
    signal.throwIfAborted();
    if (!Number.isInteger(part.number) || part.number < 1 || part.number > count) mismatch();
    const blob = slice(file, session.partSize, part.number);
    if (!part.digest || part.size !== blob.size || part.digest !== await digest(blob)) mismatch();
    signal.throwIfAborted();
    progress(checked += part.size);
  }
}

function etag(value: string) {
  return value.replace(/^"|"$/g, '');
}

async function put(part: SignedPart, blob: Blob, signal: AbortSignal, timeout: number): Promise<Part> {
  const url = safeURL(part.url);
  const headers = new Headers(part.headers);
  headers.delete('Host');
  headers.delete('Content-Length');
  const limit = deadline(timeout, signal);
  let response: Response;
  try {
    response = await fetch(url, {
      method: 'PUT', headers, body: blob, signal: limit.signal, credentials: 'omit',
      redirect: 'error', referrerPolicy: 'no-referrer',
    });
  } catch {
    limit.check();
    throw new VoraError('network_error', 'OSS upload failed. Check connectivity and CORS.');
  }
  if (!response.ok) {
    throw new VoraError(response.status === 403 ? 'expired_part' : 'oss_error',
      'OSS rejected an upload part.', response.status);
  }
  const tag = response.headers.get('ETag');
  if (!tag) throw new VoraError('missing_etag', 'Configure OSS CORS to expose ETag.');
  return { number: part.number, size: blob.size, etag: etag(tag) };
}

export async function transfer(
  api: API, path: string, file: File, session: Session, store: Store, skipProof: boolean,
  concurrency: number, signal: AbortSignal, progress: Progress,
) {
  const { id, partSize } = session;
  const count = Math.ceil(file.size / partSize);
  if (!Number.isSafeInteger(partSize) || partSize <= 0 || count > 10000) {
    throw new VoraError('invalid_parts', 'Server returned an invalid part size.');
  }
  const parts = new Map<number, Part>();
  const saved = store.parts;
  let loaded = 0;
  const remote = await api.request<Part[]>(path + '/parts', 'GET', undefined, signal);
  for (const p of remote ?? []) {
    if (p.number < 1 || p.number > count || !Number.isInteger(p.number) ||
        p.size !== slice(file, partSize, p.number).size || !p.etag || parts.has(p.number)) continue;
    const local = saved.get(p.number);
    // Without a whole-file fingerprint, a server-only part cannot be trusted.
    if ((skipProof && !local?.digest) ||
        (local && (local.size !== p.size || local.etag !== etag(p.etag)))) continue;
    parts.set(p.number, { number: p.number, size: p.size, etag: etag(p.etag) });
    loaded += p.size;
  }
  progress(loaded);

  const missing = Array.from({ length: count }, (_, i) => i + 1).filter(n => !parts.has(n));
  const stop = new AbortController();
  const abort = AbortSignal.any([signal, stop.signal]);
  const sign = (numbers: number[]) =>
    api.request<SignedPart[]>(path + '/parts', 'POST', { numbers }, abort);
  let next = 0;
  let batch: Promise<SignedPart[]>;
  async function pump() {
    while (next < missing.length) {
      abort.throwIfAborted();
      // Share each signature request without waiting for the previous 16 PUTs.
      const i = next++;
      if (i % 16 === 0) {
        const numbers = missing.slice(i, i + 16);
        batch = retry(() => sign(numbers), abort);
      }
      const number = missing[i]!;
      let current = (await batch).find(p => p.number === number);
      abort.throwIfAborted();
      const blob = slice(file, partSize, number);
      // Restored digests were already checked against this File. A missing
      // remote part needs a new PUT, but no additional local read for hashing.
      const hash = skipProof ? saved.get(number)?.digest ?? await digest(blob) : undefined;
      const part = await retry(async () => {
        if (!current) current = (await sign([number]))[0];
        if (current?.number !== number) throw new VoraError('invalid_parts', 'Missing part signature.');
        const entry = current;
        current = undefined; // A retry always obtains a new URL.
        return put(entry, blob, abort, api.partTimeout);
      }, abort);
      abort.throwIfAborted();
      await store.savePart(id, { ...part, digest: hash });
      abort.throwIfAborted();
      parts.set(number, part);
      progress(loaded += part.size);
    }
  }
  const pumps = Array.from({ length: Math.min(concurrency, missing.length) }, pump);
  try {
    await Promise.all(pumps);
  } catch (err) {
    // Drain in-flight writes before cancel removes a checkpoint or resume reads it.
    stop.abort();
    await Promise.allSettled(pumps);
    throw err;
  }
  signal.throwIfAborted();
  const sorted = [...parts.values()].sort((a, b) => a.number - b.number);
  return retry(() => api.request<Session>(path + '/complete', 'POST', { parts: sorted }, signal), signal);
}
