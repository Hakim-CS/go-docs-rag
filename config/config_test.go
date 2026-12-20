package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestLoadAppliesSafeDefaults(t *testing.T) {
	for _, k := range []string{"OPENAI_BASE_URL", "OPENAI_MODEL", "EMBEDDING_MODEL", "EMBEDDING_DIM",
		"PUBLIC_READ", "CHAT_TIMEOUT", "RATE_LIMIT_PER_MIN", "LOG_LEVEL"} {
		t.Setenv(k, "")
	}
	c := Load()
	if c.HTTPAddr != "127.0.0.1:8080" {
		t.Fatalf("HTTPAddr = %q", c.HTTPAddr)
	}
	if c.EmbeddingDim != 768 {
		t.Fatalf("EmbeddingDim = %d", c.EmbeddingDim)
	}
	if c.PublicRead || c.ChatTimeout != 120*time.Second || c.RateLimitPerMin != 30 {
		t.Fatalf("PublicRead = %v, ChatTimeout = %v, RateLimitPerMin = %d", c.PublicRead, c.ChatTimeout, c.RateLimitPerMin)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
}

func TestLoadReadsServerLimits(t *testing.T) {
	t.Setenv("CHAT_TIMEOUT", "45s")
	t.Setenv("RATE_LIMIT_PER_MIN", "5")
	c := Load()
	if c.ChatTimeout != 45*time.Second || c.RateLimitPerMin != 5 {
		t.Fatalf("ChatTimeout = %v, RateLimitPerMin = %d", c.ChatTimeout, c.RateLimitPerMin)
	}
}

// Only true or 1 opens the read routes; anything else, a typo included,
// keeps them closed.
func TestLoadReadsPublicRead(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "1": true, "TRUE": true, "": false, "false": false, "0": false, "yes": false, "ture": false} {
		t.Setenv("PUBLIC_READ", v)
		if got := Load().PublicRead; got != want {
			t.Errorf("PUBLIC_READ=%q: PublicRead = %v, want %v", v, got, want)
		}
	}
}

func TestValidateRejectsNonPositiveLimits(t *testing.T) {
	base := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30, Mode: ModeREPL,
		LogLevel: "info"}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	noTimeout, noLimit := base, base
	noTimeout.ChatTimeout = 0
	noLimit.RateLimitPerMin = 0
	for name, c := range map[string]Config{"CHAT_TIMEOUT": noTimeout, "RATE_LIMIT_PER_MIN": noLimit} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s = 0 accepted", name)
		}
	}
}

func TestValidateRejectsSameDirectories(t *testing.T) {
	c := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std", HTTPAddr: ":8080", IngestDir: "docs", ProcessedDir: "docs", ChatTimeout: time.Minute, RateLimitPerMin: 30, Mode: ModeREPL, LogLevel: "info"}
	if err := c.Validate(); err == nil {
		t.Fatal("expected same-directory validation error")
	}
}

func TestLoadReadsMode(t *testing.T) {
	t.Setenv("RAG_MODE", "")
	if c := Load(); c.Mode != ModeREPL {
		t.Fatalf("default Mode = %q, want %q", c.Mode, ModeREPL)
	}
	t.Setenv("RAG_MODE", "serve")
	if c := Load(); c.Mode != ModeServe {
		t.Fatalf("Mode = %q, want %q", c.Mode, ModeServe)
	}
}

// A typo must not silently start the REPL: in a container stdin is empty,
// so the REPL would exit at once and take the server with it.
func TestValidateRejectsUnknownMode(t *testing.T) {
	c := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		Mode: "server", LogLevel: "info"}
	if err := c.Validate(); err == nil {
		t.Fatal(`RAG_MODE "server" accepted`)
	}
}

func TestLoadReadsSeedDir(t *testing.T) {
	t.Setenv("SEED_DIR", "")
	if c := Load(); c.SeedDir != "" {
		t.Fatalf("default SeedDir = %q, want empty (off)", c.SeedDir)
	}
	t.Setenv("SEED_DIR", "./corpus")
	if c := Load(); c.SeedDir != "./corpus" {
		t.Fatalf("SeedDir = %q", c.SeedDir)
	}
}

