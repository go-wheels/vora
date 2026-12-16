import { assetPath, createAPI, createTicketRequest, VoraError, type VoraOptions } from './core.js';

export { VoraError, type VoraOptions } from './core.js';

export type MediaKind = 'file' | 'audio' | 'video';

export interface Asset {
  id: string;
  name: string;
  mime: string;
  size: number;
  kind: MediaKind;
  /** Source duration in seconds, zero for ordinary files. */
  duration: number;
  width: number;
  height: number;
  /** Source audio sample rate in Hz and channel count, both zero without audio. */
  sampleRate: number;
  channels: number;
  state: 'processing' | 'ready' | 'failed' | 'offline' | 'trashed';
  metadata: Record<string, unknown>;
  error?: string;
  createdAt: string;
  updatedAt: string;
}
interface AssetFilters {
  q?: string;
  kind?: MediaKind;
  state?: Asset['state'];
  limit?: number;
}
export type AssetQuery = AssetFilters & { offset?: number; cursor?: never };
export type BrowseQuery = AssetFilters & { cursor?: string; offset?: never };
export interface AssetPage { items: Asset[]; total: number }
export interface CursorPage { items: Asset[]; nextCursor?: string }
export type AssetChanges = Partial<Pick<Asset, 'name' | 'metadata'>>;
export interface Usage { usedBytes: number; reservedBytes: number; quotaBytes: number }
export interface Reference { type: string; id: string; slot: string }
export interface Ticket { url: string; expiresAt: string }

function searchPath(query: AssetQuery | BrowseQuery) {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value !== undefined) params.set(key, String(value));
  }
  return '/assets?' + params;
}

export function createAssets(options: VoraOptions) {
  const api = createAPI(options);
  const read = <T>(path: string, signal?: AbortSignal) => api.request<T>(path, 'GET', undefined, signal);
  const action = (verb: string) => (id: string) => api.request<Asset>(assetPath(id) + '/' + verb, 'POST');
  return {
    usage: (signal?: AbortSignal) => read<Usage>('/usage', signal),
    async list(query: AssetQuery = {}, signal?: AbortSignal) {
      if (query.cursor !== undefined) throw new VoraError('invalid_query', 'Use browse() for cursor pagination.');
      return read<AssetPage>(searchPath(query), signal);
    },
    /** Fetch one visible page without computing the total. Stop when nextCursor is absent. */
    async browse(query: BrowseQuery = {}, signal?: AbortSignal) {
      if (query.offset !== undefined) throw new VoraError('invalid_query', 'Use list() for offset pagination.');
      const path = searchPath({ ...query, cursor: query.cursor ?? '' });
      return read<CursorPage>(path, signal);
    },
    get: (id: string, signal?: AbortSignal) => read<Asset>(assetPath(id), signal),
    update: (id: string, patch: AssetChanges) => api.request<Asset>(assetPath(id), 'PATCH', patch),
    reuse: action('reuse'),
    offline: action('offline'),
    publish: action('publish'),
    trash: action('trash'),
    restore: action('restore'),
    retry: action('retry'),
    transcode: action('transcode'),
    purge: (id: string) => api.request<void>(assetPath(id), 'DELETE'),
    refs: (id: string, signal?: AbortSignal) => read<Reference[]>(assetPath(id) + '/refs', signal),
    bind: (id: string, ref: Reference) => api.request<void>(assetPath(id) + '/bind', 'POST', ref),
    unbind: (id: string, ref: Reference) => api.request<void>(assetPath(id) + '/unbind', 'POST', ref),
    play: createTicketRequest(api, 'play'),
    download: createTicketRequest(api, 'download'),
    cover: createTicketRequest(api, 'cover'),
  };
}
