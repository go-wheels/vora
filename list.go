package vora

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
)

// AssetQuery selects assets in the current space. An empty state excludes trash.
type AssetQuery struct {
	Q, State      string
	Kind          MediaKind
	Offset, Limit int
}

// AssetPage contains an offset page and the total count after authorization.
type AssetPage struct {
	Items []Asset `json:"items"`
	Total int     `json:"total"`
}

// CursorPage omits the exact count. An empty NextCursor marks the last page.
type CursorPage struct {
	Items      []Asset `json:"items"`
	NextCursor string  `json:"nextCursor,omitempty"`
}

// List counts every visible match to support numbered pages.
func (m *Media) List(ctx context.Context, f AssetQuery) (AssetPage, error) {
	page, total, err := m.list(ctx, f, nil)
	return AssetPage{Items: page.Items, Total: total}, err
}

// Browse uses a stable position instead of an offset. Pass an empty cursor
// for the first page and reuse the same filters with the returned cursor.
func (m *Media) Browse(ctx context.Context, f AssetQuery, cursor string) (CursorPage, error) {
	page, _, err := m.list(ctx, f, &cursor)
	return page, err
}

// PostgreSQL stores timestamps with microsecond precision. A cursor contains
// only the last visible position. It never grants access to a row or a space.
const cursorTime = "20060102150405.000000"

func (f AssetQuery) targets(space string, after *string) (db.ListAssetTargetsParams, error) {
	cursor := db.ListAssetTargetsParams{
		Space: space, Search: f.Q, Kind: string(f.Kind), State: f.State, BatchSize: 1024,
	}
	if f.Offset < 0 || f.Limit < 1 || f.Limit > 200 || !validField(f.Q, 512) || f.Kind != "" && !f.Kind.Valid() {
		return cursor, errInvalid
	}
	if !slices.Contains([]string{"", "trashed", "offline", "ready", "processing", "failed"}, f.State) {
		return cursor, errInvalid
	}
	if after == nil {
		return cursor, nil
	}
	if f.Offset != 0 {
		return cursor, errInvalid
	}
	cursor.BatchSize = int32(max(64, f.Limit+1))
	if *after != "" {
		stamp, id, _ := strings.Cut(*after, "_")
		at, err := time.Parse(cursorTime, stamp)
		if err != nil || !protocol.ValidID(id) {
			return cursor, errInvalid
		}
		cursor.BeforeAt, cursor.BeforeID = &at, id
	}
	return cursor, nil
}

func (m *Media) list(ctx context.Context, f AssetQuery, after *string) (CursorPage, int, error) {
	out := CursorPage{Items: []Asset{}}
	p, err := m.principal(ctx)
	if err != nil {
		return out, 0, err
	}
	if !m.allowed(ctx, p, ActionList, Target{}) {
		return out, 0, errForbidden
	}
	if f.Limit == 0 {
		f.Limit = 30
	}
	cursor, err := f.targets(p.Space, after)
	if err != nil {
		return out, 0, err
	}
	// Fetch only authorization targets until we know which assets are on
	// the page. Each sqlc batch releases its connection before host checks.
	q := db.New(m.cfg.DB)
	page := make([]string, 0, f.Limit)
	var total int
	var lastVisible db.ListAssetTargetsRow
scan:
	for {
		batch, err := q.ListAssetTargets(ctx, cursor)
		if err != nil {
			return out, 0, err
		}
		for _, row := range batch {
			if err := ctx.Err(); err != nil {
				return out, 0, err
			}
			if !m.allowed(ctx, p, ActionRead, Target{AssetID: row.ID, OwnerID: row.OwnerID}) {
				continue
			}
			if after != nil && len(page) == f.Limit {
				out.NextCursor = lastVisible.CreatedAt.UTC().Format(cursorTime) + "_" + lastVisible.ID
				break scan
			}
			if total >= f.Offset && len(page) < f.Limit {
				page = append(page, row.ID)
				lastVisible = row
			}
			total++
		}
		if len(batch) < int(cursor.BatchSize) {
			break
		}
		last := batch[len(batch)-1]
		cursor.BeforeAt, cursor.BeforeID = &last.CreatedAt, last.ID
		cursor.BatchSize = min(1024, 2*cursor.BatchSize)
	}
	if len(page) == 0 {
		return out, total, nil
	}
	rows, err := q.GetAssets(ctx, db.GetAssetsParams{Space: p.Space, IDs: page})
	if err != nil {
		return out, 0, err
	}
	for _, row := range rows {
		a, err := assetFrom(row)
		if err != nil {
			return out, 0, err
		}
		if (a.trashed != nil) == (f.State == "trashed") && (f.State == "" || a.State == f.State) {
			out.Items = append(out.Items, a)
		}
	}
	return out, total, nil
}
