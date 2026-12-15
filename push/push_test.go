package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/config"
	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/keys"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/Hakim-CS/go-docs-rag/web"
)

const testKey = "gdr_testkey_000000000000000000000000000000000000"

// testModule copies the test modules to a temporary folder and returns
// app's folder. The real go command runs on them, offline.
func testModule(t *testing.T) string {
	t.Helper()
	for k, v := range map[string]string{"GOFLAGS": "-mod=mod", "GOPROXY": "off", "GOWORK": "off", "GOTOOLCHAIN": "local"} {
		t.Setenv(k, v)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "app")
}

// recorded holds the go command's real output on the unchanged app module.
var recorded = map[string][]byte{}

// recordedModule is testModule for a test about the server's answers: the
// go command runs once per package for all of them, since each go doc
// takes a quarter of a second.
func recordedModule(t *testing.T) string {
	t.Helper()
	dir, real := testModule(t), runGo
	stubGo(t, func(args []string) ([]byte, error) {
		key := strings.Join(args, " ")
		if out, ok := recorded[key]; ok {
			return out, nil
		}
		out, err := real(t.Context(), dir, args...)
		if err == nil {
			recorded[key] = out
		}
		return out, err
	})
	return dir
}

// stubGo replaces the go command for one test.
func stubGo(t *testing.T, fn func(args []string) ([]byte, error)) {
	t.Helper()
	real := runGo
	t.Cleanup(func() { runGo = real })
	runGo = func(_ context.Context, _ string, args ...string) ([]byte, error) { return fn(args) }
}

// request is one request the fake server got.
type request struct {
	method, path, auth, raw string
	pkg                     struct{ Module, Version, Package, Text string }
	sources                 []string
}

// fakeServer answers like the push API: every package is queued and
// named "stored:<package>", so a test can tell the server's names from
// ones the client makes up. answer, when set, may answer instead.
type fakeServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
	answer   func(w http.ResponseWriter, r request) bool
}

func newFakeServer(t *testing.T, answer func(w http.ResponseWriter, r request) bool) *fakeServer {
	t.Helper()
	f := &fakeServer{answer: answer}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		req := request{method: r.Method, path: r.URL.RequestURI(), auth: r.Header.Get("Authorization"), raw: string(body)}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s: Content-Type %q", r.Method, r.URL, r.Header.Get("Content-Type"))
		}
		var set struct{ Sources []string }
		if r.Method == http.MethodPut {
			err = json.Unmarshal(body, &set)
			req.sources = set.Sources
		} else {
			err = json.Unmarshal(body, &req.pkg)
		}
		if err != nil {
			t.Errorf("%s %s: %v in %q", r.Method, r.URL, err, body)
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()
		if f.answer != nil && f.answer(w, req) {
			return
		}
		if r.Method == http.MethodPut {
			writeJSON(w, http.StatusOK, map[string]any{"project": "team-a", "sources": len(set.Sources), "not_indexed": 2})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"source": "stored:" + req.pkg.Package, "job_id": 1, "status": "queued"})
	}))
	t.Cleanup(f.Close)
	return f
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// posts returns the pushed packages by path, and puts the project calls.
func (f *fakeServer) posts() map[string]request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]request{}
	for _, r := range f.requests {
		if r.method == http.MethodPost {
			out[r.pkg.Package] = r
		}
	}
	return out
}

func (f *fakeServer) puts() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(f.requests), func(r request) bool { return r.method != http.MethodPut })
}

func (f *fakeServer) run(t *testing.T, dir string) (Summary, string, error) {
	t.Helper()
	var out bytes.Buffer
	sum, err := Run(t.Context(), Options{Dir: dir, ServerURL: f.URL, Project: "team-a", Client: f.Client(), Out: &out})
	return sum, out.String(), err
}

func paths(pkgs []goPackage) []string {
	var out []string
	for _, p := range pkgs {
		out = append(out, p.ImportPath)
	}
	return out
}

// Test imports count, from a package's own tests and from its external
// ones. The standard library and the module's own packages don't.
func TestListDirectImports(t *testing.T) {
	pkgs, err := listPackages(t.Context(), testModule(t), false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"example.com/lib", "example.com/lib/exttest", "example.com/lib/internalonly", "example.com/lib/sub", "example.com/lib/testonly"}
	if got := paths(pkgs); !slices.Equal(got, want) {
		t.Errorf("packages = %v, want %v", got, want)
	}
}

