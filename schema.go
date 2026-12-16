package vora

import (
	"context"
	_ "embed"
	"errors"

	"github.com/go-wheels/vora/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:generate sqlc generate

//go:embed schema.sql
var schema string

// InitSchema creates the current tables and indexes in one transaction.
// It needs no cloud credentials and never rewrites existing rows.
func InitSchema(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("vora: DB required")
	}
	return inTx(ctx, pool, func(tx pgx.Tx) error {
		if err := db.New(tx).LockSchema(ctx); err != nil {
			return err
		}
		// Execute the same DDL used by sqlc and standalone installations.
		if _, err := tx.Exec(ctx, schema); err != nil {
			return err
		}
		return db.New(tx).CheckSchema(ctx)
	})
}

// CheckSchema verifies read access to the six tables and selected required
// columns. It executes no DDL and can be used by the runtime database role.
func CheckSchema(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("vora: DB required")
	}
	return db.New(pool).CheckSchema(ctx)
}
