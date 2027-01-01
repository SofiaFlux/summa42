package ghtriage_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func TestPaidProfileRefusedWithoutMoneyLedger(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)

	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   "docker",
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64),
		CostControl:    "", // NOT PREPAID_QUOTA -> must fail closed!
		AllowedPaths:   cfg.AllowedPaths,
		Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		WatchInterval:  50 * time.Millisecond,
	})
	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "PREPAID_QUOTA") {
		t.Fatalf("expected refusal for non-PREPAID_QUOTA profile, got err=%v", err)
	}
}

func TestAgenticImplementPreferredFallsBackOnDockerUnavailableAndRequiredFailsClosed(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)
	missingDocker := filepath.Join(t.TempDir(), "no-such-docker")

	// Mode="required" with Docker unavailable must fail closed cleanly with ErrProviderUnavailable.
	reqImpl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   missingDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64),
		CostControl:    "PREPAID_QUOTA",
		AllowedPaths:   cfg.AllowedPaths,
		Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		ResolveWriteArgs: func(string, bool, bool) ([]string, error) {
			return []string{"-p"}, nil
		},
	})
	if _, err := reqImpl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir()); !errors.Is(err, teb.ErrProviderUnavailable) {
		t.Fatalf("expected ErrProviderUnavailable in required mode, got %v", err)
	}

	// Mode="preferred" downgrades explicitly to JSON edits and records fallback evidence.
	f2, cfg2, caseID2 := readyImplementation(t)
	prefImpl := newImplementer(t, f2, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "preferred",
		DockerBinary:   missingDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64),
		CostControl:    "PREPAID_QUOTA",
		AllowedPaths:   cfg2.AllowedPaths,
		Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		ResolveWriteArgs: func(string, bool, bool) ([]string, error) {
			return []string{"-p"}, nil
		},
	})
	res, err := prefImpl.Prepare(f2.ctx, caseID2, cfg2.Source.LocalPath, t.TempDir())
	if err != nil || res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("preferred mode fallback failed: res=%+v err=%v", res, err)
	}
	if _, raw, found, err := f2.evidenceStore.FindBySubject(f2.ctx, ghtriage.KindAgenticFallback, string(caseID2)); err != nil || !found || !strings.Contains(string(raw), `"mode":"json_edits"`) {
		t.Fatalf("expected recorded agentic fallback evidence, found=%v err=%v raw=%s", found, err, raw)
	}
}

func TestAgentCanBuildAndRunTestsInsideAndResultIsReadFromGitNotFromAgentClaim(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)
	tmp := t.TempDir()
	digest := strings.Repeat("c", 64)
	dockerLog := filepath.Join(tmp, "agent-impl.log")
	mockDocker := filepath.Join(tmp, "docker")

	// Simulates:
	// 1. AuditImage -> clean image scan
	// 2. Step-1 container -> runs with --network=none, proxy.sock ro mount, NO real credentials in env,
	//    builds/mutates code.go via real git commit inside /workspace, and returns lying stdout claim!
	// 3. Step-2 export container -> creates /out/candidate.bundle from /workspace:ro
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  info) echo "29.1.3" ;;
  image)
    cat <<'EOF'
