package vora

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

// Hooks run after the network call has started but before it returns.
type interleavedCloud struct {
	cloud
	onInitiate, onParts, onPoll func()
}

func (c interleavedCloud) Initiate(ctx context.Context, key string) (string, error) {
	if c.onInitiate != nil {
		c.onInitiate()
	}
	return c.cloud.Initiate(ctx, key)
}
func (c interleavedCloud) Parts(ctx context.Context, key, mid string) ([]Part, error) {
	if c.onParts != nil {
		c.onParts()
	}
	return c.cloud.Parts(ctx, key, mid)
}
func (c interleavedCloud) Poll(ctx context.Context, task protocol.Task) (*protocol.Result, error) {
	if c.onPoll != nil {
		c.onPoll()
	}
	return c.cloud.Poll(ctx, task)
}

func TestCancelDuringOSS(t *testing.T) {
	for _, op := range []string{"initiate", "list"} {
		t.Run(op, func(t *testing.T) {
			m, c, ctx := testMediaWithMaxConns(t, 1)
			u := start(t, m, c, ctx, true)
			interrupt := func() {
				deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				must(t, m.CancelUpload(deadline, u.ID))
			}
			var err error
			if op == "initiate" {
				m.cloud = interleavedCloud{cloud: c, onInitiate: interrupt}
				_, err = m.SignParts(ctx, u.ID, []int{1})
			} else {
				_, err = m.SignParts(ctx, u.ID, []int{1})
				must(t, err)
				m.cloud = interleavedCloud{cloud: c, onParts: interrupt}
				_, err = m.CompleteUpload(ctx, u.ID, []Part{{Number: 1, Size: u.Size, ETag: "etag"}})
			}
			if !errors.Is(err, errState) {
				t.Fatal("cancellation lost", err)
			}
			var aborts, seals int
			must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FILTER (WHERE kind='abort'),count(*) FILTER (WHERE kind='seal') FROM vora_jobs").Scan(&aborts, &seals))
			if aborts != 1 || seals != 0 {
				t.Fatal("unexpected cleanup", aborts, seals)
			}
		})
	}
}

func TestConcurrentMultipartInitiation(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	second := *m
	m.cloud = interleavedCloud{cloud: c, onInitiate: func() {
		deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := second.SignParts(deadline, u.ID, []int{1})
		must(t, err)
	}}
	_, err := m.SignParts(ctx, u.ID, []int{1})
	must(t, err)
	var loser, winner string
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT j.multipart_id,u.upload_id FROM vora_jobs j JOIN vora_uploads u ON u.object_key=j.target WHERE j.kind='abort'").Scan(&loser, &winner))
	if loser == winner || loser == "" || winner == "" {
		t.Fatal("ambiguous multipart ownership")
	}
	upload(t, m, ctx, u)
	if a := done(t, m, ctx, u); a.State != "ready" || len(c.keys) != 1 {
		t.Fatal("winning upload lost")
	}
}

func TestLeaseTakeoverFencesResult(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	for range 2 {
		ran, err := m.RunOnce(ctx)
		must(t, err)
		if !ran {
			t.Fatal("missing job")
		}
	}
	m.cloud = interleavedCloud{cloud: c, onPoll: func() {
		_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET lease='successor',run_at=now() WHERE kind='verify'")
		must(t, err)
	}}
	_, err := m.RunOnce(ctx)
	must(t, err)
	got, err := m.GetUpload(ctx, u.ID)
	must(t, err)
	if got.State != "verifying" || got.AssetID != "" {
		t.Fatal("lost lease published")
	}
	m.cloud = c
	if a := done(t, m, ctx, u); a.State != "ready" || len(c.submissions) != 1 {
		t.Fatal("claim did not recover")
	}
}

