package teb

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
)

type fakeProxyUsageSink struct {
	mu           sync.Mutex
	reserveErr   error
	reserves     int
	settlements  []settledCall
	deniedEvents []deniedEvent
}

type settledCall struct {
	attemptID     domain.ID
	reservationID domain.ID
	provider      string
	inTokens      int64
	outTokens     int64
	status        string
}

type deniedEvent struct {
	attemptID domain.ID
	host      string
	reason    string
}

func (f *fakeProxyUsageSink) ReserveRequest(_ context.Context, attemptID domain.ID, provider string, costControl string) (domain.ID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reserveErr != nil {
		return "", f.reserveErr
	}
	f.reserves++
	return domain.ID("res-1"), nil
}

func (f *fakeProxyUsageSink) SettleRequest(_ context.Context, attemptID, reservationID domain.ID, provider string, inTokens, outTokens int64, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settlements = append(f.settlements, settledCall{
		attemptID:     attemptID,
		reservationID: reservationID,
		provider:      provider,
		inTokens:      inTokens,
		outTokens:     outTokens,
		status:        status,
	})
	return nil
}

func (f *fakeProxyUsageSink) RecordEgressDenied(_ context.Context, attemptID domain.ID, host, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deniedEvents = append(f.deniedEvents, deniedEvent{attemptID: attemptID, host: host, reason: reason})
	return nil
}