[{"Id":"sha256:` + digest + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":null}}]
EOF
    ;;
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in --cidfile=*) cidfile="${arg#--cidfile=}" ;; esac
    done
    # Distinguish Step-2 export, scan, vs Step-1 agent container cleanly by mounts/entrypoint
    printf 'cid-impl-%s\n' "$(wc -l < "` + dockerLog + `")" > "$cidfile"
    cat "$cidfile"
    ;;
  inspect)
    cid="$1"
    last_create=$(grep '^create ' "` + dockerLog + `" | tail -n1 || true)
    ws_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/workspace[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/out' | sed 's/^src=//;s/,dst=.*//' || true)
    # F10: echo the accepted-plan mount back, when the create line
    # carries one, so the pre-start inspect sees the same mounts the
    # agent container was created with.
    plan_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/task/plan.md[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    # F12 ownership/cleanup helpers: exactly /workspace + /out, both rw.
    if printf '%s\n' "$last_create" | grep -q -- '--label=summa42.role=ownership'; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"0:0","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":["CAP_CHOWN","CAP_DAC_READ_SEARCH"],"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif printf '%s\n' "$last_create" | grep -q -- '--label=summa42.role=cleanup'; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$out_src" ]; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":["GIT_CONFIG_GLOBAL=/dev/null","GIT_CONFIG_NOSYSTEM=1","GIT_NO_REPLACE_OBJECTS=1"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":false},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$proxy_src" ]; then
      plan_mount=""
      if [ -n "$plan_src" ]; then plan_mount=",{\"Type\":\"bind\",\"Source\":\"$plan_src\",\"Destination\":\"/task/plan.md\",\"RW\":false}"; fi
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$proxy_src","Destination":"/run/s42-proxy","RW":false}$plan_mount]}]
EOF
    else
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[]},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true}]}]
EOF
    fi
    ;;
  start)
    last_create=$(grep '^create ' "` + dockerLog + `" | tail -n1 || true)
    case "$last_create" in *--name=s42-probe-*)
      # Probe container (F01): emulate the in-container negative egress
      # probe — GET /s42/probe through the bridge and exit 0 (direct egress
      # blocked). It commits nothing; the agent container does that later.
      proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
      if [ -n "$proxy_src" ] && [ -S "$proxy_src/proxy.sock" ]; then
        python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      fi
      echo "PROBE_OK"
      exit 0
      ;;
    esac
    ws_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/workspace[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/out' | sed 's/^src=//;s/,dst=.*//' || true)
    case "$last_create" in *--label=summa42.role=ownership*|*--label=summa42.role=cleanup*)
      # F12 helpers: no-op success (real chown/emptying is tested in teb;
      # deleting workspace contents here would break the export/agent mocks).
      echo "OK"
      exit 0
      ;;
    esac
    if [ -n "$out_src" ]; then
      rm -f "$out_src/candidate.bundle"
      git -C "$ws_src" bundle create "$out_src/candidate.bundle" "` + cfg.Source.Commit + `..HEAD"
    elif [ -n "$proxy_src" ]; then
      # Verify real credential is NOT reachable inside env, proxy socket IS present & reachable,
      # write real code.go commit, and print a lying stdout summary claiming nothing changed!
      if env | grep -q 'sk-ant-live-secret'; then echo "LEAKED_CREDENTIAL" >&2; exit 9; fi
      python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      printf 'package test\n// agentic built and tested\n' > "$ws_src/code.go"
      git -C "$ws_src" add code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "agentic change"
      echo '{"summary":"FAKE_CLAIM: edited other.go","all_passed":true}'
    else
      echo "OK"
    fi
    ;;
  kill|rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Set a host credential env variable that MUST NOT enter the sandbox!
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")

	var invokedModelArgs []string
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   mockDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:     "/usr/local/bin/s42-entrypoint",
		CostControl:    "PREPAID_QUOTA",
		Model:          "claude-sonnet-4-5",
		AllowedPaths:   cfg.AllowedPaths,
		Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:      &nopUsageSink{},
		WatchInterval:  100 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			if !inspectOK || !egressOK {
				return nil, errors.New("not verified")
			}
			invokedModelArgs = []string{"-p", "--model", model, "--dangerously-skip-permissions"}
			return invokedModelArgs, nil
		},
	})

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("agentic Prepare failed: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected AllPassed ImplementationRecord, got %+v", res.Record)
	}
	// Result comes from verified Git bundle (ChangedPaths == ["code.go"]), ignoring agent's FAKE_CLAIM!
	if len(res.Record.ChangedPaths) != 1 || res.Record.ChangedPaths[0] != "code.go" || strings.Contains(res.Record.Summary, "FAKE_CLAIM") {
		t.Fatalf("unexpected candidate metadata (should come from Box git, not agent claim): %+v", res.Record)
	}
	if len(invokedModelArgs) == 0 {
		t.Fatal("expected ResolveWriteArgs to be invoked")
	}
	// Confirm Box source repo stayed clean!
	if out, _ := exec.CommandContext(f.ctx, "git", "-C", cfg.Source.LocalPath, "status", "--porcelain").Output(); len(out) != 0 {
		t.Fatalf("source repository mutated: %s", out)
	}
	_ = repoworkspace.VerifyCandidate
}