func TestTimeoutDrainsProofWithoutPublishing(t *testing.T) {
	m, c, ctx := testMedia(t)
	readyAsset(t, m, c, ctx)
	u := start(t, m, c, ctx, false)
	_, err := m.ProveUpload(ctx, u.ID, evidence(u, c.file, false))
	must(t, err)
	_, err = m.RunOnce(ctx)
	must(t, err)
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET started_at=now()-interval '3 minutes' WHERE kind='prove'")
	must(t, err)
	runJobs(t, m, ctx)
	got, err := m.GetUpload(ctx, u.ID)
	must(t, err)
	if got.State != "uploading" || got.AssetID != "" {
		t.Fatal("timed out proof granted access")
	}
	var pending int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='prove' AND finished_at IS NULL").Scan(&pending))
	if pending != 0 {
		t.Fatal("completed proof kept a slot")
	}
}

func TestForeignSessionDoesNotWaitForLock(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	tx, err := m.cfg.DB.Begin(ctx)
	must(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "SELECT id FROM vora_uploads WHERE id=$1 FOR UPDATE", u.ID)
	must(t, err)
	for _, p := range []Principal{{"space1", "u2"}, {"other", "u1"}} {
		foreign, cancel := context.WithTimeout(context.WithValue(ctx, who{}, p), 2*time.Second)
		err = m.CancelUpload(foreign, u.ID)
		cancel()
		if !errors.Is(err, errNotFound) {
			t.Fatal("foreign lookup waited on another owner's lock", err)
		}
	}
}

func TestSharedRetryCannotForceNewTranscode(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind, c.failEncode = KindAudio, true
	a := readyAsset(t, m, c, ctx)
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	b := readyAsset(t, m, c, other)
	if a.State != "failed" || b.State != "failed" || a.blob != b.blob {
		t.Fatal("expected a shared failed rendition")
	}
	c.failEncode = false
	second := *m
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool {
		if action == "retry" {
			// B completes the shared retry before A finishes authorization.
			_, err := second.RetryTranscode(other, b.ID)
			must(t, err)
			runJobs(t, &second, other)
		}
		return action != "transcode"
	}}
	got, err := m.RetryTranscode(ctx, a.ID)
	must(t, err)
	if got.State != "ready" || got.version == "" || got.pending != "" {
		t.Fatalf("stale retry replaced a successful publication: state=%s pending=%q", got.State, got.pending)
	}
	var count int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='transcode'").Scan(&count))
	if count != 2 {
		t.Fatalf("expected the original job and one retry, got %d", count)
	}
}

func TestStaleRetryCannotClearPublishedRendition(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	j := job{ID: id(), Kind: "transcode", Target: a.blob, Profile: a.profile, TaskID: a.version}
	_, err := m.cfg.DB.Exec(ctx, "INSERT INTO vora_jobs(id,kind,target,profile,task_id) VALUES($1,$2,$3,$4,$5)", j.ID, j.Kind, j.Target, j.Profile, j.TaskID)
	must(t, err)
	must(t, m.tx(ctx, func(tx pgx.Tx) error { return retryTask(ctx, tx, j) }))
	var pending int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE finished_at IS NULL AND kind IN ('delete','transcode')").Scan(&pending))
	if pending != 0 {
		t.Fatal("late failure retried or scheduled a live version for deletion")
	}
}

func TestCollectUnusedProfile(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	m.cfg.Profile = "new-recipe"
	b := readyAsset(t, m, c, ctx)
	if b.blob != a.blob || b.version == a.version {
		t.Fatal("profiles not distinct")
	}
	_, err := m.Trash(ctx, a.ID)
	must(t, err)
	must(t, m.Purge(ctx, a.ID))
	must(t, m.Sweep(ctx))
	runJobs(t, m, ctx)
	if len(c.deleted) != 1 {
		t.Fatal("old playback grace lost", c.deleted)
	}
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_renditions SET collect_at=now() WHERE collect_at IS NOT NULL")
	must(t, err)
	must(t, m.Sweep(ctx))
	runJobs(t, m, ctx)
	if len(c.deleted) != 3 {
		t.Fatal("orphaned rendition", c.deleted)
	}
	for _, key := range c.deleted[1:] {
		if key != "cover/"+a.version+".jpg" && key != "vod/"+a.version+"/" {
			t.Fatal("collected wrong version")
		}
	}
	if _, err := m.Authorize(ctx, b.ID, "play"); err != nil {
		t.Fatal(err)
	}
}

