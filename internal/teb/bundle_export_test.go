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

func TestDockerExportArgsRequireOfflineNoProxyAndReadOnlyWorkspace(t *testing.T) {
	ws := t.TempDir()
	outDir := t.TempDir()
	cidFile := filepath.Join(t.TempDir(), "export-1.cid")

	req := teb.OCIRequest{
		AttemptID:         domain.ID("attempt_abc"),
		ContainerName:     "s42-export-attempt_abc-1",
		CIDFile:           cidFile,
		Role:              "export",
		Image:             "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64),
		Workspace:         ws,
		WorkspaceReadOnly: true,
		ExportDir:         outDir,
		Entrypoint:        "/bin/sh",
		Command:           []string{"-c", "echo ok"},
		Profile:           teb.EnforcedOfflineProfile(),
		Limits: teb.ResourceLimits{
			PIDs:        64,
			MemoryBytes: 256 << 20,
			CPUs:        0.5,
			TmpfsBytes:  64 << 20,
		},
	}

	args, err := teb.DockerCreateArgs(req)
	if err != nil {
		t.Fatalf("DockerCreateArgs for export failed: %v", err)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"--network=none",
		"--read-only",
		"--entrypoint=/bin/sh",
		"--name=s42-export-attempt_abc-1",
		"--label=summa42.role=export",
		"type=bind,src=" + ws + ",dst=/workspace,readonly",
		"type=bind,src=" + outDir + ",dst=/out",
		"--tmpfs=/tmp:rw,nosuid,nodev,size=67108864,uid=65532,gid=65532",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("export args missing %q: %#v", want, args)
		}
	}
	if strings.Contains(joined, "/run/s42-proxy") {
		t.Fatalf("export args must NOT mount /run/s42-proxy: %#v", args)
	}
	if strings.Contains(joined, ",exec,") {
		t.Fatalf("export container /tmp must NOT enable exec: %#v", args)
	}

	// Refuses mixing ExportDir with ProxyDir or writable workspace.
	badProxy := req
	badProxy.ProxyDir = t.TempDir()
	badProxy.Profile = teb.EnforcedProxyProfile()
	if _, err := teb.DockerCreateArgs(badProxy); err == nil {
		t.Fatal("expected ExportDir + ProxyDir to be refused")
	}
	badRW := req
	badRW.WorkspaceReadOnly = false
	if _, err := teb.DockerCreateArgs(badRW); err == nil {
		t.Fatal("expected ExportDir with writable /workspace to be refused")
	}

	// Verify ExportWorkspaceBundle invokes Step-2 container cleanly.
	tmp := t.TempDir()
	mockDocker := filepath.Join(tmp, "docker")
	dockerLog := filepath.Join(tmp, "export.log")
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  create)
    cidfile=""
    for a in "$@"; do case "$a" in --cidfile=*) cidfile="${a#--cidfile=}" ;; esac; done
    printf 'cid-exp-1\n' > "$cidfile"
    printf 'cid-exp-1\n'
    ;;
  inspect)
    cat <<EOF
[{"Id":"cid-exp-1","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + ws + `","Destination":"/workspace","RW":false},{"Type":"bind","Source":"` + outDir + `","Destination":"/out","RW":true}]}]
EOF
    ;;
  start)
    printf '# v2 git bundle\nfake\n' > "` + outDir + `/candidate.bundle"
    echo "EXPORTED"
    ;;
  rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prov := teb.NewDockerProvider(mockDocker)
	expRes, err := prov.ExportWorkspaceBundle(context.Background(), teb.BundleExportRequest{
		AttemptID:   domain.ID("attempt_abc"),
		Sequence:    1,
		Image:       req.Image,
		Workspace:   ws,
		ExportDir:   outDir,
		BaseSHA:     strings.Repeat("0", 40),
		MemoryBytes: 256 << 20,
	})
	if err != nil {
		t.Fatalf("ExportWorkspaceBundle failed: %v", err)
	}
	if !expRes.Created || expRes.BundlePath != filepath.Join(outDir, "candidate.bundle") {
		t.Fatalf("unexpected export result: %+v", expRes)
	}
}

// TestExportContainerKilledOnFreeze (F14): the Step-2 export container must
// be covered by the same freeze watcher as the agent container, so a failed
// CheckAlive (lease lost / freeze) kills it at once instead of letting it
// run until the outer wall-time context fires. The mock docker hangs in
// `start` and logs every invocation; the test fails if no `kill` reaches
// the container.
//
// Note: this test needs the CheckAlive seam on BundleExportRequest. Routing
// the export through WatchAndRun also needs WorkspaceReadOnly/ExportDir on
// ExecutionRequest (internal/teb/provider.go, unlisted) — see the F14
// handover.
func TestExportContainerKilledOnFreeze(t *testing.T) {
	ws := t.TempDir()
	outDir := t.TempDir()
	tmp := t.TempDir()
	mockDocker := filepath.Join(tmp, "docker")
	dockerLog := filepath.Join(tmp, "export.log")
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  create)
    cidfile=""
    for a in "$@"; do case "$a" in --cidfile=*) cidfile="${a#--cidfile=}" ;; esac; done
    printf 'cid-exp-1\n' > "$cidfile"
    printf 'cid-exp-1\n'
    ;;
  inspect)
    cat <<EOF
[{"Id":"cid-exp-1","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + ws + `","Destination":"/workspace","RW":false},{"Type":"bind","Source":"` + outDir + `","Destination":"/out","RW":true}]}]
EOF
    ;;
  start)
    sleep 60
    echo "EXPORTED"
    ;;
  kill) exit 0 ;;
  rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prov := teb.NewDockerProvider(mockDocker)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := prov.ExportWorkspaceBundle(ctx, teb.BundleExportRequest{
		AttemptID:   domain.ID("attempt_abc"),
		Sequence:    1,
		Image:       "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64),
		Workspace:   ws,
		ExportDir:   outDir,
		BaseSHA:     strings.Repeat("0", 40),
		MemoryBytes: 256 << 20,
		CheckAlive: func(ctx context.Context) error {
			return errors.New("freeze: attempt lease lost")
		},
	})
	if err == nil {
		t.Fatal("expected ExportWorkspaceBundle to fail when CheckAlive fails, got nil error")
	}
	rawLog, readErr := os.ReadFile(dockerLog)
	if readErr != nil {
		t.Fatalf("read docker log: %v", readErr)
	}
	if !strings.Contains(string(rawLog), "kill cid-exp-1") {
		t.Fatalf("expected the frozen export container to be killed, docker log:\n%s\n(err: %v)", rawLog, err)
	}
}
