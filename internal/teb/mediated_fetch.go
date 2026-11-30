package teb

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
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

func (f *mediatedFetcher) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.deny(r.Context(), w, "s42/fetch", "mediated fetch permits GET only", http.StatusForbidden)
		return
	}
	if strings.EqualFold(strings.TrimSpace(f.cfg.DataClass), "private") {
		f.deny(r.Context(), w, "s42/fetch", "mediated fetch refused for private data_class", http.StatusForbidden)
		return
	}
	rawTarget := r.URL.Query().Get("url")
	if rawTarget == "" || len(rawTarget) > f.cfg.MaxURLBytes {
		f.deny(r.Context(), w, "s42/fetch", "mediated fetch URL missing or exceeds length cap", http.StatusForbidden)
		return
	}
	parsed, err := f.validateURL(rawTarget)
	if err != nil {
		f.deny(r.Context(), w, rawTarget, err.Error(), http.StatusForbidden)
		return
	}
	if !f.admitRate() {
		f.deny(r.Context(), w, parsed.Hostname(), "mediated fetch rate or attempt cap exceeded", http.StatusTooManyRequests)
		return
	}

	resID, err := f.sink.ReserveRequest(r.Context(), f.attemptID, "mediated_fetch", f.costCtrl)
	if err != nil {
		code := http.StatusForbidden
		if errors.Is(err, domain.ErrBudgetExceeded) {
			code = http.StatusTooManyRequests
		}
		http.Error(w, "request blocked by active lease or budget gate", code)
		return
	}

	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, parsed.String(), nil)
	if err != nil {
		_ = f.sink.SettleRequest(r.Context(), f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		http.Error(w, "invalid fetch target", http.StatusBadRequest)
		return
	}
	outReq.Header.Set("Accept-Encoding", "gzip")
	resp, err := f.client.Do(outReq)
	if err != nil {
		_ = f.sink.SettleRequest(r.Context(), f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		http.Error(w, "mediated fetch upstream failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = f.sink.SettleRequest(r.Context(), f.attemptID, resID, "mediated_fetch", 0, 0, "UPSTREAM_ERROR")
		f.deny(r.Context(), w, parsed.Hostname(), "mediated fetch redirect refused", http.StatusForbidden)
		return
	}

	body, err := readBoundedFetchBody(resp, f.cfg.MaxBodyBytes)
	if err != nil {
		_ = f.sink.SettleRequest(r.Context(), f.attemptID, resID, "mediated_fetch", 0, 0, "UNKNOWN")
		http.Error(w, "mediated fetch body exceeds cap or invalid encoding", http.StatusBadGateway)
		return
	}

	sum := sha256.Sum256(body)
	if f.cfg.EvidenceRecorder != nil {
		excerpt := body
		if len(excerpt) > maxFetchEvidenceExcerpt {
			excerpt = excerpt[:maxFetchEvidenceExcerpt]
		}
		_ = f.cfg.EvidenceRecorder.RecordFetchEvidence(r.Context(), f.attemptID, FetchEvidence{
			URL: parsed.String(), Status: resp.StatusCode, SHA256: hex.EncodeToString(sum[:]),
			Bytes: int64(len(body)), Untrusted: true, Excerpt: string(excerpt),
		})
	}
	status := "OK"
	if resp.StatusCode >= 400 {
		status = "UPSTREAM_ERROR"
	}
	_ = f.sink.SettleRequest(r.Context(), f.attemptID, resID, "mediated_fetch", 0, 0, status)

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Summa42-Untrusted", "true")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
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
	_ = f.sink.RecordEgressDenied(ctx, f.attemptID, host, reason)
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
