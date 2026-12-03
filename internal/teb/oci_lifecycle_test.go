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

func TestDockerArgsAgenticLifecycleFlagsAndCredentialRefusal(t *testing.T) {
	ws := t.TempDir()
	proxyDir := t.TempDir()
	cidFile := filepath.Join(t.TempDir(), "attempt-1.cid")

	req := teb.OCIRequest{
		AttemptID:     domain.ID("attempt_123"),
		ContainerName: "s42-attempt-123",
		CIDFile:       cidFile,
		Image:         "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("b", 64),
		Workspace:     ws,
		ProxyDir:      proxyDir,
		Entrypoint:    "/usr/local/bin/s42-entrypoint",
		Command:       []string{"--help"},
		Profile:       teb.EnforcedProxyProfile(),
		Limits: teb.ResourceLimits{
			PIDs:         128,
			MemoryBytes:  1024 << 20,
			CPUs:         1.5,
			TmpfsBytes:   256 << 20,
			ShmSizeBytes: 64 << 20,
		},
		Environment: map[string]string{
			"ANTHROPIC_BASE_URL":   "http://127.0.0.1:8080/provider/anthropic",
			"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential,
		},
	}

	args, err := teb.DockerCreateArgs(req)
	if err != nil {
		t.Fatalf("DockerCreateArgs failed: %v", err)
	}
	if len(args) == 0 || args[0] != "create" {
		t.Fatalf("first arg = %v, want 'create'", args)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"--init",
		"--pull=never",
		"--log-driver=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--user=65532:65532",
		"--network=none",
		"--memory=1073741824",
		"--memory-swap=1073741824",
		"--shm-size=67108864",
		"--tmpfs=/tmp:rw,exec,nosuid,nodev,size=268435456,uid=65532,gid=65532",
		"--entrypoint=/usr/local/bin/s42-entrypoint",
		"--name=s42-attempt-123",
		"--cidfile=" + cidFile,
		"--label=summa42.attempt=attempt_123",
		"type=bind,src=" + ws + ",dst=/workspace",
		"type=bind,src=" + proxyDir + ",dst=/run/s42-proxy,readonly",
		"ANTHROPIC_AUTH_TOKEN=" + teb.PlaceholderCredential,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("DockerCreateArgs missing %q: %#v", want, args)
		}
	}
	for _, forbidden := range []string{"--rm"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("DockerCreateArgs must not include %q: %#v", forbidden, args)
		}
	}

	// Non-placeholder credential values and secret env keys must be refused.
	for k, v := range map[string]string{
		"ANTHROPIC_AUTH_TOKEN": "sk-ant-real-secret",
		"OPENAI_API_KEY":       "sk-openai-real",
		"GITHUB_TOKEN":         "ghp_secret",
		"CUSTOM_SECRET":        "oops",
	} {
		bad := req
		bad.Environment = map[string]string{k: v}
		if _, err := teb.DockerCreateArgs(bad); err == nil {
			t.Fatalf("expected credential env %s=%s to be refused", k, v)
		}
	}

	// Workspace podman.sock and symlinks must be refused.
	sockWs := t.TempDir()
	if err := os.WriteFile(filepath.Join(sockWs, "podman.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	badSock := req
	badSock.Workspace = sockWs
	if _, err := teb.DockerCreateArgs(badSock); err == nil {
		t.Fatal("expected podman.sock in workspace to be refused")
	}

	symWs := t.TempDir()
	target := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(symWs, "leak")); err != nil {
		t.Fatal(err)
	}
	badSym := req
	badSym.Workspace = symWs
	if _, err := teb.DockerCreateArgs(badSym); err == nil {
		t.Fatal("expected symlink in workspace to be refused")
	}
}

func TestDockerBackendCreateInspectStartLifecycleAndRingBuffer(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "docker.calls")
	fakeDocker := filepath.Join(tmp, "docker")

	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + logFile + `"
case "$cmd" in
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in
        --cidfile=*) cidfile="${arg#--cidfile=}" ;;
      esac
    done
    printf 'cid-test-1\n' > "$cidfile"
    printf 'cid-test-1\n'
    ;;
  inspect)
    cat <<'EOF'
[{"Id":"cid-test-1","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":128,"Memory":1073741824,"MemorySwap":1073741824,"NanoCpus":1500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=268435456,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + tmp + `/ws","Destination":"/workspace","RW":true},{"Type":"bind","Source":"` + tmp + `/proxy","Destination":"/run/s42-proxy","RW":false}]}]
EOF
    ;;
  start)
    # Emit >300 KiB on stdout with a unique tail marker to verify 256 KiB ring-buffer drain.
    python3 -c 'import sys; sys.stdout.write("A" * 300000 + "TAIL_MARKER\n")'
    ;;
  rm)
    exit 0
    ;;
  *)
    echo "unexpected docker command $cmd" >&2
    exit 2
    ;;