func TestBlockedBlobsCannotStarveSweep(t *testing.T) {
	m, _, ctx := testMedia(t)
	_, err := m.cfg.DB.Exec(ctx, `INSERT INTO vora_blobs(id,object_key,sha256,size,secret,candidate,mime,kind,duration,width,height,collect_at)
 SELECT n::text,'original/'||md5(n::text),n::text,1,'','','video/mp4','video',1,1,1,now()-interval '1 day'+n*interval '1 minute' FROM generate_series(1,65) n;
 INSERT INTO vora_renditions(blob_id,profile,pending) SELECT id,'p',md5(id) FROM vora_blobs WHERE id<>'65'`)
	must(t, err)
	must(t, m.Sweep(ctx))
	var count int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_blobs").Scan(&count))
	if count != 64 {
		t.Fatal("cleanup blocked behind pending transcodes", count)
	}
}

func TestQuotaReservedOnceAcrossHosts(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.SpaceQuotaBytes = int64(len(c.file))
	results := make(chan error, 12)
	for range cap(results) {
		go func() {
			other := *m
			user := context.WithValue(ctx, who{}, Principal{"space1", id()})
			_, err := other.StartUpload(user, UploadRequest{Name: "attempt", Size: m.cfg.SpaceQuotaBytes})
			results <- err
		}()
	}
	accepted := 0
	for range cap(results) {
		err := <-results
		var problem *Error
		if err == nil {
			accepted++
		} else if !errors.As(err, &problem) || problem.Code != "space_full" {
			t.Error(err)
		}
	}
	if accepted != 1 {
		t.Fatal("reservations", accepted)
	}
}

func TestConcurrentReferenceAndTrash(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	bound, trashed := make(chan error, 1), make(chan error, 1)
	go func() { bound <- m.Bind(ctx, a.ID, Reference{"article", "1", "hidden"}) }()
	go func() { _, err := m.Trash(ctx, a.ID); trashed <- err }()
	bindErr, trashErr := <-bound, <-trashed
	var conflict *Error
	if bindErr == nil {
		if !errors.As(trashErr, &conflict) || conflict.Code != "in_use" || len(conflict.References) > 0 {
			t.Fatal("reference bypassed or exposed", trashErr)
		}
	} else if !errors.Is(bindErr, errState) || trashErr != nil {
		t.Fatal(bindErr, trashErr)
	}
}

func TestProfileIsolationAndReattachment(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	_, err := m.Transcode(ctx, a.ID)
	must(t, err)
	next := *m
	next.cfg.Profile = "next"
	if ran, err := next.RunOnce(ctx); ran || err != nil {
		t.Fatal("wrong recipe claimed work", err)
	}
	if _, err = next.Transcode(ctx, a.ID); !errors.Is(err, errState) {
		t.Fatal("wrong recipe replaced existing output")
	}
	runJobs(t, m, ctx)
	a, err = m.Get(ctx, a.ID)
	must(t, err)
	b := readyAsset(t, &next, c, ctx)
	_, err = m.Trash(ctx, a.ID)
	must(t, err)
	must(t, m.Purge(ctx, a.ID))
	revived := readyAsset(t, m, c, ctx)
	if revived.version != a.version || revived.version == b.version {
		t.Fatal("grace period failed to preserve existing recipe")
	}
	var retiring bool
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT collect_at IS NOT NULL FROM vora_renditions WHERE blob_id=$1 AND profile=$2", a.blob, a.profile).Scan(&retiring))
	if retiring {
		t.Fatal("reactivated rendition still retiring")
	}
}
