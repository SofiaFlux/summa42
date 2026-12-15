package teb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// ImageAuditReport captures pre-run inspection and static scan results of an OCI image.
type ImageAuditReport struct {
	Image      string   `json:"image"`
	Digest     string   `json:"digest"`
	Entrypoint string   `json:"entrypoint"`
	Passed     bool     `json:"passed"`
	Findings   []string `json:"findings,omitempty"`
}

type imageInspectEntry struct {
	ID     string `json:"Id"`
	Config struct {
		Entrypoint []string            `json:"Entrypoint"`
		Volumes    map[string]struct{} `json:"Volumes"`
	} `json:"Config"`
}

const imageAuditScanScript = `set -u
find / -xdev \( -perm -4000 -o -perm -2000 \) 2>/dev/null | sed 's/^/SETUID:/' || true
for bin in docker podman nerdctl ssh sudo; do
  p=$(command -v "$bin" 2>/dev/null || true)
  [ -n "$p" ] && echo "CLI:$p"
done
for base in /root /home/* /tmp; do
  for sub in .claude .codex .gemini .copilot .commandcode; do
    [ -e "$base/$sub" ] && echo "AUTH:$base/$sub"
  done
done || true
echo "OK"`

// ImageAuditRequest configures AuditImage. It mirrors BundleExportRequest so
// fields can be added without touching callers (F14).
type ImageAuditRequest struct {
	// AttemptID is optional and used only for container labels, so an audit
	// container orphaned by a Box crash is reaped at the next start.
	AttemptID          domain.ID
	Image              string
	ExpectedEntrypoint string
	// CheckAlive, when set, is polled by the freeze watcher while the scan
	// container runs; a failure kills the container at once (F14). Callers
	// running under an Attempt pass the Attempt's lease check here. A nil
	// CheckAlive bounds the scan by ctx only (killed when ctx is cancelled).
	CheckAlive func(ctx context.Context) error
}

