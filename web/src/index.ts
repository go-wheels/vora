import { createAssets } from './assets.js';
import { createPlayer } from './player.js';
import { createUploader } from './upload.js';
import type { VoraOptions } from './core.js';

export { VoraError, type VoraOptions } from './core.js';
export { createAssets } from './assets.js';
export type {
  Asset, AssetChanges, AssetPage, AssetQuery, BrowseQuery, CursorPage, MediaKind, Reference, Ticket, Usage,
} from './assets.js';
export { createUploader, type UploadOptions, type UploadTask, type UploadProgress } from './upload.js';
export { createPlayer, type Player, type PlayerOptions } from './player.js';

export interface Vora {
  assets: ReturnType<typeof createAssets>;
  upload: ReturnType<typeof createUploader>;
  attach: ReturnType<typeof createPlayer>;
}

export function createVora(options: VoraOptions): Vora {
  return {
    assets: createAssets(options),
    upload: createUploader(options),
    attach: createPlayer(options),
  };
}
