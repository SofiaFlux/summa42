package teb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

const defaultMaxProxyBodyBytes int64 = 10 << 20

// ProxyUsageSink binds every forwarded sandbox request to an active Attempt
// lease, a 1-unit hard-cap reservation, usage settlement, and denied egress signals.
type ProxyUsageSink interface {
	ReserveRequest(ctx context.Context, attemptID domain.ID, provider string, costControl string) (reservationID domain.ID, err error)
	SettleRequest(ctx context.Context, attemptID, reservationID domain.ID, provider string, inTokens, outTokens int64, status string) error
	RecordEgressDenied(ctx context.Context, attemptID domain.ID, host, reason string) error
}

// AttemptGateChecker is the gate-without-charge half of ReserveRequest
// (F21, decision F00(c)): registry and mediated-fetch requests are not
// charged to the model envelope, but every such request still re-checks
// the active lease and the containment ladder (spec §2.3) instead of
// waiting for the next watcher poll. A sink that cannot check the gate
// fails closed: checkAttemptGate refuses the request.
type AttemptGateChecker interface {
	CheckAttemptGate(ctx context.Context, attemptID domain.ID) error
}

func checkAttemptGate(ctx context.Context, sink ProxyUsageSink, attemptID domain.ID) error {
	gate, ok := sink.(AttemptGateChecker)
	if !ok {
		return errors.New("proxy usage sink cannot check the attempt gate")
	}
	return gate.CheckAttemptGate(ctx, attemptID)
}

// ProxyRoute maps a sandbox proxy path prefix onto a single validated upstream provider.
//
// Every route must name its credential (F11): either a TokenProvider, whose
// host-held token the proxy injects, or NoCredential set explicitly. The
// proxy strips the sandbox's own Authorization header in both cases, so a
// NoCredential route forwards requests with no credential at all. It exists
// for tests and diagnostic commands (agentic-probe, agentic-proxy-check
// without --oauth-cred-file) only; the production implement path refuses it.
type ProxyRoute struct {
	Prefix        string
	Provider      string
	Upstream      *url.URL
	TokenProvider TokenProvider
	NoCredential  bool
	RequiredBetas []string
	AllowedPaths  map[string][]string
	Transport     http.RoundTripper
}

// AgenticProxyConfig configures a per-Attempt Unix-socket reverse proxy.
type AgenticProxyConfig struct {
	AttemptID    domain.ID
	SocketPath   string
	CostControl  string
	UsageSink    ProxyUsageSink
	Routes       []ProxyRoute
	Fetch        *MediatedFetchConfig
	Registry     *RegistryConfig
	MaxBodyBytes int64
}

// AgenticProxy serves a single Attempt over a private Unix domain socket.
type AgenticProxy struct {
	cfg           AgenticProxyConfig
	fetcher       *mediatedFetcher
	registry      *registryProxy
	mu            sync.Mutex
	listener      net.Listener
	server        *http.Server
	probeObserved atomic.Bool
}

// ProbeObserved reports whether /s42/probe received a GET request over the Unix socket.
func (p *AgenticProxy) ProbeObserved() bool {
	return p != nil && p.probeObserved.Load()
}

var allowedProxyRequestHeaders = map[string]bool{
	"Content-Type":      true,
	"Accept":            true,
	"User-Agent":        true,
	"Anthropic-Version": true,
	"Anthropic-Beta":    true,
	"Openai-Beta":       true,
}

