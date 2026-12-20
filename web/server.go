package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hakim-CS/go-docs-rag/ingest"
	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/keys"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/rag"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
)

//go:embed templates/*.gohtml
var templatesFS embed.FS

const maxUploadBytes = 10 << 20

// readyTimeout bounds the store ping behind /readyz.
const readyTimeout = 2 * time.Second

// SourceQueue is the index queue as the server uses it (jobs.Queue):
// uploads and pushed packages are enqueued, and the status route reads a
// source's state.
type SourceQueue interface {
	Enqueue(ctx context.Context, name, text string) (jobs.Enqueued, error)
	EnqueuePackage(ctx context.Context, p jobs.Package, text string) (jobs.Enqueued, error)
	Status(ctx context.Context, name string) (jobs.SourceStatus, error)
}

// uploadQueued answers a text upload or a pushed package: 202 with the
// job to follow, or 200 when the same text is already indexed.
type uploadQueued struct {
	Source    string `json:"source"`
	JobID     int64  `json:"job_id,omitempty"`
	Status    string `json:"status"`
	StatusURL string `json:"status_url,omitempty"`
}

// sourceStatus is the body of GET /v1/sources/{name}. The stored error
// is left out: it can name internal hosts, and the route is open.
type sourceStatus struct {
	Source    string     `json:"source"`
	Status    string     `json:"status"`
	Chunks    int        `json:"chunks"`
	IndexedAt *time.Time `json:"indexed_at,omitempty"`
	JobID     int64      `json:"job_id,omitempty"`
	JobStatus string     `json:"job_status,omitempty"`
	Attempts  int        `json:"attempts,omitempty"`
}

// statusURL is the status route of a source. The name is escaped, so
// names with spaces, "%" or "?" survive the round trip.
func statusURL(name string) string {
	return (&url.URL{Path: "/v1/sources/" + name}).EscapedPath()
}

type Options struct {
	SystemPromptFile string
	Title            string
	Store            vector.Store
	// Queue takes text uploads and reports source status; nil (no
	// database) turns both off with a 503.
	Queue        SourceQueue
	ProcessedDir string
	ImagesDir    string
	// HTTPAddr is the listen address. On a loopback address every route
	// is open; on any other, each route needs a key with its scope.
	HTTPAddr string
	// Keys checks the keys sent as "Authorization: Bearer <key>" and backs
	// the key admin routes; nil (no database) ignores the header.
	Keys KeyStore
	// Projects backs the /v1/projects routes and the project check of
	// /v1/search and /mcp; nil (no database) answers 503.
	Projects ProjectStore
	// PublicRead opens the read routes to requests without a key on a
	// non-loopback bind.
	PublicRead bool
	// ChatDisabled turns the chat route off (503) for a server without a
	// chat model. Search, MCP and push don't need one.
	ChatDisabled bool
	// ChatTimeout bounds one chat request (retrieval and stream) and one
	// search; 0 means no limit.
	ChatTimeout time.Duration
	// RateLimitPerMin is the request budget per minute over every /api,
	// /v1 and /mcp route together, per key (per client IP without one);
	// 0 disables the limit.
	RateLimitPerMin int
	// Logger receives the access lines and handler errors, each tagged
	// with its request ID; nil discards them.
	Logger *slog.Logger
	// Metrics receives the HTTP request metrics; nil records none. New
	// fails if they are already registered there.
	Metrics prometheus.Registerer
}

type Server struct {
	logger       *slog.Logger
	metrics      *httpMetrics // nil: no HTTP metrics
	client       *llm.Client
	embedder     llm.Embedder
	retriever    *rag.Retriever
	store        vector.Store
	queue        SourceQueue
	processedDir string
	imagesDir    string
	tpl          *template.Template
	system       string
	title        string
	addr         string
	loopback     bool // every route is open
	publicRead   bool
	chatOff      bool // no chat model: the chat route answers 503
	keys         KeyStore
	projects     ProjectStore
	chatTimeout  time.Duration
	ratePerMin   int
}

