package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
)

// goPackage is a package as go list -test describes it: a package's
// tests are entries of their own, so their imports are in Imports too.
type goPackage struct {
	ImportPath string
	Standard   bool
	Module     struct {
		Path, Version string
		Main          bool
		Replace       *struct{ Path string }
	}
	Imports []string
}

// runGo runs the go command in dir and returns its stdout; an error
// carries its stderr. A variable so that a test can make it fail.
var runGo = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("go %s: %w: %s", args[0], err, bytes.TrimSpace(exit.Stderr))
	}
	if err != nil {
		return nil, fmt.Errorf("go %s: %w", args[0], err)
	}
	return out, nil
}

// listPackages returns the packages outside the module and the standard
// library that the module in dir uses, sorted by path: those its own
// packages and their tests import or, with transitive, every one needed
// to build them. These are the files go list picks for this machine: a
// package imported only on another OS or under a build tag is not seen.
func listPackages(ctx context.Context, dir string, transitive bool) ([]goPackage, error) {
	out, err := runGo(ctx, dir, "list", "-deps", "-test", "-json=ImportPath,Standard,Module,Imports", "./...")
	if err != nil {
		return nil, err
	}
	listed := map[string]goPackage{}
	imported := map[string]bool{}
	own := false
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p goPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("read go list output: %w", err)
		}
		p.ImportPath = plainPath(p.ImportPath)
		listed[p.ImportPath] = p
		if p.Module.Main {
			own = true
			for _, path := range p.Imports {
				imported[plainPath(path)] = true
			}
		}
	}
	// go list only warns when nothing matches. Going on would push "no
	// dependencies" and empty the project.
	if !own {
		return nil, fmt.Errorf("no Go packages in %s", dir)
	}
	// An import that is not listed is "C", which is not a package.
	var pkgs []goPackage
	for path, p := range listed {
		if !p.Standard && !p.Module.Main && (transitive || imported[path]) {
			pkgs = append(pkgs, p)
		}
	}
	slices.SortFunc(pkgs, func(a, b goPackage) int { return strings.Compare(a.ImportPath, b.ImportPath) })
	return pkgs, nil
}

// plainPath cuts the suffix of a package rebuilt for a test:
// "path [p.test]" is the same package as "path".
func plainPath(path string) string {
	path, _, _ = strings.Cut(path, " ")
	return path
}