// NewAgenticProxy validates cfg and constructs an unstarted Unix-socket proxy.
func NewAgenticProxy(cfg AgenticProxyConfig) (*AgenticProxy, error) {
	if cfg.AttemptID == "" {
		return nil, errors.New("agentic proxy requires attempt_id")
	}
	cfg.SocketPath = strings.TrimSpace(cfg.SocketPath)
	if cfg.SocketPath == "" {
		return nil, errors.New("agentic proxy requires socket path")
	}
	if cfg.UsageSink == nil {
		return nil, errors.New("agentic proxy requires usage sink")
	}
	if strings.TrimSpace(cfg.CostControl) == "" {
		return nil, errors.New("agentic proxy requires cost_control")
	}
	if len(cfg.Routes) == 0 {
		return nil, errors.New("agentic proxy requires at least one route")
	}
	// Clone the routes before normalizing them: callers share one
	// ProviderRoutes slice across concurrent fan-out attempts, and the
	// normalization below must never write into the caller's slice.
	routes := make([]ProxyRoute, len(cfg.Routes))
	for i, r := range cfg.Routes {
		if r.Upstream != nil {
			upstream := *r.Upstream
			r.Upstream = &upstream
		}
		if r.RequiredBetas != nil {
			r.RequiredBetas = append([]string(nil), r.RequiredBetas...)
		}
		if r.AllowedPaths != nil {
			allowed := make(map[string][]string, len(r.AllowedPaths))
			for path, methods := range r.AllowedPaths {
				allowed[path] = append([]string(nil), methods...)
			}
			r.AllowedPaths = allowed
		}
		routes[i] = r
	}
	cfg.Routes = routes
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxProxyBodyBytes
	}
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		r.Prefix = "/" + strings.Trim(strings.TrimSpace(r.Prefix), "/")
		if r.Prefix == "/" || r.Provider == "" || r.Upstream == nil || r.Upstream.Host == "" {
			return nil, fmt.Errorf("invalid proxy route at index %d", i)
		}
		if r.TokenProvider == nil && !r.NoCredential {
			return nil, fmt.Errorf("proxy route %s at index %d has no credential: set a TokenProvider (or NoCredential for test/diagnostic routes only)", r.Prefix, i)
		}
		if r.TokenProvider != nil && r.NoCredential {
			return nil, fmt.Errorf("proxy route %s at index %d sets both a TokenProvider and NoCredential", r.Prefix, i)
		}
		if r.Transport == nil {
			r.Transport = newPublicProxyTransport()
		}
	}
	p := &AgenticProxy{cfg: cfg}
	if cfg.Fetch != nil {
		f, err := newMediatedFetcher(cfg.AttemptID, cfg.CostControl, cfg.UsageSink, *cfg.Fetch)
		if err != nil {
			return nil, err
		}
		p.fetcher = f
	}
	if cfg.Registry != nil {
		rp, err := newRegistryProxy(cfg.AttemptID, cfg.CostControl, cfg.UsageSink, *cfg.Registry)
		if err != nil {
			return nil, err
		}
		p.registry = rp
	}
	return p, nil
}

// Start listens on the configured Unix domain socket and serves until Close.
func (p *AgenticProxy) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.server != nil {
		return errors.New("agentic proxy already started")
	}
	if err := os.MkdirAll(filepath.Dir(p.cfg.SocketPath), 0o711); err != nil {
		return err
	}
	_ = os.Remove(p.cfg.SocketPath)
	ln, err := net.Listen("unix", p.cfg.SocketPath)
	if err != nil {
		return err
	}
	// Rootless containers map UID 65532 to a sub-UID; parent dir access controls reachability.
	if err := os.Chmod(p.cfg.SocketPath, 0o666); err != nil {
		_ = ln.Close()
		return err
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	p.listener = ln
	p.server = srv
	go func() {
		<-ctx.Done()
		_ = p.Close()
	}()
	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

// Close shuts down the proxy server and removes its Unix socket file.
func (p *AgenticProxy) Close() error {
	p.mu.Lock()
	srv := p.server
	ln := p.listener
	p.server = nil
	p.listener = nil
	p.mu.Unlock()

	var err error
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = srv.Shutdown(ctx)
		cancel()
	} else if ln != nil {
		err = ln.Close()
	}
	_ = os.Remove(p.cfg.SocketPath)
	return err
}