type nopUsageSink struct{}

func (*nopUsageSink) ReserveRequest(context.Context, domain.ID, string, string) (domain.ID, error) {
	return domain.ID("res_1"), nil
}
func (*nopUsageSink) CheckAttemptGate(context.Context, domain.ID) error { return nil }
func (*nopUsageSink) SettleRequest(context.Context, domain.ID, domain.ID, string, int64, int64, string) error {
	return nil
}
func (*nopUsageSink) RecordEgressDenied(context.Context, domain.ID, string, string) error {
	return nil
}

// F20: mediated fetch requires an evidence recorder; the fake sink
// records nothing but satisfies the interface so fetch configs build.
func (*nopUsageSink) RecordFetchEvidence(context.Context, domain.ID, teb.FetchEvidence) error {
	return nil
}

// TestAcceptedPlanReachesHarness (F10): the agent must receive the accepted
// plan. The fake docker fails the agent container unless the plan text is
// found in the read-only file mounted at /task/plan.md, the harness task
// argument carries the "Implement the plan in /task/plan.md" prompt, and the
// SUMMA42_PLAN_PATH variable (fan-out extraEnv pattern, agentic_fanout.go)
// names that path.
func TestAcceptedPlanReachesHarness(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)
	tmp := t.TempDir()
	digest := strings.Repeat("c", 64)
	dockerLog := filepath.Join(tmp, "agent-impl.log")
	mockDocker := filepath.Join(tmp, "docker")

	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  info) echo "29.1.3" ;;
  image)
    cat <<'EOF'
