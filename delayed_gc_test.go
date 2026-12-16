package vora

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

func TestReuploadBeforeAndAfterCollection(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	first := readyAsset(t, m, c, ctx)
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	purgeLast := func(owner context.Context, a Asset) {
		t.Helper()
		_, err := m.Trash(owner, a.ID)
		must(t, err)
		// Bound the purge transaction's timestamp with the database clock.
		var before, after, original, rendition time.Time
		must(t, m.cfg.DB.QueryRow(ctx, "SELECT now()").Scan(&before))
		must(t, m.Purge(owner, a.ID))
		must(t, m.cfg.DB.QueryRow(ctx, `SELECT now(), b.collect_at, r.collect_at
 FROM vora_blobs b JOIN vora_renditions r ON r.blob_id=b.id
 WHERE b.id=$1 AND r.profile=$2`, a.blob, a.profile).Scan(&after, &original, &rendition))
		if original.Before(before.Add(7*time.Hour)) || original.After(after.Add(7*time.Hour)) || !rendition.Equal(original) {
			t.Fatalf("wrong grace period: original=%v rendition=%v purge between %v and %v", original, rendition, before, after)
		}
		must(t, m.Sweep(ctx))
		var queued bool
		must(t, m.cfg.DB.QueryRow(ctx, "SELECT EXISTS(SELECT FROM vora_jobs WHERE kind='delete' AND finished_at IS NULL)").Scan(&queued))
		if queued {
			t.Fatal("physical cleanup queued during grace period")
		}
	}

	purgeLast(ctx, first)
	// An unowned original cannot be obtained by proof. Re-verifying a full
	// upload during the grace period can safely revive both immutable keys.
	u := start(t, m, c, other, false)
	u, err := m.ProveUpload(other, u.ID, evidence(u, c.file, false))
	must(t, err)
	if u.State != "uploading" {
		t.Fatalf("retiring blob offered for proof: %s", u.State)
	}
	upload(t, m, other, u)
	revived := done(t, m, other, u)
	if revived.blob != first.blob || revived.key != first.key || revived.version != first.version || revived.State != "ready" {
		t.Fatal("full upload failed to reuse retired content")
	}
	var active bool
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT b.collect_at IS NULL AND r.collect_at IS NULL
 FROM vora_blobs b JOIN vora_renditions r ON r.blob_id=b.id
 WHERE b.id=$1 AND r.profile=$2`, revived.blob, revived.profile).Scan(&active))
	if !active || len(c.deleted) != 1 || c.keys[first.key] != first.Size {
		t.Fatal("expected both deadlines canceled and only the duplicate upload removed", c.deleted)
	}

	purgeLast(other, revived)
	// Advance only this test schema's deadlines, then pause the delete
	// worker after Sweep commits but before it can reach storage.
	_, err = m.cfg.DB.Exec(ctx, `UPDATE vora_blobs SET collect_at=collect_at-interval '7 hours';
 UPDATE vora_renditions SET collect_at=collect_at-interval '7 hours'`)
	must(t, err)
	must(t, m.Sweep(ctx))
	must(t, m.Sweep(ctx))
	tag, err := m.cfg.DB.Exec(ctx, `UPDATE vora_jobs SET run_at=now()+interval '1 hour'
 WHERE kind='delete' AND finished_at IS NULL AND run_at <= now()`)
	must(t, err)
	if tag.RowsAffected() != 3 {
		t.Fatalf("expected exactly three due deletions, got %d", tag.RowsAffected())
	}
	fresh := readyAsset(t, m, c, ctx)
	if fresh.blob == first.blob || fresh.key == first.key || fresh.version == first.version {
		t.Fatal("re-upload reused an identity already queued for deletion")
	}
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET run_at=now() WHERE kind='delete' AND finished_at IS NULL")
	must(t, err)
	runJobs(t, m, ctx)
	retired := c.deleted[1:]
	if len(retired) != 3 || !slices.Contains(retired, first.key) || !slices.Contains(retired, protocol.VODPrefix(first.version)) ||
		!slices.Contains(retired, protocol.CoverKey(first.version)) || len(c.keys) != 1 || c.keys[fresh.key] != first.Size {
		t.Fatal("delayed deletion affected the wrong generation", retired)
	}
	_, err = m.Authorize(ctx, fresh.ID, "play")
	must(t, err)
}

func TestSupersededVersionGracePeriod(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	_, err := m.Transcode(ctx, a.ID)
	must(t, err)
	runJobs(t, m, ctx)
	current, err := m.Get(ctx, a.ID)
	must(t, err)
	if current.version == a.version || current.State != "ready" || len(c.deleted) != 0 {
		t.Fatal("replacement did not preserve old links", c.deleted)
	}
	// The old playlist and cover must be retained for seven hours starting
	// at publication, even if encoding the replacement took hours.
	tag, err := m.cfg.DB.Exec(ctx, `UPDATE vora_jobs j SET run_at=now()
 FROM vora_renditions r WHERE r.blob_id=$1 AND r.profile=$2
 AND j.kind='delete' AND j.finished_at IS NULL AND j.run_at=r.updated_at+interval '7 hours'`, a.blob, a.profile)
	must(t, err)
	if tag.RowsAffected() != 2 {
		t.Fatalf("expected two delayed deletion jobs, got %d", tag.RowsAffected())
	}
	runJobs(t, m, ctx)
	if len(c.deleted) != 2 || !slices.Contains(c.deleted, protocol.VODPrefix(a.version)) || !slices.Contains(c.deleted, protocol.CoverKey(a.version)) {
		t.Fatal("expected cleanup of only the previous rendition", c.deleted)
	}
	_, err = m.Authorize(ctx, a.ID, "play")
	must(t, err)
}

func TestRetriedTranscodeCollectsLateWrites(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	pending, err := m.Transcode(ctx, a.ID)
	must(t, err)
	c.failTask = true
	runJobs(t, m, ctx)
	first := pending.pending
	next, err := m.Get(ctx, a.ID)
	must(t, err)
	if first == "" || next.pending == "" || first == next.pending || next.version != a.version {
		t.Fatal("retry must keep the published version and allocate a fresh target")
	}
	// A PUT initiated by the failed attempt can complete after FC returns.
	vod, cover := protocol.VODPrefix(first), protocol.CoverKey(first)
	c.keys[vod], c.keys[cover] = 1, 1
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET run_at=now() WHERE kind='transcode' AND attempt=1")
	must(t, err)
	runJobs(t, m, ctx)
	current, err := m.Get(ctx, a.ID)
	must(t, err)
	if current.version != next.pending || len(c.deleted) != 0 {
		t.Fatal("retry failed to publish safely or cleaned too early", c.deleted)
	}
	tag, err := m.cfg.DB.Exec(ctx, `UPDATE vora_jobs SET run_at=now()
 WHERE kind='delete' AND target IN ($1, $2) AND finished_at IS NULL
 AND run_at=started_at+interval '26 hours'`, vod, cover)
	must(t, err)
	if tag.RowsAffected() != 2 {
		t.Fatal("missing delayed cleanup of failed attempt")
	}
	runJobs(t, m, ctx)
	if len(c.deleted) != 2 || c.keys[vod] != 0 || c.keys[cover] != 0 {
		t.Fatal("late output survived cleanup", c.deleted)
	}
}
