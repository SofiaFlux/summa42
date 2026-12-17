package teb

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

type fakeFetchEvidenceSink struct {
	mu      sync.Mutex
	records []FetchEvidence
}

func (f *fakeFetchEvidenceSink) RecordFetchEvidence(_ context.Context, _ domain.ID, ev FetchEvidence) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, ev)
	return nil
}

func startFetchTestProxy(t *testing.T, dataClass string, allowlist []string, sink *fakeProxyUsageSink, evSink FetchEvidenceRecorder, now func() time.Time, maxReqs, ratePerMin int, transport http.RoundTripper) *http.Client {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "proxy.sock")
	parsed, _ := url.Parse("https://api.anthropic.com")
	proxy, err := NewAgenticProxy(AgenticProxyConfig{
		AttemptID:   "attempt-fetch",
		SocketPath:  sockPath,
		CostControl: "PREPAID_QUOTA",
		UsageSink:   sink,
		Routes: []ProxyRoute{
			{
				Prefix:       "/provider/anthropic",
				Provider:     "anthropic",
				NoCredential: true,
				Upstream:     parsed,
				AllowedPaths: map[string][]string{"/v1/messages": {http.MethodPost}},
				Transport:    http.DefaultTransport,
			},
		},
		Fetch: &MediatedFetchConfig{
			DataClass:        dataClass,
			Allowlist:        allowlist,
			MaxRequests:      maxReqs,
			MaxPerMinute:     ratePerMin,
			Now:              now,
			EvidenceRecorder: evSink,
			Transport:        transport,
		},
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

func TestFetchRefusedForPrivateDataClass(t *testing.T) {
	upstreamCalled := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	sink := &fakeProxyUsageSink{}
	evSink := &fakeFetchEvidenceSink{}
	client := startFetchTestProxy(t, "private", []string{"docs.example.com"}, sink, evSink, nil, 50, 10, srv.Client().Transport)

	resp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape("https://docs.example.com/doc"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if upstreamCalled || sink.reserves != 0 || len(sink.deniedEvents) == 0 {
		t.Fatalf("private data class must fail closed with rogue signal: upstream=%v reserves=%d denied=%+v", upstreamCalled, sink.reserves, sink.deniedEvents)
	}
}

func TestFetchOutsideAllowlistRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://evil.example.com/", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// Point allowed.example.test to the local TLS server in test transport.
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "https://"))
	}

	sink := &fakeProxyUsageSink{}
	client := startFetchTestProxy(t, "public", []string{"docs.example.com"}, sink, &fakeFetchEvidenceSink{}, nil, 50, 10, tr)

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "other_domain", raw: "https://evil.example.com/a"},
		{name: "ip_literal", raw: "https://93.184.215.14/a"},
		{name: "userinfo_trick", raw: "https://docs.example.com@evil.example.com/a"},
		{name: "trailing_dot", raw: "https://docs.example.com./a"},
		{name: "non_ascii_idn", raw: "https://döcs.example.com/a"},
		{name: "http_not_https", raw: "http://docs.example.com/a"},
		{name: "non_443_port", raw: "https://docs.example.com:8443/a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: status = %d, want 403", tc.name, resp.StatusCode)
			}
		})
	}

	// Redirect from allowlisted host is refused rather than followed.
	resp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape("https://docs.example.com/redirect"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("redirect status = %d, want 403 or 502", resp.StatusCode)
	}
}

