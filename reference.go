package vora

import (
	"context"
	"errors"

	"github.com/go-wheels/vora/internal/db"
	"github.com/jackc/pgx/v5"
)

// Reference identifies the business object and slot that use an asset.
type Reference struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Slot string `json:"slot"`
}

// Bindings applies reference changes within the host transaction.
type Bindings struct {
	m  *Media
	tx pgx.Tx
}

// WithTx uses the host's transaction for reference changes. The caller commits or rolls it back.
func (m *Media) WithTx(tx pgx.Tx) *Bindings { return &Bindings{m: m, tx: tx} }

// Bind adds the reference within the host transaction.
func (b *Bindings) Bind(ctx context.Context, assetID string, r Reference) error {
	if b.tx == nil {
		return errInvalid
	}
	return b.m.changeReference(ctx, b.tx, assetID, r, ActionBind)
}

// Unbind removes the reference within the host transaction.
func (b *Bindings) Unbind(ctx context.Context, assetID string, r Reference) error {
	if b.tx == nil {
		return errInvalid
	}
	return b.m.changeReference(ctx, b.tx, assetID, r, ActionUnbind)
}

// Bind records an idempotent reference to an asset outside the trash.
func (m *Media) Bind(ctx context.Context, assetID string, r Reference) error {
	return m.changeReference(ctx, nil, assetID, r, ActionBind)
}

// Unbind removes the specified reference if it exists.
func (m *Media) Unbind(ctx context.Context, assetID string, r Reference) error {
	return m.changeReference(ctx, nil, assetID, r, ActionUnbind)
}

func (m *Media) changeReference(ctx context.Context, tx pgx.Tx, assetID string, r Reference, action Action) error {
	if !validText(r.Type, 128) || !validText(r.ID, 256) || !validField(r.Slot, 128) {
		return errInvalid
	}
	p, err := m.principal(ctx)
	if err != nil {
		return err
	}
	q := db.New(m.cfg.DB)
	if tx != nil {
		q = db.New(tx)
	}
	target, err := m.accessTarget(ctx, q, p, assetID, ActionRead)
	if err != nil {
		return err
	}
	params := db.BindReferenceParams{AssetID: assetID, RefType: r.Type, RefID: r.ID, Slot: r.Slot}
	target.Reference = &r
	if !m.allowed(ctx, p, action, target) {
		return errForbidden
	}
	apply := func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.LockReferenceTarget(ctx, db.LockReferenceTargetParams{Space: p.Space, ID: assetID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if row.OwnerID != target.OwnerID {
			return errForbidden
		}
		if action == ActionUnbind {
			return q.UnbindReference(ctx, db.UnbindReferenceParams(params))
		}
		if row.Trashed {
			return errState
		}
		return q.BindReference(ctx, params)
	}
	if tx != nil {
		return apply(tx)
	}
	return m.tx(ctx, apply)
}

// References returns only bindings the host allows this principal to see.
func (m *Media) References(ctx context.Context, assetID string) ([]Reference, error) {
	p, err := m.principal(ctx)
	if err != nil {
		return nil, err
	}
	q := db.New(m.cfg.DB)
	target, err := m.accessTarget(ctx, q, p, assetID, ActionRead)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListReferences(ctx, target.AssetID)
	if err != nil {
		return nil, err
	}
	refs := make([]Reference, 0, len(rows))
	for _, row := range rows {
		r := Reference{Type: row.RefType, ID: row.RefID, Slot: row.Slot}
		target.Reference = &r
		if m.allowed(ctx, p, ActionRefs, target) {
			refs = append(refs, r)
		}
	}
	return refs, nil
}
