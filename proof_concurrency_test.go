package vora

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestConcurrentProofsAcrossPrincipals(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	source := readyAsset(t, m, c, ctx)
	before := len(c.submissions)
	m.cfg.ProofBytesPerHour = source.Size
	peer, err := newMedia(m.cfg, c)
	must(t, err)

	// Adjacent claimants share a space or a user ID. Each has enough
	// budget for exactly one full proof, including a failed verification.
	users := []Principal{{"a", "alice"}, {"a", "bob"}, {"b", "bob"}}
	const forged = 1
	owners := make([]context.Context, len(users))
	sessions := make([]Upload, len(users))
	proofs := make([]UploadProof, len(users))
	for i, user := range users {
		owners[i] = context.WithValue(ctx, who{}, user)
		sessions[i] = start(t, m, c, owners[i], false)
		proofs[i] = evidence(sessions[i], c.file, i == forged)
	}

	var wg sync.WaitGroup
	for i, u := range sessions {
		for _, host := range []*Media{m, peer} {
			wg.Go(func() {
				got, err := host.ProveUpload(owners[i], u.ID, proofs[i])
				if err != nil || got.State != "proving" || got.Nonce != "" || got.AssetID != "" {
					t.Errorf("claim %d: state=%q err=%v", i, got.State, err)
				}
			})
		}
		wg.Go(func() {
			other := owners[(i+1)%len(users)]
			if got, err := peer.ProveUpload(other, u.ID, proofs[i]); !errors.Is(err, errNotFound) || got != (Upload{}) {
				t.Errorf("foreign claim %d disclosed a session", i)
			}
		})
	}
	wg.Wait()
	runJobs(t, m, ctx)

	assets := map[string]bool{source.ID: true}
	for i, u := range sessions {
		owner := owners[i]
		// A retry after the worker has cleared the nonce must return the
		// original verdict without a second job or another logical asset.
		got, err := peer.ProveUpload(owner, u.ID, proofs[i])
		must(t, err)
		if i == forged {
			if got.State != "uploading" || got.AssetID != "" {
				t.Fatal("invalid proof reused another claimant's result")
			}
			if _, err := m.ProveUpload(owner, u.ID, evidence(u, c.file, false)); !errors.Is(err, errState) {
				t.Fatal("accepted a replacement proof for a consumed challenge")
			}
		} else {
			a, err := m.Get(owner, got.AssetID)
			must(t, err)
			if got.State != "done" || assets[a.ID] || a.owner != users[i].ID || a.blob != source.blob || a.version != source.version {
				t.Fatalf("claim %d did not create an independent asset on the shared version", i)
			}
			assets[a.ID] = true
		}
		next := start(t, m, c, owner, false)
		got, err = m.ProveUpload(owner, next.ID, evidence(next, c.file, false))
		must(t, err)
		if got.State != "uploading" {
			t.Fatalf("claim %d exceeded its hourly byte budget", i)
		}
	}
	runJobs(t, peer, ctx)
	if n := len(c.submissions) - before; n != len(users) {
		t.Fatalf("got %d cloud submissions, want one per claimant", n)
	}
}
