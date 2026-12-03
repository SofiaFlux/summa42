// Command s42-entrypoint is the audited entrypoint of the Summa42 sandbox image.
//
// It prepares the container's writable home, starts the loopback TCP-to-Unix
// bridge that reaches the Box-held egress proxy, wraps the harness invocation in
// a wall-time limit, and then execs the harness. It runs as the unprivileged
// sandbox user (UID 65532), so it never needs host credentials: the Box injects
// them on the far side of the proxy socket.
package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// ProxySocketPath is mounted read-only by the Box for the agentic Attempt.
	ProxySocketPath = "/run/s42-proxy/proxy.sock"
	// BridgeListenAddr is the loopback address the harness receives through
	// ANTHROPIC_BASE_URL=http://127.0.0.1/provider/anthropic (port 80).
	BridgeListenAddr = "127.0.0.1:80"
	// DefaultHome lives on the writable /tmp tmpfs.
	DefaultHome = "/tmp/home"
	// WallSecondsEnv carries the Box-supplied wall-time limit in seconds.
	WallSecondsEnv = "S42_WALL_SECONDS"
	// TimeoutExitCode mirrors GNU timeout's convention.
	TimeoutExitCode = 124
)

func main() {
	code, err := run(os.Args[1:], os.Environ())
	if err != nil {
		fmt.Fprintln(os.Stderr, "s42-entrypoint:", err)
	}
	os.Exit(code)
}

func run(argv, environ []string) (int, error) {
	if len(argv) == 0 {
		return 2, errors.New("usage: s42-entrypoint <command> [args...]")
	}

	env, err := prepareEnvironment(environ)
	if err != nil {
		return 1, err
	}

	if err := startBridge(*env); err != nil {
		return 1, err
	}

	wall, err := wallTimeout(*env)
	if err != nil {
		return 1, err
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = *env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return 126, fmt.Errorf("start %s: %w", argv[0], err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	if wall <= 0 {
		return exitCode(<-done), nil
	}
	select {
	case werr := <-done:
		return exitCode(werr), nil
	case <-time.After(wall):
		// Kill the whole process group so harness children (builds, tests) die too.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		fmt.Fprintf(os.Stderr, "s42-entrypoint: wall time %s exceeded; killed %s\n", wall, argv[0])
		return TimeoutExitCode, nil
	}
}

// prepareEnvironment sets the writable HOME/TMP locations the harness expects and
// creates them on the /tmp tmpfs. Caller-provided values win.
func prepareEnvironment(environ []string) (*[]string, error) {
	env := append([]string(nil), environ...)
	home := strings.TrimSpace(envValue(env, "HOME"))
	if home == "" {
		home = DefaultHome
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("create HOME %s: %w", home, err)
	}
	env = setEnv(env, "HOME", home)
	defaults := map[string]string{
		"TMPDIR":     "/tmp",
		"GOTMPDIR":   "/tmp/go-tmp",
		"GOCACHE":    "/tmp/go-cache",
		"GOMODCACHE": "/tmp/go-mod",
	}
	for key, value := range defaults {
		if strings.TrimSpace(envValue(env, key)) != "" {
			continue
		}
		if err := os.MkdirAll(value, 0o700); err != nil {
			return nil, fmt.Errorf("create %s %s: %w", key, value, err)
		}
		env = setEnv(env, key, value)
	}
	return &env, nil
}

// startBridge exposes the Box proxy socket to the harness on loopback TCP. When
// the sandbox has no proxy mount (e.g. an offline image audit), it warns and
// continues so non-network commands still run.
func startBridge(environ []string) error {
	if _, err := os.Stat(ProxySocketPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "s42-entrypoint: %s absent; proxy bridge not started\n", ProxySocketPath)
			return nil
		}
		return fmt.Errorf("stat proxy socket: %w", err)
	}
	listener, err := net.Listen("tcp", BridgeListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", BridgeListenAddr, err)
	}
	go serveBridge(listener, ProxySocketPath)
	return nil
}

// serveBridge accepts loopback TCP connections and forwards them to the Unix
// socket proxy. Each connection gets its own upstream dial so the Box's
// per-Attempt lease and metering stay authoritative.
func serveBridge(listener net.Listener, socketPath string) {
	for {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		go bridgeConn(client, socketPath)
	}
}

func bridgeConn(client net.Conn, socketPath string) {
	defer client.Close()
	upstream, err := net.Dial("unix", socketPath)
	if err != nil {
		return
	}
	defer upstream.Close()

	done := make(chan struct{}, 2)
	go copyHalf(upstream, client, done)
	go copyHalf(client, upstream, done)
	<-done
	// Closing both ends unblocks the other direction.
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

func copyHalf(dst, src net.Conn, done chan<- struct{}) {
	_, _ = io.Copy(dst, src)
	if closer, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
	}
	done <- struct{}{}
}

func wallTimeout(environ []string) (time.Duration, error) {
	raw := strings.TrimSpace(envValue(environ, WallSecondsEnv))
	if raw == "" {
		return 0, nil
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds < 0 {
		return 0, fmt.Errorf("invalid %s %q: want a non-negative integer", WallSecondsEnv, raw)
	}
	return time.Duration(seconds) * time.Second, nil
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
		return 1
	}
	return 1
}

func envValue(environ []string, key string) string {
	prefix := key + "="
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

func setEnv(environ []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			environ[i] = prefix + value
			return environ
		}
	}
	return append(environ, prefix+value)
}
