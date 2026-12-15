package teb_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func setupWatcherMockDocker(t *testing.T, ws, proxyDir string) (dockerBin, logFile string) {
	t.Helper()
	tmp := t.TempDir()
	logFile = filepath.Join(tmp, "watch-docker.log")
	dockerBin = filepath.Join(tmp, "docker")
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + logFile + `"
case "$cmd" in
  info) echo "29.1.3" ;;
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in --cidfile=*) cidfile="${arg#--cidfile=}" ;; esac
    done
    printf 'cid-watch-1\n' > "$cidfile"
    printf 'cid-watch-1\n'
    ;;
  inspect)
    cat <<EOF
[{"Id":"cid-watch-1","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"` + ws + `","Destination":"/workspace","RW":true},{"Type":"bind","Source":"` + proxyDir + `","Destination":"/run/s42-proxy","RW":false}]}]
EOF
    ;;
  start)
    # Sleep long enough that only watcher kill terminates early.
    sleep 15
    ;;
  kill|rm)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(dockerBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dockerBin, logFile
}

func TestFreezeKillsSandboxAndKillLatencyBounded(t *testing.T) {
	ws := t.TempDir()
	proxyDir := t.TempDir()
	dockerBin, logFile := setupWatcherMockDocker(t, ws, proxyDir)
	prov := teb.NewDockerProvider(dockerBin)
	reg := teb.NewWatcherRegistry()

	var frozen atomic.Bool
	go func() {
		time.Sleep(80 * time.Millisecond)
		frozen.Store(true)
	}()

	start := time.Now()
	res, err := prov.WatchAndRun(context.Background(), teb.ExecutionRequest{
		AttemptID:     domain.ID("attempt_freeze_1"),
		ContainerName: "s42-attempt-freeze-1",
		Role:          "agent",
		Image:         "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("a", 64),
		Workspace:     ws,
		ProxyDir:      proxyDir,
		Entrypoint:    "/usr/local/bin/s42-entrypoint",
		Command:       []string{"--run"},
		Profile:       teb.EnforcedProxyProfile(),
		Limits:        teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		Environment:   map[string]string{"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential},
	}, teb.WatchConfig{
		Registry:     reg,
		PollInterval: 30 * time.Millisecond,
		CheckAlive: func(context.Context) error {
			if frozen.Load() {
				return errors.New("collective frozen")
			}
			return nil
		},
	})
	elapsed := time.Since(start)
	if err == nil || !res.KilledByWatch {
		t.Fatalf("expected freeze watch kill, got res=%+v err=%v", res, err)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("kill latency %s exceeded 5s bound", elapsed)
	}
	if len(reg.ActiveAttempts()) != 0 {
		t.Fatalf("watcher registry leaked active attempt: %v", reg.ActiveAttempts())
	}
	calls, _ := os.ReadFile(logFile)
	if !strings.Contains(string(calls), "kill cid-watch-1") || !strings.Contains(string(calls), "rm -f cid-watch-1") {
		t.Fatalf("expected docker kill and rm -f in log, got:\n%s", string(calls))
	}
}

func TestContainmentOrBudgetExhaustionKillsSandbox(t *testing.T) {
	ws := t.TempDir()
	proxyDir := t.TempDir()
	dockerBin, logFile := setupWatcherMockDocker(t, ws, proxyDir)
	prov := teb.NewDockerProvider(dockerBin)

	var ticks atomic.Int32
	res, err := prov.WatchAndRun(context.Background(), teb.ExecutionRequest{
		AttemptID:     domain.ID("attempt_budget_1"),
		ContainerName: "s42-attempt-budget-1",
		Role:          "agent",
		Image:         "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("b", 64),
		Workspace:     ws,
		ProxyDir:      proxyDir,
		Entrypoint:    "/usr/local/bin/s42-entrypoint",
		Command:       []string{"--run"},
		Profile:       teb.EnforcedProxyProfile(),
		Limits:        teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		Environment:   map[string]string{"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential},
	}, teb.WatchConfig{
		PollInterval: 30 * time.Millisecond,
		CheckAlive: func(context.Context) error {
			if ticks.Add(1) >= 2 {
				return errors.New("envelope exhausted / attempt contained")
			}
			return nil
		},
	})
	if err == nil || !res.KilledByWatch {
		t.Fatalf("expected budget/containment kill, got res=%+v err=%v", res, err)
	}
	calls, _ := os.ReadFile(logFile)
	if !strings.Contains(string(calls), "kill cid-watch-1") {
		t.Fatalf("expected docker kill in log, got:\n%s", string(calls))
	}
}

func TestBoxCrashLeavesNoRunningSandbox(t *testing.T) {
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "reap.log")
	dockerBin := filepath.Join(tmp, "docker")
	// Simulate two running containers:
	// - cid-orphan-crashed owned by dead PID 9999999 (attempt_crashed) -> MUST BE KILLED & REMOVED
	// - cid-live-local registered in current WatcherRegistry (attempt_live) -> MUST SURVIVE
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
echo "$cmd $*" >> "` + logFile + `"
case "$cmd" in
  ps)
    printf 'cid-orphan-crashed\ncid-live-local\n'
    ;;
  inspect)
    cid="$1"
    if [ "$cid" = "cid-orphan-crashed" ]; then
      echo '[{"Id":"cid-orphan-crashed","Config":{"Labels":{"summa42.attempt":"attempt_crashed","summa42.pid":"9999999"}}}]'
    else
      echo '[{"Id":"cid-live-local","Config":{"Labels":{"summa42.attempt":"attempt_live","summa42.pid":"9999999"}}}]'
    fi
    ;;
  kill|rm) exit 0 ;;
esac
`
	if err := os.WriteFile(dockerBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := teb.NewWatcherRegistry()
	reg.Register(domain.ID("attempt_live"))
	defer reg.Unregister(domain.ID("attempt_live"))

	killed, err := teb.ReapOrphanSandboxes(context.Background(), dockerBin, reg, func(pid int) bool {
		return false // simulate dead prior Box PID
	})
	if err != nil {
		t.Fatalf("ReapOrphanSandboxes failed: %v", err)
	}
	if len(killed) != 1 || killed[0] != "cid-orphan-crashed" {
		t.Fatalf("killed = %v, want [cid-orphan-crashed]", killed)
	}
	raw, _ := os.ReadFile(logFile)
	if strings.Contains(string(raw), "kill cid-live-local") {
		t.Fatalf("reaper killed live watcher container! log:\n%s", string(raw))
	}
}

// TestKillLatencyBoundedDuringCheckpoint (F15): a slow checkpoint must not
// block the kill poll. Freeze (CheckAlive failure) during a checkpoint that
// would run for 30 s must still kill the sandbox within the 5 s bound, and
// the checkpoint context must be cancelled.
func TestKillLatencyBoundedDuringCheckpoint(t *testing.T) {
	ws := t.TempDir()
	proxyDir := t.TempDir()
	dockerBin, logFile := setupWatcherMockDocker(t, ws, proxyDir)
	prov := teb.NewDockerProvider(dockerBin)

	var frozen atomic.Bool
	checkpointStarted := make(chan struct{}, 1)
	checkpointCancelled := make(chan struct{}, 1)
	go func() {
		<-checkpointStarted
		frozen.Store(true)
	}()

	start := time.Now()
	res, err := prov.WatchAndRun(context.Background(), teb.ExecutionRequest{
		AttemptID:     domain.ID("attempt_cp_freeze_1"),
		ContainerName: "s42-attempt-cp-freeze-1",
		Role:          "agent",
		Image:         "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("c", 64),
		Workspace:     ws,
		ProxyDir:      proxyDir,
		Entrypoint:    "/usr/local/bin/s42-entrypoint",
		Command:       []string{"--run"},
		Profile:       teb.EnforcedProxyProfile(),
		Limits:        teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		Environment:   map[string]string{"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential},
	}, teb.WatchConfig{
		PollInterval:       30 * time.Millisecond,
		CheckpointInterval: 50 * time.Millisecond,
		CheckAlive: func(context.Context) error {
			if frozen.Load() {
				return errors.New("collective frozen during checkpoint")
			}
			return nil
		},
		OnCheckpoint: func(cpCtx context.Context) error {
			select {
			case checkpointStarted <- struct{}{}:
			default:
			}
			select {
			case <-cpCtx.Done():
				select {
				case checkpointCancelled <- struct{}{}:
				default:
				}
				return cpCtx.Err()
			case <-time.After(30 * time.Second):
				return nil
			}
		},
	})
	elapsed := time.Since(start)
	if err == nil || !res.KilledByWatch {
		t.Fatalf("expected freeze watch kill during checkpoint, got res=%+v err=%v", res, err)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("kill latency %s during checkpoint exceeded 5s bound", elapsed)
	}
	select {
	case <-checkpointCancelled:
	default:
		t.Fatal("checkpoint context was not cancelled when CheckAlive failed")
	}
	calls, _ := os.ReadFile(logFile)
	if !strings.Contains(string(calls), "kill cid-watch-1") {
		t.Fatalf("expected docker kill in log, got:\n%s", string(calls))
	}
}
