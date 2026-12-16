package vora

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUploadRequestReplay(t *testing.T) {
	for _, quota := range []bool{false, true} {
		name := "owner"
		if quota {
			name = "space"
		}
		t.Run(name, func(t *testing.T) {
			m, c, ctx := testMedia(t)
			m.cfg.MaxOpenUploads = 1
			req := UploadRequest{RequestID: id(), Name: "same", Size: int64(len(c.file))}
			if quota {
				m.cfg.SpaceQuotaBytes = req.Size
				oversized := req
				oversized.Size++
				if _, err := m.StartUpload(ctx, oversized); err == nil {
					t.Fatal("first request exceeded quota")
				}
			}
			var wg sync.WaitGroup
			type result struct {
				u   Upload
				err error
			}
			var results [12]result
			for i := range results {
				wg.Go(func() { results[i].u, results[i].err = m.StartUpload(ctx, req) })
			}
			wg.Wait()
			u := results[0].u
			for _, r := range results {
				must(t, r.err)
				if u.ID == "" || u.ID != r.u.ID || u.Nonce == "" || r.u.Nonce != u.Nonce || !u.ExpiresAt.Equal(r.u.ExpiresAt) {
					t.Fatal("replay changed challenge, ID or deadline")
				}
			}
			for _, different := range []UploadRequest{
				{RequestID: req.RequestID, Name: "different", Size: req.Size},
				{RequestID: req.RequestID, Name: req.Name, Size: req.Size + 1},
				{RequestID: req.RequestID, Name: req.Name, Size: req.Size, SkipProof: true},
			} {
				var problem *Error
				if _, err := m.StartUpload(ctx, different); !errors.As(err, &problem) || problem.Code != "request_mismatch" || problem.Status != 409 {
					t.Fatalf("changed request accepted: %v", err)
				}
			}
			usage, err := m.Usage(ctx)
			must(t, err)
			if usage.ReservedBytes != u.Size {
				t.Fatalf("reserved %d bytes", usage.ReservedBytes)
			}
			first := evidence(u, c.file, false)
			_, err = m.ProveUpload(ctx, u.ID, first)
			must(t, err)
			replay, err := m.StartUpload(ctx, req)
			must(t, err)
			if replay.State != "uploading" || replay.Nonce != "" {
				t.Fatal("challenge was reissued")
			}
			upload(t, m, ctx, replay)
			a := done(t, m, ctx, u)
			must(t, m.CancelUploadRequest(ctx, req.RequestID))
			replay, err = m.StartUpload(ctx, req)
			must(t, err)
			if replay.State != "done" || replay.AssetID != a.ID {
				t.Fatal("lost completed asset")
			}
		})
	}
}

func TestUploadRequestScope(t *testing.T) {
	m, _, ctx := testMedia(t)
	req := UploadRequest{RequestID: id(), Name: "one", Size: 1, SkipProof: true}
	u, err := m.StartUpload(ctx, req)
	must(t, err)
	for _, p := range []Principal{{"space1", "other"}, {"other", "u1"}} {
		v, err := m.StartUpload(context.WithValue(ctx, who{}, p), req)
		must(t, err)
		if v.ID == u.ID {
			t.Fatal("replay crossed principal or space")
		}
	}
	must(t, m.CancelUpload(ctx, u.ID))
	v, err := m.StartUpload(ctx, req)
	must(t, err)
	if v.ID != u.ID || v.State != "canceled" {
		t.Fatal("canceled session was recreated")
	}
	req.RequestID = id()
	u, err = m.StartUpload(ctx, req)
	must(t, err)
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()-interval '1 second' WHERE id=$1", u.ID)
	must(t, err)
	if _, err = m.StartUpload(ctx, req); !errors.Is(err, errExpired) {
		t.Fatalf("expired session replay: %v", err)
	}
	req.RequestID = strings.Repeat("G", 32)
	if _, err = m.StartUpload(ctx, req); !errors.Is(err, errInvalid) {
		t.Fatalf("accepted invalid ID: %v", err)
	}
}

