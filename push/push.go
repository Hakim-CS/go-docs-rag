// Package push sends the docs of a Go module's dependencies to the
// server and makes them a project's whole set of sources. It runs where
// the module builds (a developer's machine or CI), because it asks the go
// command for the packages and their docs: so the versions are go.mod's,
// and private modules need no access from the server.
package push

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxTries = 5
	// maxWait bounds one wait for the rate limit, whatever the server
	// asks for; defaultWait is for a 429 that doesn't say.
	maxWait     = 2 * time.Minute
	defaultWait = 30 * time.Second
)

// Options says what to push, and where.
type Options struct {
	Dir        string // a folder in the module
	ServerURL  string
	Project    string
	Key        string // sent as a Bearer token; empty sends no header
	Transitive bool   // also the dependencies of the dependencies
	Client     *http.Client
	Out        io.Writer // progress and the summary; never the key
}

// Summary counts packages by what happened to them.
type Summary struct {
	Found, Queued, Unchanged int
	NoAPI                    int // nothing exported, so not pushed
	Failed                   int
}

func (s Summary) String() string {
	return fmt.Sprintf("found %d, queued %d, unchanged %d, no API %d, failed %d", s.Found, s.Queued, s.Unchanged, s.NoAPI, s.Failed)
}

// Run pushes every package, then sets the project to exactly the pushed
// ones. If any package fails it pushes the rest but leaves the project
// alone, so the project never loses docs to a bad run, and returns an
// error.
func Run(ctx context.Context, o Options) (Summary, error) {
	pkgs, err := listPackages(ctx, o.Dir, o.Transitive)
	if err != nil {
		return Summary{}, err
	}
	c := newClient(o)
	sum := Summary{Found: len(pkgs)}
	names := []string{} // not nil: the server refuses null as a missing list
	for _, p := range pkgs {
		name, err := c.pushPackage(ctx, o.Dir, p, &sum)
		if ctx.Err() != nil {
			return sum, ctx.Err()
		}
		if err != nil {
			sum.Failed++
			fmt.Fprintf(o.Out, "%s: %s\n", p.ImportPath, oneLine(err.Error()))
			continue
		}
		if name != "" {
			names = append(names, name)
		}
	}
	if sum.Failed > 0 {
		fmt.Fprintln(o.Out, sum)
		return sum, fmt.Errorf("project %s was not changed: %d of %d packages failed", o.Project, sum.Failed, sum.Found)
	}
	set, err := c.setSources(ctx, o.Project, names)
	if err != nil {
		fmt.Fprintln(o.Out, sum)
		return sum, fmt.Errorf("project %s was not changed: %w", o.Project, err)
	}
	fmt.Fprintf(o.Out, "%s; project %s: %d sources, %d not indexed yet\n", sum, o.Project, set.Sources, set.NotIndexed)
	return sum, nil
}

// go doc prints these headings only over something exported.
var apiSection = regexp.MustCompile(`(?m)^(CONSTANTS|VARIABLES|FUNCTIONS|TYPES)$`)

// docVersion is the version in go.mod. A replaced module's code comes
// from somewhere else, so that version says nothing about it, and the
// docs are named by their content instead.
func docVersion(p goPackage, docs []byte) string {
	if p.Module.Replace == nil {
		return p.Module.Version
	}
	sum := sha256.Sum256(docs)
	return "replaced-" + hex.EncodeToString(sum[:])[:12]
}

type client struct {
	http      http.Client
	base, key string
	out       io.Writer
}

func newClient(o Options) *client {
	c := &client{http: *o.Client, base: strings.TrimRight(o.ServerURL, "/"), key: o.Key, out: o.Out}
	// The API never redirects. Following one would turn a POST into a GET
	// of some login page, and take its 200 for an answer.
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// pushPackage pushes one package's docs and returns the source name the
// server gave them, or "" for a package without an API. It counts all
// but a failure in sum.
func (c *client) pushPackage(ctx context.Context, dir string, p goPackage, sum *Summary) (string, error) {
	docs, err := runGo(ctx, dir, "doc", "-all", p.ImportPath)
	if err != nil {
		return "", err
	}
	if !apiSection.Match(docs) {
		sum.NoAPI++
		return "", nil
	}
	body := struct {
		Module  string `json:"module"`
		Version string `json:"version"`
		Package string `json:"package"`
		Text    string `json:"text"`
	}{p.Module.Path, docVersion(p, docs), p.ImportPath, string(docs)}
	var answer struct{ Source, Status string }
	if err := c.send(ctx, http.MethodPost, "/v1/packages", body, &answer); err != nil {
		return "", err
	}
	if answer.Source == "" {
		return "", errors.New("the server's answer names no source")
	}
	if answer.Status == "indexed" {
		sum.Unchanged++
	} else {
		sum.Queued++
	}
	return answer.Source, nil
}

type projectSet struct {
	Sources    int `json:"sources"`
	NotIndexed int `json:"not_indexed"`
}

func (c *client) setSources(ctx context.Context, project string, names []string) (projectSet, error) {
	var set projectSet
	body := map[string][]string{"sources": names}
	err := c.send(ctx, http.MethodPut, "/v1/projects/"+url.PathEscape(project)+"/sources", body, &set)
	return set, err
}

// send makes one API call and decodes the answer. When the server says
// the rate limit is reached it waits and tries again: a first push can
// have more packages than one minute allows.
func (c *client) send(ctx context.Context, method, path string, body, answer any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // "<-chan" would grow, and the server limits the body
	if err := enc.Encode(body); err != nil {
		return err
	}
	for try := 1; ; try++ {
		resp, err := c.do(ctx, method, path, buf.Bytes())
		if err != nil {
			return err
		}
		// 1 MiB is far over any answer of the API.
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		switch {
		case resp.StatusCode == http.StatusTooManyRequests && try < maxTries:
			wait := retryAfter(resp.Header.Get("Retry-After"))
			fmt.Fprintf(c.out, "rate limit reached, waiting %v\n", wait)
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		case resp.StatusCode < 200 || resp.StatusCode > 299:
			return fmt.Errorf("%s: %s", resp.Status, data)
		default:
			if err := json.Unmarshal(data, answer); err != nil {
				return fmt.Errorf("%s, but not an answer of the push API (is the URL right?): %w", resp.Status, err)
			}
			return nil
		}
	}
}

func (c *client) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	return c.http.Do(req)
}

// retryAfter reads the header's seconds, at most maxWait.
func retryAfter(header string) time.Duration {
	n, err := strconv.ParseInt(header, 10, 64)
	if err != nil || n < 0 {
		return defaultWait
	}
	return time.Duration(min(n, int64(maxWait/time.Second))) * time.Second
}

// oneLine keeps a failure on one line of a CI log: go's errors and a
// proxy's error pages have many.
func oneLine(s string) string {
	const max = 300
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "") + "..."
	}
	return cmp.Or(s, "unknown error")
}
