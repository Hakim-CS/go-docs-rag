// Command rag runs the Go docs assistant: terminal chat, web chat,
// and a watcher that ingests files dropped into INGEST_DIR. With -serve
// (or RAG_MODE=serve) it runs only the web chat and the watcher, until
// SIGINT or SIGTERM. With -worker (or RAG_MODE=worker) it runs only index
// workers and metrics: a replica that scales indexing apart from the API.
// "rag admin create-key" creates an API key (see admin.go), and "rag push"
// sends a module's dependency docs to a server (see push.go).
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
	flag.Usage = func() {
		fmt.Fprint(flag.CommandLine.Output(), "usage: rag [-serve | -worker]\n       rag admin create-key -name NAME -scope read|write|admin\n       rag push [-url URL] [-project NAME] [-dir DIR] [-transitive]\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	cmd, err := subcommand(flag.Args(), *serve, *worker)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		flag.Usage()
		os.Exit(2)
	}

	// Ctrl-C / SIGTERM cancels every in-flight model request, the
	// watcher and the web server via this one context.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cmd != "" {
		run := runAdmin
		if cmd == "push" {
			run = runPush
		}
		code := run(ctx, flag.Args()[1:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}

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

// subcommand returns the subcommand the arguments after the flags name, or
// "" for none (the normal start). A subcommand is a one-off job, not a
// server role, so -serve and -worker don't go with it. An unknown word is
// an error, so a typo doesn't start the chat or the server.
func subcommand(args []string, serve, worker bool) (string, error) {
	if len(args) == 0 {
		return "", nil
	}
	if args[0] != "admin" && args[0] != "push" {
		return "", fmt.Errorf("unknown subcommand %q", args[0])
	}
	if serve || worker {
		return "", fmt.Errorf("rag %s does not take -serve or -worker", args[0])
	}
	return args[0], nil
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
