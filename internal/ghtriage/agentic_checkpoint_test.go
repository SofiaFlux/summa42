package ghtriage_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func writeCheckpointMockDocker(t *testing.T, baseSHA, stepBody string) (mockDocker, stateDir string) {
	t.Helper()
	tmp := t.TempDir()
	mockDocker = filepath.Join(tmp, "docker")
	stateDir = filepath.Join(tmp, "mock-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("d", 64)

	script := `#!/bin/sh
set -eu
STATE="` + stateDir + `"
cmd="$1"
shift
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
    argsfile=$(mktemp "$STATE/cid-XXXXXX")
    cid=$(basename "$argsfile")
    mv "$argsfile" "$STATE/$cid.args"
    printf '%s\n' "$@" > "$STATE/$cid.args"
    printf '%s\n' "$cid" > "$cidfile"
    echo "$cid"
    ;;
  inspect)
    cid="$1"
    argsfile="$STATE/$cid.args"
    if grep -q 's42-probe-' "$argsfile" 2>/dev/null; then
      # Probe container: the inspect-fail control file makes its inspect
      # fail, so the pre-start inspect evidence is missing (F01).
      if [ -f "$STATE/inspect-fail" ]; then echo "inspect failed (test control)" >&2; exit 1; fi
    fi
    ws_src=$(grep -o 'src=[^,]*,dst=/workspace[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(grep -o 'src=[^,]*,dst=/out' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    # F10: echo the accepted-plan mount back, when the create line
    # carries one, so the pre-start inspect sees the same mounts the
    # agent container was created with.
    plan_src=$(grep -o 'src=[^,]*,dst=/task/plan.md[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    # F12 ownership/cleanup helpers: exactly /workspace + /out, both rw.
    if grep -q -- '--label=summa42.role=ownership' "$argsfile" 2>/dev/null; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"0:0","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":["CAP_CHOWN","CAP_DAC_READ_SEARCH"],"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif grep -q -- '--label=summa42.role=cleanup' "$argsfile" 2>/dev/null; then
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
    if [ "$1" = "-a" ]; then shift; fi
    cid="$1"
    argsfile="$STATE/$cid.args"
    if grep -q 's42-probe-' "$argsfile" 2>/dev/null; then
      # Probe container (F01): emulate the in-container negative egress
      # probe — GET /s42/probe through the bridge and exit 0 only when
      # direct egress is blocked; the probe-fail control file makes it
      # exit 1. It commits nothing.
      proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
      if [ -n "$proxy_src" ] && [ -S "$proxy_src/proxy.sock" ]; then
        python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      fi
      if [ -f "$STATE/probe-fail" ]; then echo "probe failed: direct egress reachable" >&2; exit 1; fi
      echo "PROBE_OK"
      exit 0
    fi
    ws_src=$(grep -o 'src=[^,]*,dst=/workspace[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(grep -o 'src=[^,]*,dst=/out' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    if grep -q -- '--label=summa42.role=ownership' "$argsfile" 2>/dev/null || grep -q -- '--label=summa42.role=cleanup' "$argsfile" 2>/dev/null; then
      # F12 helpers: no-op success (real chown/emptying is tested in teb;
      # deleting workspace contents here would break the export/agent mocks).
      echo "OK"
      exit 0
    fi
    if [ -n "$out_src" ]; then
      if git -C "$ws_src" rev-parse --verify HEAD >/dev/null 2>&1 && ! git -C "$ws_src" diff-tree --quiet "` + baseSHA + `" HEAD; then
        rm -f "$out_src/candidate.bundle"
        git -C "$ws_src" bundle create "$out_src/candidate.bundle" "` + baseSHA + `..HEAD"
        touch "$STATE/export.done"
        echo "EXPORTED"
      else
        echo "NO_CHANGE"
      fi
    elif [ -n "$proxy_src" ]; then
      python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
` + stepBody + `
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
	return mockDocker, stateDir
}

func TestResumeStartsFromLastCheckpoint(t *testing.T) {
	// F02: the plan contract must name other.go — the agent writes it in
	// Attempt 2, so the unified owner scope (plan ∩ manifest) must admit it.
	f, cfg, caseID := readyImplementationWithPlanPaths(t, []string{"code.go", "code_test.go", "other.go"}, []string{"test", "-f", "code.go"}, []string{"test", "-f", "other.go"})
	digest := strings.Repeat("d", 64)
	wsRoot := t.TempDir()

	stepBody := `
      attempt_n_file="$STATE/attempt_num"
      n=$(cat "$attempt_n_file" 2>/dev/null || echo 0)
      n=$((n + 1))
      echo "$n" > "$attempt_n_file"
      if [ "$n" = "1" ]; then
        # Attempt 1 makes checkpoint commit in code.go, writes harness session state & hostile git config,
        # waits briefly for periodic Step-2 checkpoint export, then crashes.
        printf 'package test\nfunc Part1() int { return 1 }\n' > "$ws_src/code.go"
        git -C "$ws_src" add code.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp1: add code.go"
        mkdir -p "$ws_src/.claude"
        printf '{"session":"secret-attempt1"}' > "$ws_src/.claude/session.json"
        git -C "$ws_src" config core.hooksPath /tmp/hostile-hooks
        i=0
        while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 40 ]; do
          sleep 0.05
          i=$((i + 1))
        done
        sleep 0.05
        exit 137
      else
        # Attempt 2 must already see code.go + cp1 message, MUST NOT see .claude or hostile core.hooksPath!
        test -f "$ws_src/code.go" || { echo "missing checkpoint file"; exit 21; }
        test ! -e "$ws_src/.claude/session.json" || { echo "harness state leaked"; exit 22; }
        hooks=$(git -C "$ws_src" config --get core.hooksPath || true)
        [ "$hooks" = "/dev/null" ] || { echo "hooks leaked: $hooks"; exit 23; }
        git -C "$ws_src" log --format=%B -n1 | grep -q "cp1: add code.go" || { echo "missing cp1 message in git log"; exit 24; }
        grep -q "SUMMA42_CHECKPOINT_COMMIT=" "$argsfile" || { echo "missing SUMMA42_CHECKPOINT_COMMIT"; exit 25; }
        grep -q "cp1: add code.go" "$argsfile" || { echo "missing SUMMA42_CHECKPOINT_MESSAGES"; exit 26; }
        printf 'package test\nfunc Part2() int { return 2 }\n' > "$ws_src/other.go"
        git -C "$ws_src" add other.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp2: add other.go"
      fi
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:     testProviderRoutes(),
		Mode:               "required",
		DockerBinary:       mockDocker,
		Image:              "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:         "/usr/local/bin/s42-entrypoint",
		CostControl:        "PREPAID_QUOTA",
		Model:              "claude-sonnet-4-5",
		AllowedPaths:       []string{"code.go", "other.go"},
		Limits:             teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:          &nopUsageSink{},
		WatchInterval:      50 * time.Millisecond,
		CheckpointInterval: 40 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	// Attempt 1 fails/crashes after periodic checkpoint capture.
	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot); err == nil {
		t.Fatal("expected Attempt 1 simulated crash to fail")
	}
	// Verify a checkpoint record was persisted for Attempt 1.
	_, cpRaw, found, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindAgenticCheckpoint, 16, func(_ evidence.EvidenceObject, raw []byte) bool {
		var rec ghtriage.AgenticCheckpointRecord
		return json.Unmarshal(raw, &rec) == nil && rec.CaseID == caseID
	})
	if err != nil || !found {
		t.Fatalf("expected persisted checkpoint after Attempt 1, found=%v err=%v", found, err)
	}
	var cpRec ghtriage.AgenticCheckpointRecord
	if err := json.Unmarshal(cpRaw, &cpRec); err != nil {
		t.Fatal(err)
	}
	// Destroy Attempt 1 workspace completely before starting Attempt 2 to prove Attempt 2
	// resumes solely from evidence without reading Attempt 1's tainted workspace directory.
	if err := os.RemoveAll(filepath.Join(wsRoot, string(cpRec.AttemptID))); err != nil {
		t.Fatal(err)
	}

	res2, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot)
	if err != nil {
		t.Fatalf("Attempt 2 resume Prepare failed: %v", err)
	}
	if res2.Record == nil || !res2.Record.AllPassed {
		t.Fatalf("expected passing ImplementationRecord from Attempt 2, got %+v", res2.Record)
	}
	if res2.Record.AttemptID == cpRec.AttemptID {
		t.Fatalf("expected distinct AttemptID for resumed attempt, both=%s", res2.Record.AttemptID)
	}
	got := strings.Join(res2.Record.ChangedPaths, ",")
	if got != "code.go,other.go" {
		t.Fatalf("ChangedPaths = %q, want code.go,other.go", got)
	}
}