func TestWritesReleaseConnectionForAuthorization(t *testing.T) {
	m, c, ctx := testMediaWithMaxConns(t, 1)
	a := readyAsset(t, m, c, ctx)
	var proposed string
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool {
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := m.cfg.DB.Ping(check); err != nil {
			t.Errorf("%s waits for a connection held by Vora: %v", action, err)
			return false
		}
		if action == ActionRead && target.AssetID != a.ID {
			proposed = target.AssetID
		}
		return true
	}}
	name := "renamed"
	_, err := m.Update(ctx, a.ID, AssetChanges{Name: &name})
	must(t, err)
	b, err := m.Reuse(ctx, a.ID)
	must(t, err)
	if b.ID == "" || proposed != b.ID {
		t.Fatal("new read grant was not checked for the created ID")
	}
	ref := Reference{Type: "article", ID: "123"}
	must(t, m.Bind(ctx, a.ID, ref))
	var conflict *Error
	if _, err := m.Trash(ctx, a.ID); !errors.As(err, &conflict) || conflict.Code != "in_use" || len(conflict.References) != 1 {
		t.Fatalf("unexpected conflict %v", err)
	}
	must(t, m.Unbind(ctx, a.ID, ref))
	_, err = m.Trash(ctx, a.ID)
	must(t, err)
	must(t, m.Purge(ctx, a.ID))
}

func TestWritesRecheckOwnerUnderLock(t *testing.T) {
	for _, action := range []Action{ActionUpdate, ActionBind} {
		t.Run(string(action), func(t *testing.T) {
			m, c, ctx := testMediaWithMaxConns(t, 1)
			a := readyAsset(t, m, c, ctx)
			m.cfg.Authorizer = conditionalPolicy{allow: func(op Action, target Target) bool {
				if op == action {
					check, cancel := context.WithTimeout(ctx, time.Second)
					defer cancel()
					_, err := m.cfg.DB.Exec(check, "UPDATE vora_assets SET owner_id='other' WHERE id=$1", target.AssetID)
					must(t, err)
				}
				return true
			}}
			name := "unauthorized"
			var err error
			if action == ActionUpdate {
				_, err = m.Update(ctx, a.ID, AssetChanges{Name: &name})
			} else {
				err = m.Bind(ctx, a.ID, Reference{Type: "article", ID: "2"})
			}
			if !errors.Is(err, errForbidden) {
				t.Fatalf("owner change accepted: %v", err)
			}
		})
	}
}

func TestCancelUploadRequest(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.MaxOpenUploads = 1
	req := UploadRequest{RequestID: id(), Name: "upload", Size: int64(len(c.file)), SkipProof: true}
	first, err := m.StartUpload(ctx, req)
	must(t, err)
	_, err = m.SignParts(ctx, first.ID, []int{1})
	must(t, err)
	path := "/upload-requests/" + req.RequestID
	for _, p := range []Principal{{"space1", "other"}, {"other", "u1"}} {
		request(t, m, context.WithValue(ctx, who{}, p), "DELETE", path, "", 204, nil)
	}
	tx, err := m.cfg.DB.Begin(ctx)
	must(t, err)
	defer tx.Rollback(ctx)
	must(t, m.lockReservations(ctx, tx, "space1", "u1"))
	check, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	mixed := *m
	mixed.cfg.SpaceQuotaBytes = req.Size
	err = mixed.CancelUploadRequest(check, req.RequestID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation did not wait for creator: %v", err)
	}
	must(t, tx.Rollback(ctx))
	current, err := m.GetUpload(ctx, first.ID)
	must(t, err)
	if current.State != "uploading" {
		t.Fatalf("cross-scope cancellation %s", current.State)
	}
	for range 2 {
		request(t, m, ctx, "DELETE", path, "", 204, nil)
	}
	var count int
	must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='abort'").Scan(&count))
	if count != 1 {
		t.Fatalf("queued %d aborts", count)
	}
	replay, err := m.StartUpload(ctx, req)
	must(t, err)
	if replay.State != "canceled" || replay.ID != first.ID {
		t.Fatal("canceled session reopened")
	}
	req.RequestID = id()
	_, err = m.StartUpload(ctx, req)
	must(t, err)
}

func TestRunDrainsExpiredUploadBacklog(t *testing.T) {
	m, _, ctx := testMedia(t)
	m.cfg.MaxOpenUploads = 1
	m.cfg.PollInterval = time.Hour
	_, err := m.cfg.DB.Exec(ctx, `INSERT INTO vora_uploads(id,space,owner_id,name,size,part_size,state,nonce,object_key,expires_at)
 SELECT i::text,'space1','u1','pending',1,1,'challenge','','key'||i,now()-interval '1 minute'
 FROM generate_series(1,$1::int) i`, 2*expiryBatchSize+1)
	must(t, err)
	// The synchronous reservation path must stay bounded, even during a burst.
	req := UploadRequest{Name: "new", Size: 1}
	if _, err = m.StartUpload(ctx, req); !errors.Is(err, errLimit) {
		t.Fatalf("expected backpressure: %v", err)
	}
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(run) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		u, err := m.Usage(ctx)
		must(t, err)
		if u.ReservedBytes == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sweeper stalled with %d expired bytes", u.ReservedBytes)
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, err = m.StartUpload(ctx, req)
	must(t, err)
}
