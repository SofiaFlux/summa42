package main

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func entrypointScript(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("s42-entrypoint")
	if err != nil {
		t.Fatalf("resolve entrypoint: %v", err)
	}
	return path
}

func runEntrypoint(t *testing.T, env []string, argv ...string) (string, int) {
	t.Helper()
	command := exec.Command("sh", append([]string{entrypointScript(t)}, argv...)...)
	command.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	output, err := command.CombinedOutput()
	if err == nil {
		return string(output), 0
	}
	exit, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("run entrypoint: %v\n%s", err, output)
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return string(output), 128 + int(status.Signal())
	}
	return string(output), exit.ExitCode()
}

func TestEntrypointPreparesEnvironmentAndExecsCommand(t *testing.T) {
	dir := t.TempDir()
	paths := map[string]string{
		"HOME":       filepath.Join(dir, "home"),
		"TMPDIR":     filepath.Join(dir, "tmp"),
		"GOTMPDIR":   filepath.Join(dir, "go-tmp"),
		"GOCACHE":    filepath.Join(dir, "go-cache"),
		"GOMODCACHE": filepath.Join(dir, "go-mod"),
	}
	marker := filepath.Join(dir, "env.txt")
	env := make([]string, 0, len(paths))
	for key, value := range paths {
		env = append(env, key+"="+value)
	}

	output, code := runEntrypoint(t, env, "sh", "-c",
		`printf '%s\n' "$HOME" "$TMPDIR" "$GOTMPDIR" "$GOCACHE" "$GOMODCACHE" > "$1"`,
		"sh", marker)
	if code != 0 {
		t.Fatalf("entrypoint exit = %d, want 0\n%s", code, output)
	}

	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	got := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := []string{paths["HOME"], paths["TMPDIR"], paths["GOTMPDIR"], paths["GOCACHE"], paths["GOMODCACHE"]}
	if len(got) != len(want) {
		t.Fatalf("environment lines = %d, want %d: %q", len(got), len(want), raw)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("environment[%d] = %q, want %q", i, got[i], want[i])
		}
		if _, statErr := os.Stat(want[i]); statErr != nil {
			t.Fatalf("directory %q not created: %v", want[i], statErr)
		}
	}
}

func TestEntrypointReturnsTheHarnessExitCode(t *testing.T) {
	output, code := runEntrypoint(t, []string{"HOME=" + t.TempDir()}, "sh", "-c", "exit 7")
	if code != 7 {
		t.Fatalf("entrypoint exit = %d, want 7\n%s", code, output)
	}
}

func TestEntrypointKillsTheHarnessAfterTheWallTime(t *testing.T) {
	started := time.Now()
	output, code := runEntrypoint(t, []string{
		"HOME=" + t.TempDir(),
		"S42_WALL_SECONDS=1",
	}, "sh", "-c", "sleep 30")
	elapsed := time.Since(started)
	if code != 137 {
		t.Fatalf("entrypoint exit = %d, want 137 (128+SIGKILL)\n%s", code, output)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("wall-time entrypoint took %s, want under 10s", elapsed)
	}
}

func TestEntrypointRejectsAnInvalidWallTime(t *testing.T) {
	output, code := runEntrypoint(t, []string{
		"HOME=" + t.TempDir(),
		"S42_WALL_SECONDS=soon",
	}, "true")
	if code == 0 {
		t.Fatalf("entrypoint accepted an invalid wall time\n%s", output)
	}
	if !strings.Contains(output, "S42_WALL_SECONDS") {
		t.Fatalf("entrypoint error does not name S42_WALL_SECONDS: %q", output)
	}
}

func TestServeBridgeForwardsLoopbackTCPToUnixSocket(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "proxy.sock")
	upstream, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer upstream.Close()
	go func() {
		conn, acceptErr := upstream.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	defer listener.Close()
	go serveBridge(listener, socketPath)

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("echo = %q, want %q", string(buf), "ping")
	}
}
