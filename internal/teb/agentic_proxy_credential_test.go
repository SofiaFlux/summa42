package teb

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// F11 (C5.md:25, C4.md:21): a provider route without a TokenProvider strips
// the client's Authorization header and forwards the request with no
// credential. The constructor must refuse such a route instead of starting
// a proxy in silent no-credential mode.
func TestProviderRouteWithoutTokenProviderRefused(t *testing.T) {
	upstream, err := url.Parse("https://api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := NewAgenticProxy(AgenticProxyConfig{
		AttemptID:   "attempt-1",
		SocketPath:  filepath.Join(t.TempDir(), "proxy.sock"),
		CostControl: "PREPAID_QUOTA",
		UsageSink:   &fakeProxyUsageSink{},
		Routes: []ProxyRoute{
			{
				Prefix:   "/provider/anthropic",
				Provider: "anthropic",
				Upstream: upstream,
				// TokenProvider deliberately nil: the F11 defect.
				AllowedPaths: map[string][]string{
					"/v1/messages":              {http.MethodPost},
					"/v1/messages/count_tokens": {http.MethodPost},
				},
				Transport: http.DefaultTransport,
			},
		},
	})
	if err == nil {
		_ = proxy.Close()
		t.Fatal("NewAgenticProxy accepted a provider route without a TokenProvider; want refusal (no provider route without a credential)")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "credential") &&
		!strings.Contains(strings.ToLower(err.Error()), "token") {
		t.Fatalf("refusal error = %q, want it to name the missing credential/token provider", err)
	}
}

// The NoCredential marker is an explicit opt-out; setting it together with a
// TokenProvider is ambiguous and refused.
func TestProviderRouteWithTokenProviderAndNoCredentialRefused(t *testing.T) {
	upstream, _ := url.Parse("https://api.anthropic.com")
	proxy, err := NewAgenticProxy(AgenticProxyConfig{
		AttemptID:   "attempt-1",
		SocketPath:  filepath.Join(t.TempDir(), "proxy.sock"),
		CostControl: "PREPAID_QUOTA",
		UsageSink:   &fakeProxyUsageSink{},
		Routes: []ProxyRoute{{
			Prefix:        "/provider/anthropic",
			Provider:      "anthropic",
			Upstream:      upstream,
			TokenProvider: staticTestToken("t"),
			NoCredential:  true,
			AllowedPaths:  map[string][]string{"/v1/messages": {http.MethodPost}},
		}},
	})
	if err == nil {
		_ = proxy.Close()
		t.Fatal("NewAgenticProxy accepted a route with both TokenProvider and NoCredential")
	}
}

type staticTestToken string

func (s staticTestToken) Token(context.Context) (string, error) { return string(s), nil }
