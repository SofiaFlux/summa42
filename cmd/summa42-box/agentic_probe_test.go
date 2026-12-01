//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/project"
)

func TestAgenticProbeReadsProjectManifestAndRunsOCILifecycle(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()
	slug := "agentic-proj"
	digest := strings.Repeat("d", 64)
	wsRoot := filepath.Join(f.home, "ws", slug)
	repoDir := filepath.Join(f.home, "repos", slug)
	credFile := filepath.Join(f.home, "cred_"+slug)
	for _, d := range []string{wsRoot, repoDir, filepath.Join(f.home, "projects", slug)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(credFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd, err := project.NewCreateCommand(f.owner, domain.ID(f.collectiveID), slug, slug, "create "+slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	proj, err := f.projects.CreateSigned(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	rawManifest, err := json.MarshalIndent(map[string]any{
		"schema_version": 1,
		"project":        slug,
		"agentic":        "required",
		"sandbox_image":  "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		"sandbox_limits": map[string]any{
			"pids":                  128,
			"memory_bytes":          1073741824,
			"cpus":                  1.5,
			"tmpfs_bytes":           268435456,
			"workspace_quota_bytes": 536870912,
			"max_attempt_wall_time": "1h",
		},
		"data_class":     "public",
		"workspace_root": wsRoot,
		"repositories": []map[string]any{{
			"id":              "main",
			"host":            "github",
			"repository":      "SofiaFlux/" + slug,
			"local_path":      repoDir,
			"base_branch":     "main",
			"credential_file": credFile,
			"data_class":      "public",
		}},
		"models": map[string]any{
			"producer": map[string]any{"binary": "claude", "user": "nobody", "timeout": "10m"},
			"reviewer": map[string]any{"binary": "codex", "user": "daemon", "timeout": "10m"},
		},
		"limits": map[string]any{"max_steps": 3, "remaining_budget": 10, "max_repairs": 1},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "projects", slug, "project.json"), rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	_, mDigest, err := project.LoadManifestFile(f.home, slug)
	if err != nil {
		t.Fatal(err)
	}
	aCmd, err := project.NewApplyCommand(f.owner, domain.ID(f.collectiveID), proj.ID, slug, mDigest, "apply", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.projects.ApplyManifestSigned(ctx, aCmd); err != nil {
		t.Fatal(err)
	}

	probeWs := filepath.Join(f.home, "probe-ws")
	if err := os.MkdirAll(probeWs, 0o755); err != nil {
		t.Fatal(err)
	}
	dockerLog := filepath.Join(f.home, "mock-docker.log")
	mockDocker := filepath.Join(f.home, "docker")
	mockScript := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  info) echo "29.1.3" ;;
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in --cidfile=*) cidfile="${arg#--cidfile=}" ;; esac
    done
    printf 'cid-probe-1\n' > "$cidfile"
    printf 'cid-probe-1\n'
    ;;
  inspect)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "` + dockerLog + `" | tail -n1 | sed 's/^src=//;s/,dst=.*//')
    cat <<EOF
[{"Id":"cid-probe-1","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":128,"Memory":1073741824,"MemorySwap":1073741824,"NanoCpus":1500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=268435456,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + probeWs + `","Destination":"/workspace","RW":true},{"Type":"bind","Source":"${proxy_src}","Destination":"/run/s42-proxy","RW":false}]}]
EOF
    ;;
  start) echo "probe-ok" ;;
  rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := executeAgenticProbe(ctx, []string{
		"--project", slug,
		"--workspace", probeWs,
		"--docker-binary", mockDocker,
		"--", "true",
	}, &out); err != nil {
		t.Fatalf("executeAgenticProbe failed: %v", err)
	}

	var parsed struct {
		Project          string `json:"project"`
		Image            string `json:"image"`
		InspectVerified  bool   `json:"inspect_verified"`
		EnforcementLevel string `json:"enforcement_level"`
		ExitCode         int    `json:"exit_code"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("decode agentic-probe output %q: %v", out.String(), err)
	}
	if parsed.Project != slug || parsed.Image != "ghcr.io/sofiaflux/sandbox@sha256:"+digest || !parsed.InspectVerified || parsed.EnforcementLevel != "ENFORCED" || parsed.ExitCode != 0 {
		t.Fatalf("unexpected probe output: %+v", parsed)
	}
}