// The watcher moves files out of INGEST_DIR, so seeding the same folder
// would race it for every file.
func TestValidateRejectsSeedDirEqualToIngestDir(t *testing.T) {
	c := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "./docs", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		Mode: ModeREPL, SeedDir: "docs/", LogLevel: "info"}
	if err := c.Validate(); err == nil {
		t.Fatal("SEED_DIR equal to INGEST_DIR accepted")
	}
}

func TestLoadReadsLogLevel(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	if c := Load(); c.LogLevel != "info" || c.SlogLevel() != slog.LevelInfo {
		t.Fatalf("default LogLevel = %q (%v), want info", c.LogLevel, c.SlogLevel())
	}
	t.Setenv("LOG_LEVEL", "DEBUG")
	if c := Load(); c.SlogLevel() != slog.LevelDebug {
		t.Fatalf("LOG_LEVEL=DEBUG gives %v, want DEBUG", c.SlogLevel())
	}
}

// A typo must not silently log at another level: "verbose" would hide
// nothing and "warning" would quietly drop every info line.
func TestValidateRejectsUnknownLogLevel(t *testing.T) {
	base := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		Mode: ModeREPL}
	for _, level := range []string{"debug", "info", "warn", "error", "Warn"} {
		c := base
		c.LogLevel = level
		if err := c.Validate(); err != nil {
			t.Errorf("LOG_LEVEL %q rejected: %v", level, err)
		}
	}
	for _, level := range []string{"verbose", "warning", "info+1", ""} {
		c := base
		c.LogLevel = level
		if err := c.Validate(); err == nil {
			t.Errorf("LOG_LEVEL %q accepted", level)
		}
	}
}

func TestLoadReadsMetricsAddr(t *testing.T) {
	t.Setenv("METRICS_ADDR", "")
	if c := Load(); c.MetricsAddr != "" {
		t.Fatalf("default MetricsAddr = %q, want empty (off)", c.MetricsAddr)
	}
	t.Setenv("METRICS_ADDR", "127.0.0.1:9090")
	if c := Load(); c.MetricsAddr != "127.0.0.1:9090" {
		t.Fatalf("MetricsAddr = %q", c.MetricsAddr)
	}
}