func TestNoHarnessStateCrossesAttempts(t *testing.T) {
	TestResumeStartsFromLastCheckpoint(t)
}

func TestCheckpointOfOldAttemptIsNotAResult(t *testing.T) {
	f, cfg, caseID := readyImplementation(t, []string{"test", "-f", "code.go"})
	digest := strings.Repeat("d", 64)
	wsRoot := t.TempDir()

	stepBody := `
      attempt_n_file="$STATE/attempt_num"
      n=$(cat "$attempt_n_file" 2>/dev/null || echo 0)
      n=$((n + 1))
      echo "$n" > "$attempt_n_file"
      if [ "$n" = "1" ]; then
        printf 'package test\nfunc FromAttempt1() {}\n' > "$ws_src/code.go"
        git -C "$ws_src" add code.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp1"
        i=0
        while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 40 ]; do
          sleep 0.05
          i=$((i + 1))
        done
        sleep 0.05
        exit 137
      else
        # Attempt 2 also crashes before completing -> old checkpoint must NEVER count as Attempt 2's result!
        exit 137
      fi
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:     testProviderRoutes(),
		Mode:               "required",
		DockerBinary:       mockDocker,
		Image:              "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:         "/usr/local/bin/s42-entrypoint",
		CostControl:        "PREPAID_QUOTA",
		Model:              "claude-sonnet-4-5",
		AllowedPaths:       []string{"code.go"},
		Limits:             teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:          &nopUsageSink{},
		WatchInterval:      50 * time.Millisecond,
		CheckpointInterval: 40 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot); err == nil {
		t.Fatal("expected Attempt 1 crash to fail")
	}
	cpObj, cpRaw, found, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindAgenticCheckpoint, 16, func(_ evidence.EvidenceObject, raw []byte) bool {
		return len(raw) > 0
	})
	if err != nil || !found {
		t.Fatalf("expected checkpoint evidence from Attempt 1, found=%v err=%v", found, err)
	}
	if _, _, hasResult, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindImplementation, 16, func(_ evidence.EvidenceObject, _ []byte) bool { return true }); err != nil || hasResult {
		t.Fatalf("checkpoint alone must never create implementation result (hasResult=%v err=%v)", hasResult, err)
	}
	if err := ghtriage.ValidateAttemptCheckpointResult(domain.NewID("attempt"), cpObj, cpRaw); err == nil {
		t.Fatal("expected ValidateAttemptCheckpointResult to reject checkpoint of old Attempt")
	}

	// Attempt 2 starts and fails without completing; old checkpoint must still never become a result.
	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot); err == nil {
		t.Fatal("expected Attempt 2 crash to fail")
	}
	if _, _, hasResult, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindImplementation, 16, func(_ evidence.EvidenceObject, _ []byte) bool { return true }); err != nil || hasResult {
		t.Fatalf("failed Attempt 2 must not promote old checkpoint as result (hasResult=%v err=%v)", hasResult, err)
	}
}

func TestDirtyCheckpointDiscardedWithoutOverwritingValidCheckpoint(t *testing.T) {
	f, cfg, caseID := readyImplementation(t, []string{"test", "-f", "code.go"})
	digest := strings.Repeat("d", 64)
	wsRoot := t.TempDir()

	stepBody := `
      attempt_n_file="$STATE/attempt_num"
      n=$(cat "$attempt_n_file" 2>/dev/null || echo 0)
      n=$((n + 1))
      echo "$n" > "$attempt_n_file"
      if [ "$n" = "1" ]; then
        printf 'package test\nfunc ValidCP() {}\n' > "$ws_src/code.go"
        git -C "$ws_src" add code.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp-valid"
        i=0
        while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 40 ]; do
          sleep 0.05
          i=$((i + 1))
        done
        sleep 0.05
        rm -f "$STATE/export.done"
        # Dirty commit introducing forbidden invisible bidirectional/zero-width character.
        python3 -c 'open("'"$ws_src/code.go"'", "w").write("package test\nfunc DirtyCP() {} // \u200b\n")'
        git -C "$ws_src" add code.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp-dirty"
        i=0
        while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 40 ]; do
          sleep 0.05
          i=$((i + 1))
        done
        sleep 0.05
        exit 137
      else
        git -C "$ws_src" log -1 --format=%B | grep -q "cp-valid" || { echo "dirty checkpoint overwrote valid checkpoint!"; exit 27; }
        git -C "$ws_src" log -1 --format=%B | grep -vq "cp-dirty" || { echo "dirty checkpoint leaked into Attempt 2!"; exit 28; }
        # F23: a resumed Attempt must add its own commit to be a result.
        printf 'package test\nfunc ValidCP() {}\nfunc Attempt2() {}\n' > "$ws_src/code.go"
        git -C "$ws_src" add code.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp2"
      fi
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:     testProviderRoutes(),
		Mode:               "required",
		DockerBinary:       mockDocker,
		Image:              "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:         "/usr/local/bin/s42-entrypoint",
		CostControl:        "PREPAID_QUOTA",
		Model:              "claude-sonnet-4-5",
		AllowedPaths:       []string{"code.go"},
		Limits:             teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:          &nopUsageSink{},
		WatchInterval:      50 * time.Millisecond,
		CheckpointInterval: 40 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot); err == nil {
		t.Fatal("expected Attempt 1 crash to fail")
	}
	res2, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot)
	if err != nil {
		t.Fatalf("Attempt 2 Prepare failed: %v", err)
	}
	if res2.Record == nil || !res2.Record.AllPassed {
		t.Fatalf("expected valid resume after discarding dirty checkpoint, got %+v", res2.Record)
	}
}

