// Package db opens the application's Postgres database: it applies the
// versioned schema migrations, then builds the one connection pool every
// store shares.
package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

// Open migrates the database at dsn and returns a pool whose connections
// all know the vector type.
func Open(ctx context.Context, dsn string, embeddingDim int) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse DSN: %w", err)
	}

	// Migrations run first, on a connection of their own: the pool's
	// AfterConnect registers the vector type, which a fresh database only
	// has after migration 1 creates the extension.
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig.Copy())
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	err = Migrate(ctx, conn, Params{EmbeddingDim: embeddingDim})
	conn.Close(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return pgxvec.RegisterTypes(ctx, conn)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect: %w", err)
	}
	return pool, nil
}
