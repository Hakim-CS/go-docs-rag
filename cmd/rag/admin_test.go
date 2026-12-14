package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/keys"
)

// stdout carries only the key, so KEY=$(rag admin create-key ...) works;
// the note for the person goes to stderr and doesn't repeat the key.
func TestAdminCreateKeyPrintsOnlyTheKey(t *testing.T) {
	ctx := context.Background()
	dsn := dbtest.Fresh(t)
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("EMBEDDING_DIM", "3")

	var stdout, stderr bytes.Buffer
	if code := runAdmin(ctx, []string{"create-key", "-name", "ci", "-scope", "write"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("stdout = %q, want one line", stdout.String())
	}
	raw := lines[0]

	pool, err := db.Open(ctx, dsn, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	k, err := keys.New(pool).Authenticate(ctx, raw)
	if err != nil {
		t.Fatalf("printed key doesn't authenticate: %v", err)
	}
	if k.Scope != keys.Write || k.Name != "ci" {
		t.Errorf("key = %+v, want name ci, scope write", k)
	}
	if !strings.Contains(stderr.String(), raw[:12]) || strings.Contains(stderr.String(), raw) {
		t.Errorf("stderr = %q, want the prefix %q and not the key", stderr.String(), raw[:12])
	}
}

// Usage errors exit 2 before connecting: DATABASE_URL points nowhere, so a
// connection attempt would exit 1 instead.
func TestAdminRejectsUnknownScope(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://nobody@127.0.0.1:1/none")
	for _, args := range [][]string{
		{"create-key", "-name", "ci", "-scope", "owner"},
		{"create-key", "-name", "ci"},
		{"create-key", "-scope", "read"},
		{"create-key", "-name", "ci", "-scope", "read", "extra"},
		{"delete-key"},
		{},
	} {
		var stdout, stderr bytes.Buffer
		code := runAdmin(context.Background(), args, &stdout, &stderr)
		if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage") {
			t.Errorf("%q: exit %d, stdout %q, stderr %q; want exit 2, usage on stderr", args, code, stdout.String(), stderr.String())
		}
	}
}

func TestAdminNeedsDatabaseURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	var stdout, stderr bytes.Buffer
	code := runAdmin(context.Background(), []string{"create-key", "-name", "ci", "-scope", "read"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "DATABASE_URL") {
		t.Errorf("exit %d, stderr %q; want exit 2 naming DATABASE_URL", code, stderr.String())
	}
}

// A subcommand is a one-off job, not a server role.
func TestAdminSubcommandRejectsModeFlags(t *testing.T) {
	for _, f := range []struct{ serve, worker bool }{{true, false}, {false, true}} {
		if _, err := subcommand([]string{"admin", "create-key"}, f.serve, f.worker); err == nil {
			t.Errorf("serve=%v worker=%v: admin accepted", f.serve, f.worker)
		}
	}
	if got, err := subcommand([]string{"admin", "create-key"}, false, false); err != nil || got != "admin" {
		t.Errorf("admin: %q, %v", got, err)
	}
	if got, err := subcommand(nil, true, false); err != nil || got != "" {
		t.Errorf("no arguments: %q, %v; want the normal start", got, err)
	}
}

// A mistyped subcommand must not start the chat or the server.
func TestUnknownSubcommandIsAUsageError(t *testing.T) {
	if _, err := subcommand([]string{"amdin", "create-key"}, false, false); err == nil {
		t.Error("unknown subcommand accepted")
	}
}
