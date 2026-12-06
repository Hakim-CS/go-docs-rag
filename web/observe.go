package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

const requestIDHeader = "X-Request-Id"

// A client's request ID is kept only when it is short and plain, so it
// can neither split a log line nor bloat it.
var clientRequestID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

type requestIDKey struct{}

func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails: since Go 1.24 it crashes the program instead
	return hex.EncodeToString(b[:])
}

// requestIDHandler adds the request ID to every record logged with a
// request's context, so a handler's error line can be joined to its
// access line without passing the ID around.
type requestIDHandler struct{ slog.Handler }

func (h requestIDHandler) Handle(ctx context.Context, rec slog.Record) error {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		rec.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, rec)
}

func (h requestIDHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return requestIDHandler{h.Handler.WithAttrs(attrs)}
}

func (h requestIDHandler) WithGroup(name string) slog.Handler {
	return requestIDHandler{h.Handler.WithGroup(name)}
}

// observe gives each request an ID, turns a panic into a 500 and one
// JSON record, and logs one line per request. It is the outermost
// middleware, so the line also covers what the inner ones answer, such
// as the rate limiter's 429s.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get(requestIDHeader)
		if !clientRequestID.MatchString(id) {
			id = newRequestID()
		}
		w.Header().Set(requestIDHeader, id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		// The wrapper keeps http.Flusher, which the chat stream needs.
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

		defer func() {
			v := recover()
			if v != nil && v != http.ErrAbortHandler {
				s.logger.ErrorContext(ctx, "panic", "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				// Ignored once the response has started: the client then
				// sees a cut-off body.
				ww.WriteHeader(http.StatusInternalServerError)
			}
			s.logRequest(ctx, r, ww, time.Since(start))
			if v == http.ErrAbortHandler {
				panic(v) // net/http's way to abort a response, not a failure
			}
		}()
		next.ServeHTTP(ww, r.WithContext(ctx))
	})
}

// logRequest writes the access line. It names the matched route pattern
// next to the path, and leaves out the query string (it can name private
// code) and every header (Authorization holds a key).
func (s *Server) logRequest(ctx context.Context, r *http.Request, ww middleware.WrapResponseWriter, d time.Duration) {
	route := routePattern(ctx)
	status := ww.Status()
	if status == 0 { // nothing written, or flushed before WriteHeader: net/http sent 200
		status = http.StatusOK
	}
	level := slog.LevelInfo
	if route == "/healthz" || route == "/readyz" {
		level = slog.LevelDebug // probes come every few seconds
	}
	s.logger.LogAttrs(ctx, level, "http request",
		slog.String("method", r.Method),
		slog.String("route", route),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Int("bytes", ww.BytesWritten()),
		slog.Float64("duration_ms", float64(d.Microseconds())/1000),
		slog.String("remote_addr", r.RemoteAddr),
	)
}

// routePattern is the chi pattern the request matched, or "unmatched".
// Logs and metrics use it instead of the path, so random paths can't
// create new values.
func routePattern(ctx context.Context) string {
	if p := chi.RouteContext(ctx).RoutePattern(); p != "" {
		return p
	}
	return "unmatched"
}
