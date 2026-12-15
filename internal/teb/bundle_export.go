package teb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// BundleExportRequest configures an offline Step-2 container that exports BaseSHA..HEAD
// from a read-only /workspace into /out/candidate.bundle without executing repo hooks.
type BundleExportRequest struct {
	AttemptID   domain.ID
	Sequence    int
	Image       string
	Workspace   string
	ExportDir   string
	CIDFile     string
	BaseSHA     string
	MemoryBytes int64
	CPUs        float64
	// CheckAlive, when set, is polled by the freeze watcher while the export
	// container runs; a failure kills the container at once (F14). Callers
	// running under an Attempt pass the Attempt's lease check here. A nil
	// CheckAlive bounds the export by ctx only (killed when ctx is cancelled).
	CheckAlive func(ctx context.Context) error
}

// BundleExportResult describes whether the container wrote /out/candidate.bundle.
type BundleExportResult struct {
	Created         bool
	BundlePath      string
	InspectVerified bool
	Stdout          string
}

// The export script sets its own umask so candidate.bundle is
// readable by the Box regardless of the image default, and removes
// any stale bundle first (F12): /out is reused across checkpoint and
// final exports, so a previous bundle must never survive a NO_CHANGE
// export or block `git bundle create` (which refuses to overwrite).
// rm -f unlinks a planted symlink itself, never its target, and
// fails closed on a planted directory.
const bundleExportScript = `set -eu
umask 022
rm -f /out/candidate.bundle
base="$1"
if ! git -C /workspace -c core.hooksPath=/dev/null -c safe.directory=/workspace rev-parse --verify HEAD >/dev/null 2>&1; then
  echo "NO_CHANGE"
  exit 0
fi
if ! git -C /workspace -c core.hooksPath=/dev/null -c safe.directory=/workspace merge-base --is-ancestor "$base" HEAD >/dev/null 2>&1; then
  echo "NO_CHANGE"
  exit 0
fi
if git -C /workspace -c core.hooksPath=/dev/null -c safe.directory=/workspace diff-tree --quiet "$base" HEAD; then
  echo "NO_CHANGE"
  exit 0
fi
git -C /workspace -c core.hooksPath=/dev/null -c safe.directory=/workspace bundle create /out/candidate.bundle "${base}..HEAD"
echo "EXPORTED"`

// ExportWorkspaceBundle launches an offline read-only-workspace Step-2 container
// to produce candidate.bundle inside req.ExportDir.
func (p *DockerProvider) ExportWorkspaceBundle(ctx context.Context, req BundleExportRequest) (BundleExportResult, error) {
	if p == nil || p.backend == nil || p.backend.binary == "" {
		return BundleExportResult{}, ErrProviderUnavailable
	}
	req.Image = strings.TrimSpace(req.Image)
	req.Workspace = strings.TrimSpace(req.Workspace)
	req.ExportDir = strings.TrimSpace(req.ExportDir)
	req.BaseSHA = strings.TrimSpace(req.BaseSHA)
	if req.Image == "" || req.Workspace == "" || req.ExportDir == "" || req.BaseSHA == "" {
		return BundleExportResult{}, errors.New("image, workspace, export_dir, and base_sha are required for bundle export")
	}
	mem := req.MemoryBytes
	if mem <= 0 {
		mem = 256 << 20
	}
	cpus := req.CPUs
	if cpus <= 0 {
		cpus = 0.5
	}
	name := ""
	if req.AttemptID != "" {
		name = fmt.Sprintf("s42-export-%s-%d", req.AttemptID, req.Sequence)
	}

	// Registry stays nil: WatcherRegistry is a plain set, not a counter, so
	// a checkpoint export nested inside the main run would unregister the
	// main run's Attempt on return (F14).
	ociRes, err := p.WatchAndRun(ctx, ExecutionRequest{
		AttemptID:         req.AttemptID,
		ContainerName:     name,
		CIDFile:           req.CIDFile,
		Role:              "export",
		Image:             req.Image,
		Workspace:         req.Workspace,
		WorkspaceReadOnly: true,
		ExportDir:         req.ExportDir,
		Entrypoint:        "/bin/sh",
		Command:           []string{"-c", bundleExportScript, "s42-export", req.BaseSHA},
		Profile:           EnforcedOfflineProfile(),
		Limits: ResourceLimits{
			PIDs:        64,
			MemoryBytes: mem,
			CPUs:        cpus,
			TmpfsBytes:  64 << 20,
		},
		Environment: map[string]string{
			"GIT_CONFIG_NOSYSTEM":    "1",
			"GIT_CONFIG_GLOBAL":      "/dev/null",
			"GIT_NO_REPLACE_OBJECTS": "1",
		},
	}, WatchConfig{CheckAlive: req.CheckAlive})
	if err != nil {
		return BundleExportResult{InspectVerified: ociRes.InspectVerified, Stdout: ociRes.Stdout}, err
	}
	bundlePath := filepath.Join(req.ExportDir, "candidate.bundle")
	if _, statErr := os.Lstat(bundlePath); errors.Is(statErr, os.ErrNotExist) {
		return BundleExportResult{Created: false, InspectVerified: ociRes.InspectVerified, Stdout: ociRes.Stdout}, nil
	}
	return BundleExportResult{
		Created:         true,
		BundlePath:      bundlePath,
		InspectVerified: ociRes.InspectVerified,
		Stdout:          ociRes.Stdout,
	}, nil
}
