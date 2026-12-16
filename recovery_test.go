package vora

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRestartAcrossSealAndPoll(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	// Simulate an OSS commit followed by process death before the SQL acknowledgement.
	must(t, m.seal(ctx, u.ID))
	_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET lease='old',run_at=now()-interval '1 minute' WHERE kind='seal'")
	must(t, err)
	// An independent host reclaims the lease, HEADs the key and submits verification.
	restarted, err := newMedia(m.cfg, c)
	must(t, err)
	for range 2 {
		ran, err := restarted.RunOnce(ctx)
		must(t, err)
		if !ran {
			t.Fatal("job not reclaimed")
		}
	}
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET started_at=now()-interval '2 hours' WHERE phase='poll'")
	must(t, err)
	a := done(t, restarted, ctx, u)
	if a.State != "ready" || len(c.tasks) != 1 || len(c.keys) != 1 {
		t.Fatal("lost sealed or completed object")
	}
}

func TestVerificationOutage(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	for range 2 {
		ran, err := m.RunOnce(ctx)
		must(t, err)
		if !ran {
			t.Fatal("job not dispatched")
		}
	}
	c.failTask = true
	_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET attempt=2 WHERE kind='verify'")
	must(t, err)
	runJobs(t, m, ctx)
	u, err = m.GetUpload(ctx, u.ID)
	must(t, err)
	if !u.Retryable || u.State != "failed" || len(c.keys) != 1 {
		t.Fatal("failed verification not retained")
	}
	request(t, m, ctx, "POST", "/uploads/"+u.ID+"/retry", "", 200, &u)
	if a := done(t, m, ctx, u); a.State != "ready" {
		t.Fatal(a.State)
	}
}

func TestSubmissionRetryKeepsExecutionBudget(t *testing.T) {
	for _, kind := range []string{"verify", "transcode", "prove"} {
		t.Run(kind, func(t *testing.T) {
			m, c, ctx := testMedia(t)
			switch kind {
			case "verify":
				u := start(t, m, c, ctx, true)
				upload(t, m, ctx, u)
				_, err := m.RunOnce(ctx) // seal
				must(t, err)
			case "transcode":
				c.kind = KindAudio
				a := readyAsset(t, m, c, ctx)
				_, err := m.Transcode(ctx, a.ID)
				must(t, err)
			case "prove":
				readyAsset(t, m, c, ctx)
				u := start(t, m, c, ctx, false)
				_, err := m.ProveUpload(ctx, u.ID, evidence(u, c.file, false))
				must(t, err)
			}
			c.failSubmit = true
			_, err := m.RunOnce(ctx)
			must(t, err)
			var before, after time.Time
			must(t, m.cfg.DB.QueryRow(ctx, `UPDATE vora_jobs SET run_at=now(),started_at=now()-interval '1 minute'
 WHERE kind=$1 AND finished_at IS NULL AND failures=1 RETURNING started_at`, kind).Scan(&before))
			_, err = m.RunOnce(ctx)
			must(t, err)
			must(t, m.cfg.DB.QueryRow(ctx, `SELECT started_at FROM vora_jobs
 WHERE kind=$1 AND phase='poll' AND finished_at IS NULL`, kind).Scan(&after))
			n := len(c.submissions)
			if n < 2 || c.submissions[n-2] != c.submissions[n-1] {
				t.Fatal("retry changed FC task ID")
			}
			if kind == "prove" && !before.Equal(after) {
				t.Fatal("retry extended proof deadline")
			}
			if kind != "prove" && after.Sub(before) < 59*time.Second {
				t.Fatal("submission outage consumed execution budget")
			}
		})
	}
}

