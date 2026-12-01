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
	stepBody := `
      mkdir -p "$ws_src/pkg"
      i=0
      while [ "$i" -lt 80 ]; do
        printf 'package pkg\nconst File%03d = %d\n' "$i" "$i" > "$ws_src/pkg/f$(printf '%03d' "$i").go"
        i=$((i + 1))
      done
      git -C "$ws_src" add pkg
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "add 80 files"
`

	// Default mode ("") must reject >64 files cleanly.
	f1, cfg1, caseID1 := readyImplementation(t, []string{"true"})
	mockDocker1, _ := writeCheckpointMockDocker(t, cfg1.Source.Commit, stepBody)
	implDefault := newImplementer(t, f1, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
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
		t.Fatalf("expected 64-file cap error without git_push mode, got err=%v", err)
	}

	// With PublishMode="git_push", all 80 files pass collection & validation cleanly.
	f2, cfg2, caseID2 := readyImplementation(t, []string{"true"})
	mockDocker2, _ := writeCheckpointMockDocker(t, cfg2.Source.Commit, stepBody)
	implPush := newImplementer(t, f2, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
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
		t.Fatalf("expected git_push mode to accept 80 files, got err=%v", err)
	}
	if res.Record == nil || !res.Record.AllPassed || len(res.Record.ChangedPaths) != 80 {
		t.Fatalf("unexpected 80-file record: %+v", res.Record)
	}
	// Idempotent replay with WithAgentic config also succeeds for all 80 paths.
	replay, err := implPush.Prepare(f2.ctx, caseID2, cfg2.Source.LocalPath, t.TempDir())
	if err != nil || !replay.Reused || len(replay.Record.ChangedPaths) != 80 {
		t.Fatalf("replay failed: %+v err=%v", replay, err)
	}
}
