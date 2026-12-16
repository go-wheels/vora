package vora

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

type conditionalPolicy struct {
	testPolicy
	allow func(Action, Target) bool
}

func (p conditionalPolicy) Allow(_ context.Context, _ Principal, action Action, target Target) bool {
	return p.allow(action, target)
}

func readyAsset(t *testing.T, m *Media, c *memoryCloud, ctx context.Context) Asset {
	t.Helper()
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	return done(t, m, ctx, u)
}

func TestWritePermissionDoesNotDiscloseMetadata(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool { return action != "read" }}
	name := "changed"
	if got, err := m.Update(ctx, a.ID, AssetChanges{Name: &name}); !errors.Is(err, errForbidden) || got.ID != "" {
		t.Error("write returned private asset")
	}
	if _, err := m.Reuse(ctx, a.ID); !errors.Is(err, errForbidden) {
		t.Error("reuse bypassed read")
	}
	m.cfg.Authorizer = testPolicy{}
	latest, err := m.Get(ctx, a.ID)
	must(t, err)
	if latest.Name != a.Name {
		t.Error("denied update committed")
	}
}

func TestOfflineDuringAuthorization(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool {
		if action == "download" {
			_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_assets SET offline=true WHERE id=$1", target.AssetID)
			must(t, err)
		}
		return true
	}}
	if got, err := m.Authorize(ctx, a.ID, "download"); !errors.Is(err, errState) || got.URL != "" {
		t.Fatal("signed a withdrawn asset")
	}
}

func TestDuplicateCannotRetryFailedRendition(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind, c.failEncode = KindVideo, true
	a := readyAsset(t, m, c, ctx)
	if a.State != "failed" {
		t.Fatal(a.State)
	}
	other := context.WithValue(ctx, who{}, Principal{"another", "u2"})
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool { return action != "retry" && action != "transcode" }}
	c.failEncode = false
	v := start(t, m, c, other, false)
	_, err := m.ProveUpload(other, v.ID, evidence(v, c.file, false))
	must(t, err)
	b := done(t, m, other, v)
	if b.State != "failed" || b.blob != a.blob {
		t.Fatal("automatic retry on duplicate", b.State)
	}
	m.cfg.Authorizer = testPolicy{}
	_, err = m.RetryTranscode(ctx, a.ID)
	must(t, err)
	runJobs(t, m, ctx)
	b, err = m.Get(other, b.ID)
	must(t, err)
	if b.State != "ready" {
		t.Fatal("explicit retry failed")
	}
}

func TestProofSingleUseAndCancellation(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.MaxProofs = 1
	readyAsset(t, m, c, ctx)
	u := start(t, m, c, ctx, false)
	v := evidence(u, c.file, false)
	for range 2 {
		got, err := m.ProveUpload(ctx, u.ID, v)
		must(t, err)
		if got.State != "proving" {
			t.Fatal(got.State)
		}
	}
	v.Tag = random(32)
	if _, err := m.ProveUpload(ctx, u.ID, v); !errors.Is(err, errState) {
		t.Error("different request accepted for spent challenge")
	}
	ran, err := m.RunOnce(ctx)
	must(t, err)
	if !ran {
		t.Fatal("no proof task")
	}
	must(t, m.CancelUpload(ctx, u.ID))
	next := start(t, m, c, ctx, false)
	got, err := m.ProveUpload(ctx, next.ID, evidence(next, c.file, false))
	must(t, err)
	if got.State != "uploading" {
		t.Fatal("cancellation bypassed in-flight proof limit")
	}
	runJobs(t, m, ctx)
	got, err = m.GetUpload(ctx, u.ID)
	must(t, err)
	if got.State != "canceled" || got.AssetID != "" {
		t.Fatal("late proof accepted")
	}
	last := start(t, m, c, ctx, false)
	got, err = m.ProveUpload(ctx, last.ID, evidence(last, c.file, false))
	must(t, err)
	if got.State != "proving" {
		t.Fatal("proof slot leaked")
	}
}

func TestReplayNeverDeletesCurrentVersion(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	j := job{Kind: "transcode", Target: a.blob, Profile: a.profile, TaskID: a.version}
	must(t, m.tx(ctx, func(tx pgx.Tx) error {
		return m.finish(ctx, tx, j, &protocol.Result{ID: j.TaskID, Kind: KindVideo, OutputBytes: 100})
	}))
	var n int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='delete'").Scan(&n))
	if n != 0 {
		t.Error("replaying published result scheduled deletion")
	}
	// Even a stale delete job must be harmless.
	must(t, m.tx(ctx, func(tx pgx.Tx) error {
		if err := discardVersion(ctx, tx, a.Kind, j.TaskID, 0); err != nil {
			return err
		}
		return enqueue(ctx, tx, "delete", a.key)
	}))
	runJobs(t, m, ctx)
	if len(c.deleted) != 0 {
		t.Fatal("live object removed")
	}
}

func TestSealAcknowledgementOnce(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	_, err := m.RunOnce(ctx)
	must(t, err)
	must(t, m.tx(ctx, func(tx pgx.Tx) error { return m.finish(ctx, tx, job{Kind: "seal", Target: u.ID}, &protocol.Result{}) }))
	var n int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='verify'").Scan(&n))
	if n != 1 {
		t.Fatal("duplicate verification", n)
	}
}

func TestExpiredSessionStillVerifyingCountsAgainstLimit(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.MaxOpenUploads = 1
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=$1", time.Now().Add(-time.Hour))
	must(t, err)
	if _, err = m.StartUpload(ctx, UploadRequest{Name: "more", Size: 1}); !errors.Is(err, errLimit) {
		t.Fatal("bypassed active limit")
	}
}
