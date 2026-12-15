package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

// pushServer is a loopback server with a project "team-a" that knows the
// sources in known.
func pushServer(t *testing.T, opts Options, known ...string) (http.Handler, *fakeQueue, *fakeProjects) {
	t.Helper()
	q := newFakeQueue()
	ps := &fakeProjects{names: map[string]bool{"team-a": true}, known: known}
	opts.HTTPAddr, opts.Store, opts.Queue, opts.Projects = loopbackAddr, newMemStore(), q, ps
	return newTestServer(t, "", opts).Routes(), q, ps
}

func pushBody(t *testing.T, module, version, pkg, text string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"module": module, "version": version, "package": pkg, "text": text})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func push(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, jsonRequest(http.MethodPost, "/v1/packages", body), "")
}

func setSources(t *testing.T, h http.Handler, project, body string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, jsonRequest(http.MethodPut, "/v1/projects/"+project+"/sources", body), "")
}

func TestPushPackageQueues(t *testing.T) {
	h, q, _ := pushServer(t, Options{})
	const name = "example.com/m@v1.2.3/sub"
	w := push(t, h, pushBody(t, "example.com/m", "v1.2.3", "example.com/m/sub", "package sub"))
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body %q; want 202", w.Code, w.Body)
	}
	if got, want := decode[uploadQueued](t, w), (uploadQueued{Source: name, JobID: 42, Status: "queued", StatusURL: "/v1/sources/" + name}); got != want {
		t.Errorf("body = %+v, want %+v", got, want)
	}
	if q.packages[name] != "package sub" {
		t.Errorf("queued packages = %v, want the text under %s", q.packages, name)
	}
}

func TestPushPackageUnchangedIs200(t *testing.T) {
	h, q, _ := pushServer(t, Options{})
	q.unchanged = true
	w := push(t, h, pushBody(t, "example.com/m", "v1.2.3", "example.com/m", "package m"))
	if want := `{"source":"example.com/m@v1.2.3","status":"indexed"}` + "\n"; w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("status = %d, body %q; want 200 %q", w.Code, w.Body, want)
	}
}

// The client learns which field is wrong.
func TestPushPackageInvalidIs400(t *testing.T) {
	h, q, _ := pushServer(t, Options{})
	for body, want := range map[string]string{
		pushBody(t, "example.com/m", "1.2.3", "example.com/m", "x"):      "version",
		pushBody(t, "example.com/m", "v1.2.3", "example.com/other", "x"): "example.com/other",
		pushBody(t, "../x", "v1.2.3", "../x", "x"):                       "../x",
		`{"module":"example.com/m","surprise":1}`:                        "invalid JSON body",
		`not json`: "invalid JSON body",
		pushBody(t, "example.com/m", "v1.2.3", "example.com/m", "x") + "{}": "one object",
	} {
		if w := push(t, h, body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: status %d, body %q; want 400 naming %q", body, w.Code, w.Body, want)
		}
	}
	if len(q.packages) != 0 {
		t.Errorf("queued %v, want nothing", q.packages)
	}
}

// The text limit is the documented one; the body limit leaves room for
// JSON escapes and stops a body that would not be read at all.
func TestPushPackageTooLargeIs413(t *testing.T) {
	h, _, _ := pushServer(t, Options{})
	const max = 10 << 20
	of := func(text string) string { return pushBody(t, "example.com/m", "v1.2.3", "example.com/m", text) }
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"10 MiB of text":         {of(strings.Repeat("a", max)), http.StatusAccepted},
		"one byte more":          {of(strings.Repeat("a", max+1)), http.StatusRequestEntityTooLarge},
		"a body over the limit":  {of(strings.Repeat("a", 13<<20)), http.StatusRequestEntityTooLarge},
		"padding after the text": {of("x") + strings.Repeat(" ", 12<<20), http.StatusRequestEntityTooLarge},
	} {
		w := push(t, h, c.body)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", name, w.Code, c.want)
		}
		if c.want == http.StatusRequestEntityTooLarge && w.Body.String() != "package docs over 10 MiB\n" {
			t.Errorf("%s: body %q, want the limit named", name, w.Body)
		}
	}
}

// A tokenizer's docs can hold "<|im_start|>": docs are data, and one
// match must not block a push. The same text is blocked as an upload.
func TestPushPackageIsNotScannedForInjection(t *testing.T) {
	h, _, _ := pushServer(t, Options{})
	const text = "package tok\n\nconst Start = \"<|im_start|>\""
	if w := call(t, h, multipartUpload(t, "/api/upload", "file", "a.txt", text), ""); w.Code != http.StatusBadRequest {
		t.Fatalf("upload of the text: status %d, want 400 (the filter must know it)", w.Code)
	}
	if w := push(t, h, pushBody(t, "example.com/tok", "v1.0.0", "example.com/tok", text)); w.Code != http.StatusAccepted {
		t.Fatalf("push: status %d, body %q; want 202", w.Code, w.Body)
	}
}

func TestPushPackageWritesNothingToDisk(t *testing.T) {
	dir := t.TempDir()
	h, _, _ := pushServer(t, Options{ProcessedDir: dir})
	if w := push(t, h, pushBody(t, "example.com/m", "v1.2.3", "example.com/m", "package m")); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("processed dir has %v (%v), want nothing", entries, err)
	}
}

