package vora

import (
	"context"
	"errors"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
)

func appendVersionKeys(keys []string, kind MediaKind, version string) []string {
	if version == "" {
		return keys
	}
	keys = append(keys, protocol.VODPrefix(version))
	// A late task can outlive its blob. In that case clean both possible outputs.
	if kind == KindVideo || kind == "" {
		keys = append(keys, protocol.CoverKey(version))
	}
	return keys
}

func enqueueDeletes(ctx context.Context, q *db.Queries, keys []string, delay time.Duration) error {
	if len(keys) == 0 {
		return nil
	}
	return q.EnqueueDeletes(ctx, db.EnqueueDeletesParams{Targets: keys, DelayMS: delay.Milliseconds()})
}

// A delayed or replayed delete must never remove a live object.
// Only immutable, single-use keys can be reclaimed.
func (m *Media) deleteUnused(ctx context.Context, key string) error {
	kind, ref, ok := protocol.ParseMediaKey(key)
	if !ok {
		return errors.New("invalid media cleanup key")
	}
	var live bool
	var err error
	q := db.New(m.cfg.DB)
	if kind == protocol.Original {
		live, err = q.OriginalInUse(ctx, key)
	} else {
		live, err = q.VersionInUse(ctx, ref)
	}
	if err != nil || live {
		return err
	}
	return m.cloud.Delete(ctx, key)
}
