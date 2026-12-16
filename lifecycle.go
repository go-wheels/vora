package vora

import (
	"context"

	"github.com/go-wheels/vora/internal/db"
	"github.com/jackc/pgx/v5"
)

// Reuse creates an independently owned asset from a ready asset in the same space.
func (m *Media) Reuse(ctx context.Context, assetID string) (Asset, error) {
	return m.mutate(ctx, assetID, ActionReuse, func(tx pgx.Tx, a assetMutation) error {
		p := a.principal
		if a.Offline || MediaKind(a.Kind).Playable() && a.Version == "" {
			return errState
		}
		if err := m.lockReservations(ctx, tx, p.Space, ""); err != nil {
			return err
		}
		if err := m.checkCapacity(ctx, tx, p.Space, "", a.Size); err != nil {
			return err
		}
		_, err := m.attachBlob(ctx, tx, source{space: p.Space, owner: p.ID, name: a.Name, kind: "reuse", external: id()}, a.BlobID, a.resultID)
		return err
	})
}

// RetryTranscode retries a failed rendition without replacing a working version.
func (m *Media) RetryTranscode(ctx context.Context, assetID string) (Asset, error) {
	return m.transcode(ctx, assetID, ActionRetry)
}

// Transcode requests a new version of the asset's shared rendition.
func (m *Media) Transcode(ctx context.Context, assetID string) (Asset, error) {
	return m.transcode(ctx, assetID, ActionTranscode)
}

func (m *Media) transcode(ctx context.Context, assetID string, action Action) (Asset, error) {
	return m.mutate(ctx, assetID, action, func(tx pgx.Tx, a assetMutation) error {
		if !MediaKind(a.Kind).Playable() {
			return errState
		}
		// A shared retry may have finished while the host checked permission.
		if action == ActionRetry && a.Error == "" {
			return nil
		}
		return m.schedule(ctx, tx, a.BlobID, a.Profile, string(action))
	})
}

// Offline stops new delivery grants without revoking unexpired URLs.
func (m *Media) Offline(ctx context.Context, assetID string) (Asset, error) {
	return m.setPublication(ctx, assetID, ActionOffline)
}

// Publish enables delivery after checking that playable content has a rendition.
func (m *Media) Publish(ctx context.Context, assetID string) (Asset, error) {
	return m.setPublication(ctx, assetID, ActionPublish)
}

func (m *Media) setPublication(ctx context.Context, assetID string, action Action) (Asset, error) {
	return m.mutate(ctx, assetID, action, func(tx pgx.Tx, a assetMutation) error {
		if action == ActionPublish && MediaKind(a.Kind).Playable() && a.Version == "" {
			return errState
		}
		return db.New(tx).SetAssetOffline(ctx, db.SetAssetOfflineParams{ID: assetID, Offline: action == ActionOffline})
	})
}

// Restore returns a trashed asset to the offline state.
func (m *Media) Restore(ctx context.Context, assetID string) (Asset, error) {
	return m.mutate(ctx, assetID, ActionRestore, func(tx pgx.Tx, _ assetMutation) error {
		return db.New(tx).RestoreAsset(ctx, assetID)
	})
}

// Trash moves an unreferenced asset into the recycle bin.
func (m *Media) Trash(ctx context.Context, assetID string) (Asset, error) {
	return m.remove(ctx, assetID, ActionTrash)
}

// Purge permanently removes a trashed asset. Physical cleanup is deferred.
func (m *Media) Purge(ctx context.Context, assetID string) error {
	_, err := m.remove(ctx, assetID, ActionPurge)
	return err
}

func (m *Media) remove(ctx context.Context, assetID string, action Action) (Asset, error) {
	conflict := problem(409, "in_use", "asset is in use")
	out, err := m.mutate(ctx, assetID, action, func(tx pgx.Tx, a assetMutation) error {
		q := db.New(tx)
		used, err := q.HasReferences(ctx, assetID)
		if err != nil {
			return err
		}
		if used {
			return conflict
		}
		if action == ActionPurge {
			if err := q.LockBlobForPurge(ctx, a.BlobID); err != nil {
				return err
			}
			return purge(ctx, q, []string{assetID})
		}
		return q.TrashAsset(ctx, assetID)
	})
	// Existence under lock blocks deletion even when every reference is hidden.
	// Fetch optional conflict details only after releasing the lock.
	if err == conflict {
		conflict.References, _ = m.References(ctx, assetID)
	}
	return out, err
}

// Both callers lock the assets and their originals before purging.
func purge(ctx context.Context, q *db.Queries, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	blobs, err := q.PurgeAssets(ctx, ids)
	if err != nil {
		return err
	}
	return q.RetireUnusedContent(ctx, blobs)
}
