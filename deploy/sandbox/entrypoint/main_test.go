package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWallTimeout(t *testing.T) {
	cases := []struct {
		name    string
		environ []string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset means host-enforced", environ: nil, want: 0},
		{name: "seconds", environ: []string{WallSecondsEnv + "=7200"}, want: 2 * time.Hour},
		{name: "zero disables", environ: []string{WallSecondsEnv + "=0"}, want: 0},
		{name: "invalid", environ: []string{WallSecondsEnv + "=soon"}, wantErr: true},
		{name: "negative", environ: []string{WallSecondsEnv + "=-1"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := wallTimeout(tc.environ)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("wallTimeout(%v) = %s, want error", tc.environ, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("wallTimeout(%v): %v", tc.environ, err)
			}
			if got != tc.want {
				t.Fatalf("wallTimeout(%v) = %s, want %s", tc.environ, got, tc.want)
			}
		})
	}
}

func TestPrepareEnvironmentCreatesWritableHomeAndCaches(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	env, err := prepareEnvironment([]string{"HOME=" + home})
	if err != nil {
		t.Fatalf("prepareEnvironment: %v", err)
	}
	if got := envValue(*env, "HOME"); got != home {
		t.Fatalf("HOME = %q, want %q", got, home)
	}
	for _, key := range []string{"TMPDIR", "GOTMPDIR", "GOCACHE", "GOMODCACHE"} {
		value := envValue(*env, key)
		if value == "" {
			t.Fatalf("%s not set", key)
		}
		if _, statErr := os.Stat(value); statErr != nil {
			t.Fatalf("%s=%s not created: %v", key, value, statErr)
		}
	}
	if _, statErr := os.Stat(home); statErr != nil {
		t.Fatalf("HOME not created: %v", statErr)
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

func TestRunRequiresACommand(t *testing.T) {
	code, err := run(nil, nil)
	if err == nil {
		t.Fatal("expected usage error")
	}
	if code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
}
