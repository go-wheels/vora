package vora

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/go-wheels/vora/internal/protocol"
)

func TestMediaMetadata(t *testing.T) {
	audio := protocol.Result{Kind: KindAudio, MIME: "audio/mpeg", Duration: 1.5, SampleRate: 44100, Channels: 1}
	video := protocol.Result{Kind: KindVideo, MIME: "video/mp4", Duration: 10, Width: 960, Height: 540}
	file := protocol.Result{Kind: KindFile, MIME: "application/pdf"}
	for _, r := range []protocol.Result{audio, video, file} {
		if !validMetadata(&r) {
			t.Errorf("rejected %s metadata", r.Kind)
		}
	}
	video.SampleRate, video.Channels = 48000, 2
	if !validMetadata(&video) {
		t.Fatal("rejected video with audio")
	}
	for _, change := range []func(*protocol.Result){
		func(r *protocol.Result) { r.Kind = "" },
		func(r *protocol.Result) { r.Kind = "image" },
		func(r *protocol.Result) { r.Kind = KindFile },
		func(r *protocol.Result) { r.Kind = KindVideo },
		func(r *protocol.Result) { r.MIME = "video/mp4" },
		func(r *protocol.Result) { r.MIME = "audio/" },
		func(r *protocol.Result) { r.MIME = "audio/*" },
		func(r *protocol.Result) { r.MIME = "audio/ " },
		func(r *protocol.Result) { r.MIME = "audio/mp4/extra" },
		func(r *protocol.Result) { r.Width = 1 },
		func(r *protocol.Result) { r.Channels = 0 },
		func(r *protocol.Result) { r.SampleRate = 0 },
		func(r *protocol.Result) { r.Duration = 0 },
		func(r *protocol.Result) { r.Duration = math.NaN() },
		func(r *protocol.Result) { r.Duration = math.Inf(1) },
	} {
		r := audio
		change(&r)
		if validMetadata(&r) {
			t.Errorf("accepted inconsistent metadata %+v", r)
		}
	}
}

func TestVideoMetadataBounds(t *testing.T) {
	for _, tc := range []struct {
		mime          string
		width, height int
		valid         bool
	}{
		{"video/mp4", 2, 8192, true},
		{"video/ogg", 8192, 2, true},
		{"application/ogg", 8192, 2, false},
		{"video/", 1280, 720, false},
		{"video/*", 1280, 720, false},
		{"audio/mp4", 1280, 720, false},
		{"application/pdf", 1280, 720, false},
		{"video/mp4", 1, 720, false},
		{"video/mp4", 1280, 1, false},
		{"video/mp4", 8193, 720, false},
		{"video/mp4", 1280, 8193, false},
	} {
		r := protocol.Result{Kind: KindVideo, MIME: tc.mime, Duration: 1, Width: tc.width, Height: tc.height}
		if validMetadata(&r) != tc.valid {
			t.Errorf("unexpected metadata verdict for %s %dx%d", tc.mime, tc.width, tc.height)
		}
	}
}

func TestAudioSharingAndCollection(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindAudio
	a := readyAsset(t, m, c, ctx)
	if a.State != "ready" || a.Kind != KindAudio || a.version == "" || a.MIME != "audio/mpeg" ||
		a.Duration != 130 || a.SampleRate != 44100 || a.Channels != 1 || a.Width != 0 || a.Height != 0 {
		t.Fatal("lost source metadata", a)
	}
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	request(t, m, other, "POST", "/assets/"+a.ID+"/play", "", 404, nil)
	u := start(t, m, c, other, false)
	_, err := m.ProveUpload(other, u.ID, evidence(u, c.file, false))
	must(t, err)
	b := done(t, m, other, u)
	if a.ID == b.ID || a.blob != b.blob || a.version != b.version || b.Kind != KindAudio || b.SampleRate != a.SampleRate {
		t.Fatal("proof did not reuse the verified audio")
	}
	encodes := 0
	for _, task := range c.tasks {
		if task.Kind == "transcode" {
			encodes++
			if task.MediaKind != KindAudio || task.Version != a.version {
				t.Fatal("wrong audio task")
			}
		}
	}
	if encodes != 1 || len(c.keys) != 1 {
		t.Fatal("duplicate content", encodes, len(c.keys))
	}
	var ticket Ticket
	base := "/assets/" + a.ID
	request(t, m, ctx, "POST", base+"/play", "", 200, &ticket)
	if !strings.HasSuffix(ticket.URL, "/vod/"+a.version+"/master.m3u8") {
		t.Fatal("wrong playback directory")
	}
	request(t, m, ctx, "POST", base+"/cover", "", 409, nil)
	request(t, m, ctx, "POST", base+"/download", "", 200, nil)
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool { return action == "play" }}
	request(t, m, ctx, "POST", base+"/play", "", 200, nil)
	request(t, m, ctx, "POST", base+"/download", "", 403, nil)
	m.cfg.Authorizer = testPolicy{}

	request(t, m, ctx, "POST", base+"/trash", "", 200, nil)
	request(t, m, ctx, "DELETE", base, "", 204, nil)
	must(t, m.Sweep(ctx))
	request(t, m, other, "POST", "/assets/"+b.ID+"/play", "", 200, nil)
	request(t, m, other, "POST", "/assets/"+b.ID+"/trash", "", 200, nil)
	request(t, m, other, "DELETE", "/assets/"+b.ID, "", 204, nil)
	must(t, m.Sweep(ctx))
	runJobs(t, m, ctx)
	if len(c.deleted) != 0 {
		t.Fatal("early cleanup", c.deleted)
	}
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_blobs SET collect_at=now() WHERE id=$1 AND collect_at IS NOT NULL", a.blob)
	must(t, err)
	must(t, m.Sweep(ctx))
	runJobs(t, m, ctx)
	if len(c.deleted) != 2 || !slices.Contains(c.deleted, a.key) || !slices.Contains(c.deleted, protocol.VODPrefix(a.version)) {
		t.Fatal("expected only the original and HLS directory", c.deleted)
	}
}