// AuditImage inspects image config (no VOLUMEs, expected entrypoint) and runs a
// hardened read-only offline scan container checking setuid, container/ssh/sudo CLIs,
// and pre-baked model authentication directories. The scan mounts an empty
// temporary directory as /workspace, never the Attempt workspace, and fails
// closed unless the scan output ends with the OK sentinel (F14).
func (p *DockerProvider) AuditImage(ctx context.Context, req ImageAuditRequest) (ImageAuditReport, error) {
	if p == nil || p.backend == nil || p.backend.binary == "" {
		return ImageAuditReport{}, ErrProviderUnavailable
	}
	image := strings.TrimSpace(req.Image)
	expectedEntrypoint := strings.TrimSpace(req.ExpectedEntrypoint)
	if image == "" {
		return ImageAuditReport{}, errors.New("image reference is required for audit")
	}

	inspectCmd := exec.CommandContext(ctx, p.backend.binary, "image", "inspect", image)
	inspectCmd.Env = minimalDockerEnv()
	raw, err := inspectCmd.CombinedOutput()
	if err != nil {
		return ImageAuditReport{Image: image}, fmt.Errorf("docker image inspect failed: %w (%s)", err, strings.TrimSpace(string(raw)))
	}
	var entries []imageInspectEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return ImageAuditReport{Image: image}, fmt.Errorf("parse docker image inspect: %w", err)
	}
	if len(entries) != 1 {
		return ImageAuditReport{Image: image}, fmt.Errorf("expected 1 inspected image, got %d", len(entries))
	}
	entry := entries[0]
	if len(entry.Config.Volumes) > 0 {
		return ImageAuditReport{Image: image, Digest: entry.ID},
			fmt.Errorf("%w: image declares VOLUMEs which bypass workspace/tmpfs bounds", ErrBypassDetected)
	}
	var gotEntrypoint string
	if len(entry.Config.Entrypoint) > 0 {
		gotEntrypoint = entry.Config.Entrypoint[0]
	}
	if expectedEntrypoint != "" && gotEntrypoint != expectedEntrypoint {
		return ImageAuditReport{Image: image, Digest: entry.ID, Entrypoint: gotEntrypoint},
			fmt.Errorf("%w: image Entrypoint=%v, want %q", ErrBypassDetected, entry.Config.Entrypoint, expectedEntrypoint)
	}

	scanDir, err := os.MkdirTemp("", "s42-image-audit-")
	if err != nil {
		return ImageAuditReport{Image: image, Digest: entry.ID, Entrypoint: gotEntrypoint},
			fmt.Errorf("create image audit scan directory: %w", err)
	}
	defer os.RemoveAll(scanDir)

	// Registry stays nil: WatcherRegistry is a plain set, not a counter, so
	// a nested registration of the same Attempt would unregister the main
	// run on return. The audit also runs outside the main run, so
	// registering it would protect nothing today (F14).
	scanRes, scanErr := p.WatchAndRun(ctx, ExecutionRequest{
		AttemptID:  req.AttemptID,
		Role:       "audit",
		Image:      image,
		Workspace:  scanDir,
		Entrypoint: "/bin/sh",
		Command:    []string{"-c", imageAuditScanScript},
		Profile:    EnforcedOfflineProfile(),
		Limits: ResourceLimits{
			PIDs:        64,
			MemoryBytes: 256 << 20,
			CPUs:        0.5,
		},
	}, WatchConfig{CheckAlive: req.CheckAlive})
	if scanErr != nil {
		return ImageAuditReport{Image: image, Digest: entry.ID, Entrypoint: gotEntrypoint}, scanErr
	}

	var findings []string
	sawOK := false
	for _, line := range strings.Split(scanRes.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "OK" {
			sawOK = true
		}
		if strings.HasPrefix(line, "SETUID:") || strings.HasPrefix(line, "CLI:") || strings.HasPrefix(line, "AUTH:") {
			findings = append(findings, line)
		}
	}
	if len(findings) == 0 && !sawOK {
		return ImageAuditReport{
			Image:      image,
			Digest:     entry.ID,
			Entrypoint: gotEntrypoint,
			Passed:     false,
		}, fmt.Errorf("%w: image audit scan of %s produced no OK sentinel", ErrBypassDetected, image)
	}
	if len(findings) > 0 {
		return ImageAuditReport{
			Image:      image,
			Digest:     entry.ID,
			Entrypoint: gotEntrypoint,
			Passed:     false,
			Findings:   findings,
		}, fmt.Errorf("%w: image audit rejected %s (%s)", ErrBypassDetected, image, strings.Join(findings, ", "))
	}
	return ImageAuditReport{
		Image:      image,
		Digest:     entry.ID,
		Entrypoint: gotEntrypoint,
		Passed:     true,
	}, nil
}

// VerifyEnforcedExecution confirms that an OCI execution claimed as ENFORCED
// holds both pre-start inspect verification and a verified egress assessment.
func VerifyEnforcedExecution(res ExecutionResult, egress ModelEgressAssessment) (domain.EnforcementLevel, error) {
	if !res.InspectVerified {
		return domain.EnforcementUnenforced, fmt.Errorf("%w: container inspect verification missing", ErrEnforcementMismatch)
	}
	if res.EnforcementLevel != domain.EnforcementEnforced {
		return domain.EnforcementUnenforced, fmt.Errorf("%w: result level is %s, want ENFORCED", ErrEnforcementMismatch, res.EnforcementLevel)
	}
	for _, reqGuarantee := range enforcedOfflineGuarantees() {
		if !res.Guarantees[reqGuarantee] {
			return domain.EnforcementUnenforced, fmt.Errorf("%w: missing guarantee %s", ErrEnforcementMismatch, reqGuarantee)
		}
	}
	if !res.Guarantees[GuaranteeModelEgressMediated] {
		return domain.EnforcementUnenforced, fmt.Errorf("%w: missing guarantee %s", ErrEnforcementMismatch, GuaranteeModelEgressMediated)
	}
	if !egress.Verified() {
		return domain.EnforcementUnenforced, fmt.Errorf("%w: ModelEgressAssessment not verified", ErrEnforcementMismatch)
	}
	return domain.EnforcementEnforced, nil
}
