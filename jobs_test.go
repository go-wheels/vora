package vora

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestProofExpiresWhileWaitingForRendition(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	u := start(t, m, c, ctx, false)
	_, err := m.ProveUpload(ctx, u.ID, evidence(u, c.file, false))
	must(t, err)
	_, err = m.RunOnce(ctx) // Submit proof before the deadline.
	must(t, err)

	// Publication can hold the rendition lock after the proof owns the blob
	// lock. If the session expires while waiting, the asset must roll back.
	lock, err := m.cfg.DB.Begin(ctx)
	must(t, err)
	defer lock.Rollback(ctx)
	_, err = lock.Exec(ctx, "SELECT blob_id FROM vora_renditions WHERE blob_id=$1 FOR UPDATE", a.blob)
	must(t, err)
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()+interval '300 milliseconds' WHERE id=$1", u.ID)
	must(t, err)
	released := make(chan error, 1)
	go func() {
		time.Sleep(350 * time.Millisecond)
		released <- lock.Commit(ctx)
	}()
	_, err = m.RunOnce(ctx)
	must(t, <-released)
	must(t, err)
	var state, asset string
	var assets, active int
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT state,asset_id,
 (SELECT count(*) FROM vora_assets),
 (SELECT count(*) FROM vora_jobs WHERE kind='prove' AND finished_at IS NULL)
 FROM vora_uploads WHERE id=$1`, u.ID).Scan(&state, &asset, &assets, &active))
	if state != "uploading" || asset != "" || assets != 1 || active != 0 {
		t.Fatalf("late proof state=%s asset=%q assets=%d active=%d", state, asset, assets, active)
	}
}

func TestExpiredProofCleanup(t *testing.T) {
	m, c, ctx := testMedia(t)
	readyAsset(t, m, c, ctx)
	for _, submitted := range []bool{false, true} {
		u := start(t, m, c, ctx, false)
		_, err := m.ProveUpload(ctx, u.ID, evidence(u, c.file, false))
		must(t, err)
		wantDeletes := 0
		if submitted {
			_, err = m.RunOnce(ctx)
			must(t, err)
			wantDeletes = 1
		}
		_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()-interval '1 second' WHERE id=$1", u.ID)
		must(t, err)
		before := len(c.submissions)
		runJobs(t, m, ctx)
		if len(c.submissions) != before {
			t.Fatal("dispatched a proof for an expired session")
		}
		var deletes int
		must(t, m.cfg.DB.QueryRow(ctx, `SELECT count(*) FROM vora_jobs d
 JOIN vora_jobs p ON p.task_id=d.target
 WHERE p.kind='prove' AND p.target=$1 AND d.kind='result'`, u.ID).Scan(&deletes))
		if deletes != wantDeletes {
			t.Fatalf("submitted=%v: got %d result deletions, want %d", submitted, deletes, wantDeletes)
		}
	}
}

type jobDeadlineTrace map[string]time.Duration

func (trace jobDeadlineTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	for _, name := range []string{"ClaimJob", "LockJobLease", "TrySweepLock"} {
		if strings.HasPrefix(d.SQL, "-- name: "+name+" ") {
			deadline, _ := ctx.Deadline()
			trace[name] = time.Until(deadline)
		}
	}
	return ctx
}

func (jobDeadlineTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestJobDatabaseTimeouts(t *testing.T) {
	trace := jobDeadlineTrace{}
	m, c, ctx := testMediaWithPool(t, func(cfg *pgxpool.Config) { cfg.ConnConfig.Tracer = trace })
	upload(t, m, ctx, start(t, m, c, ctx, true))
	_, err := m.RunOnce(ctx)
	must(t, err)
	must(t, m.Sweep(ctx))
	for _, name := range []string{"ClaimJob", "LockJobLease", "TrySweepLock"} {
		if d := trace[name]; d <= 0 || d > time.Minute {
			t.Errorf("%s missing a bounded database deadline: %v", name, d)
		}
	}
}
