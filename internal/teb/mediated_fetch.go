package teb

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

const (
	defaultMaxFetchURLBytes  = 2048
	defaultMaxFetchRequests  = 50
	defaultMaxFetchPerMinute = 10
	defaultMaxFetchBodyBytes = 1 << 20
	maxFetchEvidenceExcerpt  = 256 << 10
)

// FetchEvidence describes one allowed mediated fetch recorded as untrusted evidence.
type FetchEvidence struct {
	URL       string `json:"url"`
	Status    int    `json:"status"`
	SHA256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
	Untrusted bool   `json:"untrusted"`
	Excerpt   string `json:"excerpt,omitempty"`
}

// FetchEvidenceRecorder persists agent.fetch.v1 evidence outside the sandbox.
type FetchEvidenceRecorder interface {
	RecordFetchEvidence(ctx context.Context, attemptID domain.ID, ev FetchEvidence) error
}

// MediatedFetchConfig configures /s42/fetch containment and evidence logging.
type MediatedFetchConfig struct {
	DataClass        string
	Allowlist        []string
	MaxRequests      int
	MaxPerMinute     int
	MaxURLBytes      int
	MaxBodyBytes     int64
	Now              func() time.Time
	EvidenceRecorder FetchEvidenceRecorder
	Transport        http.RoundTripper
}

type mediatedFetcher struct {
	attemptID domain.ID
	costCtrl  string
	sink      ProxyUsageSink
	cfg       MediatedFetchConfig
	allowed   map[string]bool
	client    *http.Client
	mu        sync.Mutex
	total     int
	window    []time.Time
}

