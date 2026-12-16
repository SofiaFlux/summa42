package teb

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// writeHelperMockDocker installs a mock docker binary that logs every
// invocation's argv NUL-separated (so multi-line script arguments
// survive), answers inspect with inspectJSON, and exits start with
// startExit.
func writeHelperMockDocker(t *testing.T, inspectJSON string, startExit int) (binary, logPath string) {
	t.Helper()
	tmp := t.TempDir()
	binary = filepath.Join(tmp, "docker")
	logPath = filepath.Join(tmp, "docker.log")
	inspectPath := filepath.Join(tmp, "inspect.json")
	if err := os.WriteFile(inspectPath, []byte(inspectJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
for a in "$@"; do printf '%s\0' "$a" >> "` + logPath + `"; done
printf 'END\0' >> "` + logPath + `"
cmd="$1"
shift
case "$cmd" in
  create)
    cidfile=""
    for a in "$@"; do case "$a" in --cidfile=*) cidfile="${a#--cidfile=}" ;; esac; done
    printf 'cid-helper-1\n' > "$cidfile"
    printf 'cid-helper-1\n'
    ;;
  inspect) cat "` + inspectPath + `" ;;
  start) exit ` + string(rune('0'+startExit)) + ` ;;
  kill|rm) exit 0 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, logPath
}

// readMockInvocations parses the NUL-separated argv log into one
// []string per docker invocation.
func readMockInvocations(t *testing.T, logPath string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var invocations [][]string
	var current []string
	for _, field := range strings.Split(string(raw), "\x00") {
		if field == "END" {
			invocations = append(invocations, current)
			current = nil
			continue
		}
		if field == "" && current == nil {
			continue
		}
		current = append(current, field)
	}
	return invocations
}

func mockCreateArgs(t *testing.T, logPath string) []string {
	t.Helper()
	for _, invocation := range readMockInvocations(t, logPath) {
		if len(invocation) > 0 && invocation[0] == "create" {
			return invocation[1:]
		}
	}
	t.Fatal("mock docker never saw create")
	return nil
}

type helperMount struct {
	Source, Destination string
	RW                  bool
}

