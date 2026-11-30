package teb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
