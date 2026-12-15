// Package keys owns the api_keys table: API keys, each with a scope (read,
// write or admin). Only a key's SHA-256 is stored; the key itself is shown
// once, when it is created.
package keys

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrUnauthorized is a key that is malformed, unknown or revoked. The
	// three are not told apart, so a client learns nothing from trying.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrNotFound means no key has the ID.
	ErrNotFound = errors.New("key not found")
	// ErrInvalid wraps every input error, so callers can answer 400.
	ErrInvalid = errors.New("invalid key request")
)

// Scope is what a key may do. Each scope allows everything the ones below
// it do: read (search, status) < write (upload, push) < admin (keys and
// projects).
type Scope string

const (
	Read  Scope = "read"
	Write Scope = "write"
	Admin Scope = "admin"
)

// rank orders the scopes; 0 is no scope.
func (s Scope) rank() int {
	switch s {
	case Read:
		return 1
	case Write:
		return 2
	case Admin:
		return 3
	}
	return 0
}

// ParseScope accepts exactly read, write or admin.
func ParseScope(s string) (Scope, error) {
	if Scope(s).rank() == 0 {
		return "", fmt.Errorf("%w: scope must be read, write or admin", ErrInvalid)
	}
	return Scope(s), nil
}

// Allows reports whether a key with scope s may use a route that needs
// need. The empty scope allows nothing, and a route can't need it.
func (s Scope) Allows(need Scope) bool {
	return need.rank() > 0 && s.rank() >= need.rank()
}

// Key describes a stored key. It has no hash field, so no caller can leak
// one.
type Key struct {
	ID         int64
	Name       string
	Prefix     string // the key's first 12 characters, to tell keys apart
	Scope      Scope
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

const (
	keyPrefix = "gdr_"
	// keyBytes of randomness: 256 bits can't be guessed, so a fast hash
	// is enough to store them (a password would need a slow one).
	keyBytes   = 32
	shownChars = 12
	maxName    = 64
	// lastUsedEvery limits last_used_at writes, so a busy key doesn't
	// write a row on every request.
	lastUsedEvery = time.Minute
)

var keyLen = len(keyPrefix) + base64.RawURLEncoding.EncodedLen(keyBytes)

type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time // the clock for the last-used check; tests move it

	mu        sync.Mutex
	lastWrite map[int64]time.Time // key ID → when this process last wrote last_used_at
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, now: time.Now, lastWrite: map[int64]time.Time{}}
}

// Create stores a new key and returns it. The raw key is in no table and
// no log: the caller shows it once.
func (s *Store) Create(ctx context.Context, name string, scope Scope) (string, Key, error) {
	if err := validName(name); err != nil {
		return "", Key{}, err
	}
	if _, err := ParseScope(string(scope)); err != nil {
		return "", Key{}, err
	}
	b := make([]byte, keyBytes)
	if _, err := rand.Read(b); err != nil {
		return "", Key{}, err
	}
	raw := keyPrefix + base64.RawURLEncoding.EncodeToString(b)
	k := Key{Name: name, Prefix: raw[:shownChars], Scope: scope}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_keys (name, prefix, sha256, scope) VALUES ($1, $2, $3, $4)
		RETURNING id, created_at`,
		name, k.Prefix, hash(raw), string(scope)).Scan(&k.ID, &k.CreatedAt)
	if err != nil {
		return "", Key{}, fmt.Errorf("create key: %w", err)
	}
	return raw, k, nil
}

// Authenticate returns the key raw is, if it exists and is not revoked;
// otherwise ErrUnauthorized. A malformed key costs no query. Any other
// error is the database's.
func (s *Store) Authenticate(ctx context.Context, raw string) (Key, error) {
	if !wellFormed(raw) {
		return Key{}, ErrUnauthorized
	}
	k, err := scanKey(s.pool.QueryRow(ctx,
		`SELECT `+keyColumns+` FROM api_keys WHERE sha256 = $1 AND revoked_at IS NULL`, hash(raw)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Key{}, ErrUnauthorized
	}
	if err != nil {
		return Key{}, fmt.Errorf("authenticate key: %w", err)
	}
	if err := s.markUsed(ctx, k.ID); err != nil {
		return Key{}, err
	}
	return k, nil
}

// markUsed writes last_used_at at most once a minute per key: the map
// skips the write in this process, and the SQL condition does the same
// across replicas.
func (s *Store) markUsed(ctx context.Context, id int64) error {
	now := s.now()
	s.mu.Lock()
	if last, ok := s.lastWrite[id]; ok && now.Sub(last) < lastUsedEvery {
		s.mu.Unlock()
		return nil
	}
	s.lastWrite[id] = now
	s.mu.Unlock()

	_, err := s.pool.Exec(ctx, `
		UPDATE api_keys SET last_used_at = now()
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, id)
	if err != nil {
		// Forget the mark, so the next request writes again.
		s.mu.Lock()
		delete(s.lastWrite, id)
		s.mu.Unlock()
		return fmt.Errorf("record key use: %w", err)
	}
	return nil
}

// List returns every key, revoked ones too, newest first.
func (s *Store) List(ctx context.Context) ([]Key, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+keyColumns+` FROM api_keys ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list keys: %w", err)
	}
	ks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Key, error) { return scanKey(row) })
	if err != nil {
		return nil, fmt.Errorf("list keys: %w", err)
	}
	return ks, nil
}

// Revoke stops a key from authenticating. Revoking a revoked key is not an
// error and keeps its first revocation time.
func (s *Store) Revoke(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `UPDATE api_keys SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("revoke key %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %d", ErrNotFound, id)
	}
	return nil
}

const keyColumns = `id, name, prefix, scope, created_at, last_used_at, revoked_at`

func scanKey(row pgx.Row) (Key, error) {
	var k Key
	var scope string
	err := row.Scan(&k.ID, &k.Name, &k.Prefix, &scope, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt)
	k.Scope = Scope(scope)
	return k, err
}

func hash(raw string) []byte {
	sum := sha256.Sum256([]byte(raw))
	return sum[:]
}

// wellFormed checks the prefix, the length and the base64url alphabet.
func wellFormed(raw string) bool {
	if len(raw) != keyLen || !strings.HasPrefix(raw, keyPrefix) {
		return false
	}
	for _, c := range []byte(raw[len(keyPrefix):]) {
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// validName keeps names printable: they appear in lists and log lines.
func validName(name string) error {
	if name == "" || len(name) > maxName || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("%w: key name must be 1 to 64 bytes of UTF-8 without control characters", ErrInvalid)
	}
	return nil
}