func New(client *llm.Client, embedder llm.Embedder, retriever *rag.Retriever, opts Options) (*Server, error) {
	tpl, err := template.ParseFS(templatesFS, "templates/*.gohtml")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}

	title := opts.Title
	if title == "" {
		title = "Go Docs Assistant"
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var metrics *httpMetrics
	if opts.Metrics != nil {
		if metrics, err = newHTTPMetrics(opts.Metrics); err != nil {
			return nil, err
		}
	}

	s := &Server{
		logger:       slog.New(requestIDHandler{logger.Handler()}),
		metrics:      metrics,
		client:       client,
		embedder:     embedder,
		retriever:    retriever,
		store:        opts.Store,
		queue:        opts.Queue,
		processedDir: opts.ProcessedDir,
		imagesDir:    opts.ImagesDir,
		tpl:          tpl,
		system:       readSystemPrompt(opts.SystemPromptFile),
		title:        title,
		addr:         opts.HTTPAddr,
		loopback:     isLoopbackAddr(opts.HTTPAddr),
		publicRead:   opts.PublicRead,
		chatOff:      opts.ChatDisabled,
		keys:         opts.Keys,
		projects:     opts.Projects,
		chatTimeout:  opts.ChatTimeout,
		ratePerMin:   opts.RateLimitPerMin,
	}
	s.logAccessMode()
	return s, nil
}

func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.observe)
	r.Get("/healthz", s.handleHealth)
	r.Get("/readyz", s.handleReady)
	r.Get("/chat", s.handleChatPage)

	// Every other route has a scope (see require). authenticate runs
	// before the limiter, so the limiter can count per key.
	r.Group(func(r chi.Router) {
		r.Use(s.refuseOtherSites, s.authenticate)
		read, write, admin := s.require(keys.Read), s.require(keys.Write), s.require(keys.Admin)

		// The API: one request budget over all of it.
		r.Group(func(r chi.Router) {
			if s.ratePerMin > 0 {
				r.Use(limit(s.ratePerMin))
			}
			r.With(read, s.injectionDefense).Post("/api/chat/stream", s.handleChatStream)
			r.With(read).Get("/v1/sources/*", s.handleSourceStatus)
			r.With(read).Get("/v1/search", s.handleSearch)
			mcp := s.mcpHandler()
			r.With(read).Handle("/mcp", mcp)
			r.With(read).Handle("/mcp/{project}", mcp)

			r.With(write, s.injectionDefense).Post("/api/upload", s.handleUpload)
			if s.imagesDir != "" {
				r.With(write, s.injectionDefense).Post("/api/upload/image", s.handleUploadImage)
			}
			if s.client.HasVision() {
				r.With(write).Post("/api/caption", s.handleCaption)
			}
			r.With(write).Post("/v1/packages", s.handlePushPackage)
			r.With(write).Put("/v1/projects/{name}/sources", s.handleSetProjectSources)

			r.With(admin).Get("/v1/keys", s.handleListKeys)
			r.With(admin).Post("/v1/keys", s.handleCreateKey)
			r.With(admin).Delete("/v1/keys/{id}", s.handleRevokeKey)
			r.With(admin).Post("/v1/projects", s.handleCreateProject)
		})

		if s.imagesDir != "" {
			r.With(read).Handle("/images/*", http.StripPrefix("/images", noDirListing(http.FileServer(http.Dir(s.imagesDir)))))
		}
	})

	return r
}

// serverError logs err and sends only msg, so internal details (paths,
// database and upstream errors) stay in the server log.
func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error, msg string) {
	s.logger.ErrorContext(r.Context(), "request failed", "reason", msg, "err", err)
	http.Error(w, msg, http.StatusInternalServerError)
}

// noDirListing 404s directory paths so the images directory can't be
// enumerated; individual files are still served.
func noDirListing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"ok"}`)
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.store == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status":"not_ready","reason":"no vector store configured"}`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.logger.ErrorContext(r.Context(), "vector store ping failed", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status":"not_ready","reason":"vector store unreachable"}`)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"ready"}`)
}

type captionResponse struct {
	Description string `json:"description"`
}

func (s *Server) handleCaption(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		s.rejectBody(w, r, err, "malformed multipart form")
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		http.Error(w, "missing image field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	if !ingest.IsImage(filepath.Base(header.Filename)) {
		http.Error(w, "unsupported image format", http.StatusUnsupportedMediaType)
		return
	}

	content, err := io.ReadAll(file)
	if err != nil {
		s.rejectBody(w, r, err, "could not read upload")
		return
	}

	mime := header.Header.Get("Content-Type")
	desc, err := s.client.DescribeImage(r.Context(), mime, content)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "caption failed", "file", header.Filename, "err", err)
		http.Error(w, "caption failed", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(captionResponse{Description: strings.TrimSpace(desc)})
}

type uploadImageResponse struct {
	Source      string `json:"source"`
	ImagePath   string `json:"image_path"`
	Description string `json:"description"`
	Bytes       int    `json:"bytes"`
	Chunks      int    `json:"chunks"`
}

