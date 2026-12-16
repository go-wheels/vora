package vora

import (
	"context"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

// source is independent of the upload session. Sealed recordings can later
// enter the same pipeline with their own source and external ID.
type source struct {
	space, owner, name, kind, external, object string
	size                                       int64
}

func (m *Media) ingest(ctx context.Context, tx pgx.Tx, s source, r protocol.Result) (string, error) {
	blob, err := db.New(tx).UpsertBlob(ctx, db.UpsertBlobParams{
		ID: id(), ObjectKey: s.object, SHA256: r.SHA256, Size: s.size, Secret: r.Secret,
		Candidate: protocol.Index(r.Secret), MIME: r.MIME, Kind: string(r.Kind), Duration: r.Duration,
		Width: int32(r.Width), Height: int32(r.Height), SampleRate: int32(r.SampleRate), Channels: int32(r.Channels),
	})
	if err != nil {
		return "", err
	}
	if blob.ObjectKey != s.object {
		if err = enqueue(ctx, tx, "delete", s.object); err != nil {
			return "", err
		}
	}
	return m.attachLockedBlob(ctx, tx, s, blob.ID, id(), MediaKind(blob.Kind))
}

// Reuse takes the same lock that ingestion and proof already hold.
func (m *Media) attachBlob(ctx context.Context, tx pgx.Tx, s source, blob, assetID string) (string, error) {
	kind, err := db.New(tx).LockActiveBlob(ctx, blob)
	if err != nil {
		return "", err
	}
	return m.attachLockedBlob(ctx, tx, s, blob, assetID, MediaKind(kind))
}

func (m *Media) attachLockedBlob(ctx context.Context, tx pgx.Tx, s source, blob, assetID string, kind MediaKind) (string, error) {
	if err := db.New(tx).CreateAsset(ctx, db.CreateAssetParams{
		ID: assetID, Space: s.space, OwnerID: s.owner, BlobID: blob, Profile: m.cfg.Profile,
		Name: s.name, Source: s.kind, ExternalID: s.external,
	}); err != nil {
		return "", err
	}
	if kind.Playable() {
		if err := m.schedule(ctx, tx, blob, m.cfg.Profile, "attach"); err != nil {
			return "", err
		}
	}
	return assetID, nil
}

func (m *Media) schedule(ctx context.Context, tx pgx.Tx, blob, profile, action string) error {
	if profile != m.cfg.Profile {
		return errState
	}
	version := id()
	q := db.New(tx)
	n, err := q.ScheduleRendition(ctx, db.ScheduleRenditionParams{
		BlobID: blob, Profile: profile, Pending: version, Action: action,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		if action != "attach" {
			return nil // A concurrent request already started or finished the work.
		}
		// A second owner can adopt the previous result (including failure)
		// during the grace period, without scheduling another transcode.
		return q.RetainRendition(ctx, db.RetainRenditionParams{BlobID: blob, Profile: profile})
	}
	return q.EnqueueJob(ctx, db.EnqueueJobParams{ID: id(), Kind: "transcode", Target: blob, Profile: profile, TaskID: version})
}