[{"Id":"sha256:` + digest + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":null}}]
EOF
    ;;
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in --cidfile=*) cidfile="${arg#--cidfile=}" ;; esac
    done
    printf 'cid-impl-%s\n' "$(wc -l < "` + dockerLog + `")" > "$cidfile"
    cat "$cidfile"
    ;;
  inspect)
    cid="$1"
    last_create=$(grep '^create ' "` + dockerLog + `" | tail -n1 || true)
    ws_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/workspace[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/out' | sed 's/^src=//;s/,dst=.*//' || true)
    plan_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/task/plan.md[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    # F12 ownership/cleanup helpers: exactly /workspace + /out, both rw.
    if printf '%s\n' "$last_create" | grep -q -- '--label=summa42.role=ownership'; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"0:0","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":["CAP_CHOWN","CAP_DAC_READ_SEARCH"],"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif printf '%s\n' "$last_create" | grep -q -- '--label=summa42.role=cleanup'; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$out_src" ]; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":["GIT_CONFIG_GLOBAL=/dev/null","GIT_CONFIG_NOSYSTEM=1","GIT_NO_REPLACE_OBJECTS=1"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":false},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$proxy_src" ]; then
      plan_mount=""
      if [ -n "$plan_src" ]; then plan_mount=",{\"Type\":\"bind\",\"Source\":\"$plan_src\",\"Destination\":\"/task/plan.md\",\"RW\":false}"; fi
      plan_env=""
      if printf '%s\n' "$last_create" | grep -q 'SUMMA42_PLAN_PATH=/task/plan.md'; then plan_env=',"SUMMA42_PLAN_PATH=/task/plan.md"'; fi
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"$plan_env]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$proxy_src","Destination":"/run/s42-proxy","RW":false}$plan_mount]}]
EOF
    else
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[]},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true}]}]
EOF
    fi
    ;;
  start)
    last_create=$(grep '^create ' "` + dockerLog + `" | tail -n1 || true)
    ws_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/workspace[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/out' | sed 's/^src=//;s/,dst=.*//' || true)
    case "$last_create" in *--label=summa42.role=ownership*|*--label=summa42.role=cleanup*)
      # F12 helpers: no-op success (real chown/emptying is tested in teb;
      # deleting workspace contents here would break the export/agent mocks).
      echo "OK"
      exit 0
      ;;
    esac
    if [ -n "$out_src" ]; then
      rm -f "$out_src/candidate.bundle"
      git -C "$ws_src" bundle create "$out_src/candidate.bundle" "` + cfg.Source.Commit + `..HEAD"
    elif [ -n "$proxy_src" ]; then
      # The F01 egress probe (s42-probe-*) shares the proxy mount but is not
      # the agent: it only needs the mediated /s42/probe hit (so the proxy
      # records ProbeObserved) and exit 0 (direct egress blocked).
      case "$last_create" in
        *--name=s42-attempt-*) ;;
        *)
          python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
          echo "OK"
          exit 0
          ;;
      esac
      # F10: the agent container must receive the accepted plan.
      plan_mount=$(printf '%s\n' "$last_create" | grep -o -e '--mount=type=bind,src=[^ ]*,dst=/task/plan.md,readonly' || true)
      if [ -z "$plan_mount" ]; then echo "F10: no read-only /task/plan.md mount in docker create args" >&2; exit 9; fi
      plan_src=$(printf '%s\n' "$plan_mount" | sed 's/.*src=//;s/,dst=.*//')
      # F10 (Opus): the plan file must be world-readable (0444) — the
      # agent runs as UID 65532 and could not read a Box-owned 0600
      # file on a real daemon. A 0600 file fails this test.
      plan_mode=$(stat -c %a "$plan_src")
      if [ "$plan_mode" != "444" ]; then echo "F10: plan file mode $plan_mode, want 444" >&2; exit 9; fi
      if ! grep -q 'Fix the save crash' "$plan_src" || ! grep -q 'Fix save' "$plan_src"; then echo "F10: accepted plan text not found in mounted /task/plan.md" >&2; exit 9; fi
      if ! printf '%s\n' "$last_create" | grep -q 'Implement the plan in /task/plan.md'; then echo "F10: harness task argument missing prompt for /task/plan.md" >&2; exit 9; fi
      if ! printf '%s\n' "$last_create" | grep -q 'SUMMA42_PLAN_PATH=/task/plan.md'; then echo "F10: SUMMA42_PLAN_PATH env missing" >&2; exit 9; fi
      if env | grep -q 'sk-ant-live-secret'; then echo "LEAKED_CREDENTIAL" >&2; exit 9; fi
      python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      printf 'package test\n// agentic built and tested\n' > "$ws_src/code.go"
      git -C "$ws_src" add code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "agentic change"
      echo '{"summary":"implemented accepted plan","all_passed":true}'
    else
      echo "OK"
    fi
    ;;
  kill|rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")

	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   mockDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:     "/usr/local/bin/s42-entrypoint",
		CostControl:    "PREPAID_QUOTA",
		Model:          "claude-sonnet-4-5",
		AllowedPaths:   cfg.AllowedPaths,
		Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:      &nopUsageSink{},
		WatchInterval:  100 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			if !inspectOK || !egressOK {
				return nil, errors.New("not verified")
			}
			return []string{"-p", "--model", model, "--dangerously-skip-permissions"}, nil
		},
	})

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("agentic Prepare failed, plan did not reach harness: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected AllPassed ImplementationRecord, got %+v", res.Record)
	}
	if len(res.Record.ChangedPaths) != 1 || res.Record.ChangedPaths[0] != "code.go" {
		t.Fatalf("unexpected candidate metadata: %+v", res.Record)
	}
}

