package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/keys"
	"github.com/Hakim-CS/go-docs-rag/projects"
)

// fakeKeys is an in-memory KeyStore. A raw key is any string here; the
// format rules are the keys package's, tested there.
type fakeKeys struct {
	mu      sync.Mutex
	byRaw   map[string]keys.Key
	revoked map[int64]bool
	order   []keys.Key
	authErr error // returned by Authenticate when set
}

func newFakeKeys() *fakeKeys {
	return &fakeKeys{byRaw: map[string]keys.Key{}, revoked: map[int64]bool{}}
}

// add stores a key as Create would and returns it.
func (f *fakeKeys) add(raw, name string, scope keys.Scope) keys.Key {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := keys.Key{ID: int64(len(f.order) + 1), Name: name, Prefix: raw[:12], Scope: scope, CreatedAt: time.Now()}
	f.byRaw[raw] = k
	f.order = append(f.order, k)
	return k
}

func (f *fakeKeys) Authenticate(_ context.Context, raw string) (keys.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authErr != nil {
		return keys.Key{}, f.authErr
	}
	k, ok := f.byRaw[raw]
	if !ok || f.revoked[k.ID] {
		return keys.Key{}, keys.ErrUnauthorized
	}
	return k, nil
}

func (f *fakeKeys) Create(_ context.Context, name string, scope keys.Scope) (string, keys.Key, error) {
	if name == "" {
		return "", keys.Key{}, fmt.Errorf("%w: empty name", keys.ErrInvalid)
	}
	if _, err := keys.ParseScope(string(scope)); err != nil {
		return "", keys.Key{}, err
	}
	raw := fmt.Sprintf("gdr_created%036d", len(f.order)+1)
	return raw, f.add(raw, name, scope), nil
}

func (f *fakeKeys) List(context.Context) ([]keys.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []keys.Key
	for i := len(f.order) - 1; i >= 0; i-- {
		k := f.order[i]
		if f.revoked[k.ID] {
			at := time.Now()
			k.RevokedAt = &at
		}
		out = append(out, k)
	}
	return out, nil
}

func (f *fakeKeys) Revoke(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id < 1 || id > int64(len(f.order)) {
		return fmt.Errorf("%w: %d", keys.ErrNotFound, id)
	}
	f.revoked[id] = true
	return nil
}

// fakeProjects is an in-memory ProjectStore with the real name rule.
// Counts answers from counts for a project in names. SetSources records
// the set in sets and knows only the sources in known.
type fakeProjects struct {
	mu     sync.Mutex
	names  map[string]bool
	counts map[string]projects.Counts
	known  []string
	sets   map[string][]string
}

func (f *fakeProjects) SetSources(_ context.Context, name string, sources []string) (projects.Counts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.names[name] {
		return projects.Counts{}, fmt.Errorf("set sources of %s: %w", name, projects.ErrNotFound)
	}
	var unknown []string
	for _, src := range sources {
		if strings.ContainsRune(src, 0) { // as Postgres does
			return projects.Counts{}, errors.New("invalid byte sequence for encoding UTF8: 0x00")
		}
		if !slices.Contains(f.known, src) {
			unknown = append(unknown, src)
		}
	}
	if len(unknown) > 0 {
		return projects.Counts{}, fmt.Errorf("set sources of %s: %w", name, &projects.UnknownSourcesError{Names: unknown})
	}
	if f.sets == nil {
		f.sets = map[string][]string{}
	}
	f.sets[name] = sources
	return projects.Counts{Sources: len(sources), NotIndexed: f.counts[name].NotIndexed}, nil
}

func (f *fakeProjects) Counts(_ context.Context, name string) (projects.Counts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.names[name] {
		return projects.Counts{}, fmt.Errorf("count sources of %s: %w", name, projects.ErrNotFound)
	}
	return f.counts[name], nil
}