// helperInspectJSON renders an inspect response satisfying every
// helper check except whatever the caller mutates via user, capAdd
// and mounts.
func helperInspectJSON(t *testing.T, user string, capAdd []string, mounts []helperMount) string {
	t.Helper()
	c := inspectContainer{ID: "cid-helper-1"}
	c.Config.User = user
	c.Config.Entrypoint = []string{"/bin/sh"}
	c.Config.Env = []string{}
	c.HostConfig.ReadonlyRootfs = true
	c.HostConfig.CapDrop = []string{"ALL"}
	c.HostConfig.CapAdd = capAdd
	c.HostConfig.SecurityOpt = []string{"no-new-privileges"}
	c.HostConfig.NetworkMode = "none"
	c.HostConfig.IpcMode = "private"
	c.HostConfig.PidsLimit = 64
	c.HostConfig.Memory = 256 << 20
	c.HostConfig.MemorySwap = 256 << 20
	c.HostConfig.NanoCpus = 500000000
	c.HostConfig.Tmpfs = map[string]string{"/tmp": "rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}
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
	return string(raw)
}

func helperDirs(t *testing.T) (ws, out string) {
	t.Helper()
	tmp := t.TempDir()
	ws = filepath.Join(tmp, "ws")
	out = filepath.Join(tmp, "out")
	for _, dir := range []string{ws, out} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return ws, out
}

const helperImage = "ghcr.io/sofiaflux/sandbox@sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestHandoffWorkspaceOwnershipArgsExact(t *testing.T) {
	ws, out := helperDirs(t)
	inspect := helperInspectJSON(t, "0:0", []string{"DAC_READ_SEARCH", "CHOWN"}, []helperMount{
		{Source: ws, Destination: "/workspace", RW: true},
		{Source: out, Destination: "/out", RW: true},
	})
	binary, logPath := writeHelperMockDocker(t, inspect, 0)
	prov := NewDockerProvider(binary)
	err := prov.HandoffWorkspaceOwnership(context.Background(), WorkspaceOwnershipRequest{
		AttemptID: domain.ID("attempt_abc"),
		Image:     helperImage,
		Workspace: ws,
		ExportDir: out,
		CheckAlive: func(ctx context.Context) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("HandoffWorkspaceOwnership failed: %v", err)
	}
	args := mockCreateArgs(t, logPath)

	for _, want := range []string{
		"--init", "--pull=never", "--log-driver=none",
		"--read-only",
		"--cap-drop=ALL",
		"--cap-add=CHOWN",
		"--cap-add=DAC_READ_SEARCH",
		"--security-opt=no-new-privileges",
		"--user=0:0",
		"--pids-limit=64",
		"--memory=268435456", "--memory-swap=268435456",
		"--cpus=0.5",
		"--tmpfs=/tmp:rw,nosuid,nodev,size=67108864,uid=65532,gid=65532",
		"--network=none",
		"--mount=type=bind,src=" + ws + ",dst=/workspace",
		"--workdir=/workspace",
		"--mount=type=bind,src=" + out + ",dst=/out",
		"--name=s42-ownership-attempt_abc",
		"--label=summa42.attempt=attempt_abc",
		"--label=summa42.role=ownership",
		"--entrypoint=/bin/sh",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("ownership create args missing %q: %#v", want, args)
		}
	}
	// Exactly two binds, exactly the two caps in canonical order
	// after cap-drop, one user flag, no env, no userns games.
	var mounts, capAdds []string
	users := 0
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--mount="):
			mounts = append(mounts, arg)
		case strings.HasPrefix(arg, "--cap-add="):
			capAdds = append(capAdds, arg)
		case strings.HasPrefix(arg, "--user="):
			users++
		case arg == "-e" || strings.HasPrefix(arg, "--userns"):
			t.Fatalf("ownership create args contain forbidden %q: %#v", arg, args)
		}
	}
	if len(mounts) != 2 {
		t.Fatalf("ownership mounts = %v, want exactly /workspace and /out", mounts)
	}
	if !slices.Equal(capAdds, []string{"--cap-add=CHOWN", "--cap-add=DAC_READ_SEARCH"}) {
		t.Fatalf("ownership cap-add = %v, want exactly CHOWN+DAC_READ_SEARCH", capAdds)
	}
	if users != 1 {
		t.Fatalf("ownership --user flags = %d, want 1: %#v", users, args)
	}
	if slices.Index(args, "--cap-drop=ALL") > slices.Index(args, "--cap-add=CHOWN") {
		t.Fatalf("cap-drop must precede cap-add: %#v", args)
	}
	// Fixed argv tail: image, -c, the exact chown command.
	tail := args[len(args)-3:]
	if !slices.Equal(tail, []string{helperImage, "-c", "chown -R -P 65532:65532 /workspace /out"}) {
		t.Fatalf("ownership argv tail = %#v, want fixed chown argv", tail)
	}
}

func TestHandoffWorkspaceOwnershipFailureEndsAttempt(t *testing.T) {
	ws, out := helperDirs(t)
	inspect := helperInspectJSON(t, "0:0", []string{"CHOWN", "DAC_READ_SEARCH"}, []helperMount{
		{Source: ws, Destination: "/workspace", RW: true},
		{Source: out, Destination: "/out", RW: true},
	})
	binary, _ := writeHelperMockDocker(t, inspect, 3)
	prov := NewDockerProvider(binary)
	err := prov.HandoffWorkspaceOwnership(context.Background(), WorkspaceOwnershipRequest{
		AttemptID: domain.ID("attempt_abc"),
		Image:     helperImage,
		Workspace: ws,
		ExportDir: out,
	})
	if err == nil {
		t.Fatal("expected chown container failure to fail the handover, got nil")
	}
}

