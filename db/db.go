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

// efSearch is hnsw.ef_search on every connection. pgvector's default of 40
// returned a different top-5 than exact search for 7-10% of the eval
// questions whenever the index was used, and which questions changed with
// how the graph was built. 400 matched exact search on every index state
// tried; 800 keeps a margin. See README.
const efSearch = 800

// iterativeScan is hnsw.iterative_scan on every connection. An HNSW scan
// applies a WHERE clause (the project filter) after it has found its
// ef_search candidates, so a project with few chunks among them could get
// fewer than k rows. An iterative scan keeps scanning until k rows pass the
// filter (or hnsw.max_scan_tuples is reached); strict_order keeps them in
// exact distance order. pgvector 0.8 has it off by default.
const iterativeScan = "strict_order"

// Open migrates the database at dsn and returns a pool whose connections
// all know the vector type and search the HNSW index with efSearch and
// iterativeScan.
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
		if err := pgxvec.RegisterTypes(ctx, conn); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, fmt.Sprintf("SET hnsw.ef_search = %d; SET hnsw.iterative_scan = %s", efSearch, iterativeScan))
		return err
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
