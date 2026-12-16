package teb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

const (
	// PlaceholderCredential is the only allowed value for allowlisted credential
	// environment variable names passed into an OCI agentic sandbox.
	PlaceholderCredential = "s42-placeholder"

	// PlanMountPath is the read-only mount point of the accepted plan file
	// inside an agentic sandbox (F10). The agent reads the accepted plan
	// from this path; SUMMA42_PLAN_PATH names it in the container env.
	PlanMountPath = "/task/plan.md"

	streamRingBufferBytes = 256 * 1024
	defaultShmBytes       = 64 << 20

	// DefaultNoFileLimit is the --ulimit nofile cap for agentic sandboxes
	// (F16, C5.md:29). The manifest has no nofile field, so cmd/ applies
	// this fixed bound: generous enough for compiler/git file churn,
	// finite so an agent cannot exhaust host file descriptors.
	DefaultNoFileLimit = 4096
)

type ResourceLimits struct {
	PIDs          int
	MemoryBytes   int64
	CPUs          float64
	TmpfsBytes    int64
	ShmSizeBytes  int64
	FileSizeBytes int64
	NoFile        int64
}

type OCIRequest struct {
	AttemptID     domain.ID
	ContainerName string
	CIDFile       string
	// Role pins the container user/caps allowlist and the mount
	// validation depth (B1, see workspaceMountShallow): post-handoff
	// roles (agent, probe, export, cleanup) validate their mounts
	// shallowly because the Box cannot list the handed-off tree;
	// ownership/audit/empty/unknown roles stay deep, fail-closed.
	Role              string
	Image             string
	Workspace         string
	WorkspaceReadOnly bool
	ExportDir         string
	ProxyDir          string
	// PlanFile, when set, is the Box-owned file holding the accepted plan
	// (JSON from Plan.Canonical()). It is mounted read-only at
	// PlanMountPath in the agent container; it is never mounted in the
	// export container.
	PlanFile    string
	Entrypoint  string
	Command     []string
	Profile     Profile
	NetworkName string
	Limits      ResourceLimits
	Environment map[string]string
	// ContainerUser and CapAdd mirror ExecutionRequest: see there for
	// the fail-closed allowlist enforced by buildContainerFlags (F12).
	ContainerUser string
	CapAdd        []string
	// WallTime is exported to the entrypoint as S42_WALL_SECONDS.
	WallTime time.Duration
}

// The only container users buildContainerFlags will ever emit (F12).
// sandboxContainerUser is the unprivileged UID every agent, export,
// audit and cleanup container runs as. ownershipContainerUser is root
// inside the container and is admitted solely for the ownership helper
// (Role "ownership") together with exactly ownershipCapAdd, in every
// daemon mode: rootless maps it to the host user, rootful keeps it
// contained by cap-drop ALL + CHOWN/DAC_READ_SEARCH, no-new-privileges,
// a read-only rootfs, no network and exactly the /workspace + /out
// binds, all verified by inspect before start.
const (
	sandboxContainerUser   = "65532:65532"
	ownershipContainerUser = "0:0"
)

// ownershipCapAdd is the exact capability set of the ownership helper:
// CHOWN to hand /workspace and /out to the sandbox UID, DAC_READ_SEARCH
// so the recursive chown can traverse directories the agent made
// unreadable. No other CapAdd is accepted for any container.
var ownershipCapAdd = []string{"CHOWN", "DAC_READ_SEARCH"}

type OCIResult struct {
	ContainerID     string
	InspectVerified bool
	ExitCode        int
	Stdout          string
	Stderr          string
}

type DockerBackend struct {
	binary string
}

func NewDockerBackend(binary string) *DockerBackend {
	return &DockerBackend{binary: strings.TrimSpace(binary)}
}

// DockerArgs builds hardened `docker run --rm` arguments for legacy callers.
func DockerArgs(request OCIRequest) ([]string, error) {
	flags, err := buildContainerFlags(request, false)
	if err != nil {
		return nil, err
	}
	return append([]string{"run", "--rm"}, flags...), nil
}

// DockerCreateArgs builds hardened `docker create` arguments (omitting `--rm` so
// inspect runs before start and explicit `docker rm -f` cleans up afterwards).
func DockerCreateArgs(request OCIRequest) ([]string, error) {
	flags, err := buildContainerFlags(request, true)
	if err != nil {
		return nil, err
	}
	return append([]string{"create"}, flags...), nil
}

