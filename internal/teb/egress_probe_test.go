package teb_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// probeFakeDocker writes a fake docker whose `start` behaviour is chosen by
// the mode file: "ok" exits 0, "fail" exits 1, "hang" sleeps until killed.
func probeFakeDocker(t *testing.T, mode string) (docker, ws, proxyDir string) {
	t.Helper()
	tmp := t.TempDir()
	ws = filepath.Join(tmp, "ws")
	proxyDir = filepath.Join(tmp, "proxy")
	for _, d := range []string{ws, proxyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	docker = filepath.Join(tmp, "docker")
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
case "$cmd" in
  create)
    for arg in "$@"; do
      case "$arg" in --cidfile=*) printf 'cid-probe\n' > "${arg#--cidfile=}" ;; esac
    done
    ;;
  inspect)
    cat <<'EOF'
[{"Id":"cid-probe","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + ws + `","Destination":"/workspace","RW":true},{"Type":"bind","Source":"` + proxyDir + `","Destination":"/run/s42-proxy","RW":false}]}]
EOF
    ;;
  start)
    case "` + mode + `" in
      ok) exit 0 ;;
      fail) exit 1 ;;
      hang) exec sleep 30 ;;
    esac
    ;;
  rm) exit 0 ;;
esac
`
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return docker, ws, proxyDir
}

func probeRequest(ws, proxyDir string) teb.EgressProbeRequest {
	return teb.EgressProbeRequest{
		AttemptID:  domain.ID("attempt_probe"),
		Image:      "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("c", 64),
		Workspace:  ws,
		ProxyDir:   proxyDir,
		Entrypoint: "/usr/local/bin/s42-entrypoint",
		Limits:     teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
	}
}

// TestEgressProbeContextEndIsError (F01): a probe cut short by the Attempt's
// context is inconclusive, not a negative result. It must surface the
// context error so the failure is classified as a timeout, not as a stable
// egress refusal.
func TestEgressProbeContextEndIsError(t *testing.T) {
	docker, ws, proxyDir := probeFakeDocker(t, "hang")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := teb.NewDockerProvider(docker).ProbeEgress(ctx, probeRequest(ws, proxyDir), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the probe to return the context error, got %v", err)
	}
}

// TestEgressProbeNegativeResult (F01): a probe that ran and exited non-zero
// is a completed negative result. Its evidence is labelled as the probe's,
// so it cannot be confused with the agent run's own inspect evidence.
func TestEgressProbeNegativeResult(t *testing.T) {
	docker, ws, proxyDir := probeFakeDocker(t, "fail")
	res, err := teb.NewDockerProvider(docker).ProbeEgress(context.Background(), probeRequest(ws, proxyDir), nil)
	if err != nil {
		t.Fatalf("a completed negative probe is a result, not an error: %v", err)
	}
	if res.DirectBlocked || !res.InspectVerified {
		t.Fatalf("expected InspectVerified and DirectBlocked=false, got %+v", res)
	}
	a := res.Assessment()
	if a.Verified() {
		t.Fatalf("a negative probe must not verify the egress assessment: %+v", a)
	}
	got := strings.Join(res.Evidence, ",")
	if !strings.Contains(got, "probe:inspect:verified") || !strings.Contains(got, "probe:exit_code:1") {
		t.Fatalf("expected probe-labelled evidence with the exit code, got %q", got)
	}
}

// TestEgressProbePositiveEvidenceIsLabelled (F01): the positive probe's
// evidence carries the probe: prefix.
func TestEgressProbePositiveEvidenceIsLabelled(t *testing.T) {
	docker, ws, proxyDir := probeFakeDocker(t, "ok")
	res, err := teb.NewDockerProvider(docker).ProbeEgress(context.Background(), probeRequest(ws, proxyDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DirectBlocked {
		t.Fatalf("expected DirectBlocked, got %+v", res)
	}
	for _, e := range res.Evidence {
		if !strings.HasPrefix(e, "probe:") {
			t.Fatalf("probe evidence %q is not labelled as the probe's", e)
		}
	}
}
