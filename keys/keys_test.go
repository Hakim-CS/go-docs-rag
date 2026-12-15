package keys

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestScopeAllows(t *testing.T) {
	want := map[Scope]map[Scope]bool{
		Read:  {Read: true, Write: false, Admin: false},
		Write: {Read: true, Write: true, Admin: false},
		Admin: {Read: true, Write: true, Admin: true},
	}
	for have, row := range want {
		for need, ok := range row {
			if got := have.Allows(need); got != ok {
				t.Errorf("%s.Allows(%s) = %v, want %v", have, need, got, ok)
			}
		}
	}
	// The zero Scope is no key: it allows nothing, and nothing needs it.
	if Scope("").Allows(Read) || Admin.Allows("") {
		t.Error("the empty scope allows or is allowed")
	}
}

func TestParseScopeRejectsUnknown(t *testing.T) {
	for _, s := range []string{"read", "write", "admin"} {
		if got, err := ParseScope(s); err != nil || string(got) != s {
			t.Errorf("ParseScope(%q) = %q, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "owner", "Admin", " read"} {
		if _, err := ParseScope(s); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseScope(%q) err = %v, want ErrInvalid", s, err)
		}
	}
}

// openStore gives a store on a fresh, migrated database.
func openStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool, err := db.Open(context.Background(), dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(pool), pool
}

// closedStore gives a store whose pool is closed: any query fails, so a
// test that passes with it proves no query ran.
func closedStore(t *testing.T) *Store {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	return New(pool)
}

func TestCreatedKeyAuthenticates(t *testing.T) {
	ctx := context.Background()
	s, pool := openStore(t)

	raw, k, err := s.Create(ctx, "ci", Write)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(raw, "gdr_") || len(raw) != 47 {
		t.Fatalf("key %q: want gdr_ and 47 characters", raw)
	}
	if k.Prefix != raw[:12] || k.Name != "ci" || k.Scope != Write {
		t.Errorf("Create returned %+v", k)
	}
	got, err := s.Authenticate(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != k.ID || got.Scope != Write {
		t.Errorf("Authenticate = %+v, want ID %d scope write", got, k.ID)
	}

	// The table holds the key's hash and nothing that is the key.
	var stored []byte
	var inRow bool
	if err := pool.QueryRow(ctx, `SELECT sha256, position($2 IN t::text) > 0 FROM api_keys t WHERE id = $1`, k.ID, raw).Scan(&stored, &inRow); err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256([]byte(raw)); !bytes.Equal(stored, sum[:]) {
		t.Errorf("sha256 column = %x, want SHA-256 of the key", stored)
	}
	if inRow {
		t.Error("a column of the row contains the raw key")
	}
}

func TestAuthenticateRejectsUnknownAndRevoked(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)

	unknown := "gdr_" + strings.Repeat("A", 43)
	if _, err := s.Authenticate(ctx, unknown); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("unknown key: err = %v, want ErrUnauthorized", err)
	}
	raw, k, err := s.Create(ctx, "old", Read)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, raw); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("revoked key: err = %v, want ErrUnauthorized", err)
	}
}

// A malformed key is refused before any query, so junk in the header costs
// nothing. A well-formed key with the database down is a database error,
// not a 401: the client must not be told its key is wrong.
func TestMalformedKeyNeedsNoDatabase(t *testing.T) {
	ctx := context.Background()
	s := closedStore(t)
	for _, raw := range []string{"gdr_short", "gdr_" + strings.Repeat("!", 43), "Bearer x", ""} {
		if _, err := s.Authenticate(ctx, raw); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("Authenticate(%q) err = %v, want ErrUnauthorized", raw, err)
		}
	}
	_, err := s.Authenticate(ctx, "gdr_"+strings.Repeat("A", 43))
	if err == nil || errors.Is(err, ErrUnauthorized) {
		t.Errorf("well-formed key, database down: err = %v, want a database error", err)
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	s := closedStore(t)
	cases := []struct {
		name  string
		scope Scope
	}{
		{"", Read},
		{strings.Repeat("n", 65), Read},
		{"bad\xffutf8", Read},
		{"tab\there", Read},
		{"ok", "owner"},
	}
	for _, c := range cases {
		if _, _, err := s.Create(ctx, c.name, c.scope); !errors.Is(err, ErrInvalid) {
			t.Errorf("Create(%q, %q) err = %v, want ErrInvalid", c.name, c.scope, err)
		}
	}
}

func TestLastUsedIsWrittenAtMostOncePerMinute(t *testing.T) {
	ctx := context.Background()
	s, pool := openStore(t)
	clock := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }

	raw, k, err := s.Create(ctx, "ci", Read)
	if err != nil {
		t.Fatal(err)
	}
	lastUsed := func() *time.Time {
		var at *time.Time
		if err := pool.QueryRow(ctx, `SELECT last_used_at FROM api_keys WHERE id = $1`, k.ID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	auth := func() {
		if _, err := s.Authenticate(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}

	auth()
	if lastUsed() == nil {
		t.Fatal("first use did not set last_used_at")
	}
	// Moved back by SQL, so only the store's own minute check can stop the
	// next write.
	if _, err := pool.Exec(ctx, `UPDATE api_keys SET last_used_at = now() - interval '2 minutes' WHERE id = $1`, k.ID); err != nil {
		t.Fatal(err)
	}
	old := *lastUsed()

	auth()
	if got := *lastUsed(); !got.Equal(old) {
		t.Errorf("second use in the same minute wrote last_used_at (%v, was %v)", got, old)
	}

	clock = clock.Add(61 * time.Second)
	auth()
	if got := *lastUsed(); !got.After(old) {
		t.Errorf("use a minute later left last_used_at at %v", got)
	}
}

func TestRevokeUnknownKeyIsNotFound(t *testing.T) {
	s, _ := openStore(t)
	if err := s.Revoke(context.Background(), 999999); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// Revoking twice is not an error, and the first revocation time stays.
func TestRevokeTwiceKeepsTheFirstTime(t *testing.T) {
	ctx := context.Background()
	s, pool := openStore(t)
	_, k, err := s.Create(ctx, "ci", Read)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE api_keys SET revoked_at = revoked_at - interval '1 hour' WHERE id = $1`, k.ID); err != nil {
		t.Fatal(err)
	}
	var first time.Time
	if err := pool.QueryRow(ctx, `SELECT revoked_at FROM api_keys WHERE id = $1`, k.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, k.ID); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	var second time.Time
	if err := pool.QueryRow(ctx, `SELECT revoked_at FROM api_keys WHERE id = $1`, k.ID).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if !second.Equal(first) {
		t.Errorf("revoked_at moved from %v to %v", first, second)
	}
}

func TestListShowsKeysNewestFirst(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	ids := map[string]int64{}
	for _, name := range []string{"a", "b", "c"} {
		_, k, err := s.Create(ctx, name, Read)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = k.ID
	}
	if err := s.Revoke(ctx, ids["b"]); err != nil {
		t.Fatal(err)
	}

	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, k := range list {
		names = append(names, k.Name)
		if revoked := k.RevokedAt != nil; revoked != (k.Name == "b") {
			t.Errorf("key %s: RevokedAt = %v", k.Name, k.RevokedAt)
		}
	}
	if got := strings.Join(names, ","); got != "c,b,a" {
		t.Errorf("List = %s, want c,b,a", got)
	}
}