func TestAudioFilterAndPermissions(t *testing.T) {
	m, c, ctx := testMedia(t)
	request(t, m, ctx, "POST", "/uploads", `{"name":"a.mp3","size":15,"kind":"audio"}`, 400, nil)
	request(t, m, ctx, "GET", "/assets?kind=image", "", 400, nil)
	for _, kind := range []MediaKind{KindFile, KindVideo, KindAudio} {
		c.file, c.kind = []byte(kind), kind
		a := readyAsset(t, m, c, ctx)
		if kind == KindFile {
			for _, op := range []string{"play", "cover", "transcode"} {
				request(t, m, ctx, "POST", "/assets/"+a.ID+"/"+op, "", 409, nil)
			}
		}
	}
	var page AssetPage
	request(t, m, ctx, "GET", "/assets?kind=audio&state=ready&q=test&limit=1", "", 200, &page)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Kind != KindAudio || page.Items[0].SampleRate != 44100 {
		t.Fatal("incorrect audio page", page)
	}
	a := page.Items[0]
	request(t, m, ctx, "PATCH", "/assets/"+a.ID, `{"kind":"video"}`, 400, nil)
	reused, err := m.Reuse(ctx, a.ID)
	must(t, err)
	if reused.ID == a.ID || reused.Kind != KindAudio || reused.State != "ready" {
		t.Fatal("lost media type on reuse")
	}
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool { return target.AssetID != reused.ID }}
	page, err = m.List(ctx, AssetQuery{Kind: KindAudio, Limit: 1})
	must(t, err)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != a.ID {
		t.Fatal("filtered totals leaked an unreadable asset", page)
	}
}

type mistypedCloud struct{ cloud }

func (c mistypedCloud) Poll(ctx context.Context, task protocol.Task) (*protocol.Result, error) {
	r, err := c.cloud.Poll(ctx, task)
	if r != nil {
		r.Kind = KindVideo
	}
	return r, err
}

func TestAudioRetryAndPublication(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind, c.failEncode = KindAudio, true
	a := readyAsset(t, m, c, ctx)
	if a.State != "failed" || a.Kind != KindAudio {
		t.Fatal("failed transcode was published")
	}
	if _, err := m.Publish(ctx, a.ID); !errors.Is(err, errState) {
		t.Fatal("republished without audio")
	}
	c.failEncode = false
	a, err := m.RetryTranscode(ctx, a.ID)
	must(t, err)
	if a.State != "processing" {
		t.Fatal("not processing")
	}
	runJobs(t, m, ctx)
	a, err = m.Get(ctx, a.ID)
	must(t, err)
	if a.State != "ready" || a.version == "" {
		t.Fatal("no published audio after retry")
	}
	m.cloud = mistypedCloud{c}
	replacement, err := m.Transcode(ctx, a.ID)
	must(t, err)
	cover := protocol.CoverKey(replacement.pending)
	c.keys[cover] = 128 // Simulate the unexpected video worker's JPEG output.
	runJobs(t, m, ctx)
	got, err := m.Get(ctx, a.ID)
	must(t, err)
	if got.version != a.version || got.State != "ready" || got.Error != "media_kind_mismatch" || got.pending != "" {
		t.Fatal("bad replacement affected the current publication", got)
	}
	var code string
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT error FROM vora_jobs WHERE task_id=$1", replacement.pending).Scan(&code))
	if code != got.Error {
		t.Fatal("host rejection not recorded", code)
	}
	if len(c.deleted) != 0 {
		t.Fatal("rejected output deleted without a grace period", c.deleted)
	}
	badVOD := protocol.VODPrefix(replacement.pending)
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET run_at=now() WHERE kind='delete' AND target IN ($1,$2)", cover, badVOD)
	must(t, err)
	runJobs(t, m, ctx)
	if len(c.deleted) != 2 || !slices.Contains(c.deleted, cover) || !slices.Contains(c.deleted, badVOD) {
		t.Fatal("incomplete or unsafe rejection cleanup", c.deleted)
	}
	m.cloud = c
	_, err = m.RetryTranscode(ctx, a.ID)
	must(t, err)
	runJobs(t, m, ctx)
	got, err = m.Get(ctx, a.ID)
	must(t, err)
	if got.version == "" || got.version == a.version || got.Error != "" || got.State != "ready" {
		t.Fatal("replacement not published")
	}
	var covers int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='delete' AND target LIKE 'cover/%' AND target<>$1", cover).Scan(&covers))
	if covers != 0 {
		t.Fatal("audio scheduled cover deletion")
	}
}

func TestAudioRejectsInconsistentProbe(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindAudio
	m.cloud = mistypedCloud{c}
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	runJobs(t, m, ctx)
	got, err := m.GetUpload(ctx, u.ID)
	must(t, err)
	if got.State != "failed" || got.Error != "invalid_result" || got.AssetID != "" || got.Retryable {
		t.Fatal("accepted inconsistent probe result", got)
	}
	// Like any failed verification, the sealed source has a deletion grace period.
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET run_at=now() WHERE kind='delete' AND run_at>now()")
	must(t, err)
	runJobs(t, m, ctx)
	if len(c.keys) != 0 || len(c.deleted) != 1 {
		t.Fatal("orphaned source after invalid result", c.deleted)
	}
}
