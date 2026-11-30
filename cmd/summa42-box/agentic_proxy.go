package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func init() {
	subcommands["agentic-proxy-check"] = runAgenticProxyCheck
}

func runAgenticProxyCheck(ctx context.Context, args []string) error {
	return executeAgenticProxyCheck(ctx, args, os.Stdout)
}

func executeAgenticProxyCheck(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("agentic-proxy-check", flag.ContinueOnError)
	attemptID := flags.String("attempt-id", "", "active Attempt ID bound to the proxy")
	upstreamRaw := flags.String("upstream", "", "optional provider base URL to exercise end-to-end forwarding")
	provider := flags.String("provider", "anthropic", "provider route name")
	oauthCredFile := flags.String("oauth-cred-file", "", "optional private OAuth credential JSON file for host-side injection and refresh")
	oauthRefreshURL := flags.String("oauth-refresh-url", "", "optional OAuth refresh endpoint override")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*attemptID) == "" {
		return errors.New("--attempt-id is required")
	}

	box, err := openOwnerBox(ctx)
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()

	upstreamURL := "https://api.anthropic.com"
	var routeTransport http.RoundTripper
	if strings.TrimSpace(*upstreamRaw) != "" {
		upstreamURL = strings.TrimSpace(*upstreamRaw)
		routeTransport = http.DefaultTransport
	}
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		return fmt.Errorf("parse --upstream: %w", err)
	}

	sockDir, err := os.MkdirTemp("", "s42-proxy-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "proxy.sock")

	var tokenProvider teb.TokenProvider
	var requiredBetas []string
	if strings.TrimSpace(*oauthCredFile) != "" {
		oauthClient := (*http.Client)(nil)
		if strings.TrimSpace(*oauthRefreshURL) != "" {
			oauthClient = http.DefaultClient
		}
		tp, err := teb.NewFileOAuthTokenProvider(teb.OAuthProviderConfig{
			CredentialFile: *oauthCredFile,
			RefreshURL:     *oauthRefreshURL,
			HTTPClient:     oauthClient,
		})
		if err != nil {
			return err
		}
		tokenProvider = tp
		requiredBetas = []string{"oauth-2025-04-20"}
	}

	proxy, err := teb.NewAgenticProxy(teb.AgenticProxyConfig{
		AttemptID:   domain.ID(strings.TrimSpace(*attemptID)),
		SocketPath:  sockPath,
		CostControl: string(resources.CostPrepaidQuota),
		UsageSink:   box.ProxyUsageSink(),
		Routes: []teb.ProxyRoute{
			{
				Prefix:        "/provider/" + strings.TrimSpace(*provider),
				Provider:      strings.TrimSpace(*provider),
				Upstream:      parsed,
				TokenProvider: tokenProvider,
				RequiredBetas: requiredBetas,
				AllowedPaths: map[string][]string{
					"/v1/messages":              {http.MethodPost},
					"/v1/messages/count_tokens": {http.MethodPost},
				},
				Transport: routeTransport,
			},
		},
	})
	if err != nil {
		return err
	}
	if err := proxy.Start(ctx); err != nil {
		return err
	}
	defer proxy.Close()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dCtx, "unix", sockPath)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	hygieneResp, err := client.Get("http://unix/provider/" + strings.TrimSpace(*provider) + "/v1/../secrets")
	if err != nil {
		return err
	}
	_ = hygieneResp.Body.Close()

	forwardStatus := 0
	if strings.TrimSpace(*upstreamRaw) != "" {
		fwdResp, err := client.Post("http://unix/provider/"+strings.TrimSpace(*provider)+"/v1/messages", "application/json", strings.NewReader(`{}`))
		if err != nil {
			return err
		}
		_ = fwdResp.Body.Close()
		forwardStatus = fwdResp.StatusCode
	}

	return json.NewEncoder(out).Encode(map[string]any{
		"attempt_id":     strings.TrimSpace(*attemptID),
		"hygiene_status": hygieneResp.StatusCode,
		"forward_status": forwardStatus,
	})
}
