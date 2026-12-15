package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// clearPushEnv keeps the caller's own settings out of a test.
func clearPushEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GODOCS_URL", "GODOCS_PROJECT", "GODOCS_KEY"} {
		t.Setenv(k, "")
	}
}

// A key on the command line would stay in the shell history and in CI
// logs, so there is no flag for it, and the error doesn't repeat it.
func TestPushCommandHasNoKeyFlag(t *testing.T) {
	clearPushEnv(t)
	var stdout, stderr bytes.Buffer
	code := runPush(context.Background(), []string{"-url", "http://127.0.0.1:1", "-project", "team-a", "-key", "gdr_secret"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "GODOCS_KEY") {
		t.Errorf("exit %d, stderr %q; want exit 2 and the variable's name", code, stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "gdr_secret") {
		t.Error("the output repeats the key")
	}
}

// Every mistake in the arguments is found before the go command or the
// server is needed: -dir doesn't exist, so running would exit 1.
func TestPushCommandNeedsURLAndProject(t *testing.T) {
	clearPushEnv(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-project", "team-a"}, "-url"},
		{[]string{"-url", "http://127.0.0.1:1"}, "-project"},
		{[]string{"-url", "127.0.0.1:8080", "-project", "team-a"}, "-url"},
		{[]string{"-url", "ftp://127.0.0.1", "-project", "team-a"}, "-url"},
		{[]string{"-url", "http://127.0.0.1:1", "-project", "../x"}, "project name"},
		{[]string{"-url", "http://127.0.0.1:1", "-project", "team-a", "extra"}, "extra"},
	} {
		var stdout, stderr bytes.Buffer
		code := runPush(context.Background(), append([]string{"-dir", "/does/not/exist"}, c.args...), &stdout, &stderr)
		if first, _, _ := strings.Cut(stderr.String(), "\n"); code != 2 || !strings.Contains(first, c.want) || !strings.Contains(stderr.String(), "usage") {
			t.Errorf("%q: exit %d, stderr %q; want exit 2 naming %s", c.args, code, stderr.String(), c.want)
		}
	}
}

// CI sets the three variables; the key may come with a trailing newline,
// as secrets often do.
func TestPushCommandReadsTheEnvironment(t *testing.T) {
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_, _ = io.WriteString(w, `{"project":"from-env","sources":0,"not_indexed":0}`)
	}))
	defer srv.Close()
	t.Setenv("GODOCS_URL", srv.URL)
	t.Setenv("GODOCS_PROJECT", "from-env")
	t.Setenv("GODOCS_KEY", "gdr_fromenv\n")
	t.Setenv("GOWORK", "off")

	// lib has no dependencies, so the only request sets the project.
	var stdout, stderr bytes.Buffer
	if code := runPush(context.Background(), []string{"-dir", "../../push/testdata/lib"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if auth != "Bearer gdr_fromenv" || path != "/v1/projects/from-env/sources" {
		t.Errorf("Authorization %q, path %q; want the values from the environment", auth, path)
	}
	if !strings.HasPrefix(stdout.String(), "found 0, ") || stderr.Len() != 0 {
		t.Errorf("stdout %q, stderr %q; want the summary on stdout", stdout.String(), stderr.String())
	}
}

func TestPushCommandFailureExits1(t *testing.T) {
	clearPushEnv(t)
	var stdout, stderr bytes.Buffer
	code := runPush(context.Background(), []string{"-url", "http://127.0.0.1:1", "-project", "team-a", "-dir", "/does/not/exist"}, &stdout, &stderr)
	if code != 1 || stderr.Len() == 0 || strings.Contains(stderr.String(), "usage") {
		t.Errorf("exit %d, stderr %q; want exit 1 with the reason", code, stderr.String())
	}
}

func TestPushSubcommandRejectsModeFlags(t *testing.T) {
	if got, err := subcommand([]string{"push", "-url", "x"}, false, false); err != nil || got != "push" {
		t.Errorf("push: %q, %v", got, err)
	}
	if _, err := subcommand([]string{"push"}, true, false); err == nil {
		t.Error("rag -serve push accepted")
	}
}
