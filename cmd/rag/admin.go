package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/Hakim-CS/go-docs-rag/config"
	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/keys"
)

const adminUsage = `usage: rag admin create-key -name NAME -scope read|write|admin

Creates an API key and prints it on stdout, once. Talks to the database
directly (DATABASE_URL, and EMBEDDING_DIM if it is not 768), so it works
before any key exists.`

// runAdmin runs "rag admin <command>" and returns the exit code: 0 done,
// 1 failed, 2 usage error. Usage errors are found before connecting.
func runAdmin(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "create-key" {
		fmt.Fprintln(stderr, adminUsage)
		return 2
	}
	fs := flag.NewFlagSet("create-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, adminUsage) }
	name := fs.String("name", "", "who or what uses the key, for example ci or alice")
	scopeFlag := fs.String("scope", "", "read, write or admin")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	scope, scopeErr := keys.ParseScope(*scopeFlag)
	var problem string
	switch {
	case *name == "":
		problem = "-name is required"
	case scopeErr != nil:
		problem = "-scope must be read, write or admin"
	case fs.NArg() > 0:
		problem = "unexpected argument " + fs.Arg(0)
	}
	if problem != "" {
		fmt.Fprintf(stderr, "%s\n%s\n", problem, adminUsage)
		return 2
	}

	cfg := config.Load()
	if cfg.DatabaseURL == "" {
		fmt.Fprintln(stderr, "rag admin needs DATABASE_URL: keys are stored in the database")
		return 2
	}
	if cfg.EmbeddingDim <= 0 {
		fmt.Fprintln(stderr, "EMBEDDING_DIM must be greater than zero")
		return 2
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL, cfg.EmbeddingDim)
	if err != nil {
		fmt.Fprintf(stderr, "open database: %v\n", err)
		return 1
	}
	defer pool.Close()

	raw, k, err := keys.New(pool).Create(ctx, *name, scope)
	if err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, keys.ErrInvalid) {
			return 2
		}
		return 1
	}
	// Only the key goes to stdout, so KEY=$(rag admin create-key ...) works.
	fmt.Fprintln(stdout, raw)
	fmt.Fprintf(stderr, "created key %d (%s, %s): store it now, it is not shown again\n", k.ID, k.Prefix, k.Scope)
	return 0
}