func TestPushNeedsDatabaseAndJSON(t *testing.T) {
	bare := newTestServer(t, "", Options{HTTPAddr: loopbackAddr}).Routes()
	h, _, _ := pushServer(t, Options{})
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/packages", pushBody(t, "example.com/m", "v1.2.3", "example.com/m", "x")},
		{http.MethodPut, "/v1/projects/team-a/sources", `{"sources":[]}`},
	} {
		if w := call(t, bare, jsonRequest(r.method, r.path, r.body), ""); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without a database: status %d, want 503", r.path, w.Code)
		}
		req := jsonRequest(r.method, r.path, r.body)
		req.Header.Set("Content-Type", "text/plain")
		if w := call(t, h, req, ""); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s as text/plain: status %d, want 415", r.path, w.Code)
		}
	}
}

func TestPushErrorIs500(t *testing.T) {
	logger, buf := captureLogs(slog.LevelInfo)
	h, q, _ := pushServer(t, Options{Logger: logger})
	q.err = errors.New("dial tcp db.internal:5432: connection refused")
	w := push(t, h, pushBody(t, "example.com/m", "v1.2.3", "example.com/m", "x"))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "db.internal") {
		t.Fatalf("status = %d, body %q; want a generic 500", w.Code, w.Body)
	}
	if !strings.Contains(buf.String(), "db.internal") {
		t.Errorf("the cause is not in the log: %s", buf)
	}
}

// A set may mix packages with any other source, like a corpus file.
func TestSetProjectSources(t *testing.T) {
	h, _, ps := pushServer(t, Options{}, "example.com/m@v1.2.3", "sync.txt")
	w := setSources(t, h, "team-a", `{"sources":["example.com/m@v1.2.3","sync.txt"]}`)
	if want := `{"project":"team-a","sources":2,"not_indexed":0}` + "\n"; w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("status = %d, body %q; want 200 %q", w.Code, w.Body, want)
	}
	if got := ps.sets["team-a"]; !slices.Equal(got, []string{"example.com/m@v1.2.3", "sync.txt"}) {
		t.Errorf("set = %v", got)
	}
}

// An empty list empties the project, but only when it is sent: a body
// that forgot the field must not.
func TestSetProjectSourcesNeedsTheList(t *testing.T) {
	h, _, ps := pushServer(t, Options{})
	for _, body := range []string{`{}`, `{"sources":null}`} {
		if w := setSources(t, h, "team-a", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, w.Code)
		}
	}
	if _, set := ps.sets["team-a"]; set {
		t.Fatal("a body without the list changed the project")
	}
	if w := setSources(t, h, "team-a", `{"sources":[]}`); w.Code != http.StatusOK || ps.sets["team-a"] == nil {
		t.Errorf("empty list: status %d, sets %v; want 200 and an empty set", w.Code, ps.sets)
	}
}

func TestSetProjectSourcesUnknownNamesIs400(t *testing.T) {
	h, _, ps := pushServer(t, Options{}, "sync.txt")
	names := []string{"sync.txt"}
	for i := range 23 {
		names = append(names, fmt.Sprintf("missing-%02d", i))
	}
	b, err := json.Marshal(map[string][]string{"sources": names})
	if err != nil {
		t.Fatal(err)
	}
	w := setSources(t, h, "team-a", string(b))
	body := w.Body.String()
	if w.Code != http.StatusBadRequest || strings.Count(body, "missing-") != 20 || !strings.Contains(body, "3 more") || strings.Contains(body, "sync.txt") {
		t.Fatalf("status = %d, body %q; want 400 with 20 of the 23 unknown names", w.Code, body)
	}
	if len(ps.sets) != 0 {
		t.Errorf("sets = %v, want no change", ps.sets)
	}
	// Postgres would reject NUL with a server error.
	if w := setSources(t, h, "team-a", `{"sources":["a\u0000b"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("name with NUL: status %d, want 400", w.Code)
	}
}

func TestSetProjectSourcesUnknownProjectIs404(t *testing.T) {
	h, _, _ := pushServer(t, Options{})
	w := setSources(t, h, "nope", `{"sources":[]}`)
	if want := "project not found: create it with POST /v1/projects (admin key)\n"; w.Code != http.StatusNotFound || w.Body.String() != want {
		t.Fatalf("status = %d, body %q; want 404 %q", w.Code, w.Body, want)
	}
	if w := setSources(t, h, "a%00b", `{"sources":[]}`); w.Code != http.StatusBadRequest {
		t.Errorf("a name no project can have: status %d, want 400", w.Code)
	}
}

func TestSetProjectSourcesTooManyIs400(t *testing.T) {
	h, _, ps := pushServer(t, Options{}, "a.txt")
	list := func(n int) string {
		return `{"sources":["a.txt"` + strings.Repeat(`,"a.txt"`, n-1) + `]}`
	}
	if w := setSources(t, h, "team-a", list(5001)); w.Code != http.StatusBadRequest || len(ps.sets) != 0 {
		t.Errorf("5001 names: status %d, want 400 and no change", w.Code)
	}
	if w := setSources(t, h, "team-a", list(5000)); w.Code != http.StatusOK {
		t.Errorf("5000 names: status %d, want 200", w.Code)
	}
}