func TestListTransitive(t *testing.T) {
	pkgs, err := listPackages(t.Context(), testModule(t), true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"example.com/lib", "example.com/lib/deep", "example.com/lib/exttest", "example.com/lib/internalonly", "example.com/lib/sub", "example.com/lib/testonly"}
	if got := paths(pkgs); !slices.Equal(got, want) {
		t.Errorf("packages = %v, want %v", got, want)
	}
}

// A dependency rebuilt for a test is listed as "path [p.test]": it is the
// same package. "C" is an import that go list never describes.
func TestListDropsTestVariantsAndCgo(t *testing.T) {
	stubGo(t, func([]string) ([]byte, error) {
		return []byte(`
{"ImportPath":"unsafe","Standard":true}
{"ImportPath":"example.com/dep","Module":{"Path":"example.com/dep","Version":"v1.2.3"}}
{"ImportPath":"example.com/app","Module":{"Path":"example.com/app","Main":true},"Imports":["C","unsafe","example.com/dep"]}
{"ImportPath":"example.com/dep [example.com/app.test]","Module":{"Path":"example.com/dep","Version":"v1.2.3"}}
{"ImportPath":"example.com/app [example.com/app.test]","Module":{"Path":"example.com/app","Main":true},"Imports":["C","unsafe","example.com/dep [example.com/app.test]"]}
`), nil
	})
	for _, transitive := range []bool{false, true} {
		pkgs, err := listPackages(t.Context(), ".", transitive)
		if err != nil {
			t.Fatal(err)
		}
		if got := paths(pkgs); !slices.Equal(got, []string{"example.com/dep"}) {
			t.Errorf("transitive=%v: packages = %q, want example.com/dep once", transitive, got)
		}
	}
}

// go list succeeds with a warning when nothing matches (an empty module,
// the wrong folder, build tags that exclude every file). Pushing "no
// dependencies" from there would empty the project.
func TestPushStopsWhenThereAreNoPackages(t *testing.T) {
	testModule(t) // for the environment
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/empty\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer(t, nil)
	if _, _, err := f.run(t, dir); err == nil || !strings.Contains(err.Error(), "no Go packages") {
		t.Errorf("err = %v, want one that says there are no packages", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("requests = %+v, want none", f.requests)
	}
}

// A module that uses only the standard library has an empty set: [] on
// the wire, since the server refuses null.
func TestPushModuleWithoutDependencies(t *testing.T) {
	dir := filepath.Join(filepath.Dir(testModule(t)), "lib")
	f := newFakeServer(t, nil)
	sum, _, err := f.run(t, dir)
	if err != nil || sum != (Summary{}) {
		t.Fatalf("Run = %+v, %v; want an empty summary", sum, err)
	}
	if puts := f.puts(); len(puts) != 1 || strings.TrimSpace(puts[0].raw) != `{"sources":[]}` {
		t.Errorf("puts = %+v, want one with an empty list", puts)
	}
}

// go list explains what is wrong (here: no module) on stderr.
func TestPushReportsWhatGoListSays(t *testing.T) {
	testModule(t)
	f := newFakeServer(t, nil)
	if _, _, err := f.run(t, t.TempDir()); err == nil || !strings.Contains(err.Error(), "main module") {
		t.Errorf("err = %v, want go list's own message", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("requests = %+v, want none", f.requests)
	}
}

func TestPushUploadsThenSetsProject(t *testing.T) {
	f := newFakeServer(t, nil)
	sum, out, err := f.run(t, testModule(t))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := (Summary{Found: 5, Queued: 4, NoAPI: 1}); sum != want {
		t.Errorf("summary = %+v, want %+v", sum, want)
	}
	if want := "found 5, queued 4, unchanged 0, no API 1, failed 0; project team-a: 4 sources, 2 not indexed yet\n"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	lib := f.posts()["example.com/lib"]
	if lib.path != "/v1/packages" || lib.pkg.Module != "example.com/lib" || !strings.Contains(lib.pkg.Text, "func One() int\n    One returns 1.") {
		t.Errorf("lib was pushed as %+v, want its go doc text", lib)
	}
	// Go's JSON escapes "<" to six bytes by default, and the server
	// limits the body.
	if !strings.Contains(lib.raw, "<-chan int") {
		t.Errorf("body = %s, want < unescaped", lib.raw)
	}
	if len(f.requests) == 0 {
		t.Fatal("no requests")
	}
	last := f.requests[len(f.requests)-1]
	want := []string{"stored:example.com/lib", "stored:example.com/lib/exttest", "stored:example.com/lib/sub", "stored:example.com/lib/testonly"}
	if len(f.puts()) != 1 || last.method != http.MethodPut || last.path != "/v1/projects/team-a/sources" || !slices.Equal(last.sources, want) {
		t.Errorf("last request = %+v, want one PUT with the server's names", last)
	}
}

func TestPushCountsUnchanged(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r request) bool {
		if r.pkg.Package != "example.com/lib" {
			return false
		}
		writeJSON(w, http.StatusOK, map[string]any{"source": "stored:example.com/lib", "status": "indexed"})
		return true
	})
	sum, _, err := f.run(t, recordedModule(t))
	if want := (Summary{Found: 5, Queued: 3, Unchanged: 1, NoAPI: 1}); err != nil || sum != want {
		t.Errorf("Run = %+v, %v; want %+v", sum, err, want)
	}
	if puts := f.puts(); len(puts) != 1 || len(puts[0].sources) != 4 {
		t.Errorf("puts = %+v, want the unchanged package in the set too", puts)
	}
}

