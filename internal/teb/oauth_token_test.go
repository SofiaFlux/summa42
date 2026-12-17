package teb

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestFileOAuthTokenProviderRefusesInsecurePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oauth.json")
	if err := os.WriteFile(path, []byte(`{"access_token":"tok","refresh_token":"ref","expires_at":"2030-01-01T00:00:00Z"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileOAuthTokenProvider(OAuthProviderConfig{CredentialFile: path}); err == nil {
		t.Fatal("expected 0644 credential file to be refused")
	}
}

func TestFileOAuthTokenProviderRefreshesExpiredAndPersistsAtomically(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	refreshCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls++
		var body struct {
			GrantType    string `json:"grant_type"`
			RefreshToken string `json:"refresh_token"`
			ClientID     string `json:"client_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.GrantType != "refresh_token" || body.RefreshToken != "old-refresh" || body.ClientID != "client-1" {
			t.Fatalf("unexpected refresh body: %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "oauth.json")
	initial := OAuthCredentials{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ClientID:     "client-1",
		ExpiresAt:    now.Add(10 * time.Second), // inside default 60s skew -> triggers refresh
	}
	raw, _ := json.Marshal(initial)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewFileOAuthTokenProvider(OAuthProviderConfig{
		CredentialFile: path,
		RefreshURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := p.Token(context.Background())
	if err != nil || tok != "new-access" {
		t.Fatalf("Token() = %q, %v, want new-access", tok, err)
	}
	if refreshCalls != 1 {
		t.Fatalf("refreshCalls = %d, want 1", refreshCalls)
	}

	// Second call within lifetime uses cached refreshed token without refreshing again.
	tok2, err := p.Token(context.Background())
	if err != nil || tok2 != "new-access" || refreshCalls != 1 {
		t.Fatalf("second Token() = %q, %v (refreshCalls=%d)", tok2, err, refreshCalls)
	}

	// Verify rotated refresh token was persisted atomically with 0600 permissions.
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("persisted file mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
	persistedBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted OAuthCredentials
	if err := json.Unmarshal(persistedBytes, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.AccessToken != "new-access" || persisted.RefreshToken != "new-refresh" {
		t.Fatalf("persisted creds = %+v", persisted)
	}
}

func writeCreds(t *testing.T, path string, c OAuthCredentials) {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func expiredCreds(now time.Time) OAuthCredentials {
	return OAuthCredentials{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ClientID:     "client-1",
		ExpiresAt:    now.Add(-time.Minute),
	}
}

func TestConcurrentRefreshRotatesOnce(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond) // widen the race window
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "oauth.json")
	writeCreds(t, path, expiredCreds(now))

	providers := make([]*FileOAuthTokenProvider, 2)
	for i := range providers {
		p, err := NewFileOAuthTokenProvider(OAuthProviderConfig{
			CredentialFile: path,
			RefreshURL:     srv.URL,
			HTTPClient:     srv.Client(),
			Now:            func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		providers[i] = p
	}

	var wg sync.WaitGroup
	toks := make([]string, len(providers))
	errs := make([]error, len(providers))
	for i, p := range providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			toks[i], errs[i] = p.Token(context.Background())
		}()
	}
	wg.Wait()
	for i := range providers {
		if errs[i] != nil || toks[i] != "new-access" {
			t.Fatalf("provider %d Token() = %q, %v, want new-access", i, toks[i], errs[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh calls = %d, want exactly 1 rotation across providers", got)
	}
}

func TestRefreshPersistsBeforeSwap(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.json")
	writeCreds(t, path, expiredCreds(now))

	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			// Make the persist step fail: replace the credential file with a
			// directory so the atomic rename over it cannot succeed.
			if err := os.Rename(path, path+".bak"); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Error(err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":3600}`, n, n)
	}))
	defer srv.Close()

	p, err := NewFileOAuthTokenProvider(OAuthProviderConfig{
		CredentialFile: path,
		RefreshURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := p.Token(context.Background()); err == nil {
		t.Fatalf("Token() = %q, nil, want persist failure", tok)
	}
	// Restore the original credential file. The in-memory credentials must
	// not have been swapped: the next call refreshes again instead of
	// serving the unpersisted token from cache.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".bak", path); err != nil {
		t.Fatal(err)
	}
	tok, err := p.Token(context.Background())
	if err != nil || tok != "access-2" {
		t.Fatalf("second Token() = %q, %v, want access-2 from a fresh refresh", tok, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("refresh calls = %d, want 2 (unpersisted token must not be cached)", got)
	}
}

func TestRefreshWithoutExpiresInRefused(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh"}`))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "oauth.json")
	writeCreds(t, path, expiredCreds(now))

	p, err := NewFileOAuthTokenProvider(OAuthProviderConfig{
		CredentialFile: path,
		RefreshURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := p.Token(context.Background()); err == nil {
		t.Fatalf("Token() = %q, nil, want refusal of refresh without expires_in", tok)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted OAuthCredentials
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.RefreshToken != "old-refresh" {
		t.Fatalf("persisted refresh token = %q, want old-refresh unchanged", persisted.RefreshToken)
	}
}

func TestCredentialFileSymlinkRefused(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.json")
	writeCreds(t, path, OAuthCredentials{
		AccessToken:  "real-access",
		RefreshToken: "real-refresh",
		ExpiresAt:    now.Add(time.Hour),
	})
	target := filepath.Join(dir, "elsewhere.json")
	writeCreds(t, target, OAuthCredentials{
		AccessToken:  "planted-access",
		RefreshToken: "planted-refresh",
		ExpiresAt:    now.Add(time.Hour),
	})

	p, err := NewFileOAuthTokenProvider(OAuthProviderConfig{
		CredentialFile: path,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	// Swap the validated file for a symlink after construction: the read
	// path must refuse it instead of following it.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if tok, err := p.Token(context.Background()); err == nil {
		t.Fatalf("Token() = %q, nil, want symlinked credential file refused", tok)
	}
	// Construction on a symlink is refused too.
	if _, err := NewFileOAuthTokenProvider(OAuthProviderConfig{CredentialFile: path}); err == nil {
		t.Fatal("expected constructor to refuse symlinked credential file")
	}
}

func TestCredentialFileFIFORefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oauth.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := NewFileOAuthTokenProvider(OAuthProviderConfig{CredentialFile: path})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected FIFO credential file to be refused")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("constructor hung opening FIFO credential file")
	}
}
