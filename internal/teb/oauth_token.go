package teb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const defaultAnthropicRefreshURL = "https://console.anthropic.com/v1/oauth/token"

// TokenProvider returns a valid host-held bearer token for an upstream provider.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
}

// OAuthCredentials holds the dedicated Summa42 OAuth state persisted on the host.
type OAuthCredentials struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ClientID     string    `json:"client_id,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// OAuthProviderConfig configures host-side OAuth token loading and refresh.
type OAuthProviderConfig struct {
	CredentialFile string
	RefreshURL     string
	ClientID       string
	HTTPClient     *http.Client
	Now            func() time.Time
	RefreshSkew    time.Duration
}

// FileOAuthTokenProvider manages a private OAuth credential file outside sandboxes.
type FileOAuthTokenProvider struct {
	cfg   OAuthProviderConfig
	mu    sync.Mutex
	creds *OAuthCredentials
}

// NewFileOAuthTokenProvider validates cfg and checks private file permissions.
func NewFileOAuthTokenProvider(cfg OAuthProviderConfig) (*FileOAuthTokenProvider, error) {
	cfg.CredentialFile = strings.TrimSpace(cfg.CredentialFile)
	if cfg.CredentialFile == "" {
		return nil, errors.New("oauth credential file is required")
	}
	info, err := os.Lstat(cfg.CredentialFile)
	if err != nil {
		return nil, fmt.Errorf("stat oauth credential file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("oauth credential file must be a regular private file (0600)")
	}
	if strings.TrimSpace(cfg.RefreshURL) == "" {
		cfg.RefreshURL = defaultAnthropicRefreshURL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 60 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Transport: newPublicProxyTransport(),
			Timeout:   15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &FileOAuthTokenProvider{cfg: cfg}, nil
}

// Token returns a valid access token, refreshing and persisting rotated tokens when near expiry.
func (p *FileOAuthTokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.creds == nil {
		raw, err := os.ReadFile(p.cfg.CredentialFile)
		if err != nil {
			return "", err
		}
		var c OAuthCredentials
		if err := json.Unmarshal(raw, &c); err != nil {
			return "", fmt.Errorf("parse oauth credential file: %w", err)
		}
		p.creds = &c
	}
	now := p.cfg.Now().UTC()
	if p.creds.AccessToken != "" && p.creds.ExpiresAt.After(now.Add(p.cfg.RefreshSkew)) {
		return p.creds.AccessToken, nil
	}
	if strings.TrimSpace(p.creds.RefreshToken) == "" {
		return "", errors.New("oauth access token expired and refresh_token is empty")
	}
	return p.refreshLocked(ctx, now)
}

func (p *FileOAuthTokenProvider) refreshLocked(ctx context.Context, now time.Time) (string, error) {
	clientID := strings.TrimSpace(p.cfg.ClientID)
	if clientID == "" {
		clientID = strings.TrimSpace(p.creds.ClientID)
	}
	payload, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": p.creds.RefreshToken,
		"client_id":     clientID,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.RefreshURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth refresh request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oauth refresh failed with status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || strings.TrimSpace(out.AccessToken) == "" {
		return "", errors.New("invalid oauth refresh response")
	}
	p.creds.AccessToken = out.AccessToken
	if strings.TrimSpace(out.RefreshToken) != "" {
		p.creds.RefreshToken = out.RefreshToken
	}
	if out.ExpiresIn > 0 {
		p.creds.ExpiresAt = now.Add(time.Duration(out.ExpiresIn) * time.Second)
	}
	if err := writePrivateJSON(p.cfg.CredentialFile, p.creds); err != nil {
		return "", err
	}
	return p.creds.AccessToken, nil
}

func writePrivateJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".s42-oauth-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}
