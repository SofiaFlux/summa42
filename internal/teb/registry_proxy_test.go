package teb_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
)

type testUsageSink struct {
	mu         sync.Mutex
	reserves   int
	denied     int
	gateChecks int
	gateErr    error
}

func (s *testUsageSink) CheckAttemptGate(context.Context, domain.ID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gateChecks++
	return s.gateErr
}

func (s *testUsageSink) ReserveRequest(context.Context, domain.ID, string, string) (domain.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserves++
	return "res-reg-1", nil
}

func (s *testUsageSink) SettleRequest(context.Context, domain.ID, domain.ID, string, int64, int64, string) error {
	return nil
}

func (s *testUsageSink) RecordEgressDenied(context.Context, domain.ID, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denied++
	return nil
}

func startRegistryProxy(t *testing.T, reg *teb.RegistryConfig, sink teb.ProxyUsageSink) *http.Client {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "proxy.sock")
	anth, _ := url.Parse("https://api.anthropic.com")
	proxy, err := teb.NewAgenticProxy(teb.AgenticProxyConfig{
		AttemptID:   "attempt-reg",
		SocketPath:  sockPath,
		CostControl: "PREPAID_QUOTA",
		UsageSink:   sink,
		Routes: []teb.ProxyRoute{
			{
				Prefix:       "/provider/anthropic",
				Provider:     "anthropic",
				NoCredential: true,
				Upstream:     anth,
				AllowedPaths: map[string][]string{"/v1/messages": {http.MethodPost}},
				Transport:    http.DefaultTransport,
			},
		},
		Registry: reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func TestRegistryPathCannotReachArbitraryModuleHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("v1.0.0\n"))
	}))
	defer srv.Close()
	goUpstream, _ := url.Parse(srv.URL)

	sink := &testUsageSink{}
	client := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:  "public",
		Mode:       "prefixes",
		Prefixes:   []string{"github.com/foo"},
		GoUpstream: goUpstream,
		Transport:  http.DefaultTransport,
	}, sink)

	// Whole-segment prefix allows github.com/foo/bar.
	okResp, err := client.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("allowed prefix status = %d, want 200", okResp.StatusCode)
	}

	// Segment boundary blocks github.com/foobar and arbitrary hosts.
	for _, path := range []string{
		"/registry/go/github.com/foobar/@v/list",
		"/registry/go/evil.example.net/steal/@v/list",
	} {
		resp, err := client.Get("http://unix" + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s status = %d, want 403", path, resp.StatusCode)
		}
	}

	// Non-GET/HEAD methods are refused.
	postResp, err := client.Post("http://unix/registry/go/github.com/foo/bar/@v/list", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST registry status = %d, want 403", postResp.StatusCode)
	}

	// Private projects refuse live registry access completely.
	privClient := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:  "private",
		Mode:       "prefixes",
		Prefixes:   []string{"github.com/foo"},
		GoUpstream: goUpstream,
		Transport:  http.DefaultTransport,
	}, &testUsageSink{})
	privResp, err := privClient.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	privResp.Body.Close()
	if privResp.StatusCode != http.StatusForbidden {
		t.Fatalf("private registry status = %d, want 403", privResp.StatusCode)
	}
}

func TestRegistryLockfileDerivedFromBaseSHANotWorkspace(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/app\n\ngo 1.27\n\nrequire github.com/BurntSushi/toml v1.4.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "go.mod")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	// Tamper with working tree go.mod (simulating agent edits in /workspace): must NOT widen allowlist.
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/BurntSushi/toml v1.4.0\n\tgithub.com/attacker/exfil v1.0.0\n)\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	modules, err := teb.LoadLockfileAllowlist(context.Background(), func(ctx context.Context, relPath string) ([]byte, error) {
		f, err := repoworkspace.ReadFile(ctx, repo, baseSHA, relPath, repoworkspace.MaxContextBytes)
		if err != nil {
			return nil, err
		}
		return []byte(f.Content), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("v1.4.0\n"))
	}))
	defer srv.Close()
	goUpstream, _ := url.Parse(srv.URL)

	client := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:  "public",
		Mode:       "lockfile",
		Modules:    modules,
		GoUpstream: goUpstream,
		Transport:  http.DefaultTransport,
	}, &testUsageSink{})

	// Uppercase escaping (!burnt!sushi -> BurntSushi) from BaseSHA is allowed.
	okResp, err := client.Get("http://unix/registry/go/github.com/!burnt!sushi/toml/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("BaseSHA module status = %d, want 200", okResp.StatusCode)
	}

	// Workspace-added module is refused.
	badResp, err := client.Get("http://unix/registry/go/github.com/attacker/exfil/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("workspace-modified module status = %d, want 403", badResp.StatusCode)
	}
}

