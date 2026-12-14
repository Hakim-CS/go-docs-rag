package main

import (
	"testing"

	"github.com/Hakim-CS/go-docs-rag/config"
)

func TestModeFlags(t *testing.T) {
	cases := []struct {
		name          string
		env           string // RAG_MODE
		serve, worker bool
		want          string
	}{
		{"no flag keeps RAG_MODE", config.ModeWorker, false, false, config.ModeWorker},
		{"-serve", config.ModeREPL, true, false, config.ModeServe},
		{"-worker", config.ModeREPL, false, true, config.ModeWorker},
		{"-worker over RAG_MODE=serve", config.ModeServe, false, true, config.ModeWorker},
	}
	for _, c := range cases {
		cfg := config.Config{Mode: c.env}
		if err := applyModeFlags(&cfg, c.serve, c.worker); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if cfg.Mode != c.want {
			t.Fatalf("%s: Mode = %q, want %q", c.name, cfg.Mode, c.want)
		}
	}
}

// Two roles at once is a mistake in the command line, not a choice to
// make for the user.
func TestModeFlagsRejectServeWithWorker(t *testing.T) {
	cfg := config.Config{Mode: config.ModeREPL}
	if err := applyModeFlags(&cfg, true, true); err == nil {
		t.Fatal("-serve with -worker accepted")
	}
}
