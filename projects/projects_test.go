package projects

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newStore returns a store on a fresh, migrated database, and its pool.
func newStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool, err := db.Open(context.Background(), dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(pool), pool
}

// addSource inserts a sources row with the given status, as the queue would.
func addSource(t *testing.T, pool *pgxpool.Pool, name, status string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO sources (name, status) VALUES ($1, $2)`, name, status); err != nil {
		t.Fatal(err)
	}
}

// sourcesOf is the project's set, sorted.
func sourcesOf(t *testing.T, pool *pgxpool.Pool, project string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT s.name FROM project_sources ps
		JOIN projects p ON p.id = ps.project_id
		JOIN sources s ON s.id = ps.source_id
		WHERE p.name = $1 ORDER BY s.name`, project)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestCreateProject(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if err := s.Create(ctx, "team-api"); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, "team-api"); !errors.Is(err, ErrExists) {
		t.Errorf("second Create = %v, want ErrExists", err)
	}
	for _, name := range []string{"", "a/b", "../x", "-x", strings.Repeat("a", 65)} {
		if err := s.Create(ctx, name); !errors.Is(err, ErrInvalid) {
			t.Errorf("Create(%q) = %v, want ErrInvalid", name, err)
		}
	}
}

// Names go into URLs and log lines: letters, digits, '.', '_' and '-',
// starting with a letter or digit, at most 64 characters.
func TestValidName(t *testing.T) {
	for _, name := range []string{"std", "team-api", "a.b_c", "0x", strings.Repeat("a", 64)} {
		if err := ValidName(name); err != nil {
			t.Errorf("ValidName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"", "a/b", "../x", "-x", ".x", "a b", "é", strings.Repeat("a", 65)} {
		if err := ValidName(name); !errors.Is(err, ErrInvalid) {
			t.Errorf("ValidName(%q) = %v, want ErrInvalid", name, err)
		}
	}
}

// The new set replaces the old one completely; duplicates count once.
func TestSetSourcesReplacesTheSet(t *testing.T) {
	s, pool := newStore(t)
	ctx := context.Background()
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		addSource(t, pool, n, "indexed")
	}
	if err := s.Create(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetSources(ctx, "p", []string{"a.txt", "b.txt"}); err != nil {
		t.Fatal(err)
	}
	c, err := s.SetSources(ctx, "p", []string{"b.txt", "c.txt", "c.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sourcesOf(t, pool, "p"), []string{"b.txt", "c.txt"}; !slices.Equal(got, want) {
		t.Errorf("set = %v, want %v", got, want)
	}
	if c != (Counts{Sources: 2}) {
		t.Errorf("counts = %+v, want {Sources:2 NotIndexed:0}", c)
	}
}

// A push that names a source the server doesn't have must not leave the
// project half-switched: the old set stays, and the error names the
// missing sources so the client can say which upload went wrong.
func TestSetSourcesWithUnknownNameChangesNothing(t *testing.T) {
	s, pool := newStore(t)
	ctx := context.Background()
	addSource(t, pool, "a.txt", "indexed")
	addSource(t, pool, "b.txt", "indexed")
	if err := s.Create(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetSources(ctx, "p", []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}

	_, err := s.SetSources(ctx, "p", []string{"b.txt", "x.txt", "y.txt"})
	var unknown *UnknownSourcesError
	if !errors.As(err, &unknown) {
		t.Fatalf("err = %v, want *UnknownSourcesError", err)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want it to wrap ErrInvalid", err)
	}
	if want := []string{"x.txt", "y.txt"}; !slices.Equal(unknown.Names, want) {
		t.Errorf("unknown names = %v, want %v", unknown.Names, want)
	}
	if got, want := sourcesOf(t, pool, "p"), []string{"a.txt"}; !slices.Equal(got, want) {
		t.Errorf("set = %v after a failed SetSources, want the old %v", got, want)
	}
}

func TestSetSourcesUnknownProjectIsNotFound(t *testing.T) {
	s, pool := newStore(t)
	addSource(t, pool, "a.txt", "indexed")
	if _, err := s.SetSources(context.Background(), "nope", []string{"a.txt"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// A queued or failed source is in the project but not searchable yet;
// the search API reports how many there are.
func TestCountsReportsNotIndexed(t *testing.T) {
	s, pool := newStore(t)
	ctx := context.Background()
	addSource(t, pool, "a.txt", "indexed")
	addSource(t, pool, "b.txt", "queued")
	addSource(t, pool, "c.txt", "failed")
	if err := s.Create(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetSources(ctx, "p", []string{"a.txt", "b.txt", "c.txt"}); err != nil {
		t.Fatal(err)
	}
	c, err := s.Counts(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Counts{Sources: 3, NotIndexed: 2}); c != want {
		t.Errorf("Counts = %+v, want %+v", c, want)
	}
	if _, err := s.Counts(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Counts(nope) = %v, want ErrNotFound", err)
	}
}

func TestNamesAreSorted(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	for _, n := range []string{"std", "app", "lib"} {
		if err := s.Create(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Names(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app", "lib", "std"}; !slices.Equal(got, want) {
		t.Errorf("Names = %v, want %v", got, want)
	}
}