// writeAgenticMockDocker writes the mock Docker binary the single-sandbox
// agentic path shells out to, parameterized by the file the fake agent
// commits inside /workspace. It mirrors the mock in
// TestAgentCanBuildAndRunTestsInsideAndResultIsReadFromGitNotFromAgentClaim:
// image inspection, container create/inspect/start, and an export step that
// bundles the agent's commit. Every invocation is appended to dockerLog.
func writeAgenticMockDocker(t *testing.T, tmp, digest, dockerLog, commit, writtenFile string) string {
	t.Helper()
	mockDocker := filepath.Join(tmp, "docker")
	// Control files for the F01 probe emulation: creating probe-fail makes
	// the probe container exit 1 (direct egress reachable); creating
	// inspect-fail makes the probe container's inspect fail. Both are
	// absent by default, so the probe passes.
	probeFail := filepath.Join(tmp, "probe-fail")
	inspectFail := filepath.Join(tmp, "inspect-fail")
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  info) echo "29.1.3" ;;
  image)
    cat <<'EOF'
[{"Id":"sha256:` + digest + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":null}}]
EOF
    ;;
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in --cidfile=*) cidfile="${arg#--cidfile=}" ;; esac
    done
    printf 'cid-impl-%s\n' "$(wc -l < "` + dockerLog + `")" > "$cidfile"
    cat "$cidfile"
    ;;
  inspect)
    cid="$1"
    last_create=$(grep '^create ' "` + dockerLog + `" | tail -n1 || true)
    case "$last_create" in *--name=s42-probe-*)
      # Probe container: the inspect-fail control file makes its inspect
      # fail, so the pre-start inspect evidence is missing (F01).
      if [ -f "` + inspectFail + `" ]; then echo "inspect failed (test control)" >&2; exit 1; fi
      ;;
    esac
    ws_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/workspace[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/out' | sed 's/^src=//;s/,dst=.*//' || true)
    # F10: echo the accepted-plan mount back, when the create line
    # carries one, so the pre-start inspect sees the same mounts the
    # agent container was created with.
    plan_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/task/plan.md[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    # F12 ownership/cleanup helpers: exactly /workspace + /out, both rw.
    if printf '%s\n' "$last_create" | grep -q -- '--label=summa42.role=ownership'; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"0:0","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":["CAP_CHOWN","CAP_DAC_READ_SEARCH"],"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif printf '%s\n' "$last_create" | grep -q -- '--label=summa42.role=cleanup'; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$out_src" ]; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":["GIT_CONFIG_GLOBAL=/dev/null","GIT_CONFIG_NOSYSTEM=1","GIT_NO_REPLACE_OBJECTS=1"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":false},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$proxy_src" ]; then
      plan_mount=""
      if [ -n "$plan_src" ]; then plan_mount=",{\"Type\":\"bind\",\"Source\":\"$plan_src\",\"Destination\":\"/task/plan.md\",\"RW\":false}"; fi
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$proxy_src","Destination":"/run/s42-proxy","RW":false}$plan_mount]}]
EOF
    else
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true}]}]
EOF
    fi
    ;;
  start)
    last_create=$(grep '^create ' "` + dockerLog + `" | tail -n1 || true)
    case "$last_create" in *--name=s42-probe-*)
      # Probe container: emulate the in-container negative egress probe.
      # The probe GETs /s42/probe through the bridge (mediated path) and
      # exits 0 only when direct egress is blocked; the probe-fail control
      # file makes it exit 1 (direct egress reachable). It commits nothing.
      proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
      if [ -n "$proxy_src" ] && [ -S "$proxy_src/proxy.sock" ]; then
        python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      fi
      if [ -f "` + probeFail + `" ]; then echo "probe failed: direct egress reachable" >&2; exit 1; fi
      echo "PROBE_OK"
      exit 0
      ;;
    esac
    ws_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/workspace[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/run/s42-proxy' | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/out' | sed 's/^src=//;s/,dst=.*//' || true)
    case "$last_create" in *--label=summa42.role=ownership*|*--label=summa42.role=cleanup*)
      # F12 helpers: no-op success (real chown/emptying is tested in teb;
      # deleting workspace contents here would break the export/agent mocks).
      echo "OK"
      exit 0
      ;;
    esac
    if [ -n "$out_src" ]; then
      rm -f "$out_src/candidate.bundle"
      git -C "$ws_src" bundle create "$out_src/candidate.bundle" "` + commit + `..HEAD"
    elif [ -n "$proxy_src" ]; then
      if env | grep -q 'sk-ant-live-secret'; then echo "LEAKED_CREDENTIAL" >&2; exit 9; fi
      # F63: keep a copy of the mounted plan file for the test to read.
      plan_src=$(printf '%s\n' "$last_create" | grep -o 'src=[^,]*,dst=/task/plan.md[^ ]*' | sed 's/^src=//;s/,dst=.*//' || true)
      if [ -n "$plan_src" ]; then cp "$plan_src" "` + dockerLog + `.plan"; fi
      python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      printf 'package test\n// agentic built and tested\n' > "$ws_src/` + writtenFile + `"
      git -C "$ws_src" add ` + writtenFile + `
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "agentic change"
      echo '{"summary":"FAKE_CLAIM: edited other.go","all_passed":true}'
    else
      echo "OK"
    fi
    ;;
  kill|rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return mockDocker
}

