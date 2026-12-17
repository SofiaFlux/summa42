package teb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

type fakeProxyUsageSink struct {
	mu           sync.Mutex
	reserveErr   error
	gateErr      error
	gateChecks   int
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

func (f *fakeProxyUsageSink) CheckAttemptGate(_ context.Context, _ domain.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gateChecks++
	return f.gateErr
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

// snapshot reads the recorded calls under the sink mutex. Tests must not
// read the fields directly: since F18 the proxy really flushes, so the
// client can finish reading a response before the handler goroutine settles,
// and an unlocked read races SettleRequest under -race.
func (f *fakeProxyUsageSink) snapshot() (int, []settledCall, []deniedEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reserves,
		append([]settledCall(nil), f.settlements...),
		append([]deniedEvent(nil), f.deniedEvents...)
}

// waitSettlements waits until at least n settlements are recorded, because
// settlement happens in the handler after the streamed response is flushed
// to the client (F18), not before the client sees the body end.
func (f *fakeProxyUsageSink) waitSettlements(t *testing.T, n int) []settledCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, settlements, _ := f.snapshot()
		if len(settlements) >= n {
			return settlements
		}
		if time.Now().After(deadline) {
			t.Fatalf("settlements = %+v, want at least %d recorded within 5s", settlements, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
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
				Prefix:       "/provider/anthropic",
				Provider:     "anthropic",
				NoCredential: true,
				Upstream:     parsed,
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

// Fan-out attempts share the Implementer's ProviderRoutes slice across
// goroutines; NewAgenticProxy must not mutate the caller's routes when it
// normalizes Prefix and defaults Transport (CI go-race, run 993).
func TestNewAgenticProxyConcurrentSharedRoutes(t *testing.T) {
	parsed, err := url.Parse("https://api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	routes := []ProxyRoute{
		{
			Prefix:       "provider/anthropic",
			Provider:     "anthropic",
			NoCredential: true,
			Upstream:     parsed,
			AllowedPaths: map[string][]string{
				"/v1/messages": {http.MethodPost},
			},
		},
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := NewAgenticProxy(AgenticProxyConfig{
				AttemptID:   "attempt-1",
				SocketPath:  filepath.Join(t.TempDir(), "proxy.sock"),
				CostControl: "PREPAID_QUOTA",
				UsageSink:   &fakeProxyUsageSink{},
				Routes:      routes,
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if routes[0].Prefix != "provider/anthropic" {
		t.Fatalf("caller route Prefix mutated to %q", routes[0].Prefix)
	}
	if routes[0].Transport != nil {
		t.Fatal("caller route Transport mutated")
	}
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
	settlements := sink.waitSettlements(t, 1)
	reserves, _, _ := sink.snapshot()
	if reserves != 1 || len(settlements) != 1 || settlements[0].status != "OK" {
		t.Fatalf("usage sink calls mismatch: reserves=%d settlements=%+v", reserves, settlements)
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

	reserves, _, deniedEvents := sink.snapshot()
	if upstreamCalled || reserves != 0 {
		t.Fatalf("upstreamCalled=%v reserves=%d; rejected requests must not reserve or forward", upstreamCalled, reserves)
	}
	if len(deniedEvents) == 0 {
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

type staticTokenProvider string

func (s staticTokenProvider) Token(context.Context) (string, error) { return string(s), nil }

func startOAuthTestProxy(t *testing.T, upstreamURL string, sink ProxyUsageSink, tp TokenProvider) *http.Client {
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
				Prefix:        "/provider/anthropic",
				Provider:      "anthropic",
				Upstream:      parsed,
				TokenProvider: tp,
				RequiredBetas: []string{"oauth-2025-04-20"},
				AllowedPaths: map[string][]string{
					"/v1/messages":              {http.MethodPost},
					"/v1/messages/count_tokens": {http.MethodPost},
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
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func TestAgenticProxyInjectsOAuthBearerAndMergesAnthropicBeta(t *testing.T) {
	var seenAuth, seenBeta, seenEncoding, seenPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenBeta = strings.Join(r.Header.Values("Anthropic-Beta"), ",")
		seenEncoding = r.Header.Get("Accept-Encoding")
		seenPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":11,"output_tokens":7}}`))
	}))
	defer upstream.Close()

	sink := &fakeProxyUsageSink{}
	client := startOAuthTestProxy(t, upstream.URL, sink, staticTokenProvider("real-oauth-token"))

	req, _ := http.NewRequest(http.MethodPost, "http://unix/provider/anthropic/v1/messages/count_tokens?beta=true", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer s42-placeholder")
	req.Header.Set("Anthropic-Beta", "tools-2024-04-04, oauth-2025-04-20")
	req.Header.Set("Accept-Encoding", "gzip, br")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	if seenPath != "/v1/messages/count_tokens" {
		t.Fatalf("path = %q", seenPath)
	}
	if seenAuth != "Bearer real-oauth-token" {
		t.Fatalf("Authorization = %q, want Bearer real-oauth-token", seenAuth)
	}
	if seenEncoding != "identity" {
		t.Fatalf("Accept-Encoding = %q, want identity", seenEncoding)
	}
	if !strings.Contains(seenBeta, "tools-2024-04-04") || strings.Count(seenBeta, "oauth-2025-04-20") != 1 {
		t.Fatalf("Anthropic-Beta = %q, want merged deduplicated betas", seenBeta)
	}
	settlements := sink.waitSettlements(t, 1)
	if len(settlements) != 1 || settlements[0].inTokens != 11 || settlements[0].outTokens != 7 || settlements[0].status != "OK" {
		t.Fatalf("settlements = %+v, want in=11 out=7 OK", settlements)
	}
}

func TestAgenticProxyMetersSSEAndHandlesIncompleteStreams(t *testing.T) {
	mode := "anthropic"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		switch mode {
		case "anthropic":
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":120}}}\n\n")
			flusher.Flush()
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":45}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case "openai":
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":33,\"output_tokens\":19}}}\n\n")
		case "incomplete":
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n")
		}
	}))
	defer upstream.Close()

	sink := &fakeProxyUsageSink{}
	client := startOAuthTestProxy(t, upstream.URL, sink, staticTokenProvider("tok"))

	for i, tc := range []struct {
		mode   string
		in     int64
		out    int64
		status string
	}{
		{mode: "anthropic", in: 120, out: 45, status: "OK"},
		{mode: "openai", in: 33, out: 19, status: "OK"},
		{mode: "incomplete", in: 10, out: 0, status: "UNKNOWN"},
	} {
		mode = tc.mode
		resp, err := client.Post("http://unix/provider/anthropic/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		settlements := sink.waitSettlements(t, i+1)
		got := settlements[len(settlements)-1]
		if got.status != tc.status || got.inTokens != tc.in || got.outTokens != tc.out {
			t.Fatalf("%s: settled %+v, want in=%d out=%d status=%s", tc.mode, got, tc.in, tc.out, tc.status)
		}
	}
}

// F18 (C4.md:19): FlushInterval: -1 only streams if the ResponseWriter the
// ReverseProxy writes to can flush. statusRecorder must expose Flush/Unwrap,
// or events (and even headers) stay buffered until ~4 KiB build up or the
// stream ends. The upstream sends one event, flushes, then holds the stream
// open; the client must read that event within 1 s, before release.
func TestSSEFirstEventArrivesWhileUpstreamHoldsStream(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer upstream.Close()
	defer releaseUpstream()

	sink := &fakeProxyUsageSink{}
	_, client := startTestAgenticProxy(t, upstream.URL, sink)

	type firstEvent struct {
		text string
		err  error
	}
	got := make(chan firstEvent, 1)
	go func() {
		resp, err := client.Post("http://unix/provider/anthropic/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
		if err != nil {
			got <- firstEvent{err: err}
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			got <- firstEvent{err: fmt.Errorf("status = %d, want 200", resp.StatusCode)}
			return
		}
		reader := bufio.NewReader(resp.Body)
		var sb strings.Builder
		for {
			line, err := reader.ReadString('\n')
			sb.WriteString(line)
			if err != nil {
				got <- firstEvent{text: sb.String(), err: err}
				return
			}
			if line == "\n" {
				break
			}
		}
		got <- firstEvent{text: sb.String()}
		// Drain the rest once the upstream is released, so the proxy can
		// settle and shut down cleanly.
		_, _ = io.Copy(io.Discard, reader)
	}()

	var first firstEvent
	var arrived bool
	select {
	case first = <-got:
		arrived = true
	case <-time.After(1 * time.Second):
	}
	// Release the upstream either way: on RED the client is still blocked
	// waiting for buffered headers, and cleanup must not hang.
	releaseUpstream()
	if !arrived {
		// Let the blocked request finish before failing.
		select {
		case <-got:
		case <-time.After(5 * time.Second):
		}
		t.Fatal("first SSE event did not arrive within 1s while upstream held the stream open: statusRecorder hides Flush/Unwrap, so FlushInterval -1 cannot stream")
	}
	if first.err != nil {
		t.Fatalf("reading first SSE event: %v (got %q)", first.err, first.text)
	}
	if !strings.Contains(first.text, "event: message_start") {
		t.Fatalf("first SSE event = %q, want message_start event", first.text)
	}
}

// ctxSensitiveSink mirrors the real Box sink: settlement runs a DB
// transaction (Store.WithTx -> BeginTx(ctx)), so a cancelled context makes
// SettleRequest fail and record nothing, leaving the reservation HELD and
// the usage row RESERVED. A fake that ignores ctx would mask F19.
type ctxSensitiveSink struct {
	mu          sync.Mutex
	settleErr   error
	settlements []settledCall
	denied      []deniedEvent
}

func (s *ctxSensitiveSink) ReserveRequest(context.Context, domain.ID, string, string) (domain.ID, error) {
	return domain.ID("res-1"), nil
}

func (s *ctxSensitiveSink) SettleRequest(ctx context.Context, attemptID, reservationID domain.ID, provider string, inTokens, outTokens int64, status string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settleErr != nil {
		return s.settleErr
	}
	s.settlements = append(s.settlements, settledCall{
		attemptID: attemptID, reservationID: reservationID, provider: provider,
		inTokens: inTokens, outTokens: outTokens, status: status,
	})
	return nil
}

func (s *ctxSensitiveSink) RecordEgressDenied(_ context.Context, attemptID domain.ID, host, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denied = append(s.denied, deniedEvent{attemptID: attemptID, host: host, reason: reason})
	return nil
}

func (s *ctxSensitiveSink) snapshot() ([]settledCall, []deniedEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]settledCall(nil), s.settlements...), append([]deniedEvent(nil), s.denied...)
}

// F19: the client closes mid-stream. Settlement must still run (on a
// context detached from the cancelled request) and record UNKNOWN, so the
// reservation does not stay HELD and metering cannot be dodged by an
// early close.
func TestEarlyDisconnectSettlesUnknown(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer releaseUpstream()

	sink := &ctxSensitiveSink{}
	_, client := startTestAgenticProxy(t, upstream.URL, sink)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		"http://unix/provider/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading first SSE event: %v", err)
		}
		if line == "\n" {
			break
		}
	}
	// Client disconnects mid-stream: cancel the request and close the body
	// while the upstream still holds the stream open.
	cancelReq()
	_ = resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		settlements, _ := sink.snapshot()
		if len(settlements) >= 1 {
			if settlements[0].status != "UNKNOWN" {
				t.Fatalf("settlement status = %q, want UNKNOWN after early disconnect (%+v)", settlements[0].status, settlements[0])
			}
			if settlements[0].reservationID != "res-1" {
				t.Fatalf("settled reservation = %q, want res-1", settlements[0].reservationID)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no settlement recorded within 5s of client disconnect: reservation stays HELD and usage row stays RESERVED (settlement ran on the cancelled request context and its error was discarded)")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// F19: a settlement error must not be discarded with `_ =`. It is logged
// and raised as a signal through the sink's denied-egress channel (the
// only signal path teb has), with a stable host/reason so the runtime
// dedup collapses repeats.
func TestSettlementFailureRaisesSignal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	defer upstream.Close()

	sink := &ctxSensitiveSink{settleErr: errors.New("settlement store unavailable")}
	_, client := startTestAgenticProxy(t, upstream.URL, sink)

	resp, err := client.Post("http://unix/provider/anthropic/v1/messages", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		_, denied := sink.snapshot()
		for _, ev := range denied {
			if ev.host == "proxy_settlement" && strings.Contains(ev.reason, "settlement failed") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no settlement-failure signal recorded within 5s, denied events = %+v (settlement error discarded)", denied)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
