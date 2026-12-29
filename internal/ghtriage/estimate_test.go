package ghtriage_test

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// TestEstimatorClassifiesFromRecordedSignals (F58a Part 1): a fixture
// repository at a pinned commit and a fixed issue give exactly the
// expected signals and verdict, twice in a row.
func TestEstimatorClassifiesFromRecordedSignals(t *testing.T) {
	dir, commit := greenfieldRepo(t, func(dir string) {
		writeRepoFile(t, dir, "internal/app/main.go", []byte("package app\n"))
		writeRepoFile(t, dir, "internal/app/util.go", []byte("package app\n"))
		writeRepoFile(t, dir, "internal/other/other.go", []byte("package other\n"))
		writeRepoFile(t, dir, "go.mod", []byte("module example.invalid/x\n"))
	})
	tree, err := repoworkspace.TreeListing(t.Context(), dir, commit)
	if err != nil {
		t.Fatal(err)
	}
	input := ghtriage.EstimateInput{
		CaseID: "case-1", WorkID: "work-1", Revision: "rev-1", Repository: "o/r", Commit: commit,
		Title: "Fix internal/app/main.go", Body: "also internal/other and go.mod need a look",
		Tree:                    tree,
		ManifestPresent:         true,
		ManifestAllowedPrefixes: []string{"internal/app/"},
		PinnedPaths:             []string{"internal/app/main.go"},
		RegistryMode:            "lockfile",
		Modules:                 map[string]bool{"example.invalid/dep": true},
		MaxChangedPaths:         2,
	}
	first := ghtriage.EstimateLargeWork(input)
	second := ghtriage.EstimateLargeWork(input)
	firstRaw, err := first.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	secondRaw, err := second.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstRaw, secondRaw) {
		t.Fatalf("estimate is not deterministic:\n%s\n%s", firstRaw, secondRaw)
	}
	if first.Schema != "large_work.estimate.v1" || first.Mode != "shadow" || first.Verdict != "large" {
		t.Fatalf("record = %+v, want large shadow large_work.estimate.v1", first)
	}
	s := first.Signals
	if s.ScopeFiles != 2 || s.ScopeBytes != int64(len("package app\n")*2) {
		t.Fatalf("scope signals = %d files %d bytes, want 2 files under internal/app/", s.ScopeFiles, s.ScopeBytes)
	}
	if s.NamedPaths.Total != 3 || s.NamedAreas != 3 {
		t.Fatalf("named signals = %+v areas %d, want 3 named paths in 3 areas", s.NamedPaths, s.NamedAreas)
	}
	if s.NamedOutsideScope == nil || s.NamedOutsideScope.Total != 2 {
		t.Fatalf("named outside scope = %+v, want internal/other and go.mod", s.NamedOutsideScope)
	}
	if s.DepsNamed.Total != 1 {
		t.Fatalf("deps_named = %+v, want go.mod recorded", s.DepsNamed)
	}
	if s.RegistryMode != "lockfile" || s.Greenfield {
		t.Fatalf("registry/greenfield signals = %q/%v", s.RegistryMode, s.Greenfield)
	}
	found := false
	for _, reason := range first.Reasons {
		found = found || reason.Signal == "named_outside_scope"
	}
	if !found {
		t.Fatalf("reasons = %+v, want named_outside_scope", first.Reasons)
	}
}

// TestEstimatorImportsNoNetworkOrModelPackage (F58a Part 1): go/parser
// over estimate.go finds no net, net/http, internal/teb, climodel or
// modelrun import.
func TestEstimatorImportsNoNetworkOrModelPackage(t *testing.T) {
	path := filepath.Join("estimate.go")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("estimate.go does not exist yet: %v", err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range file.Imports {
		imported := strings.Trim(spec.Path.Value, `"`)
		for _, banned := range []string{"net", "net/http", "internal/teb", "climodel", "modelrun"} {
			if imported == banned || strings.HasSuffix(imported, "/"+banned) || strings.Contains(imported, banned) {
				t.Fatalf("estimate.go imports %q, banned by F58a (%s)", imported, banned)
			}
		}
	}
}
