package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
)

var pgxpoolPkg = Package{Module: "github.com/jackc/pgx/v5", Version: "v5.9.2", Path: "github.com/jackc/pgx/v5/pgxpool"}

func TestPackageName(t *testing.T) {
	for _, c := range []struct {
		pkg  Package
		want string
	}{
		{Package{Module: "github.com/jackc/pgx/v5", Version: "v5.9.2", Path: "github.com/jackc/pgx/v5"}, "github.com/jackc/pgx/v5@v5.9.2"},
		{pgxpoolPkg, "github.com/jackc/pgx/v5@v5.9.2/pgxpool"},
	} {
		if got := c.pkg.Name(); got != c.want {
			t.Errorf("Name(%+v) = %q, want %q", c.pkg, got, c.want)
		}
	}
}

// The fields become a source name, so they follow the Go tool's own rules
// for import paths and versions: nothing can escape the module's names or
// take a file's or an upload's.
func TestPackageValidate(t *testing.T) {
	const mod = "example.com/m"
	long := mod + "/" + strings.Repeat("a", 512)
	for name, p := range map[string]Package{
		"empty":                     {},
		"no version":                {mod, "", mod},
		"parent path":               {"../x", "v1.0.0", "../x"},
		"dot-dot inside":            {"a/../b", "v1.0.0", "a/../b"},
		"path outside the module":   {mod, "v1.0.0", "example.com/other"},
		"path with the same prefix": {mod, "v1.0.0", mod + "x/y"},
		"path with dot-dot":         {mod, "v1.0.0", mod + "/../other"},
		"at sign in the module":     {"example.com/m@v1", "v1.0.0", "example.com/m@v1"},
		"at sign in the path":       {mod, "v1.0.0", mod + "/a@b"},
		"version without v":         {mod, "1.0.0", mod},
		"shorthand version":         {mod, "v1", mod},
		"build metadata":            {mod, "v1.0.0+meta", mod},
		"slash in the version":      {mod, "v1.0.0/x", mod},
		"replaced, not hex":         {mod, "replaced-XYZ", mod},
		"replaced, upper case":      {mod, "replaced-ABCDEF012345", mod},
		"replaced, too short":       {mod, "replaced-abc", mod},
		"replaced, too long":        {mod, "replaced-abcdef0123456", mod},
		"name over 512 bytes":       {mod, "v1.0.0", long},
	} {
		if err := p.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Validate(%+v) = %v, want ErrInvalid", name, p, err)
		}
	}
	for _, p := range []Package{
		pgxpoolPkg,
		{mod, "v2.0.0+incompatible", mod},
		{mod, "v0.0.0-20240101120000-abcdefabcdef", mod + "/internal/x"},
		{mod, "replaced-abcdef012345", mod},
		{"gopkg.in/yaml.v3", "v3.0.1", "gopkg.in/yaml.v3"},
		{"localmod", "replaced-abcdef012345", "localmod/sub"},
	} {
		if err := p.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", p, err)
		}
	}
}

func TestEnqueuePackageRejectsBadInput(t *testing.T) {
	q, pool := newQueue(t)
	for _, c := range []struct {
		pkg  Package
		text string
	}{
		{Package{Module: "../x", Version: "v1.0.0", Path: "../x"}, "package x"},
		{pgxpoolPkg, " \n"},
		{pgxpoolPkg, "a\x00b"},
	} {
		if _, err := q.EnqueuePackage(context.Background(), c.pkg, c.text); !errors.Is(err, ErrInvalid) {
			t.Errorf("EnqueuePackage(%+v, %q) = %v, want ErrInvalid", c.pkg, c.text, err)
		}
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM sources`).Scan(&n); err != nil || n != 0 {
		t.Errorf("sources = %d rows (%v) after bad input, want 0", n, err)
	}
}

// The second push changes nothing: the rules of Enqueue hold for packages.
func TestEnqueuePackageStoresModuleColumns(t *testing.T) {
	q, pool := newQueue(t)
	ctx := context.Background()
	first, err := q.EnqueuePackage(ctx, pgxpoolPkg, "package pgxpool")
	if err != nil || first.JobID == 0 {
		t.Fatalf("EnqueuePackage = %+v, %v; want a job", first, err)
	}
	var name string
	var got Package
	if err := pool.QueryRow(ctx, `SELECT name, module_path, module_version, package_path FROM sources`).
		Scan(&name, &got.Module, &got.Version, &got.Path); err != nil {
		t.Fatal(err)
	}
	if name != "github.com/jackc/pgx/v5@v5.9.2/pgxpool" || got != pgxpoolPkg {
		t.Errorf("stored %q %+v, want the package's name and fields", name, got)
	}
	if again, err := q.EnqueuePackage(ctx, pgxpoolPkg, "package pgxpool"); err != nil || again != first {
		t.Errorf("same text again = %+v, %v; want the same job %+v", again, err, first)
	}
}

// "@" marks a pushed package's name, so no file can take one.
func TestEnqueueRejectsNameWithAt(t *testing.T) {
	q, _ := newQueue(t)
	if _, err := q.Enqueue(context.Background(), pgxpoolPkg.Name(), "package pgxpool"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Enqueue of a package name = %v, want ErrInvalid", err)
	}
}

func TestClaimReturnsPackage(t *testing.T) {
	q, _ := newQueue(t)
	if _, err := q.EnqueuePackage(context.Background(), pgxpoolPkg, "package pgxpool"); err != nil {
		t.Fatal(err)
	}
	enqueue(t, q, "sync.txt", "package sync")
	if j := mustClaim(t, q, "w1"); j.Pkg != pgxpoolPkg || j.Name != pgxpoolPkg.Name() {
		t.Errorf("claimed %q with %+v, want %+v", j.Name, j.Pkg, pgxpoolPkg)
	}
	if j := mustClaim(t, q, "w1"); j.Pkg != (Package{}) {
		t.Errorf("file %q has package %+v, want none", j.Name, j.Pkg)
	}
}