func TestProofExpiresWhileWaitingForBlob(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	u := start(t, m, c, ctx, false)
	_, err := m.ProveUpload(ctx, u.ID, evidence(u, c.file, false))
	must(t, err)
	_, err = m.RunOnce(ctx) // submit
	must(t, err)

	lock, err := m.cfg.DB.Begin(ctx)
	must(t, err)
	defer lock.Rollback(ctx)
	_, err = lock.Exec(ctx, "SELECT id FROM vora_blobs WHERE id=$1 FOR UPDATE", a.blob)
	must(t, err)
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()+interval '300 milliseconds' WHERE id=$1", u.ID)
	must(t, err)
	released := make(chan error, 1)
	go func() {
		time.Sleep(350 * time.Millisecond)
		released <- lock.Commit(ctx)
	}()
	_, err = m.RunOnce(ctx)
	// Wait for Commit before a failure can trigger the deferred Rollback.
	must(t, <-released)
	must(t, err)
	var state, asset string
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT state,asset_id FROM vora_uploads WHERE id=$1", u.ID).Scan(&state, &asset))
	if state != "uploading" || asset != "" {
		t.Fatalf("proof granted access after expiry: %s %s", state, asset)
	}
}

func TestExpireUploadsBatch(t *testing.T) {
	m, _, ctx := testMedia(t)
	_, err := m.cfg.DB.Exec(ctx, `INSERT INTO vora_uploads(id,space,owner_id,name,size,part_size,state,nonce,object_key,upload_id,expires_at,retryable)
 SELECT md5(n::text),'s','o','x',1,1,
 (ARRAY['challenge','uploading','proving','failed'])[1+n%4],'nonce','original/'||md5(n::text),
 CASE WHEN n%2=1 THEN 'mp-'||n ELSE '' END,now()-interval '1 minute',n%4=3 FROM generate_series(1,512) n`)
	must(t, err)
	for _, want := range []int64{512, 0} {
		must(t, m.tx(ctx, func(tx pgx.Tx) error {
			got, err := expireUploads(ctx, tx, "", "")
			if err == nil && got != want {
				t.Errorf("expired %d, want %d", got, want)
			}
			return err
		}))
	}
	var stopped, jobs, aborted, deleted int
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT count(*) FROM vora_uploads
 WHERE state='canceled' AND error='expired' AND nonce='' AND NOT retryable`).Scan(&stopped))
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT count(*),
 count(*) FILTER (WHERE kind='abort' AND multipart_id=u.upload_id AND multipart_id<>'' AND profile='' AND run_at<=now()),
 count(*) FILTER (WHERE kind='delete' AND u.upload_id<>'' AND run_at>now()+interval '4 minutes')
 FROM vora_jobs j LEFT JOIN vora_uploads u ON u.object_key=j.target`).Scan(&jobs, &aborted, &deleted))
	if stopped != 512 || jobs != 512 || aborted != 256 || deleted != 256 {
		t.Fatalf("expired=%d jobs=%d abort=%d delete=%d", stopped, jobs, aborted, deleted)
	}
}

func TestQuotaAndExpiry(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.SpaceQuotaBytes = int64(len(c.file))
	u := start(t, m, c, ctx, false)
	_, err := m.StartUpload(ctx, UploadRequest{Name: "overflow", Size: 1})
	if err == nil {
		t.Fatal("reservation bypass")
	}
	other := context.WithValue(ctx, who{}, Principal{"other", "u1"})
	v := start(t, m, c, other, true)
	upload(t, m, other, v)
	a := done(t, m, other, v)
	_, err = m.Reuse(other, a.ID)
	if err == nil {
		t.Fatal("reuse bypass")
	}
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()-interval '1 second' WHERE id=$1", u.ID)
	must(t, err)
	must(t, m.Sweep(ctx))
	for _, tc := range []struct {
		ctx  context.Context
		used int64
	}{{ctx, 0}, {other, a.Size}} {
		var usage Usage
		request(t, m, tc.ctx, "GET", "/usage", "", 200, &usage)
		if usage.ReservedBytes != 0 || usage.UsedBytes != tc.used {
			t.Fatal(usage)
		}
	}
}