func (f *fakeProjects) Create(_ context.Context, name string) error {
	if err := projects.ValidName(name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.names[name] {
		return fmt.Errorf("%w: %s", projects.ErrExists, name)
	}
	if f.names == nil {
		f.names = map[string]bool{}
	}
	f.names[name] = true
	return nil
}

const (
	loopbackAddr = "127.0.0.1:8080"
	publicAddr   = "0.0.0.0:8080"

	readKey  = "gdr_readerkey_0000000000000000000000000000000000"
	writeKey = "gdr_writerkey_0000000000000000000000000000000000"
	adminKey = "gdr_adminskey_0000000000000000000000000000000000"
	badKey   = "gdr_unknownkey_000000000000000000000000000000000"
)

// accessServer is a server with every store faked and one key per scope.
func accessServer(t *testing.T, addr string, publicRead bool, opts Options) (*Server, *fakeKeys) {
	t.Helper()
	ks := newFakeKeys()
	ks.add(readKey, "reader", keys.Read)
	ks.add(writeKey, "writer", keys.Write)
	ks.add(adminKey, "admin", keys.Admin)
	opts.HTTPAddr, opts.PublicRead, opts.Keys = addr, publicRead, ks
	if opts.Store == nil {
		opts.Store = newMemStore()
	}
	if opts.Queue == nil {
		opts.Queue = newFakeQueue()
	}
	if opts.Projects == nil {
		opts.Projects = &fakeProjects{}
	}
	return newTestServer(t, "", opts), ks
}

// call sends one request with the key as a bearer token ("" sends none).
func call(t *testing.T, h http.Handler, r *http.Request, key string) *httptest.ResponseRecorder {
	t.Helper()
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// guardedRoute is a route with its scope, and the status its handler
// gives when the guard lets the request through.
type guardedRoute struct {
	need keys.Scope
	req  func(t *testing.T) *http.Request
	pass int
}

func guardedRoutes() []guardedRoute {
	return []guardedRoute{
		{keys.Read, func(*testing.T) *http.Request { return httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil) }, http.StatusNotFound},
		// No retriever in accessServer: the handler answers 503.
		{keys.Read, func(*testing.T) *http.Request { return httptest.NewRequest(http.MethodGet, "/v1/search?q=x", nil) }, http.StatusServiceUnavailable},
		{keys.Write, func(t *testing.T) *http.Request {
			return multipartUpload(t, "/api/upload", "file", "notes.txt", "some notes")
		}, http.StatusAccepted},
		{keys.Write, func(*testing.T) *http.Request {
			return jsonRequest(http.MethodPost, "/v1/packages", `{"module":"example.com/m","version":"v1.0.0","package":"example.com/m","text":"package m"}`)
		}, http.StatusAccepted},
		// accessServer has no project: the handler answers 404.
		{keys.Write, func(*testing.T) *http.Request {
			return jsonRequest(http.MethodPut, "/v1/projects/team-a/sources", `{"sources":[]}`)
		}, http.StatusNotFound},
		{keys.Admin, func(*testing.T) *http.Request { return httptest.NewRequest(http.MethodGet, "/v1/keys", nil) }, http.StatusOK},
	}
}

func TestAccessRules(t *testing.T) {
	const pass = 0 // the handler ran
	keyFor := map[string]string{"none": "", "read": readKey, "write": writeKey, "admin": adminKey, "bad": badKey}
	// want[key] lists the answer for a read, write and admin route.
	column := map[keys.Scope]int{keys.Read: 0, keys.Write: 1, keys.Admin: 2}
	everyOpen := map[string][3]int{"none": {}, "read": {}, "write": {}, "admin": {}, "bad": {401, 401, 401}}
	cases := []struct {
		addr       string
		publicRead bool
		want       map[string][3]int
	}{
		{loopbackAddr, false, everyOpen},
		{loopbackAddr, true, everyOpen},
		{publicAddr, false, map[string][3]int{
			"none": {401, 401, 401}, "read": {pass, 403, 403}, "write": {pass, pass, 403}, "admin": {}, "bad": {401, 401, 401},
		}},
		{publicAddr, true, map[string][3]int{
			"none": {pass, 401, 401}, "read": {pass, 403, 403}, "write": {pass, pass, 403}, "admin": {}, "bad": {401, 401, 401},
		}},
	}
	for _, c := range cases {
		s, _ := accessServer(t, c.addr, c.publicRead, Options{})
		h := s.Routes()
		for keyName, want := range c.want {
			for _, route := range guardedRoutes() {
				req := route.req(t)
				w := call(t, h, req, keyFor[keyName])
				expect := want[column[route.need]]
				if expect == pass {
					expect = route.pass
				}
				if w.Code != expect {
					t.Errorf("%s, public_read=%v, key %s, %s route %s: status %d, want %d (body %q)",
						c.addr, c.publicRead, keyName, route.need, req.URL.Path, w.Code, expect, w.Body)
				}
			}
		}
	}
}

// Every guarded route is registered with its scope: on a public bind no
// key is 401, a key one scope too small is 403, and the right key passes.
func TestEveryRouteHasItsScope(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{ImagesDir: t.TempDir()})
	h := s.Routes()
	below := map[keys.Scope]string{keys.Write: readKey, keys.Admin: writeKey}
	exact := map[keys.Scope]string{keys.Read: readKey, keys.Write: writeKey, keys.Admin: adminKey}
	for _, r := range []struct {
		method, path string
		need         keys.Scope
	}{
		{http.MethodPost, "/api/chat/stream", keys.Read},
		{http.MethodGet, "/v1/sources/x", keys.Read},
		{http.MethodGet, "/v1/search?q=x", keys.Read},
		{http.MethodGet, "/images/a.png", keys.Read},
		{http.MethodPost, "/api/upload", keys.Write},
		{http.MethodPost, "/api/upload/image", keys.Write},
		{http.MethodPost, "/api/caption", keys.Write},
		{http.MethodPost, "/v1/packages", keys.Write},
		{http.MethodPut, "/v1/projects/team-a/sources", keys.Write},
		{http.MethodGet, "/v1/keys", keys.Admin},
		{http.MethodPost, "/v1/keys", keys.Admin},
		{http.MethodDelete, "/v1/keys/1", keys.Admin},
		{http.MethodPost, "/v1/projects", keys.Admin},
	} {
		if w := call(t, h, httptest.NewRequest(r.method, r.path, nil), ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a key: %d, want 401", r.method, r.path, w.Code)
		}
		if key, ok := below[r.need]; ok {
			if w := call(t, h, httptest.NewRequest(r.method, r.path, nil), key); w.Code != http.StatusForbidden {
				t.Errorf("%s %s with a key below %s: %d, want 403", r.method, r.path, r.need, w.Code)
			}
		}
		if w := call(t, h, httptest.NewRequest(r.method, r.path, nil), exact[r.need]); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
			t.Errorf("%s %s with a %s key: %d, want the handler to run", r.method, r.path, r.need, w.Code)
		}
	}
}