func (p *AgenticProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		p.deny(r.Context(), w, r.Host, "websocket upgrade denied", http.StatusForbidden)
		return
	}
	rawPath, ok := cleanOriginPath(r)
	if !ok {
		p.deny(r.Context(), w, r.Host, "malformed or traversal request path", http.StatusForbidden)
		return
	}
	if rawPath == "/s42/probe" && r.Method == http.MethodGet {
		p.probeObserved.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return
	}
	if rawPath == "/s42/fetch" && p.fetcher != nil {
		p.fetcher.serveHTTP(w, r)
		return
	}
	if strings.HasPrefix(rawPath, "/registry/") && p.registry != nil {
		p.registry.serveHTTP(w, r, rawPath)
		return
	}
	route, subPath, ok := p.matchRoute(r.Method, rawPath)
	if !ok {
		p.deny(r.Context(), w, rawPath, "unallowlisted route or method", http.StatusForbidden)
		return
	}

	resID, err := p.cfg.UsageSink.ReserveRequest(r.Context(), p.cfg.AttemptID, route.Provider, p.cfg.CostControl)
	if err != nil {
		status := http.StatusForbidden
		if errors.Is(err, domain.ErrBudgetExceeded) {
			status = http.StatusTooManyRequests
		}
		http.Error(w, "request blocked by active lease or budget gate", status)
		return
	}

	// F19: settlement is deferred as a safety net, not only run after
	// ServeHTTP returns. httputil.ReverseProxy panics with
	// http.ErrAbortHandler when copying the response body fails, which
	// is exactly what a client disconnect mid-stream causes; the HTTP
	// server recovers that panic silently, so code after ServeHTTP
	// never ran and the reservation stayed HELD. The deferred settle
	// runs during unwind, records UNKNOWN (the stream did not complete,
	// so usage is unknown), and lets the panic continue to the server.
	var meter *usageMeter
	var transportFailed bool
	settled := false
	defer func() {
		if settled {
			return
		}
		var inTokens, outTokens int64
		if meter != nil {
			inTokens, outTokens, _ = meter.result(http.StatusOK, true)
		}
		log.Printf("summa42 proxy stream aborted before settlement: attempt=%s reservation=%s provider=%s; settling UNKNOWN",
			p.cfg.AttemptID, resID, route.Provider)
		settleProxyRequest(r.Context(), p.cfg.UsageSink, p.cfg.AttemptID, resID, route.Provider, inTokens, outTokens, "UNKNOWN")
	}()

	var bearer string
	if route.TokenProvider != nil {
		tok, tokErr := route.TokenProvider.Token(r.Context())
		if tokErr != nil || strings.TrimSpace(tok) == "" {
			settleProxyRequest(r.Context(), p.cfg.UsageSink, p.cfg.AttemptID, resID, route.Provider, 0, 0, "UNKNOWN")
			settled = true
			http.Error(w, "upstream credential unavailable", http.StatusBadGateway)
			return
		}
		bearer = tok
	}

	r.Body = http.MaxBytesReader(w, r.Body, p.cfg.MaxBodyBytes)
	capW := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

	rp := &httputil.ReverseProxy{
		Transport:     route.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			sanitizeAllowlistedHeaders(pr.In.Header, pr.Out.Header)
			if bearer != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+bearer)
				pr.Out.Header.Set("Accept-Encoding", "identity")
			}
			if len(route.RequiredBetas) > 0 {
				mergeTokenHeader(pr.Out.Header, "Anthropic-Beta", route.RequiredBetas)
			}
			pr.SetURL(route.Upstream)
			pr.Out.URL.Path = joinURLPath(route.Upstream.Path, subPath)
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = route.Upstream.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			if err := redactUpstreamAuthErrors(resp); err != nil {
				return err
			}
			if resp.Body != nil {
				meter = newUsageMeter(resp.Body, resp.Header.Get("Content-Type"))
				resp.Body = meter
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			transportFailed = true
			http.Error(rw, "upstream request failed", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(capW, r)

	var inTokens, outTokens int64
	settleStatus := "OK"
	if meter != nil {
		inTokens, outTokens, settleStatus = meter.result(capW.status, transportFailed)
	} else if transportFailed {
		settleStatus = "UNKNOWN"
	} else if capW.status >= 400 {
		settleStatus = "UPSTREAM_ERROR"
	}
	settleProxyRequest(r.Context(), p.cfg.UsageSink, p.cfg.AttemptID, resID, route.Provider, inTokens, outTokens, settleStatus)
	settled = true
}

// settlementTimeout bounds one detached settlement (and its failure
// signal). Settlement is a single DB transaction; 10 s is generous for it
// and still keeps a stuck store from pinning the handler goroutine.
const settlementTimeout = 10 * time.Second

// settleProxyRequest settles one proxy reservation on a context detached
// from the client request (F19). A client that disconnects mid-stream
// cancels r.Context(); settling on that context made the store
// transaction fail, leaving the reservation HELD and the usage row
// RESERVED, so an agent could dodge token metering by closing early.
// context.WithoutCancel keeps the context values but drops cancellation,
// and the timeout bounds the detached work.
//
// A settlement error is never discarded: it is logged and raised as a
// signal through RecordEgressDenied, the only signal channel teb has
// (the runtime sink turns it into a containment signal). Host and reason
// are stable (provider and status only, no error text) so the runtime
// dedup collapses repeated failures into one signal event instead of
// escalating containment on every retry.
func settleProxyRequest(ctx context.Context, sink ProxyUsageSink, attemptID, reservationID domain.ID, provider string, inTokens, outTokens int64, status string) {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settlementTimeout)
	err := sink.SettleRequest(settleCtx, attemptID, reservationID, provider, inTokens, outTokens, status)
	cancel()
	if err == nil {
		return
	}
	log.Printf("summa42 proxy settlement failed: attempt=%s reservation=%s provider=%s status=%s: %v",
		attemptID, reservationID, provider, status, err)
	signalCtx, signalCancel := context.WithTimeout(context.WithoutCancel(ctx), settlementTimeout)
	defer signalCancel()
	reason := fmt.Sprintf("proxy settlement failed for provider %s with status %s; reservation may stay HELD", provider, status)
	if sigErr := sink.RecordEgressDenied(signalCtx, attemptID, "proxy_settlement", reason); sigErr != nil {
		log.Printf("summa42 proxy settlement signal failed: attempt=%s reservation=%s provider=%s status=%s: %v",
			attemptID, reservationID, provider, status, sigErr)
	}
}

