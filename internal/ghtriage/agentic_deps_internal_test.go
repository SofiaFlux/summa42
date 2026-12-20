package ghtriage

import (
	"testing"

	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// F24a re-review m1: a pinned spec such as pypi "==6.0.1" must reach
// deps.dev as the exact version "6.0.1"; the raw spec in the URL 404s and
// the packet loses licence/vulnerability data. Only exact pins name a
// version; ranges fall back to the package URL.
func TestDependencyMetadataURLExactPins(t *testing.T) {
	cases := []struct {
		name string
		dep  repoworkspace.DependencyChange
		want string
	}{
		{"pypi double equals pin", repoworkspace.DependencyChange{Ecosystem: "pypi", Name: "requests", Version: "==6.0.1"},
			"https://api.deps.dev/v3/systems/pypi/packages/requests/versions/6.0.1"},
		{"npm equals pin", repoworkspace.DependencyChange{Ecosystem: "npm", Name: "left-pad", Version: "=1.3.0"},
			"https://api.deps.dev/v3/systems/npm/packages/left-pad/versions/1.3.0"},
		{"cargo v pin", repoworkspace.DependencyChange{Ecosystem: "cargo", Name: "serde", Version: "v1.0.219"},
			"https://api.deps.dev/v3/systems/cargo/packages/serde/versions/1.0.219"},
		{"plain exact", repoworkspace.DependencyChange{Ecosystem: "nuget", Name: "Newtonsoft.Json", Version: "13.0.3"},
			"https://api.deps.dev/v3/systems/nuget/packages/Newtonsoft.Json/versions/13.0.3"},
		{"go keeps canonical v", repoworkspace.DependencyChange{Ecosystem: "go", Name: "github.com/google/uuid", Version: "v1.6.0"},
			"https://api.deps.dev/v3/systems/go/packages/github.com%2Fgoogle%2Fuuid/versions/v1.6.0"},
		{"caret range is not exact", repoworkspace.DependencyChange{Ecosystem: "npm", Name: "left-pad", Version: "^1.3.0"},
			"https://api.deps.dev/v3/systems/npm/packages/left-pad"},
		{"open range is not exact", repoworkspace.DependencyChange{Ecosystem: "pypi", Name: "requests", Version: ">=6.0"},
			"https://api.deps.dev/v3/systems/pypi/packages/requests"},
		{"wildcard is not exact", repoworkspace.DependencyChange{Ecosystem: "npm", Name: "left-pad", Version: "1.3.x"},
			"https://api.deps.dev/v3/systems/npm/packages/left-pad"},
		{"empty version", repoworkspace.DependencyChange{Ecosystem: "pypi", Name: "requests", Version: ""},
			"https://api.deps.dev/v3/systems/pypi/packages/requests"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dependencyMetadataURL(tc.dep); got != tc.want {
				t.Fatalf("dependencyMetadataURL(%+v) = %q, want %q", tc.dep, got, tc.want)
			}
		})
	}
}
