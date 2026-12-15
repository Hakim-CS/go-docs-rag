package jobs

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// Package is a Go package whose docs are a source.
type Package struct {
	Module, Version, Path string
}

// Name is the package's source name: the module at its version, then the
// package's path inside the module, as in
// "github.com/jackc/pgx/v5@v5.9.2/pgxpool". Enqueue refuses "@", so no
// file or upload can have such a name.
func (p Package) Name() string {
	return p.Module + "@" + p.Version + strings.TrimPrefix(p.Path, p.Module)
}

// A replaced module's path and version don't say what is in it, so its
// docs are named by a content hash instead.
var replacedVersion = regexp.MustCompile(`^replaced-[0-9a-f]{12}$`)

// Validate applies the Go tool's own rules to the fields, so Name is
// unambiguous and needs no escaping. Every error wraps ErrInvalid.
func (p Package) Validate() error {
	if err := module.CheckImportPath(p.Module); err != nil {
		return fmt.Errorf("%w: module: %w", ErrInvalid, err)
	}
	if err := module.CheckImportPath(p.Path); err != nil {
		return fmt.Errorf("%w: package: %w", ErrInvalid, err)
	}
	if p.Path != p.Module && !strings.HasPrefix(p.Path, p.Module+"/") {
		return fmt.Errorf("%w: package %s is not in module %s", ErrInvalid, p.Path, p.Module)
	}
	// IsValid alone accepts shorthands ("v1"), which would give one
	// version two names.
	canonical := semver.IsValid(p.Version) && module.CanonicalVersion(p.Version) == p.Version
	if !canonical && !replacedVersion.MatchString(p.Version) {
		return fmt.Errorf("%w: version %q is not a full module version (v1.2.3) or replaced-<12 hex digits>", ErrInvalid, p.Version)
	}
	if len(p.Name()) > maxNameBytes {
		return fmt.Errorf("%w: name is over %d bytes", ErrInvalid, maxNameBytes)
	}
	return nil
}

// EnqueuePackage is Enqueue for a package's docs: the source is named
// after the package and records its fields.
func (q *Queue) EnqueuePackage(ctx context.Context, p Package, text string) (Enqueued, error) {
	if err := p.Validate(); err != nil {
		return Enqueued{}, err
	}
	return q.enqueueSource(ctx, p.Name(), p, text)
}