func newMediatedFetcher(attemptID domain.ID, costCtrl string, sink ProxyUsageSink, cfg MediatedFetchConfig) (*mediatedFetcher, error) {
	// F20 (C4.md:22): every allowed fetch records immutable evidence
	// (spec §2.3), so a fetcher without a recorder must not exist.
	if cfg.EvidenceRecorder == nil {
		return nil, errors.New("fetch evidence recorder is required for mediated fetch")
	}
	allowed := make(map[string]bool, len(cfg.Allowlist))
	for _, h := range cfg.Allowlist {
		host := strings.ToLower(strings.TrimSpace(h))
		if host == "" {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil || strings.HasSuffix(host, ".") || !isASCIIHost(host) {
			return nil, errors.New("fetch_allowlist contains invalid or IP-literal host")
		}
		allowed[host] = true
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = defaultMaxFetchRequests
	}
	if cfg.MaxPerMinute <= 0 {
		cfg.MaxPerMinute = defaultMaxFetchPerMinute
	}
	if cfg.MaxURLBytes <= 0 {
		cfg.MaxURLBytes = defaultMaxFetchURLBytes
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxFetchBodyBytes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	tr := cfg.Transport
	if tr == nil {
		tr = newPublicProxyTransport()
	}
	return &mediatedFetcher{
		attemptID: attemptID,
		costCtrl:  costCtrl,
		sink:      sink,
		cfg:       cfg,
		allowed:   allowed,
		client: &http.Client{
			Transport: tr,
			Timeout:   30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// MediatedFetchURL performs one Box-initiated mediated GET request through the exact same
// data_class, allowlist, HTTPS:443, and agent.fetch.v1 evidence rules as /s42/fetch.
func MediatedFetchURL(ctx context.Context, attemptID domain.ID, costControl string, sink ProxyUsageSink, cfg MediatedFetchConfig, targetURL string) (FetchEvidence, []byte, error) {
	if sink == nil {
		return FetchEvidence{}, nil, errors.New("proxy usage sink is required for mediated fetch")
	}
	f, err := newMediatedFetcher(attemptID, costControl, sink, cfg)
	if err != nil {
		return FetchEvidence{}, nil, err
	}
	code, _, ev, body, denyReason, fetchErr := f.fetch(ctx, targetURL)
	if fetchErr != nil {
		return FetchEvidence{}, nil, fetchErr
	}
	if denyReason != "" {
		return FetchEvidence{}, nil, fmt.Errorf("mediated fetch refused (%d): %s", code, denyReason)
	}
	if code >= 400 {
		return ev, body, fmt.Errorf("mediated fetch returned HTTP %d", code)
	}
	return ev, body, nil
}

func (f *mediatedFetcher) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.deny(r.Context(), w, "s42/fetch", "mediated fetch permits GET only", http.StatusForbidden)
		return
	}
	code, ct, _, body, denyReason, err := f.fetch(r.Context(), r.URL.Query().Get("url"))
	if denyReason != "" {
		host := "s42/fetch"
		if u, uErr := url.Parse(r.URL.Query().Get("url")); uErr == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		f.deny(r.Context(), w, host, denyReason, code)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Summa42-Untrusted", "true")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func (f *mediatedFetcher) fetch(ctx context.Context, rawTarget string) (statusCode int, contentType string, ev FetchEvidence, body []byte, denyReason string, err error) {
	if strings.EqualFold(strings.TrimSpace(f.cfg.DataClass), "private") {
		return http.StatusForbidden, "", FetchEvidence{}, nil, "mediated fetch refused for private data_class", nil
	}
	if rawTarget == "" || len(rawTarget) > f.cfg.MaxURLBytes {
		return http.StatusForbidden, "", FetchEvidence{}, nil, "mediated fetch URL missing or exceeds length cap", nil
	}
	parsed, err := f.validateURL(rawTarget)
	if err != nil {
		return http.StatusForbidden, "", FetchEvidence{}, nil, err.Error(), nil
	}
	if !f.admitRate() {
		return http.StatusTooManyRequests, "", FetchEvidence{}, nil, "mediated fetch rate or attempt cap exceeded", nil
	}

	resID, err := f.sink.ReserveRequest(ctx, f.attemptID, "mediated_fetch", f.costCtrl)
	if err != nil {
		code := http.StatusForbidden
		if errors.Is(err, domain.ErrBudgetExceeded) {
			code = http.StatusTooManyRequests
		}
		return code, "", FetchEvidence{}, nil, "", errors.New("request blocked by active lease or budget gate")
	}

	outReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		settleProxyRequest(ctx, f.sink, f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		return http.StatusBadRequest, "", FetchEvidence{}, nil, "", errors.New("invalid fetch target")
	}
	outReq.Header.Set("Accept-Encoding", "gzip")
	resp, err := f.client.Do(outReq)
	if err != nil {
		settleProxyRequest(ctx, f.sink, f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		return http.StatusBadGateway, "", FetchEvidence{}, nil, "", fmt.Errorf("mediated fetch upstream failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		settleProxyRequest(ctx, f.sink, f.attemptID, resID, "mediated_fetch", 0, 0, "UPSTREAM_ERROR")
		return http.StatusForbidden, "", FetchEvidence{}, nil, "mediated fetch redirect refused", nil
	}

	body, err = readBoundedFetchBody(resp, f.cfg.MaxBodyBytes)
	if err != nil {
		settleProxyRequest(ctx, f.sink, f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		return http.StatusBadGateway, "", FetchEvidence{}, nil, "", errors.New("mediated fetch body exceeds cap or invalid encoding")
	}

	sum := sha256.Sum256(body)
	ev = FetchEvidence{
		URL: parsed.String(), Status: resp.StatusCode, SHA256: hex.EncodeToString(sum[:]),
		Bytes: int64(len(body)), Untrusted: true,
	}
	excerpt := body
	if len(excerpt) > maxFetchEvidenceExcerpt {
		excerpt = excerpt[:maxFetchEvidenceExcerpt]
	}
	evCopy := ev
	evCopy.Excerpt = string(excerpt)
	if err := f.cfg.EvidenceRecorder.RecordFetchEvidence(ctx, f.attemptID, evCopy); err != nil {
		// F20: no evidence, no body. Refuse the response and settle
		// UNKNOWN instead of returning an unrecorded fetch.
		settleProxyRequest(ctx, f.sink, f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		return http.StatusBadGateway, "", FetchEvidence{}, nil, "", fmt.Errorf("recording fetch evidence failed: %w", err)
	}
	status := "OK"
	if resp.StatusCode >= 400 {
		status = "UPSTREAM_ERROR"
	}
	settleProxyRequest(ctx, f.sink, f.attemptID, resID, "mediated_fetch", 0, 0, status)
	return resp.StatusCode, resp.Header.Get("Content-Type"), ev, body, "", nil
}

func (f *mediatedFetcher) validateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return nil, errors.New("invalid URL or disallowed userinfo")
	}
	if u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return nil, errors.New("mediated fetch requires https on port 443")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasSuffix(host, ".") || !isASCIIHost(host) || strings.HasPrefix(host, "xn--") {
		return nil, errors.New("invalid or non-ASCII host")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, errors.New("IP literal host refused")
	}
	if !f.allowed[host] {
		return nil, errors.New("host not in fetch_allowlist")
	}
	return u, nil
}

func (f *mediatedFetcher) admitRate() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.total >= f.cfg.MaxRequests {
		return false
	}
	now := f.cfg.Now()
	cutoff := now.Add(-time.Minute)
	kept := f.window[:0]
	for _, ts := range f.window {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= f.cfg.MaxPerMinute {
		f.window = kept
		return false
	}
	f.window = append(kept, now)
	f.total++
	return true
}

func (f *mediatedFetcher) deny(ctx context.Context, w http.ResponseWriter, host, reason string, code int) {
	if err := f.sink.RecordEgressDenied(ctx, f.attemptID, host, reason); err != nil {
		log.Printf("summa42 mediated fetch: recording denied egress signal failed: attempt=%s host=%s reason=%q: %v", f.attemptID, host, reason, err)
	}
	http.Error(w, reason, code)
}

func readBoundedFetchBody(resp *http.Response, limit int64) ([]byte, error) {
	var r io.Reader = io.LimitReader(resp.Body, limit+1)
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = io.LimitReader(gz, limit+1)
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > limit {
		return nil, errors.New("response exceeds size cap")
	}
	return buf.Bytes(), nil
}

func isASCIIHost(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