func TestLateResultAndBadFingerprint(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, false)
	v := evidence(u, c.file, false)
	v.Index = id() + id()
	u, err := m.ProveUpload(ctx, u.ID, v)
	must(t, err)
	upload(t, m, ctx, u)
	runJobs(t, m, ctx)
	u, err = m.GetUpload(ctx, u.ID)
	must(t, err)
	if u.State != "failed" || u.Error != "fingerprint_mismatch" {
		t.Fatal(u.State, u.Error)
	}
	c.kind = KindVideo
	retry := start(t, m, c, ctx, true)
	upload(t, m, ctx, retry)
	a := done(t, m, ctx, retry)
	late := job{Kind: "transcode", Target: a.blob, TaskID: id(), Profile: a.profile}
	must(t, m.tx(ctx, func(tx pgx.Tx) error {
		return m.finish(ctx, tx, late, &protocol.Result{ID: late.TaskID, Kind: KindVideo, OutputBytes: 20})
	}))
	latest, err := m.Get(ctx, a.ID)
	must(t, err)
	if latest.version != a.version {
		t.Fatal("stale job overwrote current version")
	}
}

func Test5GiBManifest(t *testing.T) {
	m, _, ctx := testMedia(t)
	u, err := m.StartUpload(ctx, UploadRequest{Name: "5GiB", Size: 5 << 30, SkipProof: true})
	must(t, err)
	if u.count() != 640 {
		t.Fatal(u.count())
	}
	var parts []Part
	for i := 1; i <= u.count(); i++ {
		parts = append(parts, Part{Number: i, ETag: "etag", Size: u.length(i)})
	}
	must(t, u.check(parts))
	parts[1].Number = 1
	if u.check(parts) == nil {
		t.Fatal("duplicate segment")
	}
	_, err = m.StartUpload(ctx, UploadRequest{Name: "large", Size: 5<<30 + 1})
	if !errors.Is(err, errInvalid) {
		t.Fatal("limit bypass", err)
	}
}

type claimTrace struct{ started chan struct{} }

func (t claimTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(d.SQL, "-- name: ClaimJob ") {
		select {
		case t.started <- struct{}{}:
		default:
		}
	}
	return ctx
}

func (claimTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type blockedMerge struct {
	cloud
	entered chan string
}

func (b blockedMerge) Complete(ctx context.Context, key, _ string, _ []Part) error {
	b.entered <- key
	<-ctx.Done()
	return ctx.Err()
}

func TestRunWakesIdleWorkers(t *testing.T) {
	trace := claimTrace{started: make(chan struct{}, 8)}
	m, c, ctx := testMediaWithPool(t, func(cfg *pgxpool.Config) {
		cfg.MaxConns = 1
		cfg.ConnConfig.Tracer = trace
	})
	m.cfg.PollInterval = time.Hour
	merges := blockedMerge{cloud: c, entered: make(chan string, 4)}
	m.cloud = merges
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	stopped := make(chan error, 1)
	go func() { stopped <- m.Run(run) }()
	defer func() {
		cancel()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	select {
	case <-trace.started:
	case <-run.Done():
		t.Fatal("initial poll did not run")
	}
	// A single connection ensures that the first poll has finished before
	// the other host can commit anything. It also exposes locks held over OSS.
	other, err := newMedia(m.cfg, c)
	must(t, err)
	for range 3 {
		upload(t, other, run, start(t, other, c, run, true))
	}
	if len(trace.started) != 0 {
		t.Fatal("multiple workers polled the empty queue")
	}
	// One local commit must wake the pool and drain the backlog concurrently.
	upload(t, m, run, start(t, m, c, run, true))
	keys := make(map[string]bool)
	for len(keys) < 4 {
		select {
		case key := <-merges.entered:
			keys[key] = true
		case <-run.Done():
			t.Fatalf("only %d concurrent merges", len(keys))
		}
	}
}

func TestRunCancellation(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.PollInterval = 10 * time.Millisecond
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- m.Run(run) }()
	for run.Err() == nil {
		v, err := m.GetUpload(ctx, u.ID)
		must(t, err)
		if v.State == "done" {
			cancel()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
