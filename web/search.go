package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/projects"
)

const (
	// searchMaxQueryBytes caps q: a query is a question, not a document.
	searchMaxQueryBytes = 2048
	searchDefaultK      = 5
	searchMaxK          = 20
)

// searchHit is one chunk. Module, Version and Package are set for the
// docs of a pushed package.
type searchHit struct {
	Score   float64 `json:"score"`
	Source  string  `json:"source"`
	Module  string  `json:"module,omitempty"`
	Version string  `json:"version,omitempty"`
	Package string  `json:"package,omitempty"`
	ChunkID string  `json:"chunk_id"`
	Text    string  `json:"text"`
}

// searchResponse is the body of GET /v1/search. Project and NotIndexed
// appear only when the request names a project; NotIndexed is a pointer
// so that 0 is still sent.
type searchResponse struct {
	Project    string      `json:"project,omitempty"`
	Refused    bool        `json:"refused"`
	NotIndexed *int        `json:"not_indexed,omitempty"`
	Hits       []searchHit `json:"hits"`
}

type searchParams struct {
	query, project string
	k              int
}

// checkQuery trims a search text and checks its limits. param is what the
// client calls it, for the error.
func checkQuery(param, value string) (string, error) {
	q := strings.TrimSpace(value)
	switch {
	case q == "":
		return "", fmt.Errorf("%s is required", param)
	case len(q) > searchMaxQueryBytes:
		return "", fmt.Errorf("%s is longer than %d bytes", param, searchMaxQueryBytes)
	case !utf8.ValidString(q):
		return "", fmt.Errorf("%s is not valid UTF-8", param)
	}
	return q, nil
}

// parseSearch validates the query string. Its errors are safe to show
// the client: they name only the request's own parameters.
func parseSearch(v url.Values) (searchParams, error) {
	p := searchParams{k: searchDefaultK}
	var err error
	if p.query, err = checkQuery("q", v.Get("q")); err != nil {
		return p, err
	}
	if v.Has("k") {
		k, err := strconv.Atoi(v.Get("k"))
		if err != nil || k < 1 || k > searchMaxK {
			return p, fmt.Errorf("k must be a whole number from 1 to %d", searchMaxK)
		}
		p.k = k
	}
	// An empty project= is an error, not "search everything": a client
	// whose project variable is unset should hear about it.
	if v.Has("project") {
		p.project = v.Get("project")
		if projects.ValidName(p.project) != nil {
			return p, errors.New("invalid project name")
		}
	}
	return p, nil
}

// handleSearch answers GET /v1/search.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if s.retriever == nil || s.projects == nil {
		http.Error(w, "search is not configured (no database)", http.StatusServiceUnavailable)
		return
	}
	p, err := parseSearch(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp, err := s.search(r.Context(), p)
	if errors.Is(err, projects.ErrNotFound) {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.serverError(w, r, err, "search failed")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// search runs one search through the retriever the chat uses, for the
// REST route and the MCP tool alike. One user turn means the rewriter
// passes the question through, so it costs one embedding and one vector
// query, no chat-model call. An unknown project is projects.ErrNotFound.
func (s *Server) search(ctx context.Context, p searchParams) (searchResponse, error) {
	if s.chatTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.chatTimeout)
		defer cancel()
	}

	resp := searchResponse{Project: p.project, Hits: []searchHit{}}
	if p.project != "" {
		c, err := s.projects.Counts(ctx, p.project)
		if err != nil {
			return resp, err
		}
		resp.NotIndexed = &c.NotIndexed
	}

	results, err := s.retriever.WithScope(p.project, p.k).Search(ctx, []llm.Message{{Role: "user", Content: p.query}})
	if err != nil {
		return resp, err
	}
	for _, res := range results {
		resp.Hits = append(resp.Hits, searchHit{
			Score: score32(res.Score), Source: res.Source,
			Module: res.Module, Version: res.Version, Package: res.Package,
			ChunkID: res.ChunkID, Text: res.Content,
		})
	}
	resp.Refused = len(resp.Hits) == 0

	s.logger.LogAttrs(ctx, slog.LevelInfo, "search",
		slog.Int("query_len", len(p.query)),
		slog.String("project", p.project),
		slog.Int("k", p.k),
		slog.Int("hits", len(resp.Hits)),
		slog.Bool("refused", resp.Refused),
	)
	s.logger.DebugContext(ctx, "search query", "query", p.query)
	return resp, nil
}

// score32 returns the shortest decimal that reads back as the same
// float32. Scores are stored as float32, and their float64 widening
// prints noise digits (0.8999999761581421 for 0.9); nothing is lost.
func score32(f float64) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'g', -1, 32), 64)
	return v
}