func TestHandoffWorkspaceOwnershipInspectMismatchNeverStarts(t *testing.T) {
	ws, out := helperDirs(t)
	// Inspect reports an extra capability: the container must be
	// rejected before start.
	inspect := helperInspectJSON(t, "0:0", []string{"CHOWN", "DAC_READ_SEARCH", "SYS_ADMIN"}, []helperMount{
		{Source: ws, Destination: "/workspace", RW: true},
		{Source: out, Destination: "/out", RW: true},
	})
	binary, logPath := writeHelperMockDocker(t, inspect, 0)
	prov := NewDockerProvider(binary)
	err := prov.HandoffWorkspaceOwnership(context.Background(), WorkspaceOwnershipRequest{
		AttemptID: domain.ID("attempt_abc"),
		Image:     helperImage,
		Workspace: ws,
		ExportDir: out,
	})
	if err == nil || !strings.Contains(err.Error(), "CapAdd") {
		t.Fatalf("expected CapAdd inspect rejection, got %v", err)
	}
	for _, invocation := range readMockInvocations(t, logPath) {
		if len(invocation) > 0 && invocation[0] == "start" {
			t.Fatalf("container started despite inspect mismatch: %v", invocation)
		}
	}
}

func TestCleanupWorkspaceContentsArgsAndIgnoresCheckAlive(t *testing.T) {
	ws, out := helperDirs(t)
	inspect := helperInspectJSON(t, "65532:65532", nil, []helperMount{
		{Source: ws, Destination: "/workspace", RW: true},
		{Source: out, Destination: "/out", RW: true},
	})
	binary, logPath := writeHelperMockDocker(t, inspect, 0)
	prov := NewDockerProvider(binary)

	// Cleanup runs after Attempt cancellation: the caller passes a
	// WithoutCancel context and a CheckAlive that would fail; both
	// must be irrelevant, the method applies its own timeout.
	attemptCtx, cancelAttempt := context.WithCancel(context.Background())
	cancelAttempt()
	err := prov.CleanupWorkspaceContents(context.WithoutCancel(attemptCtx), WorkspaceOwnershipRequest{
		AttemptID: domain.ID("attempt_abc"),
		Image:     helperImage,
		Workspace: ws,
		ExportDir: out,
		CheckAlive: func(ctx context.Context) error {
			return errors.New("attempt lease lost")
		},
	})
	if err != nil {
		t.Fatalf("CleanupWorkspaceContents failed: %v", err)
	}
	args := mockCreateArgs(t, logPath)
	for _, want := range []string{
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--user=65532:65532",
		"--pids-limit=64",
		"--memory=268435456",
		"--cpus=0.5",
		"--network=none",
		"--mount=type=bind,src=" + ws + ",dst=/workspace",
		"--mount=type=bind,src=" + out + ",dst=/out",
		"--name=s42-cleanup-attempt_abc",
		"--label=summa42.role=cleanup",
		"--entrypoint=/bin/sh",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("cleanup create args missing %q: %#v", want, args)
		}
	}
	mounts := 0
	for _, arg := range args {
		if strings.HasPrefix(arg, "--mount=") {
			mounts++
			if strings.Contains(arg, "readonly") {
				t.Fatalf("cleanup mount must be read-write: %q", arg)
			}
		}
		if strings.HasPrefix(arg, "--cap-add=") {
			t.Fatalf("cleanup must not add capabilities: %#v", args)
		}
	}
	if mounts != 2 {
		t.Fatalf("cleanup mounts = %d, want exactly 2: %#v", mounts, args)
	}
	script := args[len(args)-1]
	for _, want := range []string{"/workspace", "/out", "chmod u+rwx", "-type d", "-mindepth 1 -delete"} {
		if !strings.Contains(script, want) {
			t.Fatalf("cleanup script missing %q:\n%s", want, script)
		}
	}
}

func TestCleanupScriptEmptiesContentsNotMountpoints(t *testing.T) {
	ws, out := helperDirs(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Read-only directory tree, read-only file, symlinks escaping
	// both mounts, and a stale bundle in /out.
	roDir := filepath.Join(ws, "ro", "nested")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "file.txt"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "top.txt"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "candidate.bundle"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "escape-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(out, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(ws, "ro"), roDir} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(ws, "ro"), 0o755)
		_ = os.Chmod(roDir, 0o755)
	})

	script := strings.ReplaceAll(cleanupScript, "/workspace", ws)
	script = strings.ReplaceAll(script, "/out", out)
	cmd := exec.Command("/bin/sh", "-c", script)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cleanup script failed: %v\n%s", err, output)
	}
	for _, root := range []string{ws, out} {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("mountpoint %s gone after cleanup: %v", root, err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s not emptied: %v", root, entries)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target outside the mounts was touched: %v", err)
	}
}