// The metrics listener must not take the web server's port: on Linux
// 0.0.0.0:8080 and 127.0.0.1:8080 collide too, so the check compares
// ports, not whole addresses.
func TestValidateRejectsMetricsAddrEqualToHTTPAddr(t *testing.T) {
	base := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: "127.0.0.1:8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		Mode: ModeREPL, LogLevel: "info"}
	for _, addr := range []string{"", "127.0.0.1:9090", "0.0.0.0:9090", ":9090"} {
		c := base
		c.MetricsAddr = addr
		if err := c.Validate(); err != nil {
			t.Errorf("METRICS_ADDR %q rejected: %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "0.0.0.0:8080", ":8080", "localhost:8080", "9090", "localhost"} {
		c := base
		c.MetricsAddr = addr
		if err := c.Validate(); err == nil {
			t.Errorf("METRICS_ADDR %q accepted next to HTTP_ADDR %q", addr, base.HTTPAddr)
		}
	}
}

func TestLoadReadsIndexWorkers(t *testing.T) {
	t.Setenv("INDEX_WORKERS", "")
	if c := Load(); c.IndexWorkers != 1 {
		t.Fatalf("default IndexWorkers = %d, want 1", c.IndexWorkers)
	}
	t.Setenv("INDEX_WORKERS", "0")
	if c := Load(); c.IndexWorkers != 0 {
		t.Fatalf("INDEX_WORKERS=0 gives %d, want 0 (no workers in this process)", c.IndexWorkers)
	}
	t.Setenv("INDEX_WORKERS", "3")
	if c := Load(); c.IndexWorkers != 3 {
		t.Fatalf("IndexWorkers = %d, want 3", c.IndexWorkers)
	}
}

func TestValidateRejectsNegativeIndexWorkers(t *testing.T) {
	c := Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		Mode: ModeREPL, LogLevel: "info", IndexWorkers: -1}
	if err := c.Validate(); err == nil {
		t.Fatal("INDEX_WORKERS = -1 accepted")
	}
}

func TestLoadReadsWorkerMode(t *testing.T) {
	t.Setenv("RAG_MODE", "worker")
	t.Setenv("DATABASE_URL", "postgres://rag@db/rag")
	t.Setenv("INDEX_WORKERS", "2")
	c := Load()
	if c.Mode != ModeWorker {
		t.Fatalf("Mode = %q, want %q", c.Mode, ModeWorker)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("worker mode with a database and workers: %v", err)
	}
}

// workerConfig is a valid worker-mode config.
func workerConfig() Config {
	return Config{BaseURL: "http://localhost", Model: "model", EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		LogLevel: "info", Mode: ModeWorker, DatabaseURL: "postgres://rag@db/rag", IndexWorkers: 1}
}

// A worker with no database has no queue: it would run and do nothing.
func TestValidateRejectsWorkerModeWithoutDatabase(t *testing.T) {
	c := workerConfig()
	c.DatabaseURL = ""
	if err := c.Validate(); err == nil {
		t.Fatal("worker mode without DATABASE_URL accepted")
	}
}

// INDEX_WORKERS=0 is how the API process hands indexing to worker
// replicas; in a worker replica it would leave nothing running.
func TestValidateRejectsWorkerModeWithoutWorkers(t *testing.T) {
	c := workerConfig()
	c.IndexWorkers = 0
	if err := c.Validate(); err == nil {
		t.Fatal("worker mode with INDEX_WORKERS=0 accepted")
	}
	if err := workerConfig().Validate(); err != nil {
		t.Fatalf("valid worker config rejected: %v", err)
	}
}

func TestLoadReadsSeedProject(t *testing.T) {
	t.Setenv("SEED_PROJECT", "")
	if c := Load(); c.SeedProject != DefaultSeedProject || DefaultSeedProject != "std" {
		t.Fatalf("default SeedProject = %q (DefaultSeedProject %q), want std", c.SeedProject, DefaultSeedProject)
	}
	t.Setenv("SEED_PROJECT", "team-api")
	if c := Load(); c.SeedProject != "team-api" {
		t.Fatalf("SeedProject = %q, want team-api", c.SeedProject)
	}
}

// The seed project's name goes into URLs and the eval's scope, so a bad
// name stops the start instead of failing at the first seed.
func TestValidateRejectsBadSeedProject(t *testing.T) {
	for _, name := range []string{"", "a/b", "-x", "std project"} {
		c := workerConfig()
		c.SeedProject = name
		if err := c.Validate(); err == nil {
			t.Errorf("SEED_PROJECT %q accepted", name)
		}
	}
}

// "none" turns chat off; an empty variable still means the default model,
// so a blank line in .env changes nothing.
func TestChatEnabled(t *testing.T) {
	for model, want := range map[string]bool{"": true, "gemma3": true, "none": false, "None": false} {
		t.Setenv("OPENAI_MODEL", model)
		if got := Load().ChatEnabled(); got != want {
			t.Errorf("OPENAI_MODEL=%q: ChatEnabled() = %v, want %v", model, got, want)
		}
	}
}

// The terminal chat has nothing to answer with, and the error must say
// what to run instead.
func TestValidateRejectsTerminalChatWithoutModel(t *testing.T) {
	base := Config{BaseURL: "http://localhost", Model: ChatOff, EmbeddingDim: 3, EmbeddingModel: "embed", SeedProject: "std",
		HTTPAddr: ":8080", IngestDir: "in", ProcessedDir: "out", ChatTimeout: time.Minute, RateLimitPerMin: 30,
		LogLevel: "info", DatabaseURL: "postgres://x", IndexWorkers: 1}
	repl := base
	repl.Mode = ModeREPL
	if err := repl.Validate(); err == nil || !strings.Contains(err.Error(), "-serve") {
		t.Errorf("repl without a chat model: err = %v, want one that names -serve", err)
	}
	for _, mode := range []string{ModeServe, ModeWorker} {
		c := base
		c.Mode = mode
		if err := c.Validate(); err != nil {
			t.Errorf("%s without a chat model rejected: %v", mode, err)
		}
	}
}
