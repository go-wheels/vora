package vora

import (
	"context"

	"github.com/go-wheels/vora/internal/db"
	"github.com/jackc/pgx/v5"
)

type Usage struct {
	UsedBytes     int64 `json:"usedBytes"`
	ReservedBytes int64 `json:"reservedBytes"`
	QuotaBytes    int64 `json:"quotaBytes"`
}

func (m *Media) Usage(ctx context.Context) (Usage, error) {
	p, err := m.principal(ctx)
	if err != nil {
		return Usage{}, err
	}
	if !m.allowed(ctx, p, ActionUsage, Target{}) {
		return Usage{}, errForbidden
	}
	u, _, err := m.usage(ctx, m.cfg.DB, p.Space, "")
	return u, err
}

func (m *Media) usage(ctx context.Context, conn db.DBTX, space, owner string) (Usage, int, error) {
	q := db.New(conn)
	u := Usage{QuotaBytes: m.cfg.SpaceQuotaBytes}
	if owner != "" && u.QuotaBytes == 0 {
		// Default path: only scan this owner's open sessions.
		open, err := q.CountOpenUploads(ctx, db.CountOpenUploadsParams{Space: space, OwnerID: owner})
		return u, int(open), err
	}
	stats, err := q.GetSpaceUsage(ctx, db.GetSpaceUsageParams{Space: space, OwnerID: owner})
	u.UsedBytes, u.ReservedBytes = stats.UsedBytes, stats.ReservedBytes
	return u, int(stats.OpenUploads), err
}

// Keep creation retries and quota checks in one serialization order.
func (m *Media) lockReservations(ctx context.Context, tx pgx.Tx, space, owner string) error {
	q := db.New(tx)
	// Keep the owner lock stable during a rolling quota configuration change.
	// All writers acquire locks in owner-then-space order. Reuse only needs space.
	if owner != "" {
		if err := q.LockReservations(ctx, db.LockReservationsParams{Scope: space + "/" + owner, Seed: 812}); err != nil {
			return err
		}
	}
	if m.cfg.SpaceQuotaBytes == 0 {
		return nil
	}
	return q.LockReservations(ctx, db.LockReservationsParams{Scope: space, Seed: 813})
}

// An empty owner reserves bytes for reuse without opening an upload.
func (m *Media) checkCapacity(ctx context.Context, tx pgx.Tx, space, owner string, size int64) error {
	if owner == "" && m.cfg.SpaceQuotaBytes == 0 {
		return nil
	}
	for attempt := 0; ; attempt++ {
		u, open, err := m.usage(ctx, tx, space, owner)
		if err != nil {
			return err
		}
		blocked, scope := errLimit, owner
		if u.QuotaBytes > 0 && size > u.QuotaBytes-u.UsedBytes-u.ReservedBytes {
			blocked, scope = problem(409, "space_full", "space quota exceeded"), ""
		} else if open < m.cfg.MaxOpenUploads {
			return nil
		}
		// Never discount an expired row by timestamp alone: a concurrent
		// completion may already hold its lock and be entering verification.
		if attempt != 0 {
			return blocked
		}
		n, err := expireUploads(ctx, tx, space, scope)
		if err != nil {
			return err
		}
		if n == expiryBatchSize {
			m.continueSweep()
		}
		if n == 0 {
			return blocked
		}
	}
}
