package teb

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPlanMountReadOnlyVerifiedByInspect (F10): the pre-start inspect gate
// admits the /task/plan.md mount only when the plan was requested, the
// mount is read-only, and its source is the requested file. A requested
// plan mount that is missing, an unrequested plan mount, a writable plan
// mount, a plan mount from the wrong source, and a plan mount on the
// export container are all rejected with ErrBypassDetected.
func TestPlanMountReadOnlyVerifiedByInspect(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	proxyDir := filepath.Join(tmp, "proxy")
	planFile := filepath.Join(tmp, "plan.md")
	otherFile := filepath.Join(tmp, "other.md")
	exportDir := filepath.Join(tmp, "out")
	for _, dir := range []string{ws, proxyDir, exportDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(planFile, []byte(`{"summary":"Fix the save crash"}`), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte(`{"summary":"other"}`), 0o444); err != nil {
		t.Fatal(err)
	}

	baseReq := func() OCIRequest {
		return OCIRequest{
			Workspace:  ws,
			ProxyDir:   proxyDir,
			Entrypoint: "/usr/local/bin/s42-entrypoint",
			Profile:    EnforcedProxyProfile(),
			Limits:     ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
			Environment: map[string]string{
				"ANTHROPIC_AUTH_TOKEN": PlaceholderCredential,
			},
		}
	}

	// planInspectJSON renders one inspected container whose mounts are
	// exactly the given ones, on top of a base that satisfies every
	// other inspect check (hardened agent profile, /tmp tmpfs with
	// exec unless export is set).
	planInspectJSON := func(t *testing.T, export bool, mounts []inspectMount) []byte {
		t.Helper()
		c := inspectContainer{ID: "cid-plan-1"}
		c.Config.User = "65532:65532"
		c.Config.Entrypoint = []string{"/usr/local/bin/s42-entrypoint"}
		c.Config.Env = []string{"ANTHROPIC_AUTH_TOKEN=s42-placeholder"}
		c.HostConfig.ReadonlyRootfs = true
		c.HostConfig.CapDrop = []string{"ALL"}
		c.HostConfig.SecurityOpt = []string{"no-new-privileges"}
		c.HostConfig.Privileged = false
		c.HostConfig.NetworkMode = "none"
		c.HostConfig.PidMode = ""
		c.HostConfig.IpcMode = "private"
		c.HostConfig.PidsLimit = 64
		c.HostConfig.Memory = 256 << 20
		c.HostConfig.MemorySwap = 256 << 20
		c.HostConfig.NanoCpus = 500000000
		tmpfs := "rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"
		if export {
			tmpfs = "rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"
			c.Config.Entrypoint = []string{"/bin/sh"}
		}
		c.HostConfig.Tmpfs = map[string]string{"/tmp": tmpfs}
		c.Mounts = make([]struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
			RW          bool   `json:"RW"`
		}, len(mounts))
		for i, m := range mounts {
			c.Mounts[i].Type = "bind"
			c.Mounts[i].Source = m.Source
			c.Mounts[i].Destination = m.Destination
			c.Mounts[i].RW = m.RW
		}
		raw, err := json.Marshal([]inspectContainer{c})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	wsMount := inspectMount{Source: ws, Destination: "/workspace", RW: true}
	proxyMount := inspectMount{Source: proxyDir, Destination: "/run/s42-proxy", RW: false}
	planMount := inspectMount{Source: planFile, Destination: PlanMountPath, RW: false}

	for _, tc := range []struct {
		name    string
		req     func() OCIRequest
		mounts  []inspectMount
		wantErr string
	}{
		{
			name: "requested read-only plan mount from the requested file passes",
			req: func() OCIRequest {
				r := baseReq()
				r.PlanFile = planFile
				return r
			},
			mounts: []inspectMount{wsMount, proxyMount, planMount},
		},
		{
			name: "requested plan mount missing is rejected",
			req: func() OCIRequest {
				r := baseReq()
				r.PlanFile = planFile
				return r
			},
			mounts:  []inspectMount{wsMount, proxyMount},
			wantErr: "missing /task/plan.md mount",
		},
		{
			name: "unrequested plan mount is rejected",
			req: func() OCIRequest {
				return baseReq()
			},
			mounts:  []inspectMount{wsMount, proxyMount, planMount},
			wantErr: "/task/plan.md mount=",
		},
		{
			name: "writable plan mount is rejected",
			req: func() OCIRequest {
				r := baseReq()
				r.PlanFile = planFile
				return r
			},
			mounts: []inspectMount{wsMount, proxyMount, {
				Source: planFile, Destination: PlanMountPath, RW: true,
			}},
			wantErr: "/task/plan.md mount=",
		},
		{
			name: "plan mount from the wrong source is rejected",
			req: func() OCIRequest {
				r := baseReq()
				r.PlanFile = planFile
				return r
			},
			mounts: []inspectMount{wsMount, proxyMount, {
				Source: otherFile, Destination: PlanMountPath, RW: false,
			}},
			wantErr: "/task/plan.md mount=",
		},
		{
			name: "export container must not mount the plan",
			req: func() OCIRequest {
				r := baseReq()
				r.WorkspaceReadOnly = true
				r.ExportDir = exportDir
				r.Entrypoint = "/bin/sh"
				r.PlanFile = planFile
				return r
			},
			mounts: []inspectMount{
				{Source: ws, Destination: "/workspace", RW: false},
				{Source: exportDir, Destination: "/out", RW: true},
				planMount,
			},
			wantErr: "/task/plan.md mount=",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req()
			export := req.ExportDir != ""
			raw := planInspectJSON(t, export, tc.mounts)
			err := verifyContainerInspect(req, raw)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected inspect to pass, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected inspect to fail with %q, got nil", tc.wantErr)
			}
			if !errors.Is(err, ErrBypassDetected) {
				t.Fatalf("expected ErrBypassDetected, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error to contain %q, got %v", tc.wantErr, err)
			}
		})
	}
}