func TestHelperInspectRejectsWrongCapAddUserAndMounts(t *testing.T) {
	ws, out := helperDirs(t)
	ownershipReq := OCIRequest{
		Role:          "ownership",
		Image:         helperImage,
		Workspace:     ws,
		ExportDir:     out,
		Entrypoint:    "/bin/sh",
		Profile:       workspaceHelperProfile("ownership"),
		Limits:        workspaceHelperLimits(),
		ContainerUser: "0:0",
		CapAdd:        []string{"CHOWN", "DAC_READ_SEARCH"},
	}
	cleanupReq := ownershipReq
	cleanupReq.Role = "cleanup"
	cleanupReq.Profile = workspaceHelperProfile("cleanup")
	cleanupReq.ContainerUser = "65532:65532"
	cleanupReq.CapAdd = nil

	goodMounts := []helperMount{
		{Source: ws, Destination: "/workspace", RW: true},
		{Source: out, Destination: "/out", RW: true},
	}
	for _, tc := range []struct {
		name    string
		req     OCIRequest
		user    string
		capAdd  []string
		mounts  []helperMount
		wantErr string
	}{
		{name: "ownership exact passes", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN", "DAC_READ_SEARCH"}, mounts: goodMounts},
		{name: "ownership cap order does not matter", req: ownershipReq, user: "0:0", capAdd: []string{"DAC_READ_SEARCH", "CHOWN"}, mounts: goodMounts},
		{name: "ownership missing cap", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN"}, mounts: goodMounts, wantErr: "CapAdd"},
		{name: "ownership extra cap", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN", "DAC_READ_SEARCH", "SYS_ADMIN"}, mounts: goodMounts, wantErr: "CapAdd"},
		{name: "ownership no caps", req: ownershipReq, user: "0:0", capAdd: nil, mounts: goodMounts, wantErr: "CapAdd"},
		{name: "ownership wrong user", req: ownershipReq, user: "65532:65532", capAdd: []string{"CHOWN", "DAC_READ_SEARCH"}, mounts: goodMounts, wantErr: "User="},
		{name: "ownership extra mount", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN", "DAC_READ_SEARCH"}, mounts: append(slices.Clone(goodMounts), helperMount{Source: ws, Destination: "/etc", RW: true}), wantErr: "unexpected mount"},
		{name: "ownership duplicate mount", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN", "DAC_READ_SEARCH"}, mounts: append(slices.Clone(goodMounts), goodMounts[0]), wantErr: "duplicate mount"},
		{name: "ownership missing out", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN", "DAC_READ_SEARCH"}, mounts: goodMounts[:1], wantErr: "missing /out"},
		{name: "ownership read-only workspace", req: ownershipReq, user: "0:0", capAdd: []string{"CHOWN", "DAC_READ_SEARCH"}, mounts: []helperMount{{Source: ws, Destination: "/workspace", RW: false}, goodMounts[1]}, wantErr: "/workspace mount="},
		{name: "cleanup exact passes", req: cleanupReq, user: "65532:65532", capAdd: nil, mounts: goodMounts},
		{name: "cleanup root user", req: cleanupReq, user: "0:0", capAdd: nil, mounts: goodMounts, wantErr: "User="},
		{name: "cleanup with caps", req: cleanupReq, user: "65532:65532", capAdd: []string{"CHOWN"}, mounts: goodMounts, wantErr: "CapAdd"},
		{name: "cleanup extra mount", req: cleanupReq, user: "65532:65532", capAdd: nil, mounts: append(slices.Clone(goodMounts), helperMount{Source: out, Destination: "/data", RW: true}), wantErr: "unexpected mount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := helperInspectJSON(t, tc.user, tc.capAdd, tc.mounts)
			err := verifyContainerInspect(tc.req, []byte(raw))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected inspect to pass, got %v", err)
				}
				return
			}
			if err == nil || !errors.Is(err, ErrBypassDetected) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected ErrBypassDetected containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDockerArgsRefusesCapAddAndRootOutsideOwnership(t *testing.T) {
	ws, out := helperDirs(t)
	base := OCIRequest{
		Image:      helperImage,
		Workspace:  ws,
		ExportDir:  out,
		Entrypoint: "/bin/sh",
		Command:    []string{"-c", "true"},
		Profile:    workspaceHelperProfile("ownership"),
		Limits:     workspaceHelperLimits(),
	}
	ownership := base
	ownership.Role = "ownership"
	ownership.ContainerUser = "0:0"
	ownership.CapAdd = []string{"CHOWN", "DAC_READ_SEARCH"}
	if _, err := DockerCreateArgs(ownership); err != nil {
		t.Fatalf("exact ownership request refused: %v", err)
	}
	reversed := ownership
	reversed.CapAdd = []string{"DAC_READ_SEARCH", "CHOWN"}
	args, err := DockerCreateArgs(reversed)
	if err != nil {
		t.Fatalf("reversed CapAdd order refused: %v", err)
	}
	if slices.Index(args, "--cap-add=CHOWN") > slices.Index(args, "--cap-add=DAC_READ_SEARCH") {
		t.Fatalf("CapAdd not emitted in canonical order: %#v", args)
	}
	cleanup := base
	cleanup.Role = "cleanup"
	cleanup.Profile = workspaceHelperProfile("cleanup")
	cleanup.ContainerUser = "65532:65532"
	if _, err := DockerCreateArgs(cleanup); err != nil {
		t.Fatalf("exact cleanup request refused: %v", err)
	}

	mutate := func(fn func(*OCIRequest)) OCIRequest {
		req := ownership
		fn(&req)
		return req
	}
	refused := map[string]OCIRequest{
		"capadd without ownership role": mutate(func(r *OCIRequest) { r.Role = "agent" }),
		"capadd with sandbox user":      mutate(func(r *OCIRequest) { r.ContainerUser = "65532:65532" }),
		"root without caps":             mutate(func(r *OCIRequest) { r.CapAdd = nil }),
		"root with one cap":             mutate(func(r *OCIRequest) { r.CapAdd = []string{"CHOWN"} }),
		"root with extra cap":           mutate(func(r *OCIRequest) { r.CapAdd = []string{"CHOWN", "DAC_READ_SEARCH", "SYS_ADMIN"} }),
		"root with duplicate cap":       mutate(func(r *OCIRequest) { r.CapAdd = []string{"CHOWN", "CHOWN"} }),
		"ownership as sandbox user":     mutate(func(r *OCIRequest) { r.ContainerUser = "65532:65532"; r.CapAdd = nil }),
		"ownership read-only workspace": mutate(func(r *OCIRequest) { r.WorkspaceReadOnly = true }),
		"ownership without export dir":  mutate(func(r *OCIRequest) { r.ExportDir = "" }),
		"arbitrary user":                mutate(func(r *OCIRequest) { r.Role = "agent"; r.ContainerUser = "1000:1000"; r.CapAdd = nil }),
		"named user":                    mutate(func(r *OCIRequest) { r.Role = "agent"; r.ContainerUser = "root"; r.CapAdd = nil }),
		"cleanup as root":               mutate(func(r *OCIRequest) { r.Role = "cleanup" }),
		"cleanup without explicit user": mutate(func(r *OCIRequest) {
			r.Role = "cleanup"
			r.Profile = workspaceHelperProfile("cleanup")
			r.ContainerUser = ""
			r.CapAdd = nil
		}),
		"cleanup with caps": mutate(func(r *OCIRequest) {
			r.Role = "cleanup"
			r.Profile = workspaceHelperProfile("cleanup")
			r.ContainerUser = "65532:65532"
		}),
		"export with writable workspace": mutate(func(r *OCIRequest) {
			r.Role = "export"
			r.Profile = EnforcedOfflineProfile()
			r.ContainerUser = ""
			r.CapAdd = nil
		}),
	}
	for name, req := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := DockerCreateArgs(req); err == nil {
				t.Fatalf("DockerCreateArgs accepted %s: %+v", name, req)
			}
			if _, err := DockerArgs(req); err == nil {
				t.Fatalf("DockerArgs accepted %s: %+v", name, req)
			}
		})
	}
}

func TestDaemonModeEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		want   string
	}{
		{name: "rootless", script: "#!/bin/sh\nprintf '%s' '[\"name=seccomp,profile=builtin\",\"name=rootless\"]'\n", want: "rootless"},
		{name: "rootful", script: "#!/bin/sh\nprintf '%s' '[\"name=seccomp,profile=builtin\",\"name=cgroupns\"]'\n", want: "rootful"},
		{name: "no options", script: "#!/bin/sh\nprintf '%s' 'null'\n", want: "rootful"},
		{name: "daemon error", script: "#!/bin/sh\nexit 1\n", want: "unknown"},
		{name: "garbage output", script: "#!/bin/sh\nprintf '%s' 'not json'\n", want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "docker")
			if err := os.WriteFile(binary, []byte(tc.script), 0o755); err != nil {
				t.Fatal(err)
			}
			prov := NewDockerProvider(binary)
			if got := prov.DaemonModeEvidence(context.Background()); got != tc.want {
				t.Fatalf("DaemonModeEvidence = %q, want %q", got, tc.want)
			}
		})
	}
	if got := NewDockerProvider(filepath.Join(t.TempDir(), "missing")).DaemonModeEvidence(context.Background()); got != "unknown" {
		t.Fatalf("DaemonModeEvidence with missing binary = %q, want unknown", got)
	}
	var nilProv *DockerProvider
	if got := nilProv.DaemonModeEvidence(context.Background()); got != "unknown" {
		t.Fatalf("DaemonModeEvidence on nil provider = %q, want unknown", got)
	}
}

