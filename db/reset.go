package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Reset empties everything the index holds: chunks, sources, their jobs
// and projects. API keys stay (they are not index data), and so does
// schema_migrations, so the next start doesn't re-run the migrations. Used by the eval, which owns its database; never called
// by the app.
func Reset(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `TRUNCATE documents, sources, projects CASCADE`)
	return err
}