// A key that is sent is always checked: a wrong one is not quietly
// treated as no key, even where no key is needed.
func TestBadKeyIs401EvenOnLoopback(t *testing.T) {
	s, _ := accessServer(t, loopbackAddr, false, Options{})
	w := call(t, s.Routes(), httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil), badKey)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

// Keys in URLs end up in logs and browser history, and other headers are
// not the API's: a key there counts as no key.
func TestKeyOutsideAuthorizationHeaderIsIgnored(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/sources/x?key="+readKey, nil),
		httptest.NewRequest(http.MethodGet, "/v1/sources/x?access_token="+readKey, nil),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil)
			r.Header.Set("X-API-Key", readKey)
			return r
		}(),
	} {
		if w := call(t, h, r, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %v: status %d, want 401", r.URL, r.Header, w.Code)
		}
	}
}

func TestUnauthorizedAnswerHasWWWAuthenticate(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	for _, key := range []string{"", badKey} {
		w := call(t, h, httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil), key)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("key %q: status %d, WWW-Authenticate %q; want 401 and Bearer", key, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
}

// A database error while checking a key is a 500, not a 401: the client
// must not be told its key is wrong because the database is down.
func TestKeyCheckFailureIs500(t *testing.T) {
	s, ks := accessServer(t, publicAddr, false, Options{})
	ks.authErr = errors.New("connection refused")
	w := call(t, s.Routes(), httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil), readKey)
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "refused") {
		t.Fatalf("status %d, body %q; want a generic 500", w.Code, w.Body)
	}
}

func TestKeyNeverReachesTheLog(t *testing.T) {
	var buf bytes.Buffer
	q := newFakeQueue()
	q.err = errors.New("database is down")
	s, ks := accessServer(t, publicAddr, false, Options{Queue: q, Logger: slog.New(slog.NewJSONHandler(&buf, nil))})
	k, _ := ks.Authenticate(context.Background(), writeKey)

	w := call(t, s.Routes(), multipartUpload(t, "/api/upload", "file", "notes.txt", "some notes"), writeKey)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", w.Code)
	}
	log := buf.String()
	if !strings.Contains(log, fmt.Sprintf(`"key_id":%d`, k.ID)) {
		t.Errorf("log has no key_id %d:\n%s", k.ID, log)
	}
	if strings.Contains(log, writeKey) || strings.Contains(log, writeKey[:12]) {
		t.Errorf("log contains the key or its prefix:\n%s", log)
	}
}

