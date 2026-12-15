// Package projects owns the projects and project_sources tables. A
// project is a named set of sources (a team's dependencies, or the
// standard library), and search can be limited to one project.
package projects

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound means no project has the name.
	ErrNotFound = errors.New("project not found")
	// ErrExists means Create found the name taken.
	ErrExists = errors.New("project already exists")
	// ErrInvalid wraps every input error, so callers can answer 400.
	ErrInvalid = errors.New("invalid project request")
)

// Names go into URLs (/mcp/{project}) and log lines, so they are kept to
// characters that need no escaping.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidName reports whether name can be a project name: 1 to 64 letters,
// digits, '.', '_' or '-', starting with a letter or digit.
func ValidName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%w: project name must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit", ErrInvalid)
	}
	return nil
}

// UnknownSourcesError is SetSources naming sources the server doesn't
// have. Names lists all of them, sorted.
type UnknownSourcesError struct {
	Names []string
}

func (e *UnknownSourcesError) Error() string {
	const show = 20
	if len(e.Names) <= show {
		return "unknown sources: " + strings.Join(e.Names, ", ")
	}
	return fmt.Sprintf("unknown sources: %s and %d more", strings.Join(e.Names[:show], ", "), len(e.Names)-show)
}

func (e *UnknownSourcesError) Unwrap() error { return ErrInvalid }

// Counts describes a project's set. NotIndexed counts the sources not
// searchable yet: queued, or failed.
type Counts struct {
	Sources, NotIndexed int
}

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Create adds an empty project.
func (s *Store) Create(ctx context.Context, name string) error {
	if err := ValidName(name); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO projects (name) VALUES ($1)`, name)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		return fmt.Errorf("%w: %s", ErrExists, name)
	}
	if err != nil {
		return fmt.Errorf("create project %s: %w", name, err)
	}
	return nil
}

// SetSources makes sources the project's whole set, in one transaction.
// If any name has no sources row, nothing changes and the error is an
// *UnknownSourcesError: a push that failed halfway must not leave the
// project pointing at docs the server doesn't have.
func (s *Store) SetSources(ctx context.Context, project string, sources []string) (Counts, error) {
	names := slices.Clone(sources)
	slices.Sort(names)
	names = slices.Compact(names)

	var c Counts
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Locking the project row makes concurrent SetSources on one
		// project take turns, so the last one wins whole.
		var projectID int64
		err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE name = $1 FOR UPDATE`, project).Scan(&projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrNotFound, project)
		}
		if err != nil {
			return err
		}

		rows, err := tx.Query(ctx, `SELECT name, id FROM sources WHERE name = ANY($1)`, names)
		if err != nil {
			return err
		}
		ids := map[string]int64{}
		var name string
		var id int64
		if _, err := pgx.ForEachRow(rows, []any{&name, &id}, func() error {
			ids[name] = id
			return nil
		}); err != nil {
			return err
		}
		var unknown []string
		sourceIDs := make([]int64, 0, len(names))
		for _, n := range names {
			id, ok := ids[n]
			if !ok {
				unknown = append(unknown, n)
				continue
			}
			sourceIDs = append(sourceIDs, id)
		}
		if len(unknown) > 0 {
			return &UnknownSourcesError{Names: unknown}
		}

		if _, err := tx.Exec(ctx, `DELETE FROM project_sources WHERE project_id = $1`, projectID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO project_sources (project_id, source_id)
			SELECT $1, unnest($2::bigint[])`, projectID, sourceIDs); err != nil {
			return err
		}
		c, err = counts(ctx, tx, project)
		return err
	})
	if err != nil {
		return Counts{}, fmt.Errorf("set sources of %s: %w", project, err)
	}
	return c, nil
}

// Counts returns the size of the project's set and how much of it is
// not indexed yet.
func (s *Store) Counts(ctx context.Context, project string) (Counts, error) {
	c, err := counts(ctx, s.pool, project)
	if err != nil {
		return Counts{}, fmt.Errorf("count sources of %s: %w", project, err)
	}
	return c, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func counts(ctx context.Context, q querier, project string) (Counts, error) {
	var c Counts
	err := q.QueryRow(ctx, `
		SELECT count(s.id), count(s.id) FILTER (WHERE s.status <> 'indexed')
		FROM projects p
		LEFT JOIN project_sources ps ON ps.project_id = p.id
		LEFT JOIN sources s ON s.id = ps.source_id
		WHERE p.name = $1
		GROUP BY p.id`, project).Scan(&c.Sources, &c.NotIndexed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Counts{}, fmt.Errorf("%w: %s", ErrNotFound, project)
	}
	return c, err
}

// Names returns every project name, sorted.
func (s *Store) Names(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT name FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