func TestPushSkipsPackagesWithoutAPI(t *testing.T) {
	f := newFakeServer(t, nil)
	if _, _, err := f.run(t, recordedModule(t)); err != nil {
		t.Fatal(err)
	}
	posts := f.posts()
	if _, pushed := posts["example.com/lib/internalonly"]; pushed || len(posts) != 4 {
		t.Errorf("pushed %d packages, internalonly %v; want the 4 that export something", len(posts), pushed)
	}
}

func TestVersionComesFromGoMod(t *testing.T) {
	stubGo(t, func(args []string) ([]byte, error) {
		if args[0] == "doc" {
			return []byte("package dep\n\nFUNCTIONS\n\nfunc F()\n"), nil
		}
		return []byte(`
{"ImportPath":"example.com/app","Module":{"Path":"example.com/app","Main":true},"Imports":["example.com/dep/sub"]}
{"ImportPath":"example.com/dep/sub","Module":{"Path":"example.com/dep","Version":"v1.2.3"}}
`), nil
	})
	f := newFakeServer(t, nil)
	if _, _, err := f.run(t, "."); err != nil {
		t.Fatal(err)
	}
	if p := f.posts()["example.com/dep/sub"].pkg; p.Module != "example.com/dep" || p.Version != "v1.2.3" {
		t.Errorf("pushed %+v, want module example.com/dep at v1.2.3", p)
	}
}

