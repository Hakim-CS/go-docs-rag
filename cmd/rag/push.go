package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/Hakim-CS/go-docs-rag/push"
)

const pushUsage = `usage: rag push [-url URL] [-project NAME] [-dir DIR] [-transitive]

Sends the docs of a Go module's dependencies to a go-docs-rag server and
makes them the project's whole set. Needs the go command.

  -url URL       the server (default $GODOCS_URL)
  -project NAME  an existing project (default $GODOCS_PROJECT)
  -dir DIR       a folder in the module (default .)
  -transitive    also push the dependencies of the dependencies

The API key (write scope) is read from $GODOCS_KEY only, so it stays out
of the shell history and CI logs.`

// runPush runs "rag push" and returns the exit code: 0 done, 1 the
// project was not changed, 2 usage error.
func runPush(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, pushUsage) }
	server := fs.String("url", os.Getenv("GODOCS_URL"), "")
	project := fs.String("project", os.Getenv("GODOCS_PROJECT"), "")
	dir := fs.String("dir", ".", "")
	transitive := fs.Bool("transitive", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	u, urlErr := url.Parse(*server)
	var problem string
	switch {
	case *server == "":
		problem = "-url or GODOCS_URL is required"
	case urlErr != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
		problem = "-url must look like https://docs.example.com"
	case *project == "":
		problem = "-project or GODOCS_PROJECT is required"
	case projects.ValidName(*project) != nil:
		problem = projects.ValidName(*project).Error()
	case fs.NArg() > 0:
		problem = "unexpected argument " + fs.Arg(0)
	}
	if problem != "" {
		fmt.Fprintf(stderr, "%s\n%s\n", problem, pushUsage)
		return 2
	}
	_, err := push.Run(ctx, push.Options{
		Dir:        *dir,
		ServerURL:  *server,
		Project:    *project,
		Key:        strings.TrimSpace(os.Getenv("GODOCS_KEY")),
		Transitive: *transitive,
		// Long enough for 10 MiB of docs over a slow line.
		Client: &http.Client{Timeout: 2 * time.Minute},
		Out:    stdout,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