// F21 (C4.md:24): npm requests scoped metadata as /@scope%2fname. That
// must reach the npm upstream as /@scope/name for an allowlisted scope,
// not be refused as a hostile path (which raised a High rogue signal).
func TestScopedNpmPackageAllowed(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"name":"@scope/name"}`))
	}))
	defer srv.Close()
	npmUpstream, _ := url.Parse(srv.URL)

	sink := &testUsageSink{}
	client := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:   "public",
		Mode:        "prefixes",
		Prefixes:    []string{"@scope"},
		NpmUpstream: npmUpstream,
		Transport:   http.DefaultTransport,
	}, sink)

	resp, err := client.Get("http://unix/registry/npm/@scope%2fname")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scoped npm status = %d, want 200", resp.StatusCode)
	}
	if gotPath != "/@scope/name" {
		t.Fatalf("upstream path = %q, want /@scope/name", gotPath)
	}
	if sink.denied != 0 {
		t.Fatalf("denied signals = %d, want 0 for a legitimate scoped package", sink.denied)
	}

	// Encoded traversal and %2f outside the scoped-npm form stay refused.
	for _, path := range []string{
		"/registry/npm/@scope%2f..%2fetc",
		"/registry/npm/@scope%2fname%2f..%2fsecret",
		"/registry/go/github.com%2ffoo/bar/@v/list",
		"/registry/npm/plain%2fname",
	} {
		resp, err := client.Get("http://unix" + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s status = %d, want 403", path, resp.StatusCode)
		}
	}
}

// F21 (C4.md:25, decision F00(c)): registry requests carry their own
// per-Attempt request and byte caps and are not charged to the model
// envelope, so the usage sink must see no reservation for them.
func TestRegistryCapsSeparateFromModelEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer srv.Close()
	goUpstream, _ := url.Parse(srv.URL)

	sink := &testUsageSink{}
	client := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:   "public",
		Mode:        "prefixes",
		Prefixes:    []string{"github.com/foo"},
		GoUpstream:  goUpstream,
		Transport:   http.DefaultTransport,
		MaxRequests: 2,
		MaxBytes:    1024,
	}, sink)
	for i := 1; i <= 2; i++ {
		resp, err := client.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, resp.StatusCode)
		}
	}
	resp, err := client.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("request over cap status = %d, want 429", resp.StatusCode)
	}
	if sink.reserves != 0 {
		t.Fatalf("model-envelope reservations = %d, want 0 for registry requests", sink.reserves)
	}
	if sink.gateChecks == 0 {
		t.Fatal("lease/containment gate was never checked for registry requests")
	}
	if sink.denied != 0 {
		t.Fatalf("denied signals = %d, want 0 for a cap refusal", sink.denied)
	}

	// Byte cap: the body is truncated at the cap and the next request
	// is refused once the byte budget is spent.
	byteSink := &testUsageSink{}
	byteClient := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:   "public",
		Mode:        "prefixes",
		Prefixes:    []string{"github.com/foo"},
		GoUpstream:  goUpstream,
		Transport:   http.DefaultTransport,
		MaxRequests: 100,
		MaxBytes:    5,
	}, byteSink)
	resp, err = byteClient.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 5 {
		t.Fatalf("body bytes = %d (%q), want truncated at the 5-byte cap", len(body), body)
	}
	resp, err = byteClient.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("request after byte cap spent status = %d, want 429", resp.StatusCode)
	}
	if byteSink.reserves != 0 {
		t.Fatalf("model-envelope reservations = %d, want 0", byteSink.reserves)
	}
}

// F21: the byte cap is one shared per-Attempt budget, exact under
// concurrent downloads (the normal go mod / npm shape), not a
// per-request copy of the remainder.
func TestRegistryByteCapSharedUnderConcurrency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer srv.Close()
	goUpstream, _ := url.Parse(srv.URL)

	sink := &testUsageSink{}
	client := startRegistryProxy(t, &teb.RegistryConfig{
		DataClass:   "public",
		Mode:        "prefixes",
		Prefixes:    []string{"github.com/foo"},
		GoUpstream:  goUpstream,
		Transport:   http.DefaultTransport,
		MaxRequests: 100,
		MaxBytes:    10,
	}, sink)

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get("http://unix/registry/go/github.com/foo/bar/@v/list")
			if err != nil {
				t.Error(err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			mu.Lock()
			total += len(body)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total > 10 {
		t.Fatalf("concurrent registry transfer = %d bytes, want at most the 10-byte cap", total)
	}
	if total == 0 {
		t.Fatal("no registry bytes transferred at all")
	}
}