func (p *AgenticProxy) deny(ctx context.Context, w http.ResponseWriter, target, reason string, code int) {
	if target == "" {
		target = "proxy"
	}
	if err := p.cfg.UsageSink.RecordEgressDenied(ctx, p.cfg.AttemptID, target, reason); err != nil {
		log.Printf("summa42 proxy: recording denied egress signal failed: attempt=%s target=%s reason=%q: %v", p.cfg.AttemptID, target, reason, err)
	}
	http.Error(w, reason, code)
}

func (p *AgenticProxy) matchRoute(method, cleanPath string) (ProxyRoute, string, bool) {
	for _, route := range p.cfg.Routes {
		if !strings.HasPrefix(cleanPath, route.Prefix+"/") {
			continue
		}
		subPath := strings.TrimPrefix(cleanPath, route.Prefix)
		methods, ok := route.AllowedPaths[subPath]
		if !ok {
			return ProxyRoute{}, "", false
		}
		for _, m := range methods {
			if strings.EqualFold(m, method) {
				return route, subPath, true
			}
		}
		return ProxyRoute{}, "", false
	}
	return ProxyRoute{}, "", false
}

func cleanOriginPath(r *http.Request) (string, bool) {
	if r.URL.IsAbs() || r.URL.Host != "" {
		return "", false
	}
	raw := r.RequestURI
	if raw == "" {
		raw = r.URL.RequestURI()
	}
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	// F21 (C4.md:24): npm requests scoped metadata as
	// /registry/npm/@scope%2fname. Decode exactly that one %2f after
	// the scope; every other encoded slash stays refused below.
	if decoded, ok := decodeScopedNpmPath(raw); ok {
		raw = decoded
	}
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(raw, "/") || strings.Contains(lower, "://") ||
		strings.Contains(raw, "..") || strings.Contains(lower, "%2e") ||
		strings.Contains(raw, "//") || strings.Contains(lower, "%2f") ||
		strings.Contains(raw, `\`) || strings.Contains(lower, "%5c") ||
		strings.Contains(lower, "%00") {
		return "", false
	}
	return raw, true
}

// decodeScopedNpmPath rewrites /registry/npm/@scope%2fname[/...] to
// /registry/npm/@scope/name[/...]. Scope and name must be plain npm
// name segments; anything else (a second %2f, traversal, empty
// segments) is not decoded and falls through to the refusal checks.
func decodeScopedNpmPath(raw string) (string, bool) {
	const prefix = "/registry/npm/@"
	if !strings.HasPrefix(raw, prefix) {
		return "", false
	}
	rest := raw[len(prefix):]
	i := strings.Index(strings.ToLower(rest), "%2f")
	if i <= 0 {
		return "", false
	}
	scope, tail := rest[:i], rest[i+3:]
	if !npmNameSegment(scope) {
		return "", false
	}
	name := tail
	if j := strings.IndexByte(tail, '/'); j >= 0 {
		name = tail[:j]
	}
	if !npmNameSegment(name) {
		return "", false
	}
	return prefix + scope + "/" + tail, true
}

func npmNameSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-' || r == '.' || r == '_' || r == '~':
		default:
			return false
		}
	}
	return true
}

func sanitizeAllowlistedHeaders(in, out http.Header) {
	for k := range out {
		delete(out, k)
	}
	for k, vals := range in {
		if allowedProxyRequestHeaders[http.CanonicalHeaderKey(k)] {
			out[k] = append([]string(nil), vals...)
		}
	}
}

func mergeTokenHeader(h http.Header, name string, required []string) {
	seen := make(map[string]bool)
	var merged []string
	for _, val := range h.Values(name) {
		for _, part := range strings.Split(val, ",") {
			tok := strings.TrimSpace(part)
			if tok != "" && !seen[tok] {
				seen[tok] = true
				merged = append(merged, tok)
			}
		}
	}
	for _, tok := range required {
		tok = strings.TrimSpace(tok)
		if tok != "" && !seen[tok] {
			seen[tok] = true
			merged = append(merged, tok)
		}
	}
	if len(merged) > 0 {
		h.Set(name, strings.Join(merged, ", "))
	}
}

func redactUpstreamAuthErrors(resp *http.Response) error {
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return nil
	}
	if resp.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}
	msg := []byte(`{"error":"upstream authorization refused"}`)
	resp.Body = io.NopCloser(bytes.NewReader(msg))
	resp.ContentLength = int64(len(msg))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(msg)))
	resp.Header.Del("Content-Encoding")
	return nil
}

func joinURLPath(base, sub string) string {
	if base == "" || base == "/" {
		return sub
	}
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(sub, "/")
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush forwards to the underlying writer so httputil.ReverseProxy with
// FlushInterval -1 can stream SSE events as they arrive (F18). Without it,
// http.NewResponseController(capW).Flush reports "not supported" and events
// stay buffered until ~4 KiB build up or the stream ends.
func (s *statusRecorder) Flush() {
	if flusher, ok := s.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying writer to http.ResponseController, which
// walks this chain for Flush and other optional interfaces (F18).
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

func newPublicProxyTransport() *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" && network != "tcp4" && network != "tcp6" {
				return nil, errEgressDenied
			}
			dialer := &net.Dialer{Timeout: 10 * time.Second}
			return dialPublicTCP(ctx, addr, defaultLookupIPs, dialer.DialContext)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}
}

func defaultLookupIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// dialPublicTCP validates both literal IPs and DNS answers against publicEgressIP
// so literal private/loopback targets cannot bypass egress containment.
func dialPublicTCP(ctx context.Context, target string, lookup lookupIPs, dial dialTarget) (net.Conn, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(target))
	if err != nil || host == "" || port == "" {
		return nil, errEgressDenied
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		if !publicEgressIP(literal) {
			return nil, errEgressDenied
		}
		return dial(ctx, "tcp", net.JoinHostPort(literal.Unmap().String(), port))
	}
	conn, err := dialValidatedDNS(ctx, host, port, lookup, dial)
	if err != nil {
		return nil, errEgressDenied
	}
	return conn, nil
}
