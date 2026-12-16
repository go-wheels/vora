package vora

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Asset is a logical item in one space. Metadata numbers decode as json.Number.
type Asset struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	MIME       string         `json:"mime"`
	Size       int64          `json:"size"`
	Kind       MediaKind      `json:"kind"`
	SampleRate int            `json:"sampleRate"`
	Channels   int            `json:"channels"`
	Duration   float64        `json:"duration"`
	Width      int            `json:"width"`
	Height     int            `json:"height"`
	State      string         `json:"state"`
	Metadata   map[string]any `json:"metadata"`
	Error      string         `json:"error,omitempty"`
	CreatedAt  time.Time      `json:"createdAt"`
	UpdatedAt  time.Time      `json:"updatedAt"`

	owner, blob, profile, key, version, pending string
	offline                                     bool
	trashed                                     *time.Time
}

// AssetChanges replaces the supplied fields. An empty metadata map clears the object.
type AssetChanges struct {
	Name     *string        `json:"name,omitempty"`
	Metadata map[string]any `json:"metadata,omitzero"`
}

func assetFrom(row db.GetAssetsRow) (Asset, error) {
	a := Asset{
		ID: row.ID, owner: row.OwnerID, Name: row.Name, MIME: row.MIME, Kind: MediaKind(row.Kind),
		Size: row.Size, Duration: row.Duration, Width: int(row.Width), Height: int(row.Height),
		SampleRate: int(row.SampleRate), Channels: int(row.Channels), Error: row.Error,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, offline: row.Offline, trashed: row.TrashedAt,
		blob: row.BlobID, profile: row.Profile, key: row.ObjectKey, version: row.Version, pending: row.Pending,
	}
	decoder := json.NewDecoder(bytes.NewReader(row.Metadata))
	decoder.UseNumber()
	if err := decoder.Decode(&a.Metadata); err != nil {
		return Asset{}, err
	}
	a.State = a.state()
	return a, nil
}

func getAsset(ctx context.Context, q *db.Queries, space, assetID string) (Asset, error) {
	rows, err := q.GetAssets(ctx, db.GetAssetsParams{Space: space, IDs: []string{assetID}})
	if err != nil {
		return Asset{}, err
	}
	if len(rows) == 0 {
		return Asset{}, errNotFound
	}
	return assetFrom(rows[0])
}

func (a *Asset) state() string {
	switch {
	case a.trashed != nil:
		return "trashed"
	case a.offline:
		return "offline"
	case !a.Kind.Playable() || a.version != "":
		return "ready"
	case a.Error != "":
		return "failed"
	default:
		return "processing"
	}
}
func (a *Asset) target() Target { return Target{AssetID: a.ID, OwnerID: a.owner} }

// Reference and delivery checks don't need business metadata or a rendition.
func (m *Media) accessTarget(ctx context.Context, q *db.Queries, p Principal, assetID string, action Action) (Target, error) {
	if !protocol.ValidID(assetID) {
		return Target{}, errNotFound
	}
	owner, err := q.GetAssetOwner(ctx, db.GetAssetOwnerParams{Space: p.Space, ID: assetID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Target{}, errNotFound
	}
	if err != nil {
		return Target{}, err
	}
	t := Target{AssetID: assetID, OwnerID: owner}
	if !m.allowed(ctx, p, action, t) {
		return Target{}, errForbidden
	}
	return t, nil
}

// Get returns an asset the current principal may read in this space.
func (m *Media) Get(ctx context.Context, assetID string) (Asset, error) {
	p, err := m.principal(ctx)
	if err != nil {
		return Asset{}, err
	}
	if !protocol.ValidID(assetID) {
		return Asset{}, errNotFound
	}
	a, err := getAsset(ctx, db.New(m.cfg.DB), p.Space, assetID)
	if err != nil {
		return Asset{}, err
	}
	if !m.allowed(ctx, p, ActionRead, a.target()) {
		return Asset{}, errForbidden
	}
	return a, nil
}

// Check strings and exponents before jsonb parsing. PostgreSQL rejects NUL
// and expands scientific notation into decimal digits on read.
func validMetadataJSON(data []byte) bool {
	if len(data) > 32<<10 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	remaining := (32 << 10) - len(data)
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return err == io.EOF
		}
		switch v := tok.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				depth++
				if depth > 64 {
					return false
				}
			} else {
				depth--
			}
		case string:
			if strings.ContainsRune(v, 0) {
				return false
			}
		case json.Number:
			if i := strings.IndexAny(string(v), "eE"); i >= 0 {
				exp, err := strconv.Atoi(string(v)[i+1:])
				if err != nil || exp < -remaining || exp > remaining {
					return false
				}
				remaining -= max(exp, -exp)
			}
		}
	}
}

// Update replaces the supplied name and business metadata on an active asset.
func (m *Media) Update(ctx context.Context, assetID string, c AssetChanges) (Asset, error) {
	if c.Name != nil && !validText(*c.Name, 512) || c.Name == nil && c.Metadata == nil {
		return Asset{}, errInvalid
	}
	params := db.UpdateAssetParams{ID: assetID, Name: c.Name}
	if c.Metadata != nil {
		b, err := json.Marshal(c.Metadata)
		if err != nil || !validMetadataJSON(b) {
			return Asset{}, errInvalid
		}
		params.Metadata = b
	}
	return m.mutate(ctx, assetID, ActionUpdate, func(tx pgx.Tx, _ assetMutation) error {
		err := db.New(tx).UpdateAsset(ctx, params)
		// A JSON number can exceed PostgreSQL's numeric scale even within the byte limit.
		var pg *pgconn.PgError
		if params.Metadata != nil && errors.As(err, &pg) && (pg.Code == "22003" || pg.Code == "22P05" || pg.Code == "22P02") {
			return errInvalid
		}
		return err
	})
}

type assetMutation struct {
	db.LockAssetRow
	principal Principal
	resultID  string
}

// An asset's owner and space are immutable. Authorize without holding a
// connection, then verify the identity and mutable state under the row lock.
func (m *Media) mutate(ctx context.Context, assetID string, action Action, fn func(pgx.Tx, assetMutation) error) (Asset, error) {
	p, err := m.principal(ctx)
	if err != nil {
		return Asset{}, err
	}
	target, err := m.accessTarget(ctx, db.New(m.cfg.DB), p, assetID, action)
	if err != nil {
		return Asset{}, err
	}
	if !m.allowed(ctx, p, ActionRead, target) {
		return Asset{}, errForbidden
	}
	resultID := assetID
	if action == ActionReuse {
		resultID = id()
		if !m.allowed(ctx, p, ActionUpload, Target{}) || !m.allowed(ctx, p, ActionRead, Target{AssetID: resultID, OwnerID: p.ID}) {
			return Asset{}, errForbidden
		}
	}
	var out Asset
	err = m.tx(ctx, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.LockAsset(ctx, db.LockAssetParams{Space: p.Space, ID: assetID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if row.OwnerID != target.OwnerID {
			return errForbidden
		}
		requiresTrash := action == ActionRestore || action == ActionPurge
		if (row.TrashedAt != nil) != requiresTrash {
			return errState
		}
		if err := fn(tx, assetMutation{LockAssetRow: row, principal: p, resultID: resultID}); err != nil || action == ActionPurge {
			return err
		}
		out, err = getAsset(ctx, q, p.Space, resultID)
		return err
	})
	if err != nil {
		return Asset{}, err
	}
	if action == ActionRetry || action == ActionTranscode || action == ActionReuse && out.State == "processing" {
		m.wakeJobs()
	}
	return out, nil
}