// go.mod's version says nothing about a replaced module's code, so the
// docs' own hash names it. Only the changed package gets a new name.
func TestReplacedModuleIsNamedByContent(t *testing.T) {
	dir := testModule(t)
	push := func() map[string]request {
		f := newFakeServer(t, nil)
		if _, out, err := f.run(t, dir); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return f.posts()
	}
	before := push()
	libFile := filepath.Join(dir, "..", "lib", "lib.go")
	src, err := os.ReadFile(libFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(libFile, bytes.Replace(src, []byte("One returns 1."), []byte("One returns one."), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	after := push()

	v1, v2 := before["example.com/lib"].pkg.Version, after["example.com/lib"].pkg.Version
	if !regexp.MustCompile(`^replaced-[0-9a-f]{12}$`).MatchString(v1) || v1 == v2 {
		t.Errorf("versions %q then %q, want two different replaced-<12 hex>", v1, v2)
	}
	if s1, s2 := before["example.com/lib/sub"].pkg.Version, after["example.com/lib/sub"].pkg.Version; s1 != s2 {
		t.Errorf("sub did not change, but its version went from %q to %q", s1, s2)
	}
}

// After a failure the project keeps its last good set; the other packages
// are still pushed, so the next run has less to do.
func TestPushKeepsProjectWhenAnUploadFails(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r request) bool {
		if r.pkg.Package != "example.com/lib" {
			return false
		}
		http.Error(w, "queueing the package failed", http.StatusInternalServerError)
		return true
	})
	sum, out, err := f.run(t, recordedModule(t))
	if err == nil || !strings.Contains(err.Error(), "team-a") {
		t.Errorf("err = %v, want one that names the project", err)
	}
	if want := (Summary{Found: 5, Queued: 3, NoAPI: 1, Failed: 1}); sum != want {
		t.Errorf("summary = %+v, want %+v", sum, want)
	}
	if puts := f.puts(); len(puts) != 0 {
		t.Errorf("puts = %+v, want none", puts)
	}
	if !strings.Contains(out, "example.com/lib: 500 Internal Server Error: queueing the package failed\n") || !strings.Contains(out, "failed 1") {
		t.Errorf("output = %q, want the package, the server's message and the count", out)
	}
}

func TestPushKeepsProjectWhenGoDocFails(t *testing.T) {
	dir := recordedModule(t)
	real := runGo
	stubGo(t, func(args []string) ([]byte, error) {
		if slices.Contains(args, "example.com/lib/sub") {
			return nil, errors.New("go doc: exit status 1: cannot find\n\tpackage")
		}
		return real(t.Context(), dir, args...)
	})
	f := newFakeServer(t, nil)
	sum, out, err := f.run(t, dir)
	if want := (Summary{Found: 5, Queued: 3, NoAPI: 1, Failed: 1}); err == nil || sum != want {
		t.Errorf("Run = %+v, %v; want %+v and an error", sum, err, want)
	}
	if puts := f.puts(); len(puts) != 0 {
		t.Errorf("puts = %+v, want none", puts)
	}
	if !strings.Contains(out, "example.com/lib/sub: go doc: exit status 1: cannot find package\n") {
		t.Errorf("output = %q, want the failure on one line", out)
	}
}

// The uploads worked but the project can't be set: the client says why.
func TestPushFailsWhenTheProjectIsMissing(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r request) bool {
		if r.method != http.MethodPut {
			return false
		}
		http.Error(w, "project not found: create it with POST /v1/projects (admin key)", http.StatusNotFound)
		return true
	})
	if _, _, err := f.run(t, recordedModule(t)); err == nil || !strings.Contains(err.Error(), "create it with POST /v1/projects") {
		t.Errorf("err = %v, want the server's hint", err)
	}
}

// A login page or a proxy can answer 200 (or redirect to a page that
// does) without any server behind it: that is not a pushed package.
func TestPushNeedsTheServersAnswer(t *testing.T) {
	for name, answer := range map[string]func(w http.ResponseWriter, r request) bool{
		"200 with a page": func(w http.ResponseWriter, _ request) bool {
			_, _ = io.WriteString(w, "<html>log in</html>")
			return true
		},
		"200 with other JSON": func(w http.ResponseWriter, _ request) bool {
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
			return true
		},
		"redirect": func(w http.ResponseWriter, _ request) bool {
			w.Header().Set("Location", "/login")
			w.WriteHeader(http.StatusFound)
			return true
		},
	} {
		f := newFakeServer(t, answer)
		sum, _, err := f.run(t, recordedModule(t))
		if err == nil || sum.Failed != 4 || len(f.puts()) != 0 {
			t.Errorf("%s: %+v, %v, %d puts; want 4 failures and no put", name, sum, err, len(f.puts()))
		}
		for _, r := range f.requests {
			if r.path != "/v1/packages" {
				t.Errorf("%s: the client went to %s", name, r.path)
			}
		}
	}
}

func TestPushRetriesAfter429(t *testing.T) {
	limited := false
	f := newFakeServer(t, func(w http.ResponseWriter, _ request) bool {
		if limited {
			return false
		}
		limited = true
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return true
	})
	start := time.Now()
	sum, out, err := f.run(t, recordedModule(t))
	if want := (Summary{Found: 5, Queued: 4, NoAPI: 1}); err != nil || sum != want {
		t.Fatalf("Run = %+v, %v; want %+v", sum, err, want)
	}
	if time.Since(start) < time.Second || !strings.Contains(out, "waiting 1s") {
		t.Errorf("took %v, output %q; want a wait of 1s that the output mentions", time.Since(start), out)
	}
	// 4 packages, one of them twice, and the project.
	if len(f.requests) != 6 || f.requests[0].raw != f.requests[1].raw {
		t.Errorf("%d requests, want 6, the second with the body of the first", len(f.requests))
	}
}

func TestPushGivesUpAfterFiveTries(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r request) bool {
		if r.pkg.Package != "example.com/lib" {
			return false
		}
		w.Header().Set("Retry-After", "0")
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return true
	})
	sum, out, err := f.run(t, recordedModule(t))
	if err == nil || sum.Failed != 1 || !strings.Contains(out, "example.com/lib: 429") {
		t.Errorf("Run = %+v, %v, output %q; want one failure with 429", sum, err, out)
	}
	tries := 0
	for _, r := range f.requests {
		if r.pkg.Package == "example.com/lib" {
			tries++
		}
	}
	if tries != 5 {
		t.Errorf("%d tries, want 5", tries)
	}
}

