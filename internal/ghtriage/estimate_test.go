package ghtriage_test

import (
	"bytes"
	"fmt"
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

// TestEstimatorManifestScopeIgnoresGroundingNarrowing (F58a review B1):
// signals 1 and 3 measure the manifest scope (allowed_prefixes union
// allowed_paths, minus pipeline paths); the grounding flags narrow
// signal 4 only. A grounding flag allowing one file must not make a
// second manifest-allowed file "outside scope".
func TestEstimatorManifestScopeIgnoresGroundingNarrowing(t *testing.T) {
	tree := []repoworkspace.TreeEntry{
		{Path: "internal/a.go", Size: 10, Regular: true},
		{Path: "internal/b.go", Size: 20, Regular: true},
		{Path: "ci.yml", Size: 5, Regular: true},
	}
	record := ghtriage.EstimateLargeWork(ghtriage.EstimateInput{
		CaseID: "case-1", WorkID: "work-1", Repository: "o/r",
		Title: "Fix internal/b.go", Tree: tree,
		ManifestPresent:         true,
		ManifestAllowedPrefixes: []string{"internal/"},
		PipelinePaths:           []string{"ci.yml"},
		GroundingAllowedPaths:   []string{"internal/a.go"},
		PinnedPaths:             []string{"internal/a.go"},
		RegistryMode:            "none",
	})
	s := record.Signals
	if s.ScopeFiles != 2 || s.ScopeBytes != 30 {
		t.Fatalf("scope signals = %d files %d bytes, want both manifest-allowed files", s.ScopeFiles, s.ScopeBytes)
	}
	if s.NamedOutsideScope == nil || s.NamedOutsideScope.Total != 0 {
		t.Fatalf("named outside scope = %+v, want none: internal/b.go is inside the manifest scope", s.NamedOutsideScope)
	}
	if record.Verdict != "small" || len(record.Reasons) != 0 {
		t.Fatalf("record = %q %+v, want small with no reasons", record.Verdict, record.Reasons)
	}
	// Signal 4 still uses the grounding scope: the named file outside
	// the grounding contract does not count toward grounding files.
	if s.GroundingFiles != 1 {
		t.Fatalf("grounding files = %d, want only the pinned grounding file", s.GroundingFiles)
	}
}

// TestEstimatorOutgrownGreenfieldNotAutomaticallyLarge (F58a review
// minor 1): the greenfield scaffold measurement of signal 4 applies
// only while the F27 contract does. A greenfield repository that has
// outgrown the scaffold, or is planned with normal grounding, is
// measured by the normal grounding budget, not made large by its tree
// size alone.
func TestEstimatorOutgrownGreenfieldNotAutomaticallyLarge(t *testing.T) {
	var tree []repoworkspace.TreeEntry
	for i := 0; i < 40; i++ {
		tree = append(tree, repoworkspace.TreeEntry{
			Path: fmt.Sprintf("internal/pkg%02d/file.go", i), Size: 100, Regular: true,
		})
	}
	base := ghtriage.EstimateInput{
		CaseID: "case-1", WorkID: "work-1", Repository: "o/r",
		Title: "Fix internal/pkg00/file.go", Tree: tree,
		ManifestPresent: true, Greenfield: true, RegistryMode: "none",
	}
	t.Run("outgrown scaffold with prefix fallback", func(t *testing.T) {
		input := base
		input.GroundingGreenfield = true
		input.GroundingAllowedPrefixes = []string{"internal/"}
		input.PinnedPaths = []string{"internal/pkg00/file.go"}
		record := ghtriage.EstimateLargeWork(input)
		if record.Verdict != "small" || record.Signals.GroundingOverflow {
			t.Fatalf("record = %q overflow=%v reasons=%+v, want small: 40-file tree alone is not large",
				record.Verdict, record.Signals.GroundingOverflow, record.Reasons)
		}
		if record.Signals.GroundingFiles != 1 {
			t.Fatalf("grounding files = %d, want the pinned+named set, not the whole tree", record.Signals.GroundingFiles)
		}
		if record.Signals.NamedOutsideScope != nil {
			t.Fatalf("named outside scope = %+v, want not computed for greenfield", record.Signals.NamedOutsideScope)
		}
	})
	t.Run("greenfield manifest with normal grounding", func(t *testing.T) {
		input := base
		input.GroundingAllowedPaths = []string{"internal/pkg00/file.go"}
		input.PinnedPaths = []string{"internal/pkg00/file.go"}
		record := ghtriage.EstimateLargeWork(input)
		if record.Verdict != "small" || record.Signals.GroundingOverflow {
			t.Fatalf("record = %q overflow=%v reasons=%+v, want small under normal grounding",
				record.Verdict, record.Signals.GroundingOverflow, record.Reasons)
		}
	})
	t.Run("scaffold still measured whole", func(t *testing.T) {
		input := base
		input.Tree = tree[:2]
		input.GroundingGreenfield = true
		record := ghtriage.EstimateLargeWork(input)
		if record.Verdict != "small" || record.Signals.GroundingFiles != 2 || record.Signals.ScopeFiles != 2 {
			t.Fatalf("record = %q grounding=%d scope=%d, want small scaffold measured whole",
				record.Verdict, record.Signals.GroundingFiles, record.Signals.ScopeFiles)
		}
	})
}
