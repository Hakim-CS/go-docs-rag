// Command rag runs the Go docs assistant: terminal chat, web chat,
// and a watcher that ingests files dropped into INGEST_DIR. With -serve
// (or RAG_MODE=serve) it runs only the web chat and the watcher, until
// SIGINT or SIGTERM. With -worker (or RAG_MODE=worker) it runs only index
// workers and metrics: a replica that scales indexing apart from the API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/Hakim-CS/go-docs-rag/app"
	"github.com/Hakim-CS/go-docs-rag/config"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	serve := flag.Bool("serve", false, "run the web server and watcher without the terminal chat")
	worker := flag.Bool("worker", false, "run only index workers (and metrics): no web server, watcher or seed")
	flag.Parse()

	// Ctrl-C / SIGTERM cancels every in-flight model request, the
	// watcher and the web server via this one context.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := config.Load()
	if err := applyModeFlags(&cfg, *serve, *worker); err != nil {
		fmt.Fprintln(os.Stderr, err)
		flag.Usage()
		os.Exit(2)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid configuration: %v\n", err)
		os.Exit(2)
	}
	if err := app.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// applyModeFlags lets -serve or -worker override RAG_MODE.
func applyModeFlags(cfg *config.Config, serve, worker bool) error {
	switch {
	case serve && worker:
		return errors.New("use -serve or -worker, not both")
	case serve:
		cfg.Mode = config.ModeServe
	case worker:
		cfg.Mode = config.ModeWorker
	}
	return nil
}
