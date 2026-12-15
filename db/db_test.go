package db

import (
	"context"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

// Every pooled connection gets the vector type, not just the first one:
// AfterConnect runs per connection.
func TestOpenRegistersVectorTypeOnEveryConnection(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Hold several connections at once so the pool has to open new ones.
	var conns []*pgxpool.Conn
	defer func() {
		for _, c := range conns {
			c.Release()
		}
	}()
	for range 3 {
		c, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)

		var v pgvector.Vector
		if err := c.QueryRow(ctx, `SELECT '[1,2,3]'::vector`).Scan(&v); err != nil {
			t.Errorf("vector type not registered: %v", err)
		}
	}
}
