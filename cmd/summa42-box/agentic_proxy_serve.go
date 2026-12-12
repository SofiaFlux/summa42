package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func init() {
	subcommands["agentic-proxy-serve"] = runAgenticProxyServe
}

// benchmarkUsageSink meters a bare-harness baseline run. Unlike the Box sink it
// is not bound to a database lease: the baseline is deliberately outside the
// Summa42 pipeline, but it still runs through the same credential-injecting
// proxy and reports the same request/token totals.
type benchmarkUsageSink struct {
	mu           sync.Mutex
	next         int64
	maxRequests  int
	reserved     int
	requests     int
	inputTokens  int64
	outputTokens int64
	refused      map[string]int
}

func newBenchmarkUsageSink(maxRequests int) *benchmarkUsageSink {
	return &benchmarkUsageSink{maxRequests: maxRequests, refused: map[string]int{}}
}

func (s *benchmarkUsageSink) ReserveRequest(_ context.Context, attemptID domain.ID, provider, costControl string) (domain.ID, error) {
	if attemptID == "" || provider == "" {
		return "", errors.New("attempt id and provider are required")
	}
	if costControl != string(resources.CostPrepaidQuota) {
		return "", resources.ErrHardCapUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.maxRequests > 0 && s.reserved >= s.maxRequests {
		s.refused["request_cap"]++
		return "", domain.ErrBudgetExceeded
	}
	s.next++
	s.reserved++
	return domain.ID(fmt.Sprintf("benchmark_usage_%d", s.next)), nil
}

func (s *benchmarkUsageSink) SettleRequest(_ context.Context, _ domain.ID, _ domain.ID, _ string, inTokens, outTokens int64, status string) error {
	switch status {
	case "OK", "UPSTREAM_ERROR", "UNKNOWN":
	default:
		return errors.New("invalid settlement status")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	s.inputTokens += inTokens
	s.outputTokens += outTokens
	return nil
}

func (s *benchmarkUsageSink) RecordEgressDenied(_ context.Context, _ domain.ID, host, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[strings.ToLower(strings.TrimSpace(host))+":"+strings.TrimSpace(reason)]++
	return nil
}

func (s *benchmarkUsageSink) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	refused := make(map[string]int, len(s.refused))
	for key, count := range s.refused {
		refused[key] = count
	}
	return map[string]any{
		"reserved_requests": s.reserved,
		"requests":          s.requests,
		"input_tokens":      s.inputTokens,
		"output_tokens":     s.outputTokens,
		"refused":           refused,
	}
}

func runAgenticProxyServe(ctx context.Context, args []string) error {
	return executeAgenticProxyServe(ctx, args, os.Stdout)
}

func executeAgenticProxyServe(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("agentic-proxy-serve", flag.ContinueOnError)
	socketPath := flags.String("socket", "", "Unix socket path the sandbox proxy listens on (required)")
	provider := flags.String("provider", "anthropic", "provider route name")
	upstreamRaw := flags.String("upstream", "https://api.anthropic.com", "provider base URL")
	oauthCredFile := flags.String("oauth-cred-file", "", "private OAuth credential JSON file for host-side injection and refresh (required)")
	oauthRefreshURL := flags.String("oauth-refresh-url", "", "optional OAuth refresh endpoint override")
	attemptID := flags.String("attempt-id", "", "label recorded in usage totals")
	usageOut := flags.String("usage-out", "", "write request/token totals to this JSON file on exit")
	maxRequests := flags.Int("max-requests", 0, "refuse requests beyond this many (0 = unlimited)")
	maxSeconds := flags.Int("max-seconds", 0, "stop serving after this many seconds (0 = until signal)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	sock := strings.TrimSpace(*socketPath)
	if sock == "" {
		return errors.New("agentic-proxy-serve requires --socket")
	}
	upstream, err := url.Parse(strings.TrimSpace(*upstreamRaw))
	if err != nil || upstream.Scheme != "https" || upstream.Host == "" {
		return fmt.Errorf("invalid --upstream %q", *upstreamRaw)
	}
	if *maxRequests < 0 || *maxSeconds < 0 {
		return errors.New("--max-requests and --max-seconds must be non-negative")
	}

	// F11 (C4.md:21): the benchmark proxy forwards real model traffic, so
	// it injects the Box-held OAuth credential or refuses to start.
	if strings.TrimSpace(*oauthCredFile) == "" {
		return errors.New("agentic-proxy-serve requires --oauth-cred-file (no provider route without a credential)")
	}
	oauthClient := (*http.Client)(nil)
	if strings.TrimSpace(*oauthRefreshURL) != "" {
		oauthClient = http.DefaultClient
	}
	tokenProvider, err := teb.NewFileOAuthTokenProvider(teb.OAuthProviderConfig{
		CredentialFile: *oauthCredFile,
		RefreshURL:     *oauthRefreshURL,
		HTTPClient:     oauthClient,
	})
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(sock), 0o711); err != nil {
		return fmt.Errorf("create proxy socket directory: %w", err)
	}
	sink := newBenchmarkUsageSink(*maxRequests)
	proxy, err := teb.NewAgenticProxy(teb.AgenticProxyConfig{
		AttemptID:   domain.ID(firstNonEmpty(strings.TrimSpace(*attemptID), "benchmark_bare")),
		SocketPath:  sock,
		CostControl: string(resources.CostPrepaidQuota),
		UsageSink:   sink,
		Routes: []teb.ProxyRoute{{
			Prefix:        "/provider/" + strings.TrimSpace(*provider),
			Provider:      strings.TrimSpace(*provider),
			Upstream:      upstream,
			TokenProvider: tokenProvider,
			RequiredBetas: []string{"oauth-2025-04-20"},
			// Same model paths as the production implement route, so
			// parity numbers measure the same proxy surface.
			AllowedPaths: map[string][]string{
				"/v1/messages":              {http.MethodPost},
				"/v1/messages/count_tokens": {http.MethodPost},
			},
		}},
	})
	if err != nil {
		return err
	}
	if err := proxy.Start(ctx); err != nil {
		return err
	}
	defer proxy.Close()
	_ = os.Chmod(sock, 0o666)

	ready := map[string]any{"socket": sock, "ready": true}
	if err := json.NewEncoder(out).Encode(ready); err != nil {
		return err
	}

	serveCtx := ctx
	if *maxSeconds > 0 {
		var cancel context.CancelFunc
		serveCtx, cancel = context.WithTimeout(ctx, time.Duration(*maxSeconds)*time.Second)
		defer cancel()
	}
	<-serveCtx.Done()

	if strings.TrimSpace(*usageOut) != "" {
		raw, err := json.Marshal(sink.snapshot())
		if err != nil {
			return err
		}
		if err := os.WriteFile(*usageOut, raw, 0o600); err != nil {
			return fmt.Errorf("write usage totals: %w", err)
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
