package vora

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentDedupAcrossHostsAndSpaces(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	// Hold the first verification on every host until all have claimed a
	// different job. Even on a single CPU the initial ingest is contested.
	const spaces, hostCount = 8, 8
	var waiting atomic.Int32
	release := make(chan struct{})
	backend := interleavedCloud{cloud: c, onPoll: func() {
		if waiting.Add(1) == hostCount {
			close(release)
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	var hosts [hostCount]*Media
	for i := range hosts {
		host, err := newMedia(m.cfg, backend)
		must(t, err)
		hosts[i] = host
	}

	// Reuse owner and request IDs across spaces. All 64 reservations must
	// remain independent even though the uploaded bytes are identical.
	var owners [spaces]context.Context
	var sessions [spaces * hostCount]string
	var wg sync.WaitGroup
	size := int64(len(c.file))
	for s := range owners {
		owner := context.WithValue(ctx, who{}, Principal{fmt.Sprint("space", s), "user"})
		owners[s] = owner
		for i, host := range hosts {
			wg.Go(func() {
				req := UploadRequest{RequestID: fmt.Sprintf("%032x", i+1), Name: "video", Size: size, SkipProof: true}
				u, err := host.StartUpload(owner, req)
				if err == nil {
					_, err = host.SignParts(owner, u.ID, []int{1})
				}
				if err == nil {
					_, err = hosts[(i+1)%hostCount].CompleteUpload(owner, u.ID, []Part{{Number: 1, ETag: "etag", Size: size}})
				}
				if err != nil {
					t.Errorf("upload in space %d on host %d: %v", s, i, err)
					return
				}
				sessions[s*hostCount+i] = u.ID
			})
		}
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	for _, host := range hosts {
		wg.Go(func() {
			for {
				ran, err := host.RunOnce(ctx)
				if err != nil {
					t.Error(err)
					cancel()
					return
				}
				if !ran {
					return
				}
			}
		})
	}
	wg.Wait()
	must(t, ctx.Err())

	var blobs, renditions, unfinished int
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM vora_blobs),
 (SELECT count(*) FROM vora_renditions),
 (SELECT count(*) FROM vora_jobs WHERE finished_at IS NULL OR error <> '')`).Scan(&blobs, &renditions, &unfinished))
	if blobs != 1 || renditions != 1 || unfinished != 0 {
		t.Fatalf("blobs=%d renditions=%d unfinished or failed jobs=%d", blobs, renditions, unfinished)
	}
	if len(c.submissions) != len(sessions)+1 || len(c.tasks) != len(c.submissions) {
		t.Fatalf("got %d submissions and %d distinct tasks", len(c.submissions), len(c.tasks))
	}
	verified := make(map[string]bool)
	for _, task := range c.tasks {
		if task.Kind == "verify" {
			verified[task.Key] = true
		}
	}
	if len(verified) != len(sessions) || len(c.deleted) != len(sessions)-1 || len(c.keys) != 1 {
		t.Fatalf("verified=%d deleted=%d remaining=%d", len(verified), len(c.deleted), len(c.keys))
	}
	for _, key := range c.deleted {
		if !verified[key] {
			t.Fatal("unexpected or repeated deletion", key)
		}
		delete(verified, key)
	}

	assets := make(map[string]bool)
	for i, uploadID := range sessions {
		s := i / hostCount
		owner := owners[s]
		u, err := m.GetUpload(owner, uploadID)
		must(t, err)
		if u.State != "done" || assets[u.AssetID] {
			t.Fatalf("upload %d state=%s duplicate=%v", i, u.State, assets[u.AssetID])
		}
		assets[u.AssetID] = true
		a, err := m.Get(owner, u.AssetID)
		must(t, err)
		task := c.tasks[a.version]
		if a.State != "ready" || a.pending != "" || task.Kind != "transcode" || task.Key != a.key || !verified[a.key] || c.keys[a.key] != size {
			t.Fatalf("asset %d did not publish the surviving original and its only transcode", i)
		}
		if i%hostCount != 0 {
			continue
		}
		usage, err := m.Usage(owner)
		must(t, err)
		if usage.UsedBytes != hostCount*size || usage.ReservedBytes != 0 {
			t.Fatalf("space %d usage: %+v", s, usage)
		}
		ref := Reference{"article", "1", "cover"}
		must(t, hosts[0].Bind(owner, a.ID, ref))
		other := owners[(s+1)%spaces]
		if _, err = m.Get(other, a.ID); !errors.Is(err, errNotFound) {
			t.Fatal("foreign asset lookup", err)
		}
		if err = m.Unbind(other, a.ID, ref); !errors.Is(err, errNotFound) {
			t.Fatal("foreign unbind", err)
		}
		var conflict *Error
		_, err = hosts[1].Trash(owner, a.ID)
		if !errors.As(err, &conflict) || conflict.Code != "in_use" || len(conflict.References) != 1 || conflict.References[0] != ref {
			t.Fatal("reference lost across hosts", err)
		}
	}
}
