package teb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

const (
	maxWatchPollInterval     = 5 * time.Second
	defaultWatchPollInterval = 2 * time.Second
)

// WatcherRegistry tracks Attempt IDs currently supervised by an active in-process
// watcher so orphan reapers never kill live sibling containers.
type WatcherRegistry struct {
	mu     sync.Mutex
	active map[domain.ID]struct{}
}

func NewWatcherRegistry() *WatcherRegistry {
	return &WatcherRegistry{active: map[domain.ID]struct{}{}}
}

func (r *WatcherRegistry) Register(attemptID domain.ID) {
	if r == nil || attemptID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = map[domain.ID]struct{}{}
	}
	r.active[attemptID] = struct{}{}
}

func (r *WatcherRegistry) Unregister(attemptID domain.ID) {
	if r == nil || attemptID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, attemptID)
}

func (r *WatcherRegistry) Has(attemptID domain.ID) bool {
	if r == nil || attemptID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.active[attemptID]
	return ok
}

func (r *WatcherRegistry) ActiveAttempts() []domain.ID {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.ID, 0, len(r.active))
	for id := range r.active {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// WatchConfig controls the active kill watcher wrapping WatchAndRun.
type WatchConfig struct {
	Registry           *WatcherRegistry
	PollInterval       time.Duration
	CheckAlive         func(ctx context.Context) error
	CheckpointInterval time.Duration
	OnCheckpoint       func(ctx context.Context) error
	// OnCheckpointError, when set, receives checkpoint failures (F15) so
	// the caller can record evidence / emit a hygiene signal. A checkpoint
	// error never kills the sandbox: the dirty snapshot is discarded and
	// the run continues from the last valid checkpoint. When nil, the
	// error is logged to stderr instead of being dropped silently.
	OnCheckpointError func(ctx context.Context, err error)
}

// WatchAndRun creates, verifies via inspect, starts, and actively supervises one
// Attempt container. On CheckAlive failure or ctx cancellation, it immediately kills
// and removes the container via cidfile and marks KilledByWatch=true.
func (p *DockerProvider) WatchAndRun(ctx context.Context, req ExecutionRequest, watchCfg WatchConfig) (ExecutionResult, error) {
	if p == nil || p.backend == nil || p.backend.binary == "" {
		return ExecutionResult{}, ErrProviderUnavailable
	}
	if ctx == nil {
		return ExecutionResult{}, errors.New("execution context is required")
	}

	pollInterval := watchCfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultWatchPollInterval
	}
	if pollInterval > maxWatchPollInterval {
		pollInterval = maxWatchPollInterval
	}

	// Register BEFORE `docker create` so periodic reapers never race between create & watch.
	if watchCfg.Registry != nil && req.AttemptID != "" {
		watchCfg.Registry.Register(req.AttemptID)
		defer watchCfg.Registry.Unregister(req.AttemptID)
	}

	ociReq := executionToOCIRequest(req)
	cidFile := strings.TrimSpace(ociReq.CIDFile)
	if cidFile == "" {
		tmpDir, err := os.MkdirTemp("", "s42-watch-cid-")
		if err != nil {
			return ExecutionResult{}, fmt.Errorf("create cid temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)
		cidFile = filepath.Join(tmpDir, "container.cid")
	} else {
		if _, err := os.Lstat(cidFile); err == nil {
			return ExecutionResult{}, fmt.Errorf("cidfile already exists: %s", cidFile)
		} else if !errors.Is(err, os.ErrNotExist) {
			return ExecutionResult{}, err
		}
	}
	ociReq.CIDFile = cidFile

	args, err := DockerCreateArgs(ociReq)
	if err != nil {
		return ExecutionResult{}, err
	}
	createCmd := exec.CommandContext(ctx, p.backend.binary, args...)
	createCmd.Env = minimalDockerEnv()
	if out, err := createCmd.CombinedOutput(); err != nil {
		return ExecutionResult{ExitCode: dockerExitCode(err), Stderr: strings.TrimSpace(string(out))},
			fmt.Errorf("Docker create failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	rawCID, err := os.ReadFile(cidFile)
	if err != nil {
		return ExecutionResult{}, fmt.Errorf("read cidfile: %w", err)
	}
	cid := strings.TrimSpace(string(rawCID))
	if cid == "" {
		return ExecutionResult{}, errors.New("docker create produced empty cidfile")
	}
	defer removeContainer(ctx, p.backend.binary, cid)

	inspectCmd := exec.CommandContext(ctx, p.backend.binary, "inspect", cid)
	inspectCmd.Env = minimalDockerEnv()
	inspectOut, err := inspectCmd.CombinedOutput()
	if err != nil {
		return ExecutionResult{ExitCode: dockerExitCode(err), Stderr: strings.TrimSpace(string(inspectOut))},
			fmt.Errorf("Docker inspect failed: %w", err)
	}
	if err := verifyContainerInspect(ociReq, inspectOut); err != nil {
		return ExecutionResult{ExitCode: -1, EnforcementLevel: domain.EnforcementUnenforced}, err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	stdoutBuf := newRingBuffer(streamRingBufferBytes)
	stderrBuf := newRingBuffer(streamRingBufferBytes)
	startCmd := exec.CommandContext(runCtx, p.backend.binary, "start", "-a", cid)
	startCmd.Env = minimalDockerEnv()
	startCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startCmd.Cancel = func() error {
		if startCmd.Process != nil {
			return syscall.Kill(-startCmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	startCmd.WaitDelay = 500 * time.Millisecond
	startCmd.Stdout = stdoutBuf
	startCmd.Stderr = stderrBuf
	if err := startCmd.Start(); err != nil {
		return ExecutionResult{InspectVerified: true, ExitCode: -1}, fmt.Errorf("Docker start failed: %w", err)
	}

	var killedByWatch atomic.Bool
	var watchErrMu sync.Mutex
	var watchErr error
	setWatchErr := func(e error) {
		watchErrMu.Lock()
		if watchErr == nil {
			watchErr = e
		}
		watchErrMu.Unlock()
	}

	doneCh := make(chan struct{})
	var wg sync.WaitGroup
	var checkpointWG sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		var cpTicker *time.Ticker
		var cpChan <-chan time.Time
		if watchCfg.OnCheckpoint != nil {
			cpInterval := watchCfg.CheckpointInterval
			if cpInterval <= 0 {
				cpInterval = 30 * time.Second
			}
			cpTicker = time.NewTicker(cpInterval)
			defer cpTicker.Stop()
			cpChan = cpTicker.C
		}
		// The checkpoint runs in its own goroutine (F15): a slow export
		// must never block the kill poll. checkpointCancel cancels the
		// in-flight checkpoint when the watcher kills the sandbox, so no
		// post-kill export continues on freeze/containment/lease loss.
		var checkpointRunning atomic.Bool
		var checkpointCancelMu sync.Mutex
		var checkpointCancel context.CancelFunc
		cancelCheckpoint := func() {
			checkpointCancelMu.Lock()
			cancel := checkpointCancel
			checkpointCancelMu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
		triggerKill := func(cause error) {
			killedByWatch.Store(true)
			setWatchErr(cause)
			cancelCheckpoint()
			killContainer(p.backend.binary, cid)
			cancelRun()
		}
		for {
			select {
			case <-doneCh:
				return
			case <-ctx.Done():
				triggerKill(ctx.Err())
				return
			case <-ticker.C:
				if watchCfg.CheckAlive != nil {
					checkTimeout := max(pollInterval, 2*time.Second)
					checkCtx, cancelCheck := context.WithTimeout(ctx, checkTimeout)
					cErr := watchCfg.CheckAlive(checkCtx)
					cancelCheck()
					if cErr != nil {
						triggerKill(cErr)
						return
					}
				}
			case <-cpChan:
				if watchCfg.OnCheckpoint != nil && !killedByWatch.Load() && ctx.Err() == nil &&
					checkpointRunning.CompareAndSwap(false, true) {
					cpTimeout := max(watchCfg.CheckpointInterval, 30*time.Second)
					cpCtx, cancelCP := context.WithTimeout(ctx, cpTimeout)
					checkpointCancelMu.Lock()
					checkpointCancel = cancelCP
					checkpointCancelMu.Unlock()
					checkpointWG.Add(1)
					go func() {
						defer checkpointWG.Done()
						defer checkpointRunning.Store(false)
						defer cancelCP()
						// Checkpoint inspection/hygiene errors discard only
						// the dirty snapshot and keep the sandbox alive on
						// its last valid checkpoint, but they are signalled
						// (F15), never dropped silently. An error caused by
						// the kill cancelling the checkpoint is not a
						// checkpoint failure and is not reported.
						if err := watchCfg.OnCheckpoint(cpCtx); err != nil && !killedByWatch.Load() {
							if watchCfg.OnCheckpointError != nil {
								watchCfg.OnCheckpointError(ctx, err)
							} else {
								fmt.Fprintf(os.Stderr, "sandbox checkpoint failed (discarded): %v\n", err)
							}
						}
					}()
				}
			}
		}
	}()

	waitErr := startCmd.Wait()
	close(doneCh)
	wg.Wait()
	// Join an in-flight checkpoint before returning (F15): on a kill its
	// context is already cancelled, so this only waits for it to unwind;
	// on normal exit it lets the checkpoint finish persisting instead of
	// racing the caller's teardown. The container kill itself is not
	// delayed by this join.
	checkpointWG.Wait()

	killed := killedByWatch.Load()
	watchErrMu.Lock()
	cause := watchErr
	watchErrMu.Unlock()

	level := ociReq.Profile.Level
	if waitErr != nil && !killed {
		level = domain.EnforcementUnenforced
	}
	finalErr := waitErr
	if killed && cause != nil {
		finalErr = fmt.Errorf("sandbox killed by active watcher: %w", cause)
	} else if waitErr != nil {
		finalErr = fmt.Errorf("Docker OCI execution failed: %w", waitErr)
	}
	return ExecutionResult{
		ExitCode:         dockerExitCode(waitErr),
		Stdout:           strings.TrimSpace(stdoutBuf.String()),
		Stderr:           strings.TrimSpace(stderrBuf.String()),
		EnforcementLevel: level,
		Guarantees:       ociReq.Profile.Guarantees,
		ProviderName:     p.Name(),
		InspectVerified:  true,
		KilledByWatch:    killed,
	}, finalErr
}

func killContainer(binary, cid string) {
	killCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	killCmd := exec.CommandContext(killCtx, binary, "kill", cid)
	killCmd.Env = minimalDockerEnv()
	_ = killCmd.Run()
	rmCmd := exec.CommandContext(killCtx, binary, "rm", "-f", cid)
	rmCmd.Env = minimalDockerEnv()
	_ = rmCmd.Run()
}

type orphanInspectEntry struct {
	ID     string `json:"Id"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

// ReapOrphanSandboxes finds containers carrying label summa42.attempt that are not
// supervised by registry and whose owning Box PID is dead (or equals os.Getpid()),
// killing and removing them immediately even if DB attempt leases remain ACTIVE.
func ReapOrphanSandboxes(ctx context.Context, dockerBinary string, registry *WatcherRegistry, pidAlive func(int) bool) ([]string, error) {
	dockerBinary = strings.TrimSpace(dockerBinary)
	if dockerBinary == "" {
		return nil, errors.New("docker binary required")
	}
	if pidAlive == nil {
		pidAlive = defaultPIDAlive
	}
	psCmd := exec.CommandContext(ctx, dockerBinary, "ps", "-q", "--filter", "label=summa42.attempt")
	psCmd.Env = minimalDockerEnv()
	raw, err := psCmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker ps orphans failed: %w (%s)", err, strings.TrimSpace(string(raw)))
	}
	var killed []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		cid := strings.TrimSpace(line)
		if cid == "" {
			continue
		}
		insCmd := exec.CommandContext(ctx, dockerBinary, "inspect", cid)
		insCmd.Env = minimalDockerEnv()
		insOut, err := insCmd.CombinedOutput()
		if err != nil {
			continue
		}
		var entries []orphanInspectEntry
		if json.Unmarshal(insOut, &entries) != nil || len(entries) != 1 {
			continue
		}
		labels := entries[0].Config.Labels
		attID := domain.ID(strings.TrimSpace(labels["summa42.attempt"]))
		if attID == "" {
			continue
		}
		if registry != nil && registry.Has(attID) {
			continue
		}
		ownerPID, _ := strconv.Atoi(strings.TrimSpace(labels["summa42.pid"]))
		if ownerPID > 0 && ownerPID != os.Getpid() && pidAlive(ownerPID) {
			continue
		}
		killContainer(dockerBinary, cid)
		killed = append(killed, cid)
	}
	return killed, nil
}

func defaultPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