esac
`
	ws := filepath.Join(tmp, "ws")
	proxyDir := filepath.Join(tmp, "proxy")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(proxyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cidFile := filepath.Join(tmp, "run.cid")
	req := teb.ExecutionRequest{
		AttemptID:     domain.ID("attempt_1"),
		ContainerName: "s42-attempt-1",
		CIDFile:       cidFile,
		Image:         "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("c", 64),
		Workspace:     ws,
		ProxyDir:      proxyDir,
		Entrypoint:    "/usr/local/bin/s42-entrypoint",
		Command:       []string{"--version"},
		Profile:       teb.EnforcedProxyProfile(),
		Limits: teb.ResourceLimits{
			PIDs:         128,
			MemoryBytes:  1024 << 20,
			CPUs:         1.5,
			TmpfsBytes:   256 << 20,
			ShmSizeBytes: 64 << 20,
		},
		Environment: map[string]string{"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential},
	}

	prov := teb.NewDockerProvider(fakeDocker)
	res, err := prov.Execute(ctx, req)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !res.InspectVerified || res.EnforcementLevel != domain.EnforcementEnforced {
		t.Fatalf("expected InspectVerified ENFORCED result, got %+v", res)
	}
	if !strings.HasSuffix(res.Stdout, "TAIL_MARKER") || len(res.Stdout) > 256*1024 {
		t.Fatalf("stdout ring buffer invalid: len=%d suffixOK=%v", len(res.Stdout), strings.HasSuffix(res.Stdout, "TAIL_MARKER"))
	}
	rawCalls, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawCalls)), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "create ") || !strings.HasPrefix(lines[1], "inspect ") || !strings.HasPrefix(lines[2], "start ") || !strings.HasPrefix(lines[3], "rm ") {
		t.Fatalf("unexpected docker lifecycle order: %#v", lines)
	}

	// Tampered inspect (e.g. NetworkMode bridge) must prevent start and remove container.
	_ = os.Remove(logFile)
	_ = os.Remove(cidFile)
	tampered := strings.Replace(script, `"NetworkMode":"none"`, `"NetworkMode":"bridge"`, 1)
	if err := os.WriteFile(fakeDocker, []byte(tampered), 0o755); err != nil {
		t.Fatal(err)
	}
	resTampered, err := prov.Execute(ctx, req)
	if err == nil || !errors.Is(err, teb.ErrBypassDetected) {
		t.Fatalf("expected ErrBypassDetected on tampered inspect, got res=%+v err=%v", resTampered, err)
	}
	rawCalls2, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCalls2), "\nstart ") {
		t.Fatalf("docker start must NEVER run after tampered inspect: %s", rawCalls2)
	}
	if !strings.Contains(string(rawCalls2), "\nrm ") {
		t.Fatalf("docker rm must clean up failed create/inspect container: %s", rawCalls2)
	}
}

func TestDockerCreateArgsExportsWallTimeWithoutMutatingCaller(t *testing.T) {
	req := teb.OCIRequest{
		Image:     "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("c", 64),
		Workspace: t.TempDir(),
		ProxyDir:  t.TempDir(),
		Profile:   teb.EnforcedProxyProfile(),
		Limits: teb.ResourceLimits{
			PIDs:        64,
			MemoryBytes: 256 << 20,
			CPUs:        0.5,
		},
		Environment: map[string]string{
			"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential,
		},
		WallTime: 90 * time.Minute,
	}
	args, err := teb.DockerCreateArgs(req)
	if err != nil {
		t.Fatalf("DockerCreateArgs failed: %v", err)
	}
	joined := strings.Join(args, "\x00")
	if !strings.Contains(joined, "S42_WALL_SECONDS=5400") {
		t.Fatalf("DockerCreateArgs missing S42_WALL_SECONDS=5400: %#v", args)
	}
	if _, mutated := req.Environment["S42_WALL_SECONDS"]; mutated {
		t.Fatal("DockerCreateArgs mutated the caller's Environment map")
	}
}
