package teb_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func TestImageAuditRefusesSetuidOrContainerCLI(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	writeMock := func(name, imageJSON, scanStdout string) string {
		p := filepath.Join(tmp, name)
		script := `#!/bin/sh
set -eu
cmd="$1"
shift
case "$cmd" in
  image)
    cat <<'EOF'
` + imageJSON + `
EOF
    ;;
  create)
    cidfile=""
    wssrc=""
    for arg in "$@"; do
      case "$arg" in
        --cidfile=*) cidfile="${arg#--cidfile=}" ;;
        --mount=type=bind,src=*,dst=/workspace*) wssrc="${arg#--mount=type=bind,src=}"; wssrc="${wssrc%%,*}" ;;
      esac
    done
    printf 'cid-audit-1\n' > "$cidfile"
    printf '%s' "$wssrc" > "` + filepath.Join(tmp, name+"-ws-src") + `"
    printf 'cid-audit-1\n'
    ;;
  inspect)
    wssrc=$(cat "` + filepath.Join(tmp, name+"-ws-src") + `")
    cat <<EOF
[{"Id":"cid-audit-1","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[]},"Mounts":[{"Type":"bind","Source":"$wssrc","Destination":"/workspace","RW":true}]}]
EOF
    ;;
  start)
    printf '%s\n' "` + scanStdout + `"
    ;;
  rm) exit 0 ;;
esac
`
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cleanImg := `[{"Id":"sha256:` + strings.Repeat("a", 64) + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":null}}]`
	volImg := `[{"Id":"sha256:` + strings.Repeat("a", 64) + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":{"/data":{}}}}]`
	badEntryImg := `[{"Id":"sha256:` + strings.Repeat("a", 64) + `","Config":{"Entrypoint":["/bin/bash"],"Volumes":null}}]`

	// 1. Clean image passes audit.
	cleanProv := teb.NewDockerProvider(writeMock("docker-clean", cleanImg, "OK"))
	report, err := cleanProv.AuditImage(ctx, teb.ImageAuditRequest{Image: "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64), ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"})
	if err != nil || !report.Passed {
		t.Fatalf("clean image failed audit: report=%+v err=%v", report, err)
	}

	// 2. VOLUME declaration refused.
	volProv := teb.NewDockerProvider(writeMock("docker-vol", volImg, "OK"))
	if _, err := volProv.AuditImage(ctx, teb.ImageAuditRequest{Image: "img", ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"}); !errors.Is(err, teb.ErrBypassDetected) {
		t.Fatalf("expected ErrBypassDetected on VOLUME image, got %v", err)
	}

	// 3. Mismatched Entrypoint refused.
	entryProv := teb.NewDockerProvider(writeMock("docker-entry", badEntryImg, "OK"))
	if _, err := entryProv.AuditImage(ctx, teb.ImageAuditRequest{Image: "img", ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"}); !errors.Is(err, teb.ErrBypassDetected) {
		t.Fatalf("expected ErrBypassDetected on mismatched entrypoint, got %v", err)
	}

	// 4. Setuid binary refused.
	setuidProv := teb.NewDockerProvider(writeMock("docker-setuid", cleanImg, "SETUID:/usr/bin/passwd"))
	if _, err := setuidProv.AuditImage(ctx, teb.ImageAuditRequest{Image: "img", ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"}); !errors.Is(err, teb.ErrBypassDetected) {
		t.Fatalf("expected ErrBypassDetected on setuid binary, got %v", err)
	}

	// 5. Container CLI binary (docker / ssh / sudo) refused.
	cliProv := teb.NewDockerProvider(writeMock("docker-cli", cleanImg, "CLI:/usr/bin/docker"))
	if _, err := cliProv.AuditImage(ctx, teb.ImageAuditRequest{Image: "img", ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"}); !errors.Is(err, teb.ErrBypassDetected) {
		t.Fatalf("expected ErrBypassDetected on container CLI binary, got %v", err)
	}

	// 6. Pre-baked CLI login file (.claude) refused.
	authProv := teb.NewDockerProvider(writeMock("docker-auth", cleanImg, "AUTH:/home/agent/.claude"))
	if _, err := authProv.AuditImage(ctx, teb.ImageAuditRequest{Image: "img", ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"}); !errors.Is(err, teb.ErrBypassDetected) {
		t.Fatalf("expected ErrBypassDetected on pre-baked auth dir, got %v", err)
	}
}

// TestImageAuditFailsWithoutOKSentinel (F14): the audit script ends with an
// "OK" sentinel, but the parser never checks for it. Empty (or truncated)
// scan output must fail closed with Passed: false instead of passing with
// zero findings.
//
// The mock derives the /workspace mount source from the create args, so the
// test stays valid when the scan mounts an empty temp directory instead of
// the workspace (F14 change): the inspect answer always matches the mount
// the code actually requested.
func TestImageAuditFailsWithoutOKSentinel(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(tmp, "mock-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cleanImg := `[{"Id":"sha256:` + strings.Repeat("a", 64) + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":null}}]`
	mock := filepath.Join(tmp, "docker")
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
case "$cmd" in
  image)
    cat <<'EOF'
` + cleanImg + `
EOF
    ;;
  create)
    cidfile=""
    wssrc=""
    for arg in "$@"; do
      case "$arg" in
        --cidfile=*) cidfile="${arg#--cidfile=}" ;;
        --mount=type=bind,src=*,dst=/workspace*) wssrc="${arg#--mount=type=bind,src=}"; wssrc="${wssrc%%,*}" ;;
      esac
    done
    printf 'cid-audit-1\n' > "$cidfile"
    printf '%s' "$wssrc" > "` + filepath.Join(stateDir, "ws-src") + `"
    printf 'cid-audit-1\n'
    ;;
  inspect)
    wssrc=$(cat "` + filepath.Join(stateDir, "ws-src") + `")
    cat <<EOF
[{"Id":"cid-audit-1","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[]},"Mounts":[{"Type":"bind","Source":"$wssrc","Destination":"/workspace","RW":true}]}]
EOF
    ;;
  start)
    printf '%s\n' ""
    ;;
  rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mock, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	prov := teb.NewDockerProvider(mock)
	report, err := prov.AuditImage(ctx, teb.ImageAuditRequest{Image: "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64), ExpectedEntrypoint: "/usr/local/bin/s42-entrypoint"})
	if err == nil {
		t.Fatalf("expected empty scan output to fail the audit, got report=%+v err=nil", report)
	}
	if report.Passed {
		t.Fatalf("expected Passed=false for empty scan output, got report=%+v", report)
	}
}

func TestEnforcedClaimRequiresInspectEvidence(t *testing.T) {
	fullProfile := teb.EnforcedProxyProfile()
	verifiedEgress := teb.ModelEgressAssessment{
		DirectGeneralEgressBlocked:     true,
		RequiredModelEndpointsViaProxy: true,
		Evidence:                       []string{"network=none", "proxy=/run/s42-proxy/proxy.sock"},
	}

	// Unverified inspect -> downgraded/refused.
	level, err := teb.VerifyEnforcedExecution(teb.ExecutionResult{
		InspectVerified:  false,
		EnforcementLevel: domain.EnforcementEnforced,
		Guarantees:       fullProfile.Guarantees,
	}, verifiedEgress)
	if err == nil || level == domain.EnforcementEnforced {
		t.Fatalf("expected unverified inspect to refuse ENFORCED, got level=%s err=%v", level, err)
	}

	// Unverified egress assessment (missing evidence) -> refused.
	level, err = teb.VerifyEnforcedExecution(teb.ExecutionResult{
		InspectVerified:  true,
		EnforcementLevel: domain.EnforcementEnforced,
		Guarantees:       fullProfile.Guarantees,
	}, teb.ModelEgressAssessment{DirectGeneralEgressBlocked: true, RequiredModelEndpointsViaProxy: true})
	if err == nil || level == domain.EnforcementEnforced {
		t.Fatalf("expected unverified egress assessment to refuse ENFORCED, got level=%s err=%v", level, err)
	}

	// Both inspect AND egress assessment verified -> ENFORCED allowed.
	level, err = teb.VerifyEnforcedExecution(teb.ExecutionResult{
		InspectVerified:  true,
		EnforcementLevel: domain.EnforcementEnforced,
		Guarantees:       fullProfile.Guarantees,
	}, verifiedEgress)
	if err != nil || level != domain.EnforcementEnforced {
		t.Fatalf("expected ENFORCED when both inspect and egress verified, got level=%s err=%v", level, err)
	}
}
