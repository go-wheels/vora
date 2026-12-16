import type { Reference, Ticket } from './assets.js';

export interface VoraOptions {
  baseURL: string;
  /** Applied to the application API only. */
  headers?: HeadersInit | ((signal?: AbortSignal) => HeadersInit | Promise<HeadersInit>);
  credentials?: RequestCredentials;
  /** Use a stable identifier per signed-in user and tenant. */
  resumeScope?: string;
  concurrency?: number;
  workerURL?: URL | string;
  pollIntervalMs?: number;
  /** Deadline per host request, including credentials and response body. Defaults to 30 seconds. */
  requestTimeoutMs?: number;
  /** Deadline per OSS PUT. Defaults to 15 minutes. */
  partTimeoutMs?: number;
}

export class VoraError extends Error {
  constructor(
    public readonly code: string,
    message: string,
    public readonly status?: number,
    public readonly references: Reference[] = [],
  ) {
    super(message);
    this.name = 'VoraError';
  }
}

export function safeURL(value: string, base?: string): URL {
  let url: URL;
  try {
    url = new URL(value, base);
  } catch {
    throw new VoraError('unsafe_url', 'Expected an absolute HTTPS URL.');
  }
  if (url.username || url.password || url.href.includes('#') ||
    (url.protocol !== 'https:' && !(url.protocol === 'http:' &&
      ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname)))) {
    throw new VoraError('unsafe_url', 'Expected an absolute HTTPS URL.');
  }
  return url;
}

export function idPath(id: string): string {
  if (!id || id === '.' || id === '..') throw new VoraError('invalid_id', 'Invalid identifier.');
  return encodeURIComponent(id);
}

export const assetPath = (id: string) => '/assets/' + idPath(id);

// The standalone player only needs authorization, not the asset management API.
export function createTicketRequest(api: API, purpose: 'play' | 'cover' | 'download') {
  return async (id: string, signal?: AbortSignal) => {
    const result = await retry(() => api.request<Ticket>(assetPath(id) + '/' + purpose, 'POST', undefined, signal), signal);
    safeURL(result.url);
    if (!(Date.parse(result.expiresAt) > Date.now())) {
      throw new VoraError('expired_ticket', 'Received an invalid or expired media ticket.');
    }
    return result;
  };
}

export function sleep(ms: number, signal?: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    signal?.throwIfAborted();
    const abort = () => {
      clearTimeout(timer);
      reject(signal!.reason);
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', abort);
      resolve();
    }, ms);
    signal?.addEventListener('abort', abort, { once: true });
  });
}

export async function retry<T>(operation: () => Promise<T>, signal?: AbortSignal): Promise<T> {
  for (let attempt = 0; ; attempt++) {
    signal?.throwIfAborted();
    try {
      return await operation();
    } catch (err) {
      signal?.throwIfAborted();
      if (!(err instanceof VoraError) || attempt >= 3 ||
        !(err.code === 'network_error' || err.code === 'timeout' || err.code === 'expired_part' ||
          err.status === 408 || err.status === 429 || (err.status ?? 0) >= 500)) throw err;
      await sleep((250 + Math.random() * 150) * 2 ** attempt, signal);
    }
  }
}

// A stalled request must not occupy a transfer slot forever. Only the
// caller's cancellation stops the entire retry loop.
export function deadline(ms: number, parent?: AbortSignal) {
  const timeout = AbortSignal.timeout(ms);
  const signal = parent ? AbortSignal.any([parent, timeout]) : timeout;
  function check(waitForAck = false) {
    if (!waitForAck) parent?.throwIfAborted();
    if (timeout.aborted) throw new VoraError('timeout', 'Media request timed out.');
  }
  return { timeout, signal, check };
}

// Stop waiting for shared work (e.g. credentials or a module import) without
// canceling it for other consumers. Still observe a late rejection.
export function waitFor<T extends object>(value: T | Promise<T>, signal?: AbortSignal) {
  if (!signal || !('then' in value)) return value;
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(signal.reason);
    if (signal.aborted) abort();
    else signal.addEventListener('abort', abort, { once: true });
    Promise.resolve(value).then(resolve, reject).finally(() => signal.removeEventListener('abort', abort));
  });
}

export function createAPI(options: VoraOptions) {
  const base = safeURL(options.baseURL, globalThis.location?.href);
  if (base.href.includes('?')) throw new VoraError('bad_base_url', 'baseURL cannot contain query parameters.');
  const baseURL = base.href.replace(/\/+$/, '');
  const pollInterval = options.pollIntervalMs ?? 1500;
  const requestTimeout = options.requestTimeoutMs ?? 30_000;
  const partTimeout = options.partTimeoutMs ?? 900_000;
  for (const ms of [pollInterval, requestTimeout, partTimeout]) {
    if (!Number.isInteger(ms) || ms < 1 || ms > 2_147_483_647) {
      throw new VoraError('bad_interval', 'Intervals must be positive integers up to 2147483647 ms.');
    }
  }

  async function request<T>(
    path: string, method = 'GET', body?: unknown, signal?: AbortSignal, onCreateSent?: () => void,
  ): Promise<T> {
    let payload: string | undefined;
    try { payload = JSON.stringify(body); } catch {
      throw new VoraError('invalid_request', 'The request body must be JSON serializable.');
    }
    async function send(): Promise<T> {
      signal?.throwIfAborted();
      const limit = deadline(requestTimeout, signal);
      let headers: Headers;
      try {
        const source = options.headers;
        headers = new Headers(typeof source === 'function' ? await waitFor(source(limit.signal), limit.signal) : source);
      } catch (err) {
        limit.check();
        if (err instanceof VoraError) throw err;
        // Browsers may include the full rejected field value in a TypeError.
        throw new VoraError('invalid_headers', 'Could not prepare media API headers.');
      }
      limit.check();
      if (body !== undefined) headers.set('Content-Type', 'application/json');
      // Creation is cancelable until dispatch. Once sent, the caller needs
      // the returned session ID to release its reservation.
      const waitForAck = !!onCreateSent;
      const sent = waitForAck ? limit.timeout : limit.signal;
      let response: Response;
      try {
        const pending = fetch(baseURL + path, {
          method, headers, body: payload, signal: sent,
          cache: 'no-store', redirect: 'error', credentials: options.credentials ?? 'same-origin',
        });
        onCreateSent?.();
        response = await pending;
      } catch {
        limit.check(waitForAck);
        throw new VoraError('network_error', 'Could not reach the media API.');
      }
      if (response.status === 204) {
        limit.check(waitForAck);
        return undefined as T;
      }
      const json = await response.json().catch((err: unknown) => {
        // Fetch resolves at the headers. A later stream failure can be retried
        // by idempotent callers, but it must never mask an HTTP denial.
        if (!response.ok || err instanceof SyntaxError) return null;
        limit.check(waitForAck);
        throw new VoraError('network_error', 'Could not read the media API response.');
      });
      if (!waitForAck) signal?.throwIfAborted();
      if (!response.ok) {
        throw new VoraError(json?.code ?? 'http_error', json?.message ?? 'Media request failed.',
          response.status, json?.references ?? []);
      }
      if (json === null) throw new VoraError('invalid_response', 'Expected a JSON response.');
      return json as T;
    }
    return method === 'GET' ? retry(send, signal) : send();
  }

  return { request, baseURL, pollInterval, partTimeout };
}
export type API = ReturnType<typeof createAPI>;
