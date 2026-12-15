package web

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// jsonRequest builds a request with a JSON body.
func jsonRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

// The created key is in the 201 and nowhere else: the list shows its
// prefix only.
func TestCreateKeyRouteShowsKeyOnce(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()

	w := call(t, h, jsonRequest(http.MethodPost, "/v1/keys", `{"name":"ci","scope":"write"}`), adminKey)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status %d, body %q", w.Code, w.Body)
	}
	created := decode[map[string]any](t, w)
	raw, _ := created["key"].(string)
	if raw == "" || created["name"] != "ci" || created["scope"] != "write" || created["prefix"] != raw[:12] || created["id"] == nil {
		t.Fatalf("create body = %v", created)
	}

	w = call(t, h, httptest.NewRequest(http.MethodGet, "/v1/keys", nil), adminKey)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), raw) {
		t.Fatalf("list: status %d, body %q; want 200 without the key", w.Code, w.Body)
	}
	list := decode[map[string][]map[string]any](t, w)
	var found bool
	for _, k := range list["keys"] {
		if _, ok := k["key"]; ok {
			t.Errorf("list entry has a key field: %v", k)
		}
		if k["prefix"] == raw[:12] {
			found = true
			for _, field := range []string{"id", "name", "scope", "created_at", "last_used_at", "revoked_at"} {
				if _, ok := k[field]; !ok {
					t.Errorf("list entry has no %s: %v", field, k)
				}
			}
		}
	}
	if !found {
		t.Errorf("created key not listed: %v", list)
	}
}

func TestCreateKeyRouteRejectsBadInput(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	for _, body := range []string{
		`{"name":"ci","scope":"owner"}`,
		`{"name":"","scope":"read"}`,
		`{"name":"ci"}`,
		`{"name":"ci","scope":"read","extra":1}`,
		`{"name":"ci","scope":"read"} {}`,
		`not json`,
	} {
		if w := call(t, h, jsonRequest(http.MethodPost, "/v1/keys", body), adminKey); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, w.Code)
		}
	}
}

// Keys are not cached: the request after a revoke is refused.
func TestRevokedKeyIsRejected(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	w := call(t, h, jsonRequest(http.MethodPost, "/v1/keys", `{"name":"temp","scope":"read"}`), adminKey)
	created := decode[map[string]any](t, w)
	raw := created["key"].(string)
	id := int64(created["id"].(float64))

	status := func() int {
		return call(t, h, httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil), raw).Code
	}
	if got := status(); got != http.StatusNotFound {
		t.Fatalf("before revoke: %d, want 404 (past the guard)", got)
	}
	for range 2 { // revoking twice is not an error
		w := call(t, h, httptest.NewRequest(http.MethodDelete, "/v1/keys/"+strconv.FormatInt(id, 10), nil), adminKey)
		if w.Code != http.StatusNoContent {
			t.Fatalf("revoke: status %d, body %q", w.Code, w.Body)
		}
	}
	if got := status(); got != http.StatusUnauthorized {
		t.Fatalf("after revoke: %d, want 401", got)
	}
}

func TestRevokeUnknownKeyIs404(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	if w := call(t, h, httptest.NewRequest(http.MethodDelete, "/v1/keys/999", nil), adminKey); w.Code != http.StatusNotFound {
		t.Errorf("unknown id: status %d, want 404", w.Code)
	}
	if w := call(t, h, httptest.NewRequest(http.MethodDelete, "/v1/keys/abc", nil), adminKey); w.Code != http.StatusBadRequest {
		t.Errorf("id abc: status %d, want 400", w.Code)
	}
}

func TestCreateProjectRoute(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"name":"team-a"}`, http.StatusCreated},
		{`{"name":"team-a"}`, http.StatusConflict},
		{`{"name":"../x"}`, http.StatusBadRequest},
	} {
		w := call(t, h, jsonRequest(http.MethodPost, "/v1/projects", c.body), adminKey)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d (body %q)", c.body, w.Code, c.want, w.Body)
		}
		if c.want == http.StatusCreated && strings.TrimSpace(w.Body.String()) != `{"name":"team-a"}` {
			t.Errorf("create body = %q", w.Body)
		}
	}
}

func TestAdminRoutesNeedJSON(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	for _, path := range []string{"/v1/keys", "/v1/projects"} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"name":"x","scope":"read"}`))
		r.Header.Set("Content-Type", "text/plain")
		if w := call(t, h, r, adminKey); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s text/plain: status %d, want 415", path, w.Code)
		}
		big := `{"name":"` + strings.Repeat("x", 1<<20) + `"}`
		if w := call(t, h, jsonRequest(http.MethodPost, path, big), adminKey); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s 1 MB body: status %d, want 413", path, w.Code)
		}
	}
}

// Without a database the admin routes exist but can't work.
func TestAdminRoutesWithoutDatabaseAre503(t *testing.T) {
	h := newTestServer(t, "", Options{HTTPAddr: loopbackAddr}).Routes()
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/keys", nil),
		jsonRequest(http.MethodPost, "/v1/keys", `{"name":"ci","scope":"read"}`),
		httptest.NewRequest(http.MethodDelete, "/v1/keys/1", nil),
		jsonRequest(http.MethodPost, "/v1/projects", `{"name":"a"}`),
	} {
		if w := call(t, h, r, ""); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status %d, want 503", r.Method, r.URL.Path, w.Code)
		}
	}
}
