package teb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// WorkspaceOwnershipRequest configures the F12 ownership and cleanup
// helper containers. Both helpers run the audited sandbox image with
// /bin/sh, no network, a read-only rootfs, cap-drop ALL,
// no-new-privileges and exactly two read-write binds: Workspace at
// /workspace and ExportDir at /out. The inspect profile is verified
// before start, like every WatchAndRun container.
type WorkspaceOwnershipRequest struct {
	AttemptID domain.ID
	Image     string
	Workspace string
	ExportDir string
	// CheckAlive, when set, is polled by the freeze watcher while the
	// ownership container runs; a failure kills the container at once
	// and fails the handover (and with it the Attempt — there is no
	// fallback). CleanupWorkspaceContents ignores it: cleanup must
	// continue after the Attempt context is cancelled, so callers pass
	// a context.WithoutCancel context there and the method applies its
	// own timeout.
	CheckAlive func(ctx context.Context) error
}

// ownershipScript is the fixed ownership-helper command (F12): hand
// both mounts, recursively and without following symlinks, to the
// sandbox UID so the agent (and later the export and cleanup helpers,
// which run as that UID) can write them in every daemon mode. No
// interpolation of any kind.
const ownershipScript = "chown -R -P 65532:65532 /workspace /out"

// cleanupScript empties both mounts without removing the mountpoints
// themselves (F12). Directories the agent made read-only (or even
// modeless) are first made owner-rwx — write to delete their contents,
// read+execute so find can traverse into them; -exec \; applies the
// chmod before find descends. find -P (the default) never follows
// symlinks, and -type d excludes symlinks to directories, so chmod
// can never reach outside the mounts. The chmod pass is best-effort —
// a directory not owned by the sandbox UID cannot be chmodded, but
// its contents may still be deletable through a writable parent —
// while the delete pass is authoritative: both mounts are attempted,
// and any entry that cannot be removed fails the script. Read-only
// files need no chmod; deletion needs write on the parent directory,
// which the first pass restores.
const cleanupScript = `set -u
status=0
for root in /workspace /out; do
  find "$root" -type d -exec chmod u+rwx {} \; 2>/dev/null || true
  find "$root" -mindepth 1 -delete || status=1
done
exit $status`

// cleanupTimeout bounds CleanupWorkspaceContents. The caller passes a
// context that survives Attempt cancellation (context.WithoutCancel),
// so the method imposes its own deadline instead of inheriting one
// that may already have fired.
const cleanupTimeout = 2 * time.Minute

// workspaceHelperProfile is the PartialProfile both F12 helpers run
// under. It claims every offline guarantee except, for the ownership
// helper, NonRoot — that container deliberately runs as 0:0 with
// exactly CHOWN+DAC_READ_SEARCH, pinned by buildContainerFlags
// validation and verified by inspect. Cleanup runs as the sandbox UID
// and keeps NonRoot.
func workspaceHelperProfile(role string) Profile {
	guarantees := []Guarantee{
		GuaranteeReadOnlyRoot,
		GuaranteeNoNewPrivileges,
		GuaranteeCapabilitiesDropped,
		GuaranteePIDLimit,
		GuaranteeMemoryLimit,
		GuaranteeCPULimit,
		GuaranteeNetworkIsolated,
		GuaranteeWorkspaceOnlyWrite,
		GuaranteeNoAmbientCredentials,
		GuaranteeNoContainerSocket,
	}
	if role == "cleanup" {
		guarantees = append(guarantees, GuaranteeNonRoot)
	}
	return PartialProfile("oci-"+role+"-helper", guarantees...)
}

func workspaceHelperLimits() ResourceLimits {
	return ResourceLimits{
		PIDs:        64,
		MemoryBytes: 256 << 20,
		CPUs:        0.5,
		TmpfsBytes:  64 << 20,
	}
}

func (req *WorkspaceOwnershipRequest) validate() error {
	req.Image = strings.TrimSpace(req.Image)
	req.Workspace = strings.TrimSpace(req.Workspace)
	req.ExportDir = strings.TrimSpace(req.ExportDir)
	if req.Image == "" || req.Workspace == "" || req.ExportDir == "" {
		return errors.New("image, workspace, and export_dir are required for workspace ownership/cleanup")
	}
	return nil
}

