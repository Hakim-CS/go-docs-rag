package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Hakim-CS/go-docs-rag/keys"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/go-chi/chi/v5"
)

// The admin API: keys and projects. Routes puts every handler here behind
// an admin key.

type keyCreateRequest struct {
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

// keyCreated is the only answer that carries a key.
type keyCreated struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Prefix string `json:"prefix"`
	Key    string `json:"key"`
}

// keyInfo describes a key in a list: never the key or its hash.
type keyInfo struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Scope      string     `json:"scope"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

type projectRequest struct {
	Name string `json:"name"`
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	if s.keys == nil {
		http.Error(w, "keys need a database", http.StatusServiceUnavailable)
		return
	}
	var req keyCreateRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	scope, err := keys.ParseScope(req.Scope)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw, k, err := s.keys.Create(r.Context(), req.Name, scope)
	if errors.Is(err, keys.ErrInvalid) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.serverError(w, r, err, "creating the key failed")
		return
	}
	s.logger.InfoContext(r.Context(), "api key created", "created_key_id", k.ID, "name", k.Name, "scope", string(k.Scope))
	w.Header().Set("Cache-Control", "no-store") // the body holds a secret
	writeJSON(w, http.StatusCreated, keyCreated{ID: k.ID, Name: k.Name, Scope: string(k.Scope), Prefix: k.Prefix, Key: raw})
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	if s.keys == nil {
		http.Error(w, "keys need a database", http.StatusServiceUnavailable)
		return
	}
	ks, err := s.keys.List(r.Context())
	if err != nil {
		s.serverError(w, r, err, "listing the keys failed")
		return
	}
	out := make([]keyInfo, 0, len(ks))
	for _, k := range ks {
		out = append(out, keyInfo{ID: k.ID, Name: k.Name, Scope: string(k.Scope), Prefix: k.Prefix,
			CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt})
	}
	writeJSON(w, http.StatusOK, map[string][]keyInfo{"keys": out})
}

// handleRevokeKey revokes a key. Keys are not cached, so the next request
// with it gets 401.
func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	if s.keys == nil {
		http.Error(w, "keys need a database", http.StatusServiceUnavailable)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "key id must be a number", http.StatusBadRequest)
		return
	}
	err = s.keys.Revoke(r.Context(), id)
	if errors.Is(err, keys.ErrNotFound) {
		http.Error(w, "key not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.serverError(w, r, err, "revoking the key failed")
		return
	}
	s.logger.InfoContext(r.Context(), "api key revoked", "revoked_key_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	if s.projects == nil {
		http.Error(w, "projects need a database", http.StatusServiceUnavailable)
		return
	}
	var req projectRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	err := s.projects.Create(r.Context(), req.Name)
	switch {
	case errors.Is(err, projects.ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, projects.ErrExists):
		http.Error(w, "project already exists", http.StatusConflict)
		return
	case err != nil:
		s.serverError(w, r, err, "creating the project failed")
		return
	}
	s.logger.InfoContext(r.Context(), "project created", "project", req.Name)
	writeJSON(w, http.StatusCreated, projectRequest{Name: req.Name})
}

// decodeJSON reads one JSON object into v: Content-Type application/json
// (415 otherwise), at most 1 MB (413), no unknown fields and nothing after
// the object (400). When it returns false it has answered the request.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return s.decodeJSONUpTo(w, r, v, maxJSONBodyBytes, "request body too large")
}

// decodeJSONUpTo is decodeJSON with its own body limit, and the message
// of the 413 for a body over it.
func (s *Server) decodeJSONUpTo(w http.ResponseWriter, r *http.Request, v any, limit int64, tooLarge string) bool {
	if mediaType(r) != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	err, msg := dec.Decode(v), "invalid JSON body"
	if err == nil {
		if err = dec.Decode(&struct{}{}); errors.Is(err, io.EOF) {
			return true
		}
		msg = "invalid JSON body: one object expected"
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		http.Error(w, tooLarge, http.StatusRequestEntityTooLarge)
		return false
	}
	s.rejectBody(w, r, err, msg)
	return false
}
