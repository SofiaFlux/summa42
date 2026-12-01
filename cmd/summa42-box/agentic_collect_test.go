//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgenticCollectCommandBuildsVerifiedCandidateFromStep2Export(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	srcRepo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		c := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=b@t", "GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=b@t")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(srcRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(srcRepo, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(srcRepo, "add", "app.go")
	runGit(srcRepo, "commit", "-qm", "base")
	baseSHA := runGit(srcRepo, "rev-parse", "HEAD")

	agentWs := filepath.Join(tmp, "agent-ws")
	if out, err := exec.CommandContext(ctx, "git", "clone", "-q", srcRepo, agentWs).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	runGit(agentWs, "checkout", "-q", "--detach", baseSHA)
	if err := os.WriteFile(filepath.Join(agentWs, "app.go"), []byte("package main\nfunc hello() string { return \"hi\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(agentWs, "add", "app.go")
	runGit(agentWs, "commit", "-qm", "agent commit")

	exportDir := filepath.Join(tmp, "export")
	if err := os.MkdirAll(exportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	workOut := filepath.Join(tmp, "work-out")
	dockerLog := filepath.Join(tmp, "docker.log")
	mockDocker := filepath.Join(tmp, "docker")
	imageRef := "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("f", 64)

	mockScript := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + dockerLog + `"
case "$cmd" in
  info) echo "29.1.3" ;;
  create)
    cidfile=""
    for a in "$@"; do case "$a" in --cidfile=*) cidfile="${a#--cidfile=}" ;; esac; done
    printf 'cid-col-1\n' > "$cidfile"
    printf 'cid-col-1\n'
    ;;
  inspect)
    cat <<EOF
[{"Id":"cid-col-1","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + agentWs + `","Destination":"/workspace","RW":false},{"Type":"bind","Source":"` + exportDir + `","Destination":"/out","RW":true}]}]
EOF
    ;;
  start)
    git -C "` + agentWs + `" bundle create "` + exportDir + `/candidate.bundle" "` + baseSHA + `..HEAD"
    ;;
  rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := executeAgenticCollect(ctx, []string{
		"--source-repo", srcRepo,
		"--base-sha", baseSHA,
		"--workspace", agentWs,
		"--export-dir", exportDir,
		"--work-repo", workOut,
		"--image", imageRef,
		"--docker-binary", mockDocker,
		"--allowed-path", "app.go",
	}, &out); err != nil {
		t.Fatalf("executeAgenticCollect failed: %v", err)
	}

	var parsed struct {
		Candidate struct {
			BaseSHA      string   `json:"base_sha"`
			CandidateSHA string   `json:"candidate_sha"`
			ChangedPaths []string `json:"changed_paths"`
		} `json:"candidate"`
		Oversized bool `json:"oversized"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("decode collect JSON %q: %v", out.String(), err)
	}
	if parsed.Candidate.BaseSHA != baseSHA || parsed.Candidate.CandidateSHA == "" || len(parsed.Candidate.ChangedPaths) != 1 || parsed.Candidate.ChangedPaths[0] != "app.go" || parsed.Oversized {
		t.Fatalf("unexpected collect output: %+v", parsed)
	}
}

func TestAgenticCollectRejectsManifestPipelinePaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		c := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=b@t", "GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=b@t")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(srcRepo, "init", "-q")
	_ = os.WriteFile(filepath.Join(srcRepo, "app.go"), []byte("package main\n"), 0o644)
	runGit(srcRepo, "add", "app.go")
	runGit(srcRepo, "commit", "-qm", "base")
	baseSHA := runGit(srcRepo, "rev-parse", "HEAD")

	agentWs := filepath.Join(tmp, "agent-ws")
	_, _ = exec.CommandContext(ctx, "git", "clone", "-q", srcRepo, agentWs).CombinedOutput()
	runGit(agentWs, "checkout", "-q", "--detach", baseSHA)
	_ = os.MkdirAll(filepath.Join(agentWs, "ops"), 0o755)
	_ = os.WriteFile(filepath.Join(agentWs, "ops/release.yml"), []byte("steps: []\n"), 0o644)
	runGit(agentWs, "add", "ops/release.yml")
	runGit(agentWs, "commit", "-qm", "touch ops pipeline")

	exportDir := filepath.Join(tmp, "export")
	_ = os.MkdirAll(exportDir, 0o755)
	runGit(agentWs, "bundle", "create", filepath.Join(exportDir, "candidate.bundle"), baseSHA+"..HEAD")

	var out bytes.Buffer
	err := executeAgenticCollect(ctx, []string{
		"--source-repo", srcRepo,
		"--base-sha", baseSHA,
		"--export-dir", exportDir,
		"--work-repo", filepath.Join(tmp, "work"),
		"--allowed-prefix", "ops/",
		"--pipeline-path", "ops/release.yml",
	}, &out)
	if err == nil || !strings.Contains(err.Error(), "protected pipeline") {
		t.Fatalf("expected protected pipeline rejection for ops/release.yml, got err=%v", err)
	}
}