type inspectMount struct {
	Source      string
	Destination string
	RW          bool
}

// TestInspectCapNamesNormalized (F12): real Docker inspect reports
// CapAdd with the CAP_ prefix (CAP_CHOWN, CAP_DAC_READ_SEARCH) while
// the request uses bare names. Inspect validation must normalize cap
// names (strip CAP_, case-insensitive) for both CapAdd and CapDrop
// while keeping exact-set, fail-closed semantics: an extra prefixed
// cap, a missing cap, or a prefixed cap on a container that requested
// none are all still rejected.
func TestInspectCapNamesNormalized(t *testing.T) {
	inspectJSON := func(t *testing.T, capAdd, capDrop []string) []byte {
		t.Helper()
		c := inspectContainer{ID: "cid-caps-1"}
		c.Config.User = "0:0"
		c.HostConfig.ReadonlyRootfs = true
		c.HostConfig.CapAdd = capAdd
		c.HostConfig.CapDrop = capDrop
		c.HostConfig.SecurityOpt = []string{"no-new-privileges"}
		c.HostConfig.NetworkMode = "none"
		c.HostConfig.IpcMode = "private"
		raw, err := json.Marshal([]inspectContainer{c})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	ownershipReq := OCIRequest{
		ContainerUser: "0:0",
		CapAdd:        []string{"CHOWN", "DAC_READ_SEARCH"},
		Profile: Profile{Guarantees: map[Guarantee]bool{
			GuaranteeCapabilitiesDropped: true,
		}},
	}
	plainReq := OCIRequest{
		Profile: Profile{Guarantees: map[Guarantee]bool{
			GuaranteeCapabilitiesDropped: true,
		}},
	}

	for _, tc := range []struct {
		name    string
		req     OCIRequest
		capAdd  []string
		capDrop []string
		wantErr bool
	}{
		{
			name:    "CAP_-prefixed ownership caps pass",
			req:     ownershipReq,
			capAdd:  []string{"CAP_CHOWN", "CAP_DAC_READ_SEARCH"},
			capDrop: []string{"ALL"},
		},
		{
			name:    "bare ownership caps still pass",
			req:     ownershipReq,
			capAdd:  []string{"DAC_READ_SEARCH", "CHOWN"},
			capDrop: []string{"ALL"},
		},
		{
			name:    "lowercase prefixed caps pass",
			req:     ownershipReq,
			capAdd:  []string{"cap_chown", "cap_dac_read_search"},
			capDrop: []string{"all"},
		},
		{
			name:    "extra prefixed cap rejected",
			req:     ownershipReq,
			capAdd:  []string{"CAP_CHOWN", "CAP_DAC_READ_SEARCH", "CAP_SYS_ADMIN"},
			capDrop: []string{"ALL"},
			wantErr: true,
		},
		{
			name:    "missing cap rejected",
			req:     ownershipReq,
			capAdd:  []string{"CAP_CHOWN"},
			capDrop: []string{"ALL"},
			wantErr: true,
		},
		{
			name:    "prefixed cap on plain container rejected",
			req:     plainReq,
			capAdd:  []string{"CAP_CHOWN"},
			capDrop: []string{"ALL"},
			wantErr: true,
		},
		{
			name:    "empty CapAdd on plain container passes",
			req:     plainReq,
			capAdd:  nil,
			capDrop: []string{"ALL"},
		},
		{
			name:    "wrong CapDrop rejected",
			req:     ownershipReq,
			capAdd:  []string{"CAP_CHOWN", "CAP_DAC_READ_SEARCH"},
			capDrop: []string{"NET_RAW"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyContainerInspect(tc.req, inspectJSON(t, tc.capAdd, tc.capDrop))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected inspect to fail, got nil")
				}
				if !errors.Is(err, ErrBypassDetected) {
					t.Fatalf("expected ErrBypassDetected, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected inspect to pass, got %v", err)
			}
		})
	}
}