func TestRateLimitIsPerKey(t *testing.T) {
	ks := newFakeKeys()
	const keyA = "gdr_key_a_000000000000000000000000000000000000000"
	const keyB = "gdr_key_b_000000000000000000000000000000000000000"
	ks.add(keyA, "a", keys.Read)
	ks.add(keyB, "b", keys.Read)
	s := newTestServer(t, "", Options{Store: newMemStore(), Queue: newFakeQueue(), Keys: ks, HTTPAddr: loopbackAddr, RateLimitPerMin: 2})
	h := s.Routes()
	send := func(key string) int {
		r := httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil)
		r.RemoteAddr = "192.0.2.1:1234"
		return call(t, h, r, key).Code
	}
	send(keyA)
	send(keyA)
	if got := send(keyA); got != http.StatusTooManyRequests {
		t.Fatalf("key A, third request: %d, want 429", got)
	}
	if got := send(keyB); got == http.StatusTooManyRequests {
		t.Error("key B was limited by key A's requests")
	}
	if got := send(""); got == http.StatusTooManyRequests {
		t.Error("a request without a key was limited by key A's requests")
	}
}

// Probes and the page carry no key, so they need none, and a key sent to
// them is not checked.
func TestHealthAndChatPageNeedNoKey(t *testing.T) {
	s, _ := accessServer(t, publicAddr, false, Options{})
	h := s.Routes()
	for _, path := range []string{"/healthz", "/readyz", "/chat"} {
		for _, key := range []string{"", badKey} {
			if w := call(t, h, httptest.NewRequest(http.MethodGet, path, nil), key); w.Code != http.StatusOK {
				t.Errorf("%s with key %q: status %d, want 200", path, key, w.Code)
			}
		}
	}
}

// Without a database there are no keys to check: the header is ignored.
// A public bind then stays closed (fail closed), a loopback bind open.
func TestWithoutDatabaseKeysAreIgnored(t *testing.T) {
	for _, c := range []struct {
		addr string
		want int
	}{
		{loopbackAddr, http.StatusServiceUnavailable}, // the handler: no queue
		{publicAddr, http.StatusUnauthorized},
	} {
		s := newTestServer(t, "", Options{HTTPAddr: c.addr})
		w := call(t, s.Routes(), httptest.NewRequest(http.MethodGet, "/v1/sources/x", nil), badKey)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.addr, w.Code, c.want)
		}
	}
}

// logLines decodes every JSON log record with the message msg.
func logLines(t *testing.T, buf *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// An operator must be able to see from the log whether the server is
// open: a loopback bind (or a same-host proxy in front of one) needs no key.
func TestAccessModeIsLogged(t *testing.T) {
	for _, c := range []struct {
		addr                     string
		publicRead, keysRequired bool
	}{
		{loopbackAddr, false, false},
		{publicAddr, false, true},
		{publicAddr, true, true},
	} {
		var buf bytes.Buffer
		newTestServer(t, "", Options{HTTPAddr: c.addr, PublicRead: c.publicRead, Keys: newFakeKeys(), Logger: slog.New(slog.NewJSONHandler(&buf, nil))})
		lines := logLines(t, &buf, "http access")
		if len(lines) != 1 || lines[0]["keys_required"] != c.keysRequired || lines[0]["public_read"] != c.publicRead {
			t.Errorf("%s public_read=%v: access lines %v, want keys_required=%v", c.addr, c.publicRead, lines, c.keysRequired)
		}
	}
}

// On a public bind without a database no key can be checked, so only
// PUBLIC_READ routes work: the log says why everything else is 401.
func TestPublicBindWithoutKeyStoreWarns(t *testing.T) {
	for _, c := range []struct {
		addr string
		warn bool
	}{{publicAddr, true}, {loopbackAddr, false}} {
		var buf bytes.Buffer
		newTestServer(t, "", Options{HTTPAddr: c.addr, Logger: slog.New(slog.NewJSONHandler(&buf, nil))})
		if got := len(logLines(t, &buf, "API keys can't be checked without a database")) == 1; got != c.warn {
			t.Errorf("%s: warning logged = %v, want %v\n%s", c.addr, got, c.warn, buf.String())
		}
	}
}

func TestChatPageSaysKeyNeeded(t *testing.T) {
	for _, c := range []struct {
		addr       string
		publicRead bool
		notice     bool
	}{
		{publicAddr, false, true},
		{publicAddr, true, false},
		{loopbackAddr, false, false},
	} {
		s, _ := accessServer(t, c.addr, c.publicRead, Options{})
		w := call(t, s.Routes(), httptest.NewRequest(http.MethodGet, "/chat", nil), "")
		if got := strings.Contains(w.Body.String(), "This server needs an API key"); got != c.notice {
			t.Errorf("%s public_read=%v: notice shown = %v, want %v", c.addr, c.publicRead, got, c.notice)
		}
	}
}