func TestBundleExportScriptSetsUmaskAndRemovesStaleBundle(t *testing.T) {
	umask := strings.Index(bundleExportScript, "umask 022")
	remove := strings.Index(bundleExportScript, "rm -f /out/candidate.bundle")
	create := strings.Index(bundleExportScript, "bundle create /out/candidate.bundle")
	if umask < 0 || remove < 0 || create < 0 || !(umask < remove && remove < create) {
		t.Fatalf("export script must umask, then rm -f the stale bundle, then create:\n%s", bundleExportScript)
	}
}

// TestMountValidationShallowAfterHandoffDeepBefore is the B1 regression
// test. After the ownership handoff the workspace is 0700 and the export
// dir 0711, both owned by UID 65532, so a non-root Box cannot list
// either mount; a host-side deep walk in DockerCreateArgs therefore
// failed deterministically on a real daemon (mock tests ran as root
// and missed it), and it also rejected symlinks/sockets the agent
// legitimately created inside its own workspace. Post-handoff roles
// (agent, probe, export, cleanup) and the export dir at ownership time
// must validate shallowly — the mountpoint itself only, never listing
// its contents. The planted symlink/socket below prove no listing
// happens even when the test runs as root (root could list a 0700
// foreign-owned tree, but a deep walk would still reject the symlink).
// Deep validation must survive where the Box owns the tree and it has
// security sense: the workspace before handoff (ownership role), the
// proxy dir, the plan file, and any role-less/unknown request.
func TestMountValidationShallowAfterHandoffDeepBefore(t *testing.T) {
	// Post-handoff tree: real F12 modes, agent-planted symlink and
	// socket names inside both mounts, plus an unreadable subdir.
	parent := t.TempDir()
	ws := filepath.Join(parent, "workspace")
	out := filepath.Join(parent, "out")
	proxyDir := filepath.Join(parent, "proxy")
	for _, dir := range []string{ws, out, proxyDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(parent, "outside-secret")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "agent-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "docker.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(out, "candidate.bundle")); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(ws, "unreadable")
	if err := os.MkdirAll(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })
	if err := os.Chmod(parent, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(out, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(proxyDir, 0o711); err != nil {
		t.Fatal(err)
	}

	base := OCIRequest{
		AttemptID: domain.ID("attempt_b1"),
		Image:     helperImage,
		Workspace: ws,
		Limits:    workspaceHelperLimits(),
	}

	// Post-handoff roles build args without listing either mount.
	agent := base
	agent.Role = "agent"
	agent.ProxyDir = proxyDir
	agent.Profile = EnforcedProxyProfile()
	probe := agent
	probe.Role = "probe"
	export := base
	export.Role = "export"
	export.ExportDir = out
	export.WorkspaceReadOnly = true
	export.Profile = EnforcedOfflineProfile()
	cleanup := base
	cleanup.Role = "cleanup"
	cleanup.ExportDir = out
	cleanup.Profile = workspaceHelperProfile("cleanup")
	cleanup.ContainerUser = sandboxContainerUser
	for name, req := range map[string]OCIRequest{
		"agent": agent, "probe": probe, "export": export, "cleanup": cleanup,
	} {
		if _, err := DockerCreateArgs(req); err != nil {
			t.Fatalf("%s DockerCreateArgs after handoff (0700/0711, agent symlink+socket inside) failed: %v", name, err)
		}
	}

	// Ownership: the export dir is validated shallowly (0711, empty by
	// construction, chown -P never follows), so a planted symlink in
	// /out alone must not block the handover. The workspace is still
	// Box-owned before handoff and stays deep (see below), so use a
	// clean workspace here.
	cleanWS := filepath.Join(parent, "clean-workspace")
	if err := os.MkdirAll(cleanWS, 0o700); err != nil {
		t.Fatal(err)
	}
	ownership := base
	ownership.Role = "ownership"
	ownership.Workspace = cleanWS
	ownership.ExportDir = out
	ownership.Profile = workspaceHelperProfile("ownership")
	ownership.ContainerUser = ownershipContainerUser
	ownership.CapAdd = append([]string(nil), ownershipCapAdd...)
	if _, err := DockerCreateArgs(ownership); err != nil {
		t.Fatalf("ownership DockerCreateArgs with symlink only in 0711 export dir failed: %v", err)
	}

	// Deep validation survives pre-handoff: ownership over the planted
	// workspace, and a role-less request over it, must both refuse.
	ownership.Workspace = ws
	if _, err := DockerCreateArgs(ownership); err == nil {
		t.Fatal("ownership over workspace containing symlink/docker.sock must be refused (deep pre-handoff walk)")
	}
	roleless := base
	roleless.Profile = EnforcedOfflineProfile()
	if _, err := DockerCreateArgs(roleless); err == nil {
		t.Fatal("role-less request over workspace containing symlink/docker.sock must be refused (deep default)")
	}

	// Shallow still refuses a mountpoint that is itself a symlink, for
	// both mounts, and a missing mountpoint.
	wsLink := filepath.Join(parent, "ws-link")
	if err := os.Symlink(ws, wsLink); err != nil {
		t.Fatal(err)
	}
	badAgent := agent
	badAgent.Workspace = wsLink
	if _, err := DockerCreateArgs(badAgent); err == nil {
		t.Fatal("agent workspace mountpoint symlink must be refused (shallow check)")
	}
	outLink := filepath.Join(parent, "out-link")
	if err := os.Symlink(out, outLink); err != nil {
		t.Fatal(err)
	}
	badCleanup := cleanup
	badCleanup.ExportDir = outLink
	if _, err := DockerCreateArgs(badCleanup); err == nil {
		t.Fatal("cleanup export mountpoint symlink must be refused (shallow check)")
	}
	badAgent.Workspace = filepath.Join(parent, "missing")
	if _, err := DockerCreateArgs(badAgent); err == nil {
		t.Fatal("missing agent workspace mountpoint must be refused (shallow check)")
	}

	// The proxy dir stays deep even for the agent role: an extra
	// symlink/socket next to proxy.sock is refused.
	if err := os.Symlink(outside, filepath.Join(proxyDir, "extra-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := DockerCreateArgs(agent); err == nil {
		t.Fatal("agent proxy dir containing an extra symlink must be refused (deep proxy walk)")
	}
	if err := os.Remove(filepath.Join(proxyDir, "extra-link")); err != nil {
		t.Fatal(err)
	}

	// The plan file stays strict: a symlinked plan file is refused.
	planLink := filepath.Join(parent, "plan-link.md")
	if err := os.Symlink(outside, planLink); err != nil {
		t.Fatal(err)
	}
	badPlan := agent
	badPlan.PlanFile = planLink
	if _, err := DockerCreateArgs(badPlan); err == nil {
		t.Fatal("symlinked plan file must be refused")
	}
}
