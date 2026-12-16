package vora

import (
	"context"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/jackc/pgx/v5"
)

const (
	expiryBatchSize = 512
	mediaBatchSize  = 64
	jobHistoryBatch = 2048
)

// Coalesce hints so any backlog drains in short transactions without
// waiting a minute per batch.
func (m *Media) continueSweep() {
	select {
	case m.sweepReady <- struct{}{}:
	default:
	}
}

// Sweep processes bounded batches; physical keys are never reused. The transaction
// deletes metadata and enqueues durable deletes together, even after a crash.
func (m *Media) Sweep(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var full, cleanup bool
	err := m.tx(ctx, func(tx pgx.Tx) error {
		q := db.New(tx)
		locked, err := q.TrySweepLock(ctx)
		if err != nil || !locked {
			return err
		}
		expired, err := expireUploads(ctx, tx, "", "")
		if err != nil {
			return err
		}
		assets, err := q.LockExpiredTrash(ctx, db.LockExpiredTrashParams{
			TtlSeconds: m.cfg.TrashTTL.Seconds(), BatchSize: mediaBatchSize,
		})
		if err != nil {
			return err
		}
		if err := purge(ctx, q, assets); err != nil {
			return err
		}
		blobs, err := collectBlobs(ctx, q)
		if err != nil {
			return err
		}
		profiles, err := collectProfiles(ctx, q)
		if err != nil {
			return err
		}
		uploads, err := q.PruneUploadHistory(ctx, expiryBatchSize)
		if err != nil {
			return err
		}
		jobs, err := q.PruneJobHistory(ctx, jobHistoryBatch)
		full = expired == expiryBatchSize || uploads == expiryBatchSize || jobs == jobHistoryBatch ||
			len(assets) == mediaBatchSize || blobs == mediaBatchSize || profiles == mediaBatchSize
		cleanup = expired > 0 || blobs > 0 || profiles > 0
		return err
	})
	if err != nil {
		return err
	}
	if full {
		m.continueSweep()
	}
	if cleanup {
		m.wakeJobs()
	}
	return nil
}

// The periodic sweep is global. A blocked reservation only needs to reclaim
// expired sessions in its own space or belonging to the same uploader.
func expireUploads(ctx context.Context, tx pgx.Tx, space, owner string) (int64, error) {
	return db.New(tx).RetireUploads(ctx, db.RetireUploadsParams{
		ExpireBatch: true, BatchSize: expiryBatchSize, Space: space, OwnerID: owner, State: "canceled", Error: "expired",
	})
}

func retireUpload(ctx context.Context, tx pgx.Tx, uploadID, state, code string) error {
	_, err := db.New(tx).RetireUploads(ctx, db.RetireUploadsParams{
		SessionID: uploadID, State: state, Error: code,
	})
	return err
}

func collectBlobs(ctx context.Context, q *db.Queries) (int, error) {
	params := db.LockUnusedBlobsParams{BatchSize: mediaBatchSize}
	ids, err := q.LockUnusedBlobs(ctx, params)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	// Recheck only the locked candidates in a new snapshot in case an
	// upload or a proof committed while the first query was taking locks.
	params.IDs = ids
	ids, err = q.LockUnusedBlobs(ctx, params)
	if err != nil || len(ids) == 0 {
		return len(params.IDs), err
	}
	blobs, err := q.DeleteUnusedBlobs(ctx, ids)
	if err != nil {
		return 0, err
	}
	keys := make([]string, 0, len(blobs))
	for _, b := range blobs {
		for _, v := range b.Versions {
			keys = appendVersionKeys(keys, MediaKind(b.Kind), v)
		}
		keys = append(keys, b.ObjectKey)
	}
	return len(params.IDs), enqueueDeletes(ctx, q, keys, 0)
}

// A new recipe can keep the blob alive after the last asset using the
// previous recipe was purged. Serialize with attachBlob on the same blob.
func collectProfiles(ctx context.Context, q *db.Queries) (int, error) {
	ids, err := q.LockBlobsWithUnusedProfiles(ctx, mediaBatchSize)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	profiles, err := q.DeleteUnusedProfiles(ctx, ids)
	if err != nil {
		return 0, err
	}
	keys := make([]string, 0, len(profiles))
	for _, p := range profiles {
		keys = appendVersionKeys(keys, MediaKind(p.Kind), p.Version)
	}
	return len(ids), enqueueDeletes(ctx, q, keys, 0)
}
