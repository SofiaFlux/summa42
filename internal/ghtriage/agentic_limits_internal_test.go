package ghtriage

import (
	"fmt"
	"testing"

	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// F26 (S part): without manifest limits, implement must refuse exactly what
// review refuses (64 paths / MaxReviewBytes), whatever the publish mode.
// The smaller API export limit (64 paths / MaxContextBytes) only decides
// whether an oversized candidate needs the push route.
func TestImplementAndReviewLimitsMatch(t *testing.T) {
	paths := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("pkg/f%03d.go", i)
		}
		return out
	}
	cases := []struct {
		name    string
		cfg     AgenticConfig
		paths   int
		bytes   int
		wantErr bool
	}{
		{"git_push at review limits", AgenticConfig{PublishMode: "git_push"}, 64, repoworkspace.MaxReviewBytes, false},
		{"git_push one path over review", AgenticConfig{PublishMode: "git_push"}, 65, 1024, true},
		{"git_push one byte over review", AgenticConfig{PublishMode: "git_push"}, 1, repoworkspace.MaxReviewBytes + 1, true},
		{"auto one path over review", AgenticConfig{PublishMode: "auto"}, 65, 1024, true},
		{"greenfield one byte over review", AgenticConfig{Greenfield: true}, 1, repoworkspace.MaxReviewBytes + 1, true},
		{"api oversized for export only", AgenticConfig{PublishMode: "api"}, 1, repoworkspace.MaxContextBytes + 1, true},
		{"unset raised limits are not push consent", AgenticConfig{MaxDiffBytes: repoworkspace.MaxReviewBytes}, 1, repoworkspace.MaxContextBytes + 1, true},
		{"git_push oversized for export only", AgenticConfig{PublishMode: "git_push"}, 1, repoworkspace.MaxContextBytes + 1, false},
		{"manifest limits below review bind implement", AgenticConfig{PublishMode: "git_push", MaxChangedPaths: 2, MaxDiffBytes: 2048}, 3, 1024, true},
		{"manifest byte limit below review binds implement", AgenticConfig{PublishMode: "git_push", MaxChangedPaths: 2, MaxDiffBytes: 2048}, 1, 2049, true},
		{"greenfield oversized for export only", AgenticConfig{Greenfield: true}, 1, repoworkspace.MaxContextBytes + 1, false},
		{"auto oversized for export only", AgenticConfig{PublishMode: "auto"}, 1, repoworkspace.MaxContextBytes + 1, false},
		{"unknown mode oversized for export only", AgenticConfig{PublishMode: "carrier_pigeon"}, 1, repoworkspace.MaxContextBytes + 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			impl := &Implementer{agentic: &tc.cfg}
			err := impl.checkCollectedSize(repoworkspace.CollectBundleResult{
				ChangedPaths:   paths(tc.paths),
				TotalDiffBytes: tc.bytes,
				Oversized:      tc.paths > repoworkspace.MaxExportPaths || tc.bytes > repoworkspace.MaxContextBytes,
			})
			if tc.wantErr && err == nil {
				t.Fatalf("checkCollectedSize(%d paths, %d bytes) = nil, want refusal", tc.paths, tc.bytes)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("checkCollectedSize(%d paths, %d bytes) = %v, want nil", tc.paths, tc.bytes, err)
			}
		})
	}
}
