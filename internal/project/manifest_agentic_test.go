package project

import (
	"strings"
	"testing"
	"time"
)

func TestManifestAgenticAndSandboxLimitsValidation(t *testing.T) {
	// Omitted agentic defaults safely to "off".
	base, err := ParseManifest(sampleManifestJSON(nil))
	if err != nil {
		t.Fatalf("baseline manifest failed: %v", err)
	}
	if base.EffectiveAgenticMode() != AgenticOff {
		t.Fatalf("EffectiveAgenticMode() = %q, want %q", base.EffectiveAgenticMode(), AgenticOff)
	}

	// Invalid agentic mode is rejected.
	if _, err := ParseManifest(sampleManifestJSON(func(s string) string {
		return strings.Replace(s, `"project": "daas",`, `"project": "daas", "agentic": "always",`, 1)
	})); err == nil {
		t.Fatal("expected invalid agentic mode to be rejected")
	}

	// agentic=required without @sha256 sandbox_image is rejected.
	if _, err := ParseManifest(sampleManifestJSON(func(s string) string {
		return strings.Replace(s, `"project": "daas",`, `"project": "daas", "agentic": "required",`, 1)
	})); err == nil {
		t.Fatal("expected agentic=required without sandbox_image to be rejected")
	}

	// Unpinned tag-only sandbox_image is rejected.
	if _, err := ParseManifest(sampleManifestJSON(func(s string) string {
		return strings.Replace(s, `"project": "daas",`, `"project": "daas", "agentic": "required", "sandbox_image": "ghcr.io/sofiaflux/sandbox:latest",`, 1)
	})); err == nil {
		t.Fatal("expected unpinned tag sandbox_image to be rejected")
	}

	digest := strings.Repeat("a", 64)
	validRaw := sampleManifestJSON(func(s string) string {
		extra := `"project": "daas",
  "agentic": "required",
  "sandbox_image": "ghcr.io/sofiaflux/sandbox@sha256:` + digest + `",
  "sandbox_limits": {
    "pids": 128,
    "memory_bytes": 2147483648,
    "cpus": 1.5,
    "tmpfs_bytes": 536870912,
    "workspace_quota_bytes": 1073741824,
    "max_attempt_wall_time": "2h"
  },`
		return strings.Replace(s, `"project": "daas",`, extra, 1)
	})
	m, err := ParseManifest(validRaw)
	if err != nil {
		t.Fatalf("valid agentic manifest failed: %v", err)
	}
	if m.EffectiveAgenticMode() != AgenticRequired {
		t.Fatalf("EffectiveAgenticMode() = %q, want %q", m.EffectiveAgenticMode(), AgenticRequired)
	}
	lim := m.EffectiveSandboxLimits()
	if lim.PIDs != 128 || lim.MemoryBytes != 2147483648 || lim.CPUs != 1.5 || lim.TmpfsBytes != 536870912 || lim.WorkspaceQuotaBytes != 1073741824 || lim.WallDuration != 2*time.Hour {
		t.Fatalf("EffectiveSandboxLimits() = %+v, unexpected values", lim)
	}
}

// F26 (S part): until chunked review exists, a manifest may not raise the
// candidate limits above what review can project (64 paths / 512 KiB).
func TestManifestRefusesLimitsAboveReview(t *testing.T) {
	withSandbox := func(extra string) []byte {
		return sampleManifestJSON(func(s string) string {
			return strings.Replace(s, `"greenfield": false`, `"greenfield": false, `+extra, 1)
		})
	}
	if _, err := ParseManifest(withSandbox(`"max_changed_paths": 64, "max_diff_bytes": 2097152`)); err != nil {
		t.Fatalf("limits at the chunked review ceiling refused: %v", err)
	}
	if _, err := ParseManifest(withSandbox(`"max_changed_paths": 65`)); err == nil {
		t.Fatal("max_changed_paths above the review limit accepted")
	}
	if _, err := ParseManifest(withSandbox(`"max_diff_bytes": 2097153`)); err == nil {
		t.Fatal("max_diff_bytes above the review limit accepted")
	}
}
