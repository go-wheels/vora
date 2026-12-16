package vora

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type queryCounter struct{ calls atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.calls.Add(1)
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func checkSweepHint(t *testing.T, m *Media, want bool) {
	t.Helper()
	select {
	case <-m.sweepReady:
		if !want {
			t.Fatal("partial batch scheduled a redundant sweep")
		}
	default:
		if want {
			t.Fatal("full batch did not schedule another sweep")
		}
	}
}

func TestSweepBatch(t *testing.T) {
	var tracer queryCounter
	m, _, ctx := testMediaWithPool(t, func(cfg *pgxpool.Config) { cfg.ConnConfig.Tracer = &tracer })
	_, err := m.cfg.DB.Exec(ctx, `
INSERT INTO vora_blobs(id,object_key,sha256,size,secret,candidate,mime,kind,duration,width,height)
 SELECT md5(i::text),'original/'||md5(i::text),i::text,1,'','','video/mp4','video',1,2,2
 FROM generate_series(1,64) i;
INSERT INTO vora_renditions(blob_id,profile,version) SELECT id,'video',md5(id) FROM vora_blobs;
INSERT INTO vora_assets(id,space,owner_id,blob_id,profile,name,source,external_id,trashed_at,offline)
 SELECT id,'a','u',id,'video','clip','test',id,now()-interval '31 days',true FROM vora_blobs;`)
	must(t, err)
	sweep := func(phase string) {
		t.Helper()
		tracer.calls.Store(0)
		start := time.Now()
		must(t, m.Sweep(ctx))
		t.Logf("%s: %d SQL calls in %s", phase, tracer.calls.Load(), time.Since(start))
		if tracer.calls.Load() > 16 {
			t.Fatal("sweep is issuing per-row queries")
		}
		checkSweepHint(t, m, true)
	}
	sweep("purge 64 assets")
	var retired, jobs int
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM vora_jobs)
 FROM vora_blobs b JOIN vora_renditions r ON r.blob_id=b.id
 WHERE b.collect_at > now()+interval '6 hours' AND r.collect_at=b.collect_at`).Scan(&retired, &jobs))
	if retired != 64 || jobs != 0 {
		t.Fatalf("unexpected grace period: retired=%d jobs=%d", retired, jobs)
	}
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_blobs SET collect_at=now()")
	must(t, err)
	sweep("collect 64 videos")
	select {
	case <-m.jobsReady:
	default:
		t.Fatal("committed deletes did not wake workers")
	}
	must(t, m.Sweep(ctx))
	checkSweepHint(t, m, false)
	var distinct, originals, covers, vod int
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT count(*),count(DISTINCT target),
 count(*) FILTER (WHERE target LIKE 'original/%'), count(*) FILTER (WHERE target LIKE 'cover/%.jpg'),
 count(*) FILTER (WHERE target LIKE 'vod/%/') FROM vora_jobs WHERE kind='delete' AND run_at<=now()`).Scan(&jobs, &distinct, &originals, &covers, &vod))
	if jobs != 192 || distinct != jobs || originals != 64 || covers != 64 || vod != 64 {
		t.Fatalf("wrong cleanup jobs: %d distinct=%d originals=%d covers=%d vod=%d", jobs, distinct, originals, covers, vod)
	}
}

func TestSweepContinuesEachBacklogIndependently(t *testing.T) {
	m, _, ctx := testMedia(t)
	for _, tc := range []struct {
		name, seed, count string
		batch             int
	}{
		{"uploads", `INSERT INTO vora_uploads(id,space,owner_id,name,size,part_size,state,nonce,object_key,expires_at)
 SELECT md5(i::text),'a','u','done',1,1,'done','','original/'||md5(i::text),now()-interval '8 days'
 FROM generate_series(1,$1::int) i`, "SELECT count(*) FROM vora_uploads", expiryBatchSize},
		{"jobs", `INSERT INTO vora_jobs(id,kind,target,task_id,finished_at)
 SELECT md5(i::text),'verify','upload',md5(i::text),now()-interval '31 days'
 FROM generate_series(1,$1::int) i`, "SELECT count(*) FROM vora_jobs", jobHistoryBatch},
		{"profiles", `WITH originals AS (
 INSERT INTO vora_blobs(id,object_key,sha256,size,secret,candidate,mime,kind,duration,width,height)
 SELECT md5(i::text),'original/'||md5(i::text),i::text,1,'','','video/mp4','video',1,2,2
 FROM generate_series(1,$1::int) i RETURNING id
)
INSERT INTO vora_renditions(blob_id,profile,version,collect_at)
 SELECT id,'old',md5(id),now()-interval '1 hour' FROM originals`, "SELECT count(*) FROM vora_renditions", mediaBatchSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.cfg.DB.Exec(ctx, tc.seed, tc.batch+1)
			must(t, err)
			for _, remaining := range []int{1, 0} {
				must(t, m.Sweep(ctx))
				checkSweepHint(t, m, remaining > 0)
				var n int
				must(t, m.cfg.DB.QueryRow(ctx, tc.count).Scan(&n))
				if n != remaining {
					t.Fatalf("remaining = %d, want %d", n, remaining)
				}
			}
		})
	}
}

func TestSweepSkipsBusyAndSharedOriginals(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindAudio
	busy := readyAsset(t, m, c, ctx)
	c.file = []byte("another recording")
	shared := readyAsset(t, m, c, ctx)
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	kept := readyAsset(t, m, c, other)
	_, err := m.cfg.DB.Exec(ctx, `UPDATE vora_assets SET offline=true, trashed_at=now()-interval '31 days'
 WHERE space='space1'`)
	must(t, err)
	must(t, pgx.BeginFunc(ctx, m.cfg.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT FROM vora_blobs WHERE id=$1 FOR UPDATE", busy.blob); err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := m.Sweep(deadline); err != nil {
			return err
		}
		if _, err := m.Get(ctx, busy.ID); err != nil {
			return err
		}
		if _, err := m.Get(ctx, shared.ID); err != errNotFound {
			t.Error("unlocked asset did not expire", err)
		}
		return nil
	}))
	must(t, m.Sweep(ctx))
	if _, err := m.Get(ctx, busy.ID); err != errNotFound {
		t.Fatal("skipped asset did not expire after unlock", err)
	}
	var active bool
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT b.collect_at IS NULL AND r.collect_at IS NULL
 FROM vora_blobs b JOIN vora_renditions r ON b.id=r.blob_id WHERE b.id=$1`, kept.blob).Scan(&active))
	if !active || kept.blob != shared.blob {
		t.Fatal("purging one space retired shared media")
	}
}
