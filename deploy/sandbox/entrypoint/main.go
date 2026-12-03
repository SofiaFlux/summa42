// Command s42-bridge exposes the Box proxy Unix socket on loopback TCP for the
// sandbox entrypoint.
//
// The entrypoint script starts this bridge before it execs the harness. The
// bridge never handles credentials: it forwards each connection to the Box's
// per-Attempt Unix-socket proxy, which keeps the lease, allowlist and metering
// authoritative.
package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
)

const (
	// ProxySocketPath is mounted read-only by the Box for the agentic Attempt.
	ProxySocketPath = "/run/s42-proxy/proxy.sock"
	// BridgeListenAddr is the loopback address the harness receives through
	// ANTHROPIC_BASE_URL=http://127.0.0.1/provider/anthropic (port 80).
	BridgeListenAddr = "127.0.0.1:80"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "s42-bridge:", err)
		os.Exit(1)
	}
}

func run(argv []string, stderr io.Writer) error {
	readyFile := ""
	for i := 0; i < len(argv); i++ {
		switch argv[i] {
		case "--ready-file":
			i++
			if i >= len(argv) {
				return errors.New("--ready-file needs a path")
			}
			readyFile = argv[i]
		default:
			return fmt.Errorf("unknown argument %q", argv[i])
		}
	}

	info, err := os.Stat(ProxySocketPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "s42-bridge: %s absent; proxy bridge not started\n", ProxySocketPath)
			return nil
		}
		return fmt.Errorf("stat proxy socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s is not a socket", ProxySocketPath)
	}

	listener, err := net.Listen("tcp", BridgeListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", BridgeListenAddr, err)
	}
	defer listener.Close()

	if readyFile != "" {
		if err := os.WriteFile(readyFile, []byte("ready\n"), 0o600); err != nil {
			return fmt.Errorf("write ready file: %w", err)
		}
	}

	serveBridge(listener, ProxySocketPath)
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