func TestRetryAfter(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"1": time.Second, "0": 0, "60": time.Minute,
		"3600": 2 * time.Minute, "9223372036854775807": 2 * time.Minute,
		"": 30 * time.Second, "-1": 30 * time.Second, "Wed, 21 Oct 2026 07:28:00 GMT": 30 * time.Second,
	} {
		if got := retryAfter(header); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", header, got, want)
		}
	}
}

// Ctrl-C during a wait ends the push at once, with nothing half done.
func TestPushStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	f := newFakeServer(t, func(w http.ResponseWriter, _ request) bool {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		time.AfterFunc(50*time.Millisecond, cancel)
		return true
	})
	start := time.Now()
	_, err := Run(ctx, Options{Dir: recordedModule(t), ServerURL: f.URL, Project: "team-a", Client: f.Client(), Out: io.Discard})
	if !errors.Is(err, context.Canceled) || time.Since(start) > 20*time.Second {
		t.Errorf("err = %v after %v, want context.Canceled at once", err, time.Since(start))
	}
	if len(f.requests) != 1 {
		t.Errorf("%d requests, want 1", len(f.requests))
	}
}

func TestPushSendsKeyOnlyInHeader(t *testing.T) {
	// One failure, so the output has an error line too.
	f := newFakeServer(t, func(w http.ResponseWriter, r request) bool {
		if r.pkg.Package == "example.com/lib" {
			http.Error(w, "no", http.StatusInternalServerError)
			return true
		}
		return false
	})
	dir := recordedModule(t)
	var out bytes.Buffer
	_, err := Run(t.Context(), Options{Dir: dir, ServerURL: f.URL, Project: "team-a", Key: testKey, Client: f.Client(), Out: &out})
	if err == nil || strings.Contains(err.Error()+out.String(), testKey) {
		t.Errorf("err %v, output %q; want a failure without the key", err, out.String())
	}
	for _, r := range f.requests {
		if r.auth != "Bearer "+testKey || strings.Contains(r.path+r.raw, testKey) {
			t.Errorf("%s %s: Authorization %q; want the key there and nowhere else", r.method, r.path, r.auth)
		}
	}
	// A loopback server needs no key: send no empty one.
	f = newFakeServer(t, nil)
	if _, _, err := f.run(t, dir); err != nil || f.requests[0].auth != "" {
		t.Errorf("without a key: err %v, Authorization %q; want no header", err, f.requests[0].auth)
	}
}

// The fake server above only proves the client agrees with the test. This
// one is the real API on a real database, with keys required.
func TestPushToTheRealServer(t *testing.T) {
	ctx := t.Context()
	pool, err := db.Open(ctx, dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ks, ps := keys.New(pool), projects.New(pool)
	raw, _, err := ks.Create(ctx, "ci", keys.Write)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Create(ctx, "team-a"); err != nil {
		t.Fatal(err)
	}
	s, err := web.New(llm.New(config.Config{}), nil, nil, web.Options{
		HTTPAddr: "0.0.0.0:8080", Queue: jobs.NewQueue(pool, "test"), Keys: ks, Projects: ps,
		RateLimitPerMin: 100, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Routes())
	t.Cleanup(srv.Close)

	var out bytes.Buffer
	o := Options{Dir: testModule(t), ServerURL: srv.URL + "/", Project: "team-a", Key: raw, Client: srv.Client(), Out: &out}
	for range 2 {
		sum, err := Run(ctx, o)
		if want := (Summary{Found: 5, Queued: 4, NoAPI: 1}); err != nil || sum != want {
			t.Fatalf("Run = %+v, %v; want %+v\n%s", sum, err, want, out.String())
		}
	}
	if c, err := ps.Counts(ctx, "team-a"); err != nil || c != (projects.Counts{Sources: 4, NotIndexed: 4}) {
		t.Errorf("project has %+v (%v), want the 4 packages, not indexed yet", c, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sources WHERE name ~ '^example\.com/lib@replaced-[0-9a-f]{12}(/(sub|testonly|exttest))?$'`).Scan(&n); err != nil || n != 4 {
		t.Errorf("%d sources have a package's name (%v), want 4", n, err)
	}
}
