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
	"syscall"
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
	f, err := openPrivateFile(cfg.CredentialFile, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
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

// openPrivateFile opens path without following symlinks and verifies on the
// open descriptor that it is a regular file with private permissions owned
// by this process's user. Checking the descriptor (not the path) closes the
// swap-after-Lstat window.
func openPrivateFile(path string, flag int) (*os.File, error) {
	// O_NONBLOCK: a FIFO at the path must reach the fstat check and be
	// refused, not block the open forever. No effect on regular files.
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open oauth credential file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat oauth credential file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		_ = f.Close()
		return nil, errors.New("oauth credential file must be a regular private file (0600)")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		_ = f.Close()
		return nil, errors.New("oauth credential file must be owned by the current user")
	}
	return f, nil
}

func (p *FileOAuthTokenProvider) validLocked(now time.Time) bool {
	return p.creds != nil && p.creds.AccessToken != "" &&
		p.creds.ExpiresAt.After(now.Add(p.cfg.RefreshSkew))
}

// Token returns a valid access token, refreshing and persisting rotated tokens when near expiry.
func (p *FileOAuthTokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.cfg.Now().UTC()
	if p.validLocked(now) {
		return p.creds.AccessToken, nil
	}
	// Serialize with every other process sharing this credential file. The
	// lock lives on a sibling lock file, not the credential file itself:
	// persisting renames a temp file over the credential path, so a lock on
	// the old inode would not exclude a process that opens the new one.
	unlock, err := p.lockCredentialFile(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Re-read under the lock: another process may have rotated the tokens
	// while this one waited, and refreshing again with the old refresh
	// token would send an already-rotated credential.
	creds, err := p.readCredentialFile()
	if err != nil {
		return "", err
	}
	p.creds = creds
	now = p.cfg.Now().UTC()
	if p.validLocked(now) {
		return p.creds.AccessToken, nil
	}
	if strings.TrimSpace(p.creds.RefreshToken) == "" {
		return "", errors.New("oauth access token expired and refresh_token is empty")
	}
	return p.refreshLocked(ctx, now)
}

func (p *FileOAuthTokenProvider) lockCredentialFile(ctx context.Context) (func(), error) {
	f, err := openPrivateFile(p.cfg.CredentialFile+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if err != syscall.EWOULDBLOCK {
			_ = f.Close()
			return nil, fmt.Errorf("lock oauth credential file: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (p *FileOAuthTokenProvider) readCredentialFile() (*OAuthCredentials, error) {
	f, err := openPrivateFile(p.cfg.CredentialFile, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 256<<10))
	if err != nil {
		return nil, err
	}
	var c OAuthCredentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("parse oauth credential file: %w", err)
	}
	return &c, nil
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
	if out.ExpiresIn <= 0 || out.ExpiresIn > 7*24*3600 {
		// Without expires_in the old, already-expired ExpiresAt would make
		// every later request refresh (and rotate) again.
		return "", errors.New("oauth refresh response has missing or implausible expires_in")
	}
	next := *p.creds
	next.AccessToken = out.AccessToken
	if strings.TrimSpace(out.RefreshToken) != "" {
		next.RefreshToken = out.RefreshToken
	}
	next.ExpiresAt = now.Add(time.Duration(out.ExpiresIn) * time.Second)
	// Persist before swapping the in-memory credentials: if the write
	// fails, this process must not keep serving a token whose rotated
	// refresh token exists nowhere on disk.
	if err := writePrivateJSON(p.cfg.CredentialFile, &next); err != nil {
		return "", err
	}
	p.creds = &next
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
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