func buildContainerFlags(request OCIRequest, createMode bool) ([]string, error) {
	request.Image = strings.TrimSpace(request.Image)
	request.Workspace = strings.TrimSpace(request.Workspace)
	request.ExportDir = strings.TrimSpace(request.ExportDir)
	request.ProxyDir = strings.TrimSpace(request.ProxyDir)
	request.NetworkName = strings.TrimSpace(request.NetworkName)
	request.ContainerName = strings.TrimSpace(request.ContainerName)
	request.CIDFile = strings.TrimSpace(request.CIDFile)
	request.Entrypoint = strings.TrimSpace(request.Entrypoint)
	request.Role = strings.TrimSpace(request.Role)
	request.ContainerUser = strings.TrimSpace(request.ContainerUser)
	if request.Image == "" {
		return nil, errors.New("OCI image is required")
	}
	if request.Workspace == "" {
		return nil, errors.New("OCI workspace is required")
	}
	if err := request.Profile.Validate(); err != nil {
		return nil, err
	}
	if request.Limits.PIDs <= 0 || request.Limits.MemoryBytes <= 0 || request.Limits.CPUs <= 0 {
		return nil, errors.New("positive PID, memory, and CPU limits are required")
	}
	if request.Limits.FileSizeBytes < 0 || request.Limits.NoFile < 0 {
		// Fail closed (F16): a negative ulimit must not silently drop
		// the --ulimit flag and run the sandbox unbounded.
		return nil, errors.New("fsize and nofile ulimits must not be negative")
	}
	if err := validateContainerUserAndCaps(request); err != nil {
		return nil, err
	}
	helperRole := request.Role == "ownership" || request.Role == "cleanup"
	if helperRole && request.ExportDir == "" {
		// The F12 helpers exist to act on exactly two binds,
		// /workspace and /out; without /out the shape is wrong.
		return nil, errors.New("OCI ownership/cleanup container requires an export dir mount at /out")
	}
	if request.ExportDir != "" {
		if helperRole && request.WorkspaceReadOnly {
			return nil, errors.New("OCI ownership/cleanup container requires read-write /workspace and /out mounts")
		}
		if !helperRole && !request.WorkspaceReadOnly {
			return nil, errors.New("OCI export container requires read-only /workspace mount")
		}
		if request.ProxyDir != "" || request.NetworkName != "" || request.Profile.Guarantees[GuaranteeModelEgressMediated] {
			return nil, errors.New("OCI export container must be strictly offline without proxy mounts")
		}
		if request.PlanFile != "" {
			return nil, errors.New("OCI export container must not mount the plan file")
		}
	}
	if request.Profile.Guarantees[GuaranteeModelEgressMediated] {
		if request.NetworkName == "" && request.ProxyDir == "" {
			return nil, errors.New("model-egress-mediated OCI profile requires a proxy socket directory or isolated network name")
		}
		if request.ProxyDir != "" && request.NetworkName != "" {
			return nil, errors.New("OCI proxy socket directory requires --network=none, not an external network name")
		}
	}
	if request.NetworkName != "" && !request.Profile.Guarantees[GuaranteeModelEgressMediated] {
		return nil, errors.New("OCI network attachment requires a model-egress-mediated profile")
	}
	if request.ProxyDir != "" && !request.Profile.Guarantees[GuaranteeNetworkIsolated] {
		return nil, errors.New("OCI proxy socket mount requires an isolated network profile")
	}
	if err := validateEnvironment(request.Environment); err != nil {
		return nil, err
	}

	workspace, err := filepath.Abs(request.Workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve OCI workspace: %w", err)
	}
	if err := validateMountSource(workspace, false, workspaceMountShallow(request.Role)); err != nil {
		return nil, err
	}
	var exportDir string
	if request.ExportDir != "" {
		exportDir, err = filepath.Abs(request.ExportDir)
		if err != nil {
			return nil, fmt.Errorf("resolve OCI export dir: %w", err)
		}
		if err := validateMountSource(exportDir, false, exportMountShallow(request.Role)); err != nil {
			return nil, err
		}
	}
	var proxyDir string
	if request.ProxyDir != "" {
		proxyDir, err = filepath.Abs(request.ProxyDir)
		if err != nil {
			return nil, fmt.Errorf("resolve OCI proxy dir: %w", err)
		}
		// The proxy dir is Box-owned for the whole Attempt, so it
		// always gets the deep walk (exactly proxy.sock, nothing else).
		if err := validateMountSource(proxyDir, true, false); err != nil {
			return nil, err
		}
	}
	var planFile string
	if request.PlanFile != "" {
		planFile, err = filepath.Abs(request.PlanFile)
		if err != nil {
			return nil, fmt.Errorf("resolve OCI plan file: %w", err)
		}
		if err := validatePlanFile(planFile); err != nil {
			return nil, err
		}
	}

	var args []string
	if createMode {
		args = append(args, "--init", "--pull=never", "--log-driver=none")
	}
	if request.Profile.Guarantees[GuaranteeReadOnlyRoot] {
		args = append(args, "--read-only")
	}
	if request.Profile.Guarantees[GuaranteeCapabilitiesDropped] {
		args = append(args, "--cap-drop=ALL")
	}
	// CapAdd was validated to be empty or exactly ownershipCapAdd;
	// emit it in canonical order regardless of caller order (F12).
	for _, capability := range ownershipCapAdd {
		if slices.Contains(request.CapAdd, capability) {
			args = append(args, "--cap-add="+capability)
		}
	}
	if request.Profile.Guarantees[GuaranteeNoNewPrivileges] {
		args = append(args, "--security-opt=no-new-privileges")
	}
	if request.ContainerUser != "" {
		args = append(args, "--user="+request.ContainerUser)
	} else if request.Profile.Guarantees[GuaranteeNonRoot] {
		args = append(args, "--user="+sandboxContainerUser)
	}
	if request.Profile.Guarantees[GuaranteePIDLimit] {
		args = append(args, "--pids-limit="+strconv.Itoa(request.Limits.PIDs))
	}
	if request.Profile.Guarantees[GuaranteeMemoryLimit] {
		mem := strconv.FormatInt(request.Limits.MemoryBytes, 10)
		args = append(args, "--memory="+mem, "--memory-swap="+mem)
	}
	if request.Profile.Guarantees[GuaranteeCPULimit] {
		args = append(args, "--cpus="+strconv.FormatFloat(request.Limits.CPUs, 'f', -1, 64))
	}
	shmBytes := request.Limits.ShmSizeBytes
	if shmBytes <= 0 && (createMode || request.Limits.TmpfsBytes > 0) {
		shmBytes = defaultShmBytes
	}
	if shmBytes > 0 {
		args = append(args, "--shm-size="+strconv.FormatInt(shmBytes, 10))
	}
	if request.Limits.FileSizeBytes > 0 {
		args = append(args, "--ulimit", "fsize="+strconv.FormatInt(request.Limits.FileSizeBytes, 10))
	}
	if request.Limits.NoFile > 0 {
		args = append(args, "--ulimit", "nofile="+strconv.FormatInt(request.Limits.NoFile, 10))
	}
	if request.Limits.TmpfsBytes > 0 {
		execOpt := "exec,"
		if request.ExportDir != "" {
			execOpt = ""
		}
		args = append(args, "--tmpfs=/tmp:rw,"+execOpt+"nosuid,nodev,size="+strconv.FormatInt(request.Limits.TmpfsBytes, 10)+",uid=65532,gid=65532")
	}
	if request.Profile.Guarantees[GuaranteeNetworkIsolated] {
		if request.NetworkName != "" {
			args = append(args, "--network="+request.NetworkName)
		} else {
			args = append(args, "--network=none")
		}
	}
	if request.Profile.Guarantees[GuaranteeWorkspaceOnlyWrite] {
		wsMount := "--mount=type=bind,src=" + workspace + ",dst=/workspace"
		if request.WorkspaceReadOnly {
			wsMount += ",readonly"
		}
		args = append(args, wsMount, "--workdir=/workspace")
	}
	if exportDir != "" {
		args = append(args, "--mount=type=bind,src="+exportDir+",dst=/out")
	}
	if proxyDir != "" {
		args = append(args, "--mount=type=bind,src="+proxyDir+",dst=/run/s42-proxy,readonly")
	}
	if planFile != "" {
		args = append(args, "--mount=type=bind,src="+planFile+",dst="+PlanMountPath+",readonly")
	}
	if request.ContainerName != "" {
		args = append(args, "--name="+request.ContainerName)
	}
	if request.CIDFile != "" {
		args = append(args, "--cidfile="+request.CIDFile)
	}
	if request.AttemptID != "" {
		role := request.Role
		if role == "" {
			role = "agent"
		}
		args = append(args,
			"--label=summa42.attempt="+string(request.AttemptID),
			"--label=summa42.role="+role,
			"--label=summa42.pid="+strconv.Itoa(os.Getpid()),
		)
	}
	env := exportedEnvironment(request)
	if err := validateEnvironment(env); err != nil {
		return nil, err
	}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			args = append(args, "-e", k+"="+env[k])
		}
	}
	if request.Entrypoint != "" {
		args = append(args, "--entrypoint="+request.Entrypoint)
	}
	args = append(args, request.Image)
	args = append(args, request.Command...)
	return args, nil
}

