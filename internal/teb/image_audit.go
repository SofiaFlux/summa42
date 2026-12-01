package teb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// AuditImage inspects image config (no VOLUMEs, expected entrypoint) and runs a
// hardened read-only offline scan container checking setuid, container/ssh/sudo CLIs,
// and pre-baked model authentication directories.
func (p *DockerProvider) AuditImage(ctx context.Context, image, scanWorkspace, expectedEntrypoint string) (ImageAuditReport, error) {
	if p == nil || p.backend == nil || p.backend.binary == "" {
		return ImageAuditReport{}, ErrProviderUnavailable
	}
	image = strings.TrimSpace(image)
	expectedEntrypoint = strings.TrimSpace(expectedEntrypoint)
	if image == "" {
		return ImageAuditReport{}, errors.New("image reference is required for audit")
	}
	if strings.TrimSpace(scanWorkspace) == "" {
		return ImageAuditReport{}, errors.New("workspace directory is required for image audit")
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

	scanRes, scanErr := p.backend.Run(ctx, OCIRequest{
		Image:      image,
		Workspace:  scanWorkspace,
		Entrypoint: "/bin/sh",
		Command:    []string{"-c", imageAuditScanScript},
		Profile:    EnforcedOfflineProfile(),
		Limits: ResourceLimits{
			PIDs:        64,
			MemoryBytes: 256 << 20,
			CPUs:        0.5,
		},
	})
	if scanErr != nil {
		return ImageAuditReport{Image: image, Digest: entry.ID, Entrypoint: gotEntrypoint}, scanErr
	}

	var findings []string
	for _, line := range strings.Split(scanRes.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "SETUID:") || strings.HasPrefix(line, "CLI:") || strings.HasPrefix(line, "AUTH:") {
			findings = append(findings, line)
		}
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
