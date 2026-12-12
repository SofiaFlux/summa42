package ghtriage_test

import (
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func TestAgenticLargeCandidateAllowedWithGitPushModeAndHeldWithDefaultAPI(t *testing.T) {
	digest := strings.Repeat("d", 64)
	// F02: the candidate is oversized by diff bytes (2 files x ~150 KiB >
	// 256 KiB), not by file count: the unified owner scope admits at most
	// the plan's 64 paths, so an 80-file candidate can no longer reach the
	// count cap on the single-sandbox path — the byte cap is the form of
	// the M1A-T3 limit that still applies there.
	stepBody := `
      mkdir -p "$ws_src/pkg"
      printf 'package pkg\n' > "$ws_src/pkg/big1.go"
      head -c 150000 /dev/zero | tr '\0' 'x' >> "$ws_src/pkg/big1.go"
      printf '\n' >> "$ws_src/pkg/big1.go"
      printf 'package pkg\n' > "$ws_src/pkg/big2.go"
      head -c 150000 /dev/zero | tr '\0' 'x' >> "$ws_src/pkg/big2.go"
      printf '\n' >> "$ws_src/pkg/big2.go"
      git -C "$ws_src" add pkg
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "add large files"
`

	// Default mode ("") must reject an oversized candidate cleanly.
	// F02: the plan contract must name the files, so the scope admits them.
	f1, cfg1, caseID1 := readyImplementationWithPlanPaths(t, []string{"code.go", "code_test.go", "pkg/big1.go", "pkg/big2.go"}, []string{"true"})
	mockDocker1, _ := writeCheckpointMockDocker(t, cfg1.Source.Commit, stepBody)
	implDefault := newImplementer(t, f1, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:  testProviderRoutes(),
		Mode:            "required",
		DockerBinary:    mockDocker1,
		Image:           "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:      "/usr/local/bin/s42-entrypoint",
		CostControl:     "PREPAID_QUOTA",
		Model:           "claude-sonnet-4-5",
		AllowedPrefixes: []string{"pkg/"},
		Limits:          teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:       &nopUsageSink{},
		WatchInterval:   50 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})
	if _, err := implDefault.Prepare(f1.ctx, caseID1, cfg1.Source.LocalPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "64 files") {
		t.Fatalf("expected oversized-candidate cap error without git_push mode, got err=%v", err)
	}

	// With PublishMode="git_push", the large candidate passes collection & validation cleanly.
	f2, cfg2, caseID2 := readyImplementationWithPlanPaths(t, []string{"code.go", "code_test.go", "pkg/big1.go", "pkg/big2.go"}, []string{"true"})
	mockDocker2, _ := writeCheckpointMockDocker(t, cfg2.Source.Commit, stepBody)
	implPush := newImplementer(t, f2, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:  testProviderRoutes(),
		Mode:            "required",
		DockerBinary:    mockDocker2,
		Image:           "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:      "/usr/local/bin/s42-entrypoint",
		CostControl:     "PREPAID_QUOTA",
		Model:           "claude-sonnet-4-5",
		AllowedPrefixes: []string{"pkg/"},
		PublishMode:     "git_push",
		MaxChangedPaths: 200,
		MaxDiffBytes:    4 << 20,
		Limits:          teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:       &nopUsageSink{},
		WatchInterval:   50 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})
	res, err := implPush.Prepare(f2.ctx, caseID2, cfg2.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("expected git_push mode to accept the large candidate, got err=%v", err)
	}
	if res.Record == nil || !res.Record.AllPassed || len(res.Record.ChangedPaths) != 2 {
		t.Fatalf("unexpected large-file record: %+v", res.Record)
	}
	// Idempotent replay with WithAgentic config also succeeds for both paths.
	replay, err := implPush.Prepare(f2.ctx, caseID2, cfg2.Source.LocalPath, t.TempDir())
	if err != nil || !replay.Reused || len(replay.Record.ChangedPaths) != 2 {
		t.Fatalf("replay failed: %+v err=%v", replay, err)
	}
}