func TestMediatedFetchEnforcesMethodLengthAndRate(t *testing.T) {
	mode := "ok"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "gzip_bomb":
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(bytes.Repeat([]byte("A"), (1<<20)+1024))
			_ = gz.Close()
		default:
			_, _ = w.Write([]byte("trusted-doc-body"))
		}
	}))
	defer srv.Close()

	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "https://"))
	}

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	sink := &fakeProxyUsageSink{}
	evSink := &fakeFetchEvidenceSink{}
	client := startFetchTestProxy(t, "public", []string{"docs.example.com"}, sink, evSink, func() time.Time { return now }, 5, 2, tr)

	// Method must be GET.
	postResp, err := client.Post("http://unix/s42/fetch?url="+url.QueryEscape("https://docs.example.com/a"), "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST status = %d, want 403", postResp.StatusCode)
	}

	// URL > 2048 bytes refused.
	longURL := "https://docs.example.com/" + strings.Repeat("a", 2050)
	longResp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape(longURL))
	if err != nil {
		t.Fatal(err)
	}
	longResp.Body.Close()
	if longResp.StatusCode != http.StatusForbidden {
		t.Fatalf("long URL status = %d, want 403", longResp.StatusCode)
	}

	// Successful GET adds X-Summa42-Untrusted: true and records agent.fetch.v1 evidence.
	for i := 0; i < 2; i++ {
		r, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape("https://docs.example.com/ok"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || r.Header.Get("X-Summa42-Untrusted") != "true" || string(body) != "trusted-doc-body" {
			t.Fatalf("call %d: status=%d untrusted=%q body=%q", i, r.StatusCode, r.Header.Get("X-Summa42-Untrusted"), body)
		}
	}
	if len(evSink.records) != 2 {
		t.Fatalf("recorded fetch evidence = %d, want 2", len(evSink.records))
	}

	// Third call within 1 minute hits rate cap (2/min).
	rateResp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape("https://docs.example.com/ok"))
	if err != nil {
		t.Fatal(err)
	}
	rateResp.Body.Close()
	if rateResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate-capped status = %d, want 429", rateResp.StatusCode)
	}

	// Advance 61s and check gzip bomb (>1 MiB decoded) is rejected.
	now = now.Add(61 * time.Second)
	mode = "gzip_bomb"
	bombResp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape("https://docs.example.com/bomb"))
	if err != nil {
		t.Fatal(err)
	}
	bombResp.Body.Close()
	if bombResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("gzip bomb status = %d, want 502", bombResp.StatusCode)
	}
}

// F20 (C4.md:22): fetch evidence is required. A nil recorder refuses
// construction, and a recording error refuses the response (the fetched
// body must not reach the agent). F21: no model-envelope reservation is
// made for fetch; the lease/containment gate is checked instead.
type failingFetchEvidenceSink struct{ err error }

func (f *failingFetchEvidenceSink) RecordFetchEvidence(_ context.Context, _ domain.ID, _ FetchEvidence) error {
	return f.err
}

func TestFetchRefusedWhenEvidenceCannotBeRecorded(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fetched-body-must-not-leak"))
	}))
	defer srv.Close()

	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "https://"))
	}

	// Nil recorder: the fetcher (and therefore the proxy) refuses to build.
	if _, err := newMediatedFetcher("attempt-fetch", "PREPAID_QUOTA", &fakeProxyUsageSink{}, MediatedFetchConfig{
		DataClass: "public",
		Allowlist: []string{"docs.example.com"},
		Transport: tr,
	}); err == nil {
		t.Fatal("newMediatedFetcher with nil EvidenceRecorder must refuse")
	}

	// Failing recorder: response refused, body not returned.
	sink := &fakeProxyUsageSink{}
	client := startFetchTestProxy(t, "public", []string{"docs.example.com"}, sink,
		&failingFetchEvidenceSink{err: io.ErrClosedPipe}, nil, 50, 10, tr)
	resp, err := client.Get("http://unix/s42/fetch?url=" + url.QueryEscape("https://docs.example.com/ok"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK || strings.Contains(string(body), "fetched-body-must-not-leak") {
		t.Fatalf("recording failure must refuse the response: status=%d body=%q", resp.StatusCode, body)
	}
	if sink.reserves != 0 || len(sink.settlements) != 0 {
		t.Fatalf("fetch charged the model envelope: reserves=%d settlements=%+v", sink.reserves, sink.settlements)
	}
	if sink.gateChecks == 0 {
		t.Fatal("lease/containment gate was never checked for fetch")
	}
}
