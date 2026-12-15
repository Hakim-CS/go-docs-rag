package web

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/go-chi/chi/v5"
)

// The push API: CI sends the docs of a project's dependencies, one
// package at a time, then names them as the project's whole set.

const (
	maxPackageTextBytes = 10 << 20
	// maxPackageBodyBytes leaves room for JSON escapes: go doc text is
	// mostly plain, with a tab or newline every few dozen bytes.
	maxPackageBodyBytes = 12 << 20
	packageTooLarge     = "package docs over 10 MiB"

	maxProjectSources = 5000
)

type packageRequest struct {
	Module  string `json:"module"`
	Version string `json:"version"`
	Package string `json:"package"`
	Text    string `json:"text"`
}

type projectSourcesRequest struct {
	Sources []string `json:"sources"`
}

type projectSources struct {
	Project    string `json:"project"`
	Sources    int    `json:"sources"`
	NotIndexed int    `json:"not_indexed"`
}

// handlePushPackage queues one package's docs. The text skips the
// injection filter: docs are data, search returns them with their source,
// and a tokenizer's docs that mention "<|im_start|>" must not block a
// team's push.
func (s *Server) handlePushPackage(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		http.Error(w, "push is not configured (no database)", http.StatusServiceUnavailable)
		return
	}
	var req packageRequest
	if !s.decodeJSONUpTo(w, r, &req, maxPackageBodyBytes, packageTooLarge) {
		return
	}
	if len(req.Text) > maxPackageTextBytes {
		http.Error(w, packageTooLarge, http.StatusRequestEntityTooLarge)
		return
	}
	pkg := jobs.Package{Module: req.Module, Version: req.Version, Path: req.Package}
	res, err := s.queue.EnqueuePackage(r.Context(), pkg, req.Text)
	if errors.Is(err, jobs.ErrInvalid) {
		// The queue's own checks: safe to tell.
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.serverError(w, r, err, "queueing the package failed")
		return
	}
	writeQueued(w, pkg.Name(), res)
}

// handleSetProjectSources makes the listed sources the project's whole
// set. Any existing source may be listed, a corpus file too.
func (s *Server) handleSetProjectSources(w http.ResponseWriter, r *http.Request) {
	if s.projects == nil {
		http.Error(w, "projects need a database", http.StatusServiceUnavailable)
		return
	}
	name := chi.URLParam(r, "name")
	if err := projects.ValidName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req projectSourcesRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	switch {
	case req.Sources == nil:
		// Not the same as []: a body without the list must not empty
		// the project.
		http.Error(w, "sources is required ([] empties the project)", http.StatusBadRequest)
		return
	case len(req.Sources) > maxProjectSources:
		http.Error(w, "more than "+strconv.Itoa(maxProjectSources)+" sources", http.StatusBadRequest)
		return
	case slices.ContainsFunc(req.Sources, func(n string) bool { return strings.ContainsRune(n, 0) }):
		// No source has such a name, and Postgres can't compare one.
		http.Error(w, "a source name must not contain NUL", http.StatusBadRequest)
		return
	}
	c, err := s.projects.SetSources(r.Context(), name, req.Sources)
	if errors.Is(err, projects.ErrNotFound) {
		http.Error(w, "project not found: create it with POST /v1/projects (admin key)", http.StatusNotFound)
		return
	}
	if unknown, ok := errors.AsType[*projects.UnknownSourcesError](err); ok {
		http.Error(w, unknown.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.serverError(w, r, err, "setting the project's sources failed")
		return
	}
	s.logger.InfoContext(r.Context(), "project sources set", "project", name, "sources", c.Sources, "not_indexed", c.NotIndexed)
	writeJSON(w, http.StatusOK, projectSources{Project: name, Sources: c.Sources, NotIndexed: c.NotIndexed})
}