// HandoffWorkspaceOwnership runs the ownership helper: a container
// from the audited image, --user=0:0, cap-drop ALL plus exactly
// CHOWN and DAC_READ_SEARCH, no-new-privileges, --network=none,
// read-only rootfs and exactly the /workspace + /out read-write
// binds, executing the fixed chown argv. One scheme for every daemon
// mode — rootless maps 0:0 to the host user, rootful is contained by
// the caps/profile/inspect above; there is no --userns=keep-id and no
// fallback. Any failure (create, inspect, chown exit, CheckAlive)
// returns an error and ends the Attempt.
func (p *DockerProvider) HandoffWorkspaceOwnership(ctx context.Context, req WorkspaceOwnershipRequest) error {
	if p == nil || p.backend == nil || p.backend.binary == "" {
		return ErrProviderUnavailable
	}
	if ctx == nil {
		return errors.New("execution context is required")
	}
	if err := req.validate(); err != nil {
		return err
	}
	name := ""
	if req.AttemptID != "" {
		name = fmt.Sprintf("s42-ownership-%s", req.AttemptID)
	}
	// Registry stays nil, like the export and audit helpers: a nested
	// registration of the same Attempt would unregister the main run.
	_, err := p.WatchAndRun(ctx, ExecutionRequest{
		AttemptID:     req.AttemptID,
		ContainerName: name,
		Role:          "ownership",
		Image:         req.Image,
		Workspace:     req.Workspace,
		ExportDir:     req.ExportDir,
		Entrypoint:    "/bin/sh",
		Command:       []string{"-c", ownershipScript},
		Profile:       workspaceHelperProfile("ownership"),
		Limits:        workspaceHelperLimits(),
		ContainerUser: ownershipContainerUser,
		CapAdd:        append([]string(nil), ownershipCapAdd...),
	}, WatchConfig{CheckAlive: req.CheckAlive})
	if err != nil {
		return fmt.Errorf("workspace ownership handover failed: %w", err)
	}
	return nil
}

// CleanupWorkspaceContents runs the cleanup helper: --user
// 65532:65532, cap-drop ALL with no added capabilities,
// no-new-privileges, --network=none, read-only rootfs and exactly the
// /workspace + /out read-write binds, emptying the contents of both
// mounts (never the mountpoints). It is meant to run after the
// Attempt context is cancelled: the caller passes a
// context.WithoutCancel context, CheckAlive is ignored, and the
// method applies its own timeout (cleanupTimeout) via WatchAndRun.
func (p *DockerProvider) CleanupWorkspaceContents(ctx context.Context, req WorkspaceOwnershipRequest) error {
	if p == nil || p.backend == nil || p.backend.binary == "" {
		return ErrProviderUnavailable
	}
	if ctx == nil {
		return errors.New("execution context is required")
	}
	if err := req.validate(); err != nil {
		return err
	}
	name := ""
	if req.AttemptID != "" {
		name = fmt.Sprintf("s42-cleanup-%s", req.AttemptID)
	}
	runCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	_, err := p.WatchAndRun(runCtx, ExecutionRequest{
		AttemptID:     req.AttemptID,
		ContainerName: name,
		Role:          "cleanup",
		Image:         req.Image,
		Workspace:     req.Workspace,
		ExportDir:     req.ExportDir,
		Entrypoint:    "/bin/sh",
		Command:       []string{"-c", cleanupScript},
		Profile:       workspaceHelperProfile("cleanup"),
		Limits:        workspaceHelperLimits(),
		ContainerUser: sandboxContainerUser,
	}, WatchConfig{})
	if err != nil {
		return fmt.Errorf("workspace cleanup failed: %w", err)
	}
	return nil
}

// DaemonModeEvidence reports the daemon mode as evidence only (F12):
// "rootless" when `docker info` SecurityOptions contains the
// name=rootless option, "rootful" when the options were read
// successfully without it, and "unknown" on any error. It never
// gates anything — the ownership scheme is identical in both modes.
func (p *DockerProvider) DaemonModeEvidence(ctx context.Context) string {
	if p == nil || p.backend == nil || p.backend.binary == "" || ctx == nil {
		return "unknown"
	}
	infoCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(infoCtx, p.backend.binary, "info", "--format", "{{json .SecurityOptions}}")
	cmd.Env = minimalDockerEnv()
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	var options []string
	if err := json.Unmarshal(out, &options); err != nil {
		return "unknown"
	}
	for _, option := range options {
		for _, token := range strings.Split(option, ",") {
			if strings.TrimSpace(token) == "name=rootless" {
				return "rootless"
			}
		}
	}
	return "rootful"
}
