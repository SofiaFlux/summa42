package teb

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

type inspectContainer struct {
	ID     string `json:"Id"`
	Config struct {
		User       string   `json:"User"`
		Entrypoint []string `json:"Entrypoint"`
		Env        []string `json:"Env"`
	} `json:"Config"`
	HostConfig struct {
		ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
		CapDrop        []string          `json:"CapDrop"`
		CapAdd         []string          `json:"CapAdd"`
		SecurityOpt    []string          `json:"SecurityOpt"`
		Privileged     bool              `json:"Privileged"`
		NetworkMode    string            `json:"NetworkMode"`
		PidMode        string            `json:"PidMode"`
		IpcMode        string            `json:"IpcMode"`
		PidsLimit      int64             `json:"PidsLimit"`
		Memory         int64             `json:"Memory"`
		MemorySwap     int64             `json:"MemorySwap"`
		NanoCpus       int64             `json:"NanoCpus"`
		ExtraHosts     []string          `json:"ExtraHosts"`
		Dns            []string          `json:"Dns"`
		Devices        []json.RawMessage `json:"Devices"`
		Tmpfs          map[string]string `json:"Tmpfs"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
}

func verifyContainerInspect(req OCIRequest, raw []byte) error {
	var list []inspectContainer
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("parse docker inspect output: %w", err)
	}
	if len(list) != 1 {
		return fmt.Errorf("expected 1 inspected container, got %d", len(list))
	}
	c := list[0]
	hc := c.HostConfig

	if req.Profile.Guarantees[GuaranteeReadOnlyRoot] && !hc.ReadonlyRootfs {
		return fmt.Errorf("%w: ReadonlyRootfs is false", ErrBypassDetected)
	}
	if req.Profile.Guarantees[GuaranteeCapabilitiesDropped] && !slices.Equal(normalizedCapSet(hc.CapDrop), []string{"ALL"}) {
		return fmt.Errorf("%w: CapDrop=%v, want [ALL]", ErrBypassDetected, hc.CapDrop)
	}
	// CapAdd must match the request exactly (F12): empty for every
	// container except the ownership helper, whose inspected set must
	// be exactly [CHOWN DAC_READ_SEARCH] — no more, no fewer. Real
	// Docker inspect reports caps with the CAP_ prefix
	// (CAP_CHOWN, CAP_DAC_READ_SEARCH) while requests use bare names,
	// so both sides are normalized before the exact-set comparison;
	// normalization never widens the accepted set.
	if !slices.Equal(normalizedCapSet(hc.CapAdd), normalizedCapSet(req.CapAdd)) {
		return fmt.Errorf("%w: CapAdd=%v, want exactly %v", ErrBypassDetected, hc.CapAdd, req.CapAdd)
	}
	if len(hc.Devices) > 0 {
		return fmt.Errorf("%w: unexpected Devices count=%d", ErrBypassDetected, len(hc.Devices))
	}
	if hc.Privileged {
		return fmt.Errorf("%w: container is Privileged", ErrBypassDetected)
	}
	if hc.PidMode != "" {
		return fmt.Errorf("%w: unexpected PidMode=%q", ErrBypassDetected, hc.PidMode)
	}
	if hc.IpcMode == "host" {
		return fmt.Errorf("%w: host IpcMode forbidden", ErrBypassDetected)
	}
	if len(hc.ExtraHosts) > 0 {
		return fmt.Errorf("%w: ExtraHosts=%v forbidden", ErrBypassDetected, hc.ExtraHosts)
	}
	if len(hc.Dns) > 0 {
		return fmt.Errorf("%w: custom Dns=%v forbidden", ErrBypassDetected, hc.Dns)
	}
	if req.Profile.Guarantees[GuaranteeNoNewPrivileges] && !hasSecurityOpt(hc.SecurityOpt, "no-new-privileges") {
		return fmt.Errorf("%w: missing no-new-privileges in SecurityOpt=%v", ErrBypassDetected, hc.SecurityOpt)
	}
	for _, opt := range hc.SecurityOpt {
		if strings.Contains(opt, "seccomp=unconfined") || strings.Contains(opt, "apparmor=unconfined") {
			return fmt.Errorf("%w: unconfined security profile %q", ErrBypassDetected, opt)
		}
	}
	if req.Profile.Guarantees[GuaranteeNonRoot] && c.Config.User != "65532:65532" {
		return fmt.Errorf("%w: User=%q, want 65532:65532", ErrBypassDetected, c.Config.User)
	}
	// An explicitly requested container user must match exactly (F12):
	// 0:0 for the ownership helper, 65532:65532 for cleanup.
	if wantUser := strings.TrimSpace(req.ContainerUser); wantUser != "" && c.Config.User != wantUser {
		return fmt.Errorf("%w: User=%q, want exactly %q", ErrBypassDetected, c.Config.User, wantUser)
	}

	wantNet := "none"
	if req.NetworkName != "" {
		wantNet = req.NetworkName
	}
	if req.Profile.Guarantees[GuaranteeNetworkIsolated] && hc.NetworkMode != wantNet {
		return fmt.Errorf("%w: NetworkMode=%q, want %q", ErrBypassDetected, hc.NetworkMode, wantNet)
	}
	if req.Profile.Guarantees[GuaranteePIDLimit] && hc.PidsLimit != int64(req.Limits.PIDs) {
		return fmt.Errorf("%w: PidsLimit=%d, want %d", ErrBypassDetected, hc.PidsLimit, req.Limits.PIDs)
	}
	if req.Profile.Guarantees[GuaranteeMemoryLimit] {
		if hc.Memory != req.Limits.MemoryBytes || hc.MemorySwap != hc.Memory {
			return fmt.Errorf("%w: Memory=%d MemorySwap=%d, want %d", ErrBypassDetected, hc.Memory, hc.MemorySwap, req.Limits.MemoryBytes)
		}
	}
	wantNanoCPUs := int64(math.Round(req.Limits.CPUs * 1e9))
	if req.Profile.Guarantees[GuaranteeCPULimit] && hc.NanoCpus != wantNanoCPUs {
		return fmt.Errorf("%w: NanoCpus=%d, want %d", ErrBypassDetected, hc.NanoCpus, wantNanoCPUs)
	}
	if req.Limits.TmpfsBytes > 0 {
		tmpOpts, ok := hc.Tmpfs["/tmp"]
		if !ok || !strings.Contains(tmpOpts, "nosuid") || !strings.Contains(tmpOpts, "nodev") {
			return fmt.Errorf("%w: /tmp tmpfs=%q missing required nosuid,nodev options", ErrBypassDetected, tmpOpts)
		}
		hasExec := containsTmpfsOpt(tmpOpts, "exec")
		if req.ExportDir != "" && hasExec {
			return fmt.Errorf("%w: export /tmp tmpfs=%q must not have exec", ErrBypassDetected, tmpOpts)
		}
		if req.ExportDir == "" && !hasExec {
			return fmt.Errorf("%w: agent /tmp tmpfs=%q missing required exec option", ErrBypassDetected, tmpOpts)
		}
	}
	if req.Entrypoint != "" {
		if len(c.Config.Entrypoint) == 0 || c.Config.Entrypoint[0] != req.Entrypoint {
			return fmt.Errorf("%w: Entrypoint=%v, want %q", ErrBypassDetected, c.Config.Entrypoint, req.Entrypoint)
		}
	}

	// Verify inspected environment does not contain real credentials.
	inspectedEnv := make(map[string]string, len(c.Config.Env))
	for _, kv := range c.Config.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			inspectedEnv[k] = v
		}
	}
	if err := validateEnvironment(inspectedEnv); err != nil {
		return fmt.Errorf("%w: %v", ErrBypassDetected, err)
	}

	// Verify exact mounts: /workspace (rw or ro), optional /out (rw), optional /run/s42-proxy (ro),
	// optional /task/plan.md (ro, only when the plan was requested).
	wsAbs, _ := filepath.Abs(strings.TrimSpace(req.Workspace))
	var exportAbs string
	if strings.TrimSpace(req.ExportDir) != "" {
		exportAbs, _ = filepath.Abs(strings.TrimSpace(req.ExportDir))
	}
	var proxyAbs string
	if strings.TrimSpace(req.ProxyDir) != "" {
		proxyAbs, _ = filepath.Abs(strings.TrimSpace(req.ProxyDir))
	}
	var planAbs string
	if strings.TrimSpace(req.PlanFile) != "" {
		planAbs, _ = filepath.Abs(strings.TrimSpace(req.PlanFile))
	}
	sawWS := false
	sawOut := false
	sawProxy := false
	sawPlan := false
	seenDestinations := make(map[string]bool, len(c.Mounts))
	for _, m := range c.Mounts {
		if seenDestinations[m.Destination] {
			return fmt.Errorf("%w: duplicate mount destination %q", ErrBypassDetected, m.Destination)
		}
		seenDestinations[m.Destination] = true
		switch m.Destination {
		case "/workspace":
			wantRW := !req.WorkspaceReadOnly
			if m.RW != wantRW || m.Source != wsAbs {
				return fmt.Errorf("%w: /workspace mount=%+v want src=%s rw=%v", ErrBypassDetected, m, wsAbs, wantRW)
			}
			sawWS = true
		case "/out":
			if exportAbs == "" || !m.RW || m.Source != exportAbs {
				return fmt.Errorf("%w: /out mount=%+v want src=%s rw=true", ErrBypassDetected, m, exportAbs)
			}
			sawOut = true
		case "/run/s42-proxy":
			if proxyAbs == "" || exportAbs != "" || m.RW || m.Source != proxyAbs {
				return fmt.Errorf("%w: /run/s42-proxy mount=%+v want src=%s rw=false", ErrBypassDetected, m, proxyAbs)
			}
			sawProxy = true
		case PlanMountPath:
			// F10: the accepted plan mount is admitted only when the plan
			// was requested, the mount is read-only, and its source is
			// the requested file. An export container never mounts it.
			if planAbs == "" || exportAbs != "" || m.RW || m.Source != planAbs {
				return fmt.Errorf("%w: /task/plan.md mount=%+v want src=%s rw=false", ErrBypassDetected, m, planAbs)
			}
			sawPlan = true
		default:
			return fmt.Errorf("%w: unexpected mount destination %q", ErrBypassDetected, m.Destination)
		}
	}
	if req.Profile.Guarantees[GuaranteeWorkspaceOnlyWrite] && !sawWS {
		return fmt.Errorf("%w: missing /workspace mount", ErrBypassDetected)
	}
	if exportAbs != "" && !sawOut {
		return fmt.Errorf("%w: missing /out mount", ErrBypassDetected)
	}
	if proxyAbs != "" && !sawProxy {
		return fmt.Errorf("%w: missing /run/s42-proxy mount", ErrBypassDetected)
	}
	if planAbs != "" && !sawPlan {
		return fmt.Errorf("%w: missing /task/plan.md mount", ErrBypassDetected)
	}
	// The F12 ownership/cleanup helpers run with exactly two binds,
	// /workspace and /out, both read-write (the per-mount checks above
	// pin source and RW; this pins the count and presence regardless
	// of which guarantees the profile claims).
	if role := strings.TrimSpace(req.Role); role == "ownership" || role == "cleanup" {
		if len(c.Mounts) != 2 || !sawWS || !sawOut {
			return fmt.Errorf("%w: %s helper mounts=%v, want exactly /workspace and /out", ErrBypassDetected, role, c.Mounts)
		}
	}
	return nil
}

// normalizedCapSet returns the sorted capability names with Docker's
// CAP_ prefix stripped and case folded, so inspect output
// (CAP_CHOWN) compares equal to the bare request form (CHOWN) while
// the set itself must still match exactly.
func normalizedCapSet(caps []string) []string {
	out := make([]string, 0, len(caps))
	for _, capability := range caps {
		name := strings.ToUpper(strings.TrimSpace(capability))
		out = append(out, strings.TrimPrefix(name, "CAP_"))
	}
	slices.Sort(out)
	return out
}

func containsTmpfsOpt(opts, target string) bool {
	for _, part := range strings.Split(opts, ",") {
		if strings.TrimSpace(part) == target {
			return true
		}
	}
	return false
}

func hasSecurityOpt(opts []string, target string) bool {
	for _, o := range opts {
		if o == target || strings.HasPrefix(o, target+"=") {
			return true
		}
	}
	return false
}