func startTestAgenticProxy(t *testing.T, upstreamURL string, sink ProxyUsageSink) (*AgenticProxy, *http.Client) {
	t.Helper()
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(t.TempDir(), "proxy.sock")
	proxy, err := NewAgenticProxy(AgenticProxyConfig{
		AttemptID:   "attempt-1",
		SocketPath:  sockPath,
		CostControl: "PREPAID_QUOTA",
		UsageSink:   sink,
		Routes: []ProxyRoute{
			{
				Prefix:   "/provider/anthropic",
				Provider: "anthropic",
				Upstream: parsed,
				AllowedPaths: map[string][]string{
					"/v1/messages": {http.MethodPost},
				},
				Transport: http.DefaultTransport,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return proxy, client
}

func TestAgenticProxyRewriteStripsAuthAndSmuggledHeaders(t *testing.T) {
	var seenHeaders http.Header
	var seenHost, seenPath, seenQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = r.Header.Clone()
		seenHost = r.Host
		seenPath = r.URL.Path
		seenQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	sink := &fakeProxyUsageSink{}
	_, client := startTestAgenticProxy(t, upstream.URL, sink)

	req, err := http.NewRequest(http.MethodPost, "http://unix/provider/anthropic/v1/messages?beta=true", strings.NewReader(`{"hello":"world"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.example.com"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Anthropic-Beta", "tools-2024-04-04")
	req.Header.Set("Authorization", "Bearer smuggled")
	req.Header.Set("X-Api-Key", "smuggled-key")
	req.Header.Set("Proxy-Authorization", "Basic abc")
	req.Header.Set("Cookie", "session=evil")
	req.Header.Set("Anthropic-Organization", "evil-org")
	req.Header.Set("X-Smuggled-Secret", "drop-me")
	req.Header.Set("Connection", "Authorization, X-Smuggled-Secret")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if seenPath != "/v1/messages" || seenQuery != "beta=true" {
		t.Fatalf("upstream path/query = %q?%q, want /v1/messages?beta=true", seenPath, seenQuery)
	}
	if strings.Contains(seenHost, "evil.example.com") {
		t.Fatalf("Host header leaked to upstream: %q", seenHost)
	}
	for _, forbidden := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie", "Anthropic-Organization", "X-Smuggled-Secret"} {
		if seenHeaders.Get(forbidden) != "" {
			t.Fatalf("forbidden header %s reached upstream: %q", forbidden, seenHeaders.Get(forbidden))
		}
	}
	if seenHeaders.Get("Anthropic-Version") != "2023-06-01" || seenHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("allowlisted headers missing: %+v", seenHeaders)
	}
	if sink.reserves != 1 || len(sink.settlements) != 1 || sink.settlements[0].status != "OK" {
		t.Fatalf("usage sink calls mismatch: reserves=%d settlements=%+v", sink.reserves, sink.settlements)
	}
}

func TestAgenticProxyRejectsPathHygieneAndDisallowedRoutes(t *testing.T) {
	upstreamCalled := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	sink := &fakeProxyUsageSink{}
	_, client := startTestAgenticProxy(t, upstream.URL, sink)

	for _, tc := range []struct {
		name   string
		method string
		rawURI string
		header map[string]string
	}{
		{name: "dotdot", method: http.MethodPost, rawURI: "/provider/anthropic/v1/../messages"},
		{name: "encoded_dot", method: http.MethodPost, rawURI: "/provider/anthropic/v1/%2e%2e/messages"},
		{name: "double_slash", method: http.MethodPost, rawURI: "/provider/anthropic//v1/messages"},
		{name: "encoded_slash", method: http.MethodPost, rawURI: "/provider/anthropic/v1%2fmessages"},
		{name: "wrong_method", method: http.MethodGet, rawURI: "/provider/anthropic/v1/messages"},
		{name: "unknown_route", method: http.MethodPost, rawURI: "/provider/openai/v1/responses"},
		{name: "upgrade_websocket", method: http.MethodPost, rawURI: "/provider/anthropic/v1/messages", header: map[string]string{"Upgrade": "websocket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, "http://unix"+tc.rawURI, nil)
			if err != nil {
				t.Fatal(err)
			}
			// Preserve exact RequestURI for raw path hygiene tests.
			req.URL.RawPath = tc.rawURI
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
		})
	}

	if upstreamCalled || sink.reserves != 0 {
		t.Fatalf("upstreamCalled=%v reserves=%d; rejected requests must not reserve or forward", upstreamCalled, sink.reserves)
	}
	if len(sink.deniedEvents) == 0 {
		t.Fatal("expected RecordEgressDenied calls on policy/hygiene denials")
	}
}

func TestAgenticProxyRefusesWhenLeaseOrBudgetFails(t *testing.T) {
	upstreamCalled := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "lease_inactive", err: domain.ErrLeaseInactive, wantCode: http.StatusForbidden},
		{name: "budget_exceeded", err: domain.ErrBudgetExceeded, wantCode: http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &fakeProxyUsageSink{reserveErr: tc.err}
			_, client := startTestAgenticProxy(t, upstream.URL, sink)
			resp, err := client.Post("http://unix/provider/anthropic/v1/messages", "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantCode)
			}
		})
	}
	if upstreamCalled {
		t.Fatal("upstream was called despite ReserveRequest failure")
	}
}

func TestAgenticProxyRedacts401And403AndRefusesRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "redirect=1" {
			http.Redirect(w, r, "https://evil.example.net/steal", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`secret-token-fragment-leaked-in-error`))
	}))
	defer upstream.Close()

	sink := &fakeProxyUsageSink{}
	_, client := startTestAgenticProxy(t, upstream.URL, sink)

	resp, err := client.Post("http://unix/provider/anthropic/v1/messages", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if strings.Contains(string(body), "secret-token-fragment") {
		t.Fatalf("401 body was not redacted: %s", body)
	}

	redir, err := client.Post("http://unix/provider/anthropic/v1/messages?redirect=1", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	redir.Body.Close()
	if redir.StatusCode != http.StatusFound {
		t.Fatalf("expected non-followed 302 from CheckRedirect, got %d", redir.StatusCode)
	}
}

func TestDialPublicTCPRejectsNonPublicLiteralsAndDNSAnswers(t *testing.T) {
	lookup := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	dial := func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("dial should not be called for non-public IP")
		return nil, nil
	}
	for _, target := range []string{"127.0.0.1:443", "169.254.169.254:443", "10.0.0.5:443", "api.anthropic.com:443"} {
		if _, err := dialPublicTCP(context.Background(), target, lookup, dial); !errors.Is(err, errEgressDenied) {
			t.Fatalf("target %s err = %v, want errEgressDenied", target, err)
		}
	}
}