// Run executes an OCI container with `create -> inspect -> start -> rm -f`, verifying
// container configuration before starting and draining stdout/stderr via 256 KiB ring buffers.
func (b *DockerBackend) Run(ctx context.Context, request OCIRequest) (OCIResult, error) {
	if b == nil || b.binary == "" {
		return OCIResult{}, errors.New("Docker backend is not configured")
	}
	if ctx == nil {
		return OCIResult{}, errors.New("execution context is required")
	}

	cidFile := strings.TrimSpace(request.CIDFile)
	if cidFile != "" {
		if _, err := os.Lstat(cidFile); err == nil {
			return OCIResult{}, fmt.Errorf("cidfile already exists: %s", cidFile)
		} else if !errors.Is(err, os.ErrNotExist) {
			return OCIResult{}, fmt.Errorf("stat cidfile: %w", err)
		}
	} else {
		tmpDir, err := os.MkdirTemp("", "s42-cid-")
		if err != nil {
			return OCIResult{}, fmt.Errorf("create cid temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)
		cidFile = filepath.Join(tmpDir, "container.cid")
	}

	createReq := request
	createReq.CIDFile = cidFile
	args, err := DockerCreateArgs(createReq)
	if err != nil {
		return OCIResult{}, err
	}

	createCmd := exec.CommandContext(ctx, b.binary, args...)
	createCmd.Env = minimalDockerEnv()
	if out, err := createCmd.CombinedOutput(); err != nil {
		return OCIResult{ExitCode: dockerExitCode(err), Stderr: strings.TrimSpace(string(out))},
			fmt.Errorf("Docker create failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	rawCID, err := os.ReadFile(cidFile)
	if err != nil {
		return OCIResult{}, fmt.Errorf("read cidfile: %w", err)
	}
	cid := strings.TrimSpace(string(rawCID))
	if cid == "" {
		return OCIResult{}, errors.New("docker create produced empty cidfile")
	}
	defer removeContainer(ctx, b.binary, cid)

	inspectCmd := exec.CommandContext(ctx, b.binary, "inspect", cid)
	inspectCmd.Env = minimalDockerEnv()
	inspectOut, err := inspectCmd.CombinedOutput()
	if err != nil {
		return OCIResult{ContainerID: cid, ExitCode: dockerExitCode(err), Stderr: strings.TrimSpace(string(inspectOut))},
			fmt.Errorf("Docker inspect failed: %w", err)
	}
	if err := verifyContainerInspect(createReq, inspectOut); err != nil {
		return OCIResult{ContainerID: cid, ExitCode: -1}, err
	}

	stdoutBuf := newRingBuffer(streamRingBufferBytes)
	stderrBuf := newRingBuffer(streamRingBufferBytes)
	startCmd := exec.CommandContext(ctx, b.binary, "start", "-a", cid)
	startCmd.Env = minimalDockerEnv()
	startCmd.Stdout = stdoutBuf
	startCmd.Stderr = stderrBuf
	err = startCmd.Run()

	result := OCIResult{
		ContainerID:     cid,
		InspectVerified: true,
		ExitCode:        dockerExitCode(err),
		Stdout:          stdoutBuf.String(),
		Stderr:          stderrBuf.String(),
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, fmt.Errorf("Docker OCI execution failed: %w", err)
	}
	return result, nil
}

func removeContainer(ctx context.Context, binary, cid string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	rmCmd := exec.CommandContext(cleanupCtx, binary, "rm", "-f", cid)
	rmCmd.Env = minimalDockerEnv()
	_ = rmCmd.Run()
}

func minimalDockerEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "DOCKER_HOST", "XDG_RUNTIME_DIR"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// exportedEnvironment returns the container environment after injecting the
// Box-supplied wall-time limit. It never mutates the caller's map.
func exportedEnvironment(request OCIRequest) map[string]string {
	if request.WallTime <= 0 {
		return request.Environment
	}
	env := make(map[string]string, len(request.Environment)+1)
	for k, v := range request.Environment {
		env[k] = v
	}
	env["S42_WALL_SECONDS"] = strconv.FormatInt(int64(request.WallTime/time.Second), 10)
	return env
}

// validateContainerUserAndCaps enforces the F12 allowlist for the
// container user and added capabilities, fail-closed:
//
//   - ContainerUser may only be "" (profile default), the sandbox UID
//     65532:65532, or 0:0 for the ownership helper alone.
//   - 0:0 requires Role "ownership", CapAdd exactly
//     [CHOWN DAC_READ_SEARCH], and a profile that does not claim the
//     NonRoot guarantee it would violate.
//   - A non-empty CapAdd is accepted only in that same ownership case.
//   - The reserved helper roles pin their user: "ownership" must run
//     as 0:0 with the exact caps, "cleanup" must run explicitly as
//     65532:65532 with no added caps.
func validateContainerUserAndCaps(request OCIRequest) error {
	caps := make([]string, 0, len(request.CapAdd))
	for _, capability := range request.CapAdd {
		caps = append(caps, strings.TrimSpace(capability))
	}
	exactOwnershipCaps := exactStringSet(caps, ownershipCapAdd)
	switch request.ContainerUser {
	case "", sandboxContainerUser:
	case ownershipContainerUser:
		if request.Role != "ownership" {
			return errors.New("OCI container user 0:0 is reserved for the ownership helper role")
		}
		if !exactOwnershipCaps {
			return fmt.Errorf("OCI ownership helper requires CapAdd exactly %v, got %v", ownershipCapAdd, request.CapAdd)
		}
		if request.Profile.Guarantees[GuaranteeNonRoot] {
			return errors.New("OCI ownership helper must not claim the NonRoot guarantee")
		}
	default:
		return fmt.Errorf("OCI container user %q is not allowed", request.ContainerUser)
	}
	if len(caps) > 0 && !(request.Role == "ownership" && request.ContainerUser == ownershipContainerUser && exactOwnershipCaps) {
		return fmt.Errorf("OCI CapAdd %v is reserved for the ownership helper with user 0:0 and CapAdd exactly %v", request.CapAdd, ownershipCapAdd)
	}
	if request.Role == "ownership" && request.ContainerUser != ownershipContainerUser {
		return errors.New("OCI ownership helper requires container user 0:0")
	}
	if request.Role == "cleanup" && request.ContainerUser != sandboxContainerUser {
		return errors.New("OCI cleanup helper requires container user 65532:65532")
	}
	return nil
}

// exactStringSet reports whether got holds exactly the strings in want,
// each once, in any order.
func exactStringSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	sortedGot := slices.Clone(got)
	sortedWant := slices.Clone(want)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	return slices.Equal(sortedGot, sortedWant)
}

func validateEnvironment(env map[string]string) error {
	secretMarkers := []string{"TOKEN", "KEY", "SECRET", "PASSWORD", "AUTH", "CREDENTIAL", "COOKIE", "PRIVATE"}
	for k, v := range env {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "=\r\n\x00") || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("invalid container environment key %q", k)
		}
		upper := strings.ToUpper(k)
		isSecretKey := false
		for _, m := range secretMarkers {
			if strings.Contains(upper, m) {
				isSecretKey = true
				break
			}
		}
		if !isSecretKey {
			continue
		}
		if (k == "ANTHROPIC_AUTH_TOKEN" || k == "OPENAI_API_KEY") && v == PlaceholderCredential {
			continue
		}
		return fmt.Errorf("container environment key %q is forbidden (credentials must stay in the Box proxy)", k)
	}
	return nil
}

// validatePlanFile requires the plan file to be an existing regular file,
// never a symlink or a directory. The plan file is Box-owned and mounted
// read-only, so this stays strict; it is a single file, so there is no
// tree to walk.
func validatePlanFile(planFile string) error {
	if filepath.Dir(planFile) == planFile {
		return errors.New("OCI plan file must not be the filesystem root")
	}
	info, err := os.Lstat(planFile)
	if err != nil {
		return fmt.Errorf("stat OCI plan file %s: %w", planFile, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("OCI plan file must not be a symlink: %s", planFile)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("OCI plan file must be a regular file: %s", planFile)
	}
	name := strings.ToLower(filepath.Base(planFile))
	if name == "docker.sock" || name == "podman.sock" || strings.HasSuffix(name, ".sock") {
		return fmt.Errorf("OCI plan file must not be a container socket: %s", planFile)
	}
	return nil
}

// Mount validation depth (B1). A deep validation walks the whole mount
// tree on the host and refuses any symlink or socket inside it. That is
// only possible — and only has security sense — while the Box owns the
// tree: the workspace before the ownership handoff, the proxy dir, and
// any role-less/unknown request (fail-closed default). After the F12
// handoff the workspace is 0700 and the export dir 0711, both owned by
// UID 65532, so a non-root Box cannot list either mount at all; a deep
// walk there fails deterministically on a real daemon and also rejects
// symlinks/sockets the agent legitimately created in its own workspace.
// Post-handoff roles therefore validate shallowly: the mountpoint
// itself (absolute path, exists, is a directory, not a symlink, not
// the filesystem root) and nothing inside it. That loses no protection
// that matters: symlinks inside a bind mount resolve in the container
// namespace, not on the host, and every script that acts on the mounts
// is symlink-safe (chown -R -P, find -P in cleanup, git bundle with
// hooks disabled in export, rm -f unlinking a planted bundle symlink);
// the exported bundle is re-verified host-side (O_NOFOLLOW, regular,
// nlink==1) before use. The export dir is shallow already at ownership
// time: it is empty by construction (createAttemptParent) and 0711.
func workspaceMountShallow(role string) bool {
	switch role {
	case "agent", "probe", "export", "cleanup":
		// All run after the ownership handoff in the agentic flow
		// (probe included: it mounts the handed-off workspace).
		return true
	default:
		// "ownership" (pre-handoff, last Box-side check of the
		// checkout), "audit" (Box-owned scan dir), "" and unknown
		// roles stay deep, fail-closed.
		return false
	}
}

func exportMountShallow(role string) bool {
	switch role {
	case "ownership", "export", "cleanup":
		return true
	default:
		return false
	}
}

// validateMountSource refuses a mountpoint that is the filesystem root,
// missing, a symlink, or not a directory. Unless shallow is set it also
// walks the tree and refuses symlinks and container-runtime sockets
// inside it (see the depth rules above).
func validateMountSource(mountPath string, allowProxySocket, shallow bool) error {
	if filepath.Dir(mountPath) == mountPath {
		return errors.New("OCI mount source must not be the filesystem root")
	}
	rootInfo, err := os.Lstat(mountPath)
	if err != nil {
		return fmt.Errorf("stat OCI mount source %s: %w", mountPath, err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("OCI mount source must not be a symlink: %s", mountPath)
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("OCI mount source must be a directory: %s", mountPath)
	}
	if shallow {
		return nil
	}
	var bad string
	walkErr := filepath.WalkDir(mountPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			bad = "symlink: " + path
			return filepath.SkipAll
		}
		name := strings.ToLower(d.Name())
		if name == "docker.sock" || name == "podman.sock" {
			bad = "container socket: " + path
			return filepath.SkipAll
		}
		if d.Type()&fs.ModeSocket != 0 || strings.HasSuffix(name, ".sock") {
			if allowProxySocket && path == filepath.Join(mountPath, "proxy.sock") {
				return nil
			}
			bad = "unexpected socket: " + path
			return filepath.SkipAll
		}
		return nil
	})
	if walkErr != nil && bad == "" {
		return fmt.Errorf("walk OCI mount source %s: %w", mountPath, walkErr)
	}
	if bad != "" {
		return fmt.Errorf("OCI mount source contains forbidden %s", bad)
	}
	return nil
}

func dockerExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

type ringBuffer struct {
	mu   sync.Mutex
	data []byte
	cap  int
}

func newRingBuffer(capacity int) *ringBuffer {
	return &ringBuffer{cap: capacity}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cap <= 0 || len(p) == 0 {
		return len(p), nil
	}
	if len(p) >= r.cap {
		r.data = append(r.data[:0], p[len(p)-r.cap:]...)
		return len(p), nil
	}
	if len(r.data)+len(p) <= r.cap {
		r.data = append(r.data, p...)
		return len(p), nil
	}
	overflow := len(r.data) + len(p) - r.cap
	copy(r.data, r.data[overflow:])
	r.data = append(r.data[:len(r.data)-overflow], p...)
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.data)
}