func TestResumedAttemptWithNoNewCommitIsNotAResult(t *testing.T) {
	f, cfg, caseID := readyImplementation(t, []string{"test", "-f", "code.go"})
	digest := strings.Repeat("d", 64)
	wsRoot := t.TempDir()

	stepBody := `
      attempt_n_file="$STATE/attempt_num"
      n=$(cat "$attempt_n_file" 2>/dev/null || echo 0)
      n=$((n + 1))
      echo "$n" > "$attempt_n_file"
      if [ "$n" = "1" ]; then
        printf 'package test\nfunc FromAttempt1() {}\n' > "$ws_src/code.go"
        git -C "$ws_src" add code.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp1"
        i=0
        while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 40 ]; do
          sleep 0.05
          i=$((i + 1))
        done
        sleep 0.05
        exit 137
      else
        # Attempt 2 resumes from the checkpoint and exits 0 without
        # committing: the old checkpoint tree is not its result (F23).
        test -f "$ws_src/code.go" || { echo "missing checkpoint file"; exit 21; }
        exit 0
      fi
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:     testProviderRoutes(),
		Mode:               "required",
		DockerBinary:       mockDocker,
		Image:              "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:         "/usr/local/bin/s42-entrypoint",
		CostControl:        "PREPAID_QUOTA",
		Model:              "claude-sonnet-4-5",
		AllowedPaths:       []string{"code.go"},
		Limits:             teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:          &nopUsageSink{},
		WatchInterval:      50 * time.Millisecond,
		CheckpointInterval: 40 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot); err == nil {
		t.Fatal("expected Attempt 1 crash to fail")
	}
	if _, _, found, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindAgenticCheckpoint, 16, func(_ evidence.EvidenceObject, raw []byte) bool {
		return len(raw) > 0
	}); err != nil || !found {
		t.Fatalf("expected checkpoint evidence from Attempt 1, found=%v err=%v", found, err)
	}

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot)
	if err == nil {
		t.Fatalf("resumed Attempt 2 with no new commit must be refused, got result %+v", res.Record)
	}
	if !strings.Contains(err.Error(), "no new commit") {
		t.Fatalf("refusal must name the missing new commit, got: %v", err)
	}
	if _, _, hasResult, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindImplementation, 16, func(_ evidence.EvidenceObject, _ []byte) bool { return true }); err != nil || hasResult {
		t.Fatalf("refused resumed Attempt must not record an implementation result (hasResult=%v err=%v)", hasResult, err)
	}
}

// TestCheckpointCollectionUsesOwnerScope (F52): checkpoint collection must
// use the unified owner scope (plan ∩ manifest), not the manifest scope
// alone. The plan names only code.go; the manifest also allows
// manifest_only.go. An agent commit touching both must be discarded at
// checkpoint time (rejected evidence, no stored checkpoint), exactly as
// final collection would refuse it — a checkpoint bundle must never
// contain a path the plan does not name.
func TestCheckpointCollectionUsesOwnerScope(t *testing.T) {
	f, cfg, caseID := readyImplementationWithPlanPaths(t, []string{"code.go"}, []string{"test", "-f", "code.go"})
	digest := strings.Repeat("d", 64)
	wsRoot := t.TempDir()

	stepBody := `
      printf 'package test\nfunc Planned() {}\n' > "$ws_src/code.go"
      printf 'package test\nfunc ManifestOnly() {}\n' > "$ws_src/manifest_only.go"
      git -C "$ws_src" add code.go manifest_only.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "cp: planned + manifest-only"
      i=0
      while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 100 ]; do
        sleep 0.05
        i=$((i + 1))
      done
      # Give the checkpoint capture time to collect (and, after F52,
      # reject) the exported bundle before the crash.
      sleep 1
      exit 137
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes:     testProviderRoutes(),
		Mode:               "required",
		DockerBinary:       mockDocker,
		Image:              "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:         "/usr/local/bin/s42-entrypoint",
		CostControl:        "PREPAID_QUOTA",
		Model:              "claude-sonnet-4-5",
		AllowedPaths:       []string{"code.go", "manifest_only.go"},
		Limits:             teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:          &nopUsageSink{},
		WatchInterval:      50 * time.Millisecond,
		CheckpointInterval: 40 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	if _, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, wsRoot); err == nil {
		t.Fatal("expected simulated crash to fail")
	}
	// No stored checkpoint may contain the manifest-only path.
	_, cpRaw, found, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindAgenticCheckpoint, 16, func(_ evidence.EvidenceObject, raw []byte) bool {
		var rec ghtriage.AgenticCheckpointRecord
		return json.Unmarshal(raw, &rec) == nil && rec.CaseID == caseID
	})
	if err != nil {
		t.Fatal(err)
	}
	if found {
		var rec ghtriage.AgenticCheckpointRecord
		if err := json.Unmarshal(cpRaw, &rec); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("checkpoint stored with ChangedPaths=%v; manifest_only.go is outside the owner scope and the checkpoint must be discarded", rec.ChangedPaths)
	}
	// The discard is signalled, not silent: a rejected-checkpoint record
	// names the out-of-scope path.
	_, rejRaw, rejFound, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindAgenticCheckpointRejected, 16, func(_ evidence.EvidenceObject, raw []byte) bool {
		var rec ghtriage.AgenticCheckpointRejectedRecord
		return json.Unmarshal(raw, &rec) == nil && rec.CaseID == caseID && strings.Contains(rec.Error, "manifest_only.go")
	})
	if err != nil || !rejFound {
		t.Fatalf("expected rejected-checkpoint evidence naming manifest_only.go, found=%v err=%v raw=%s", rejFound, err, rejRaw)
	}
}
