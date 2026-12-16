package vora

import (
	"context"
	"errors"
	"math"
	"mime"
	"strings"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

func validMetadata(r *protocol.Result) bool {
	if !validText(r.MIME, 256) {
		return false
	}
	noAudio := r.SampleRate == 0 && r.Channels == 0
	noVideo := r.Width == 0 && r.Height == 0
	if r.Kind == KindFile {
		return noAudio && noVideo && r.Duration == 0
	}
	if !(r.Duration > 0) || math.IsInf(r.Duration, 0) {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(r.MIME)
	family, subtype, ok := strings.Cut(mediaType, "/")
	if err != nil || !ok || subtype == "*" {
		return false
	}
	audio := protocol.ValidAudio(r.SampleRate, r.Channels)
	switch r.Kind {
	case KindAudio:
		return noVideo && audio && family == "audio"
	case KindVideo:
		return family == "video" &&
			min(r.Width, r.Height) >= 2 && max(r.Width, r.Height) <= 8192 && (noAudio || audio)
	}
	return false
}

var errLateProof = errors.New("proof expired during asset creation")

// Record host-side rejections in the job as well as in the upload or rendition.
func (m *Media) finish(ctx context.Context, tx pgx.Tx, j job, r *protocol.Result) error {
	q := db.New(tx)
	if j.Kind == "transcode" {
		row, err := q.LockRendition(ctx, db.LockRenditionParams{BlobID: j.Target, Profile: j.Profile})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if row.Version == j.TaskID {
			return nil
		}
		// A rejected or late video result may have written a cover even
		// when the source was classified as audio.
		kind := MediaKind(row.Kind)
		cleanupKind := kind
		if r.Kind == KindVideo {
			cleanupKind = KindVideo
		}
		if row.Pending != j.TaskID {
			return discardVersion(ctx, tx, cleanupKind, j.TaskID, failedVersionGrace)
		}
		if r.Error == "" && (!kind.Playable() || r.Kind != kind) {
			r.Error = "media_kind_mismatch"
		}
		if r.Error == "" && r.OutputBytes <= 0 {
			r.Error = "empty_output"
		}
		if r.Error != "" {
			if err = discardVersion(ctx, tx, cleanupKind, j.TaskID, failedVersionGrace); err != nil {
				return err
			}
			return q.FailRendition(ctx, db.FailRenditionParams{BlobID: j.Target, Profile: j.Profile, Error: r.Error})
		}
		if err = discardVersion(ctx, tx, kind, row.Version, 7*time.Hour); err != nil {
			return err
		}
		return q.PublishRendition(ctx, db.PublishRenditionParams{
			BlobID: j.Target, Profile: j.Profile, OutputBytes: r.OutputBytes,
		})
	}
	u, err := q.LockUploadForJob(ctx, j.Target)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if j.Kind == "seal" {
		if u.State != "verifying" || !u.Sealing {
			return nil
		}
		if r.Error != "" {
			return stopUpload(ctx, tx, u.ID, "failed", "merge_failed")
		}
		if err = q.ClearUploadManifest(ctx, u.ID); err != nil {
			return err
		}
		return enqueue(ctx, tx, "verify", u.ID)
	}
	s := source{space: u.Space, owner: u.OwnerID, name: u.Name, kind: "upload", external: u.ID, object: u.ObjectKey, size: u.Size}
	var assetID string
	if j.Kind == "prove" {
		if u.State != "proving" {
			return nil
		}
		var kind string
		fresh := func() bool { return !j.expired() && time.Now().Before(u.ExpiresAt) }
		if r.Error == "" && r.Valid && fresh() {
			kind, err = q.LockProofBlob(ctx, db.LockProofBlobParams{ID: u.CandidateBlob, Candidate: u.Expected, Size: u.Size})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		// Waiting for a concurrent ingest or purge can consume either deadline.
		if kind == "" || !fresh() {
			return q.RejectProof(ctx, u.ID)
		}
		assetID, err = m.attachLockedBlob(ctx, tx, s, u.CandidateBlob, id(), MediaKind(kind))
		// Creation may have waited on a different lock, e.g. a rendition
		// being published by another worker.
		if err == nil && !fresh() {
			return errLateProof
		}
	} else {
		if u.State != "verifying" || u.Sealing {
			return nil
		}
		if r.Error == "" {
			switch {
			case r.Size != u.Size || !isHex(r.SHA256, 64) || protocol.Index(r.Secret) == "" || !validMetadata(r):
				r.Error = "invalid_result"
			case u.Expected != "" && protocol.Index(r.Secret) != u.Expected:
				r.Error = "fingerprint_mismatch"
			}
		}
		if r.Error != "" {
			return stopUpload(ctx, tx, u.ID, "failed", r.Error)
		}
		assetID, err = m.ingest(ctx, tx, s, *r)
	}
	if err != nil {
		return err
	}
	return q.FinishUpload(ctx, db.FinishUploadParams{ID: u.ID, AssetID: assetID})
}