func (s *Server) handleUploadImage(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "ingest is not configured (no vector store)", http.StatusServiceUnavailable)
		return
	}

	if s.imagesDir == "" {
		http.Error(w, "image upload not configured", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		s.rejectBody(w, r, err, "malformed multipart form")
		return
	}

	description := strings.TrimSpace(r.FormValue("description"))
	if description == "" {
		http.Error(w, "description is required", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		http.Error(w, "missing 'image' field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	original := filepath.Base(header.Filename)
	if !ingest.IsImage(original) {
		http.Error(w, "unsupported image format (allowed: .png, .jpg, .jpeg, .webp, .gif)", http.StatusUnsupportedMediaType)
		return
	}

	content, err := io.ReadAll(file)
	if err != nil {
		s.rejectBody(w, r, err, "could not read upload")
		return
	}

	saved := fmt.Sprintf("%d-%s", time.Now().UnixNano(), safeFileName(original))

	if err := os.MkdirAll(s.imagesDir, 0o755); err != nil {
		s.serverError(w, r, err, "could not store image")
		return
	}

	dest := filepath.Join(s.imagesDir, saved)
	if err := os.WriteFile(dest, content, 0o644); err != nil {
		s.serverError(w, r, err, "could not store image")
		return
	}

	chunks, err := ingest.ProcessImage(r.Context(), saved, description, ingest.Options{}, s.embedder, s.store)
	if err != nil {
		_ = os.Remove(dest)
		s.serverError(w, r, fmt.Errorf("%s: %w", saved, err), "ingest failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(uploadImageResponse{
		Source:      saved,
		ImagePath:   ingest.ImagePathPrefix + saved,
		Description: description,
		Bytes:       len(content),
		Chunks:      chunks,
	})

}

func safeFileName(name string) string {
	var sb strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteRune('_')
		}
	}
	out := sb.String()
	if out == "" || out == "." || out == ".." {
		return "image"
	}
	return out
}

type chatRequest struct {
	Messages []llm.Message `json:"messages"`
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		http.Error(w, "ingest is not configured (no database)", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		s.rejectBody(w, r, err, "malformed multipart form")
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing 'file' field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	name := filepath.Base(header.Filename)
	if !ingest.IsSupported(name) {
		http.Error(w, "unsupported format", http.StatusUnsupportedMediaType)
		return
	}

	content, err := io.ReadAll(file)
	if err != nil {
		s.rejectBody(w, r, err, "could not read upload")
		return
	}

	// Corpus and watched files are stored under their bare file name, so
	// an "upload/" source can never replace one, in the index or in the
	// processed directory.
	source := fmt.Sprintf("upload/%d-%s", time.Now().UnixNano(), safeFileName(name))
	res, err := s.queue.Enqueue(r.Context(), source, string(content))
	if errors.Is(err, jobs.ErrInvalid) {
		// The queue's own checks (blank text, bad UTF-8): safe to tell.
		s.logger.WarnContext(r.Context(), "request rejected", "reason", "invalid upload", "err", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.serverError(w, r, fmt.Errorf("%s: %w", source, err), "queueing the upload failed")
		return
	}

	if s.processedDir != "" {
		dest := filepath.Join(s.processedDir, filepath.FromSlash(source))
		// The upload is queued already; a failed copy only loses the
		// archive, so the request still succeeds.
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			s.logger.WarnContext(r.Context(), "archive upload failed", "err", err)
		} else if err := os.WriteFile(dest, content, 0o644); err != nil {
			s.logger.WarnContext(r.Context(), "archive upload failed", "err", err)
		}
	}

	writeQueued(w, source, res)
}

// writeQueued answers for a text the queue took.
func writeQueued(w http.ResponseWriter, source string, res jobs.Enqueued) {
	if res.Unchanged {
		writeJSON(w, http.StatusOK, uploadQueued{Source: source, Status: "indexed"})
		return
	}
	writeJSON(w, http.StatusAccepted, uploadQueued{Source: source, JobID: res.JobID, Status: "queued", StatusURL: statusURL(source)})
}

// handleSourceStatus reports a source by name: the rest of the path, so
// names with "/" work. r.URL.Path is already unescaped.
func (s *Server) handleSourceStatus(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		http.Error(w, "sources are not configured (no database)", http.StatusServiceUnavailable)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/v1/sources/")
	st, err := s.queue.Status(r.Context(), name)
	if errors.Is(err, jobs.ErrNotFound) {
		http.Error(w, "source not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.serverError(w, r, err, "reading the source status failed")
		return
	}
	writeJSON(w, http.StatusOK, sourceStatus{
		Source: st.Name, Status: st.Status, Chunks: st.Chunks, IndexedAt: st.IndexedAt,
		JobID: st.JobID, JobStatus: st.JobStatus, Attempts: st.Attempts,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	if s.chatOff {
		http.Error(w, "chat is off on this server (it has no chat model): search with GET /v1/search, or with /mcp/{project} in an AI coding tool", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// The handler repeats injectionDefense's checks so a request that
	// skips the middleware can't skip them: JSON only, at most 1 MB,
	// parsed the same way (json.Unmarshal rejects trailing data).
	if mediaType(r) != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes))
	if err != nil {
		s.rejectBody(w, r, err, "could not read request body")
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.rejectBody(w, r, err, "invalid JSON body")
		return
	}

	if err := validateHistory(req.Messages); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	history := req.Messages
	if s.system != "" {
		history = append([]llm.Message{{Role: "system", Content: s.system}}, history...)
	}

	ctx := r.Context()
	if s.chatTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.chatTimeout)
		defer cancel()
	}

	turn := history
	if s.retriever != nil {
		ctxText, err := s.retriever.Retrieve(ctx, history)
		if err != nil {
			s.logger.ErrorContext(ctx, "retrieval failed, answering without documents", "err", err)
		} else {
			turn = rag.WithContext(history, ctxText)
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher.Flush()

	send := func(event, data string) {
		if event != "" {
			fmt.Fprintf(w, "event: %s\n", event)
		}
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	_, err = s.client.ChatStream(ctx, turn, func(delta string) {
		enc, _ := json.Marshal(delta)
		send("delta", string(enc))
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "chat stream failed", "err", err)
		msg := "the model request failed"
		if errors.Is(err, context.DeadlineExceeded) {
			msg = "the request timed out"
		}
		enc, _ := json.Marshal(msg)
		send("error", string(enc))
		return
	}
	send("done", `""`)
}

// validateHistory enforces the shape of a client-supplied conversation.
// Only user and assistant turns are accepted: the system prompt is
// server-owned, and a client-sent "system" message would otherwise
// reach the model as a real instruction.
func validateHistory(msgs []llm.Message) error {
	if len(msgs) == 0 {
		return errors.New("messages must not be empty")
	}
	for i, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			return fmt.Errorf("messages[%d]: role must be \"user\" or \"assistant\"", i)
		}
	}
	if msgs[len(msgs)-1].Role != "user" {
		return errors.New("last message must be from user")
	}
	return nil
}

// pageCanUpload reports whether the chat page's upload buttons would
// work. The page never sends a key, so only a loopback bind, where every
// route is open, lets it upload.
func (s *Server) pageCanUpload() bool {
	return s.store != nil && s.loopback
}

func (s *Server) handleChatPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	upload := s.pageCanUpload()
	images := upload && s.imagesDir != ""
	if err := s.tpl.ExecuteTemplate(w, "chat.gohtml", map[string]any{
		"Title":              s.title,
		"KeyRequired":        !s.loopback && !s.publicRead, // the page can't send one
		"ChatOff":            s.chatOff,
		"UploadEnabled":      upload,
		"ImageUploadEnabled": images,
		"CaptionEnabled":     images && s.client.HasVision(),
	}); err != nil {
		s.logger.ErrorContext(r.Context(), "render chat page", "err", err)
	}
}

// Run serves on Options.HTTPAddr until ctx is cancelled. The address
// comes from Options, not a parameter, because the access rules depend on
// it: a loopback bind needs no key.
func (s *Server) Run(ctx context.Context) error {
	return serve(ctx, newHTTPServer(s.addr, s.Routes(), s.logger))
}

// serve runs srv until ctx is cancelled, then gives open requests 5 s to
// finish.
func serve(ctx context.Context, srv *http.Server) error {
	// Buffered so the goroutine can always deliver and exit, whichever
	// select branch runs.
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// newHTTPServer sets no WriteTimeout: it would cut off long SSE answers.
// ChatTimeout bounds those instead. Errors net/http reports itself (a
// failed TLS handshake, a broken connection) go to logger, so they are
// JSON records too, not plain text on stderr.
func newHTTPServer(addr string, h http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}

func readSystemPrompt(path string) string {
	if path == "" {
		return ""
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}

	return strings.TrimSpace(string(data))
}
