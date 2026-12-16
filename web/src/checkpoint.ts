import { VoraError } from './core.js';

interface Session {
  id: string;
  index?: string;
  expiresAt: string;
}
// Save the idempotency key before dispatch. The session replaces this entry
// as soon as the host acknowledges it, before any proof or PUT can start.
type Checkpoint = Session | { requestId: string; expiresAt: string };
export interface SavedPart {
  number: number;
  size: number;
  etag: string;
  digest?: string;
}

const namespace = 'vora-upload';
// Verification can finish after the upload deadline. Match the host's
// retention window for terminal sessions before dropping recovery data.
const retention = 7 * 24 * 60 * 60 * 1000;

// Store parts separately so each PUT costs one small write even for 10,000 parts.
// Storage refusal disables cross-page resume. ListParts remains authoritative.
let opening: Promise<IDBDatabase> | undefined;
function database() {
  return opening ??= new Promise<IDBDatabase>((resolve, reject) => {
    const req = indexedDB.open(namespace, 1);
    req.onupgradeneeded = () => {
      req.result.createObjectStore('sessions');
      req.result.createObjectStore('parts');
    };
    req.onerror = () => reject(req.error);
    req.onblocked = () => reject(new Error('Storage unavailable'));
    req.onsuccess = () => {
      const db = req.result;
      // Browser-initiated disconnects invalidate the cached connection too.
      db.onclose = () => { opening = undefined; };
      db.onversionchange = () => {
        db.close();
        opening = undefined;
      };
      resolve(db);
      // Failure to start optional housekeeping must not stall opening the SDK.
      let tx: IDBTransaction;
      try { tx = db.transaction(['sessions', 'parts'], 'readwrite'); } catch { return; }
      const sessions = tx.objectStore('sessions').openCursor();
      sessions.onsuccess = () => {
        const entry = sessions.result;
        if (!entry) return;
        if (Date.parse(entry.value.expiresAt) + retention <= Date.now()) {
          if (entry.value.id) tx.objectStore('parts').delete(range(entry.value.id));
          entry.delete();
        }
        entry.continue();
      };
    };
  });
}

async function run<T>(mode: IDBTransactionMode, perform: (sessions: IDBObjectStore, parts: IDBObjectStore) => IDBRequest<T>) {
  try {
    const db = await database();
    return await new Promise<T>((resolve, reject) => {
      const tx = db.transaction(['sessions', 'parts'], mode);
      tx.onabort = () => reject(tx.error);
      const req = perform(tx.objectStore('sessions'), tx.objectStore('parts'));
      tx.oncomplete = () => resolve(req.result);
    });
  } catch {
    return undefined;
  }
}

const range = (id: string) => IDBKeyRange.bound([id, 1], [id, Number.MAX_SAFE_INTEGER]);

const active = new Set<string>();

// Do not queue a second writer: when the first finishes, a queued task
// could accidentally create a second logical asset.
export async function exclusive<T>(key: string, work: () => Promise<T>): Promise<T> {
  const busy = new VoraError('upload_busy', 'An upload for this checkpoint is already active.');
  if (active.has(key)) throw busy;
  active.add(key);
  try {
    let granted = false;
    try {
      const locks = globalThis.navigator?.locks;
      if (locks) return await locks.request(namespace + ':' + key, { ifAvailable: true }, lock => {
        if (!lock) throw busy;
        granted = true;
        return work();
      });
    } catch (err) {
      // Some embedded frames are denied access to both Web Locks and IndexedDB.
      if (granted || !(err instanceof DOMException && err.name === 'SecurityError')) throw err;
    }
    return await work();
  } finally {
    active.delete(key);
  }
}

export function checkpoint(key: string) {
  // Each Task owns one session. Keep the same snapshot through validation,
  // transfer and pauses, even if IndexedDB stops accepting writes.
  const parts = new Map<number, SavedPart>();
  let persisted: Checkpoint | undefined;
  return {
    async get() {
      const value = await run<Checkpoint | undefined>('readonly', sessions => sessions.get(key));
      persisted = value;
      return value;
    },
    async save(value: Checkpoint) {
      const stored = await run('readwrite', sessions => sessions.put(value, key));
      if (stored !== undefined) persisted = value;
    },
    parts,
    async restoreParts(id: string) {
      const saved = await run<SavedPart[]>('readonly', (_, records) => records.getAll(range(id)));
      for (const part of saved ?? []) parts.set(part.number, part);
    },
    savePart(id: string, part: SavedPart) {
      parts.set(part.number, part);
      // Without a persisted session, housekeeping could never find these rows.
      if (!persisted || !('id' in persisted) || persisted.id !== id) return;
      return run('readwrite', (_, records) => records.put(part, [id, part.number]));
    },
    // Before acknowledgement only the captured request ID can be removed.
    remove: (id?: string) => run('readwrite', (sessions, records) => {
      const current = sessions.get(key);
      current.onsuccess = () => {
        if ((id && current.result?.id === id) ||
            (persisted && 'requestId' in persisted && current.result?.requestId === persisted.requestId)) {
          sessions.delete(key);
        }
      };
      if (id) records.delete(range(id));
      return current;
    }),
  };
}