// TestAgenticCandidateOutsidePlanScopeRefused (F02): the agent's candidate
// edits a file the manifest allows but the grounded plan contract never
// named, so the unified owner scope (plan ∩ manifest) refuses the candidate
// at collection instead of letting it through on the manifest scope alone.
func TestAgenticCandidateOutsidePlanScopeRefused(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)
	tmp := t.TempDir()
	digest := strings.Repeat("c", 64)
	dockerLog := filepath.Join(tmp, "agent-impl.log")
	mockDocker := writeAgenticMockDocker(t, tmp, digest, dockerLog, cfg.Source.Commit, "other.go")

	// Set a host credential env variable that MUST NOT enter the sandbox.
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")

	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   mockDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:     "/usr/local/bin/s42-entrypoint",
		CostControl:    "PREPAID_QUOTA",
		Model:          "claude-sonnet-4-5",
		// Manifest scope is WIDER than the plan contract: it allows other.go,
		// which the plan (code.go, code_test.go) never named.
		AllowedPaths:  append(append([]string(nil), cfg.AllowedPaths...), "other.go"),
		Limits:        teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:     &nopUsageSink{},
		WatchInterval: 100 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			if !inspectOK || !egressOK {
				return nil, errors.New("not verified")
			}
			return []string{"-p", "--model", model, "--dangerously-skip-permissions"}, nil
		},
	})

	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "exceeds allowed paths/prefixes") {
		t.Fatalf("expected collection refusal for a candidate outside the plan scope, got err=%v", err)
	}
}

// TestEmptyScopeRefuses (F02): the plan contract and the manifest scope are
// disjoint, so the unified owner scope is empty and the run must fail closed
// before any sandbox starts — no attempt is consumed and no container is
// created (the Docker log may hold only the provider availability probe).
func TestEmptyScopeRefuses(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)
	tmp := t.TempDir()
	digest := strings.Repeat("c", 64)
	dockerLog := filepath.Join(tmp, "agent-impl.log")
	mockDocker := writeAgenticMockDocker(t, tmp, digest, dockerLog, cfg.Source.Commit, "code.go")

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")

	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   mockDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:     "/usr/local/bin/s42-entrypoint",
		CostControl:    "PREPAID_QUOTA",
		Model:          "claude-sonnet-4-5",
		// Manifest scope is disjoint from the plan contract (code.go,
		// code_test.go): the intersection is empty.
		AllowedPaths:  []string{"other.go"},
		Limits:        teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:     &nopUsageSink{},
		WatchInterval: 100 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			if !inspectOK || !egressOK {
				return nil, errors.New("not verified")
			}
			return []string{"-p", "--model", model, "--dangerously-skip-permissions"}, nil
		},
	})

	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "empty owner scope") {
		t.Fatalf("expected empty-scope refusal before any sandbox starts, got err=%v", err)
	}
	log, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "create ") {
		t.Fatalf("empty scope must refuse before any sandbox container is created, docker log:\n%s", log)
	}
}

// TestWriteArgsRefusedWithoutEgressAssessment (F01): the write-mode gate
// must use real evidence. When the pre-start inspect or the in-container
// negative egress probe fails, ResolveWriteArgs is not reached and the
// Attempt fails closed — no agent container starts.
func TestWriteArgsRefusedWithoutEgressAssessment(t *testing.T) {
	for _, tc := range []struct {
		name        string
		controlFile string
	}{
		{"egress probe fails", "probe-fail"},
		{"inspect fails", "inspect-fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg, caseID := readyImplementation(t)
			tmp := t.TempDir()
			digest := strings.Repeat("c", 64)
			dockerLog := filepath.Join(tmp, "agent-impl.log")
			mockDocker := writeAgenticMockDocker(t, tmp, digest, dockerLog, cfg.Source.Commit, "code.go")
			// The mock's probe emulation fails when this file exists.
			if err := os.WriteFile(filepath.Join(tmp, tc.controlFile), []byte("fail\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")

			resolveCalled := false
			impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
				ProviderRoutes: testProviderRoutes(),
				Mode:           "required",
				DockerBinary:   mockDocker,
				Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
				Entrypoint:     "/usr/local/bin/s42-entrypoint",
				CostControl:    "PREPAID_QUOTA",
				Model:          "claude-sonnet-4-5",
				AllowedPaths:   cfg.AllowedPaths,
				Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
				UsageSink:      &nopUsageSink{},
				WatchInterval:  100 * time.Millisecond,
				ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
					resolveCalled = true
					return []string{"-p", "--model", model, "--dangerously-skip-permissions"}, nil
				},
			})

			_, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
			if err == nil {
				t.Fatalf("expected Prepare to fail closed when %s, got success", tc.name)
			}
			lower := strings.ToLower(err.Error())
			if !strings.Contains(lower, "egress") && !strings.Contains(lower, "inspect") {
				t.Fatalf("expected the failure to name the egress assessment or the inspect, got err=%v", err)
			}
			if resolveCalled {
				t.Fatalf("ResolveWriteArgs must not be reached when %s", tc.name)
			}
			log, err := os.ReadFile(dockerLog)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(log), "s42-attempt-") {
				t.Fatalf("no agent container may start when %s, docker log:\n%s", tc.name, log)
			}
			if !strings.Contains(string(log), "s42-probe-") {
				t.Fatalf("expected the pre-start probe container to run when %s, docker log:\n%s", tc.name, log)
			}
		})
	}
}

// testProviderRoutes is the credentialed anthropic route the implement tests
// hand to AgenticConfig (F11: the implement path has no default route and
// refuses one without a TokenProvider). The fake docker never sends model
// traffic, so the static token is never used upstream.
func testProviderRoutes() []teb.ProxyRoute {
	upstream, _ := url.Parse("https://api.anthropic.com")
	return []teb.ProxyRoute{{
		Prefix:        "/provider/anthropic",
		Provider:      "anthropic",
		Upstream:      upstream,
		TokenProvider: staticRouteToken("test-token"),
		RequiredBetas: []string{"oauth-2025-04-20"},
		AllowedPaths: map[string][]string{
			"/v1/messages":              {http.MethodPost},
			"/v1/messages/count_tokens": {http.MethodPost},
		},
	}}
}

type staticRouteToken string

func (s staticRouteToken) Token(context.Context) (string, error) { return string(s), nil }
