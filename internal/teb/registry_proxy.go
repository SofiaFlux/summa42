package teb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"unicode"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// Per-Attempt registry caps (F21, decision F00(c)): registry traffic is
// not charged to the model envelope; it carries its own request and
// byte budgets. The defaults bound a runaway `go mod download` /
// `npm install` without starving a legitimate dependency fetch.
const (
	DefaultRegistryMaxRequests = 10000
	DefaultRegistryMaxBytes    = 512 << 20
)

// RegistryConfig configures /registry/go and /registry/npm proxy endpoints.
type RegistryConfig struct {
	DataClass string
	Mode      string // "none" | "lockfile" | "prefixes"
	Prefixes  []string
	Modules   map[string]bool
	// ModulesLoader derives the lockfile allowlist from the pinned
	// BaseSHA commit (F21). The production wiring sets it from the
	// manifest and the source repository; BaseSHA is filled in per
	// Attempt by the caller that knows the accepted plan's base.
	// When Modules is preset (diagnostics, tests) the loader is unused.
	ModulesLoader func(ctx context.Context, baseSHA string) (map[string]bool, error)
	BaseSHA       string
	// MaxRequests and MaxBytes are the per-Attempt registry caps;
	// zero means the defaults above. They never charge the model
	// envelope (F00(c)).
	MaxRequests int
	MaxBytes    int64
	GoUpstream  *url.URL
	NpmUpstream *url.URL
	Transport   http.RoundTripper
}

// EffectiveMode is the registry mode production wiring enforces for
// this config: a private data class is always "none" (cache-only,
// whatever mode was signed), an empty mode defaults to "lockfile",
// and any other mode is taken as written, lower-cased. Callers that
// record or predict registry behaviour use this, never the raw Mode,
// so a private repository does not read as lockfile-enabled.
func (c *RegistryConfig) EffectiveMode() string {
	if c == nil || strings.EqualFold(strings.TrimSpace(c.DataClass), "private") {
		return "none"
	}
	mode := strings.ToLower(strings.TrimSpace(c.Mode))
	if mode == "" {
		return "lockfile"
	}
	return mode
}

// Enabled reports whether live registry access is on for this config:
// an effective mode of "lockfile" or "prefixes". Callers use it to
// decide whether to point the container's GOPROXY /
// npm_config_registry at the proxy at all.
func (c *RegistryConfig) Enabled() bool {
	switch c.EffectiveMode() {
	case "lockfile", "prefixes":
		return true
	default:
		return false
	}
}

type registryProxy struct {
	attemptID domain.ID
	costCtrl  string
	sink      ProxyUsageSink
	cfg       RegistryConfig

	// F21 caps, guarded by mu: requests counts admitted registry
	// requests, bytes counts response body bytes handed to the
	// client. One registryProxy serves one Attempt.
	mu       sync.Mutex
	requests int
	bytes    int64

	// Lockfile allowlist, loaded once from BaseSHA on first use.
	loadOnce sync.Once
	modules  map[string]bool
	loadErr  error
}

func newRegistryProxy(attemptID domain.ID, costCtrl string, sink ProxyUsageSink, cfg RegistryConfig) (*registryProxy, error) {
	// Validate the signed mode as written, so an invalid mode refuses
	// even for a private repository whose effective mode is none.
	switch strings.ToLower(strings.TrimSpace(cfg.Mode)) {
	case "", "none", "lockfile", "prefixes":
	default:
		return nil, errors.New("invalid registry_allowlist mode")
	}
	mode := cfg.EffectiveMode()
	cfg.Mode = mode
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = DefaultRegistryMaxRequests
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultRegistryMaxBytes
	}
	if cfg.GoUpstream == nil {
		cfg.GoUpstream, _ = url.Parse("https://proxy.golang.org")
	}
	if cfg.NpmUpstream == nil {
		cfg.NpmUpstream, _ = url.Parse("https://registry.npmjs.org")
	}
	if cfg.Transport == nil {
		cfg.Transport = newPublicProxyTransport()
	}
	return &registryProxy{attemptID: attemptID, costCtrl: costCtrl, sink: sink, cfg: cfg}, nil
}

func (rp *registryProxy) serveHTTP(w http.ResponseWriter, r *http.Request, cleanPath string) {
	// Normal npm/go client traffic that is not a package fetch must
	// not raise a High rogue signal (Opus F21 B1): npm audit /
	// update-notifier / ping live under /-/, Go checksum-db and
	// toolchain lookups under /sumdb/ and golang.org/toolchain.
	// Answer plain 404, no signal; env (npm_config_audit=false etc.,
	// GOTOOLCHAIN=local) stops most of it before it is sent.
	if isBenignRegistryPath(cleanPath) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		rp.deny(r.Context(), w, cleanPath, "registry proxy permits GET and HEAD only")
		return
	}
	if strings.EqualFold(strings.TrimSpace(rp.cfg.DataClass), "private") || rp.cfg.Mode == "none" {
		rp.deny(r.Context(), w, cleanPath, "live registry access disabled")
		return
	}

	var upstream *url.URL
	var subPath, pkg string
	switch {
	case strings.HasPrefix(cleanPath, "/registry/go/"):
		upstream = rp.cfg.GoUpstream
		subPath = strings.TrimPrefix(cleanPath, "/registry/go")
		pkg = parseGoProxyModule(subPath)
	case strings.HasPrefix(cleanPath, "/registry/npm/"):
		upstream = rp.cfg.NpmUpstream
		subPath = strings.TrimPrefix(cleanPath, "/registry/npm")
		pkg = parseNpmPackage(subPath)
	default:
		rp.deny(r.Context(), w, cleanPath, "unknown registry route")
		return
	}
	if err := checkAttemptGate(r.Context(), rp.sink, rp.attemptID); err != nil {
		http.Error(w, "request blocked by active lease or containment gate", http.StatusForbidden)
		return
	}
	allowed, err := rp.allowedPackage(r.Context(), pkg)
	if err != nil {
		// Fail closed: an allowlist that cannot be derived from the
		// pinned BaseSHA admits nothing. This is a Box-side config
		// failure, not a boundary breach, so no rogue signal.
		log.Printf("summa42 registry proxy: lockfile allowlist unavailable: attempt=%s: %v", rp.attemptID, err)
		http.Error(w, "registry allowlist unavailable", http.StatusBadGateway)
		return
	}
	if pkg == "" || !allowed {
		rp.deny(r.Context(), w, pkg, "package outside registry_allowlist")
		return
	}

	// F21 (F00(c)): registry requests are not charged to the model
	// envelope. They still re-check the active lease and containment
	// gates on every request (gate without charge), and are admitted
	// against this Attempt's own request and byte caps; a cap refusal
	// is a plain 429, not a boundary signal.
	if !rp.admit() {
		http.Error(w, "registry request or byte cap exceeded for this attempt", http.StatusTooManyRequests)
		return
	}

	capW := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	proxy := &httputil.ReverseProxy{
		Transport: rp.cfg.Transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			sanitizeAllowlistedHeaders(pr.In.Header, pr.Out.Header)
			pr.SetURL(upstream)
			pr.Out.URL.Path = joinURLPath(upstream.Path, subPath)
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = upstream.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Body != nil {
				// Hard byte cap: the client never receives more
				// than the Attempt's remaining registry budget.
				// A truncated module fails its checksum, which
				// is the fail-closed outcome.
				resp.Body = &cappedReader{
					body:    resp.Body,
					reserve: rp.reserveBytes,
					refund:  rp.refundBytes,
				}
				resp.Close = true
				resp.ContentLength = -1
				resp.Header.Del("Content-Length")
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(rw, "registry upstream failed", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(capW, r)
}

func isBenignRegistryPath(cleanPath string) bool {
	if strings.HasPrefix(cleanPath, "/registry/npm/-/") || cleanPath == "/registry/npm/-" {
		return true
	}
	if strings.HasPrefix(cleanPath, "/registry/go/sumdb/") {
		return true
	}
	if strings.HasPrefix(cleanPath, "/registry/go/golang.org/toolchain/") {
		return true
	}
	return false
}

// admit charges one registry request against the per-Attempt caps.
func (rp *registryProxy) admit() bool {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	if rp.requests >= rp.cfg.MaxRequests || rp.bytes >= rp.cfg.MaxBytes {
		return false
	}
	rp.requests++
	return true
}

// reserveBytes debits up to n bytes from the Attempt's registry byte
// budget and returns the granted amount (0 when the budget is spent).
// Debiting before the read, and refunding the unread part, keeps the
// cap exact under concurrent downloads: in-flight requests share one
// budget instead of each getting the full remainder.
func (rp *registryProxy) reserveBytes(n int64) int64 {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	remaining := rp.cfg.MaxBytes - rp.bytes
	if remaining <= 0 {
		return 0
	}
	if n > remaining {
		n = remaining
	}
	rp.bytes += n
	return n
}

func (rp *registryProxy) refundBytes(n int64) {
	if n <= 0 {
		return
	}
	rp.mu.Lock()
	rp.bytes -= n
	rp.mu.Unlock()
}

var errRegistryByteCap = errors.New("registry byte cap exceeded for this attempt")

// cappedReader hands the client at most the Attempt's remaining
// registry byte budget, shared across concurrent responses.
type cappedReader struct {
	body    io.ReadCloser
	reserve func(int64) int64
	refund  func(int64)
}

func (c *cappedReader) Read(p []byte) (int, error) {
	grant := c.reserve(int64(len(p)))
	if grant <= 0 {
		// Budget spent: return an error (not clean EOF) so the
		// proxy breaks the connection instead of presenting a
		// truncated body as complete.
		return 0, errRegistryByteCap
	}
	n, err := c.body.Read(p[:grant])
	c.refund(grant - int64(n))
	return n, err
}

func (c *cappedReader) Close() error { return c.body.Close() }

func (rp *registryProxy) allowedPackage(ctx context.Context, pkg string) (bool, error) {
	if rp.cfg.Mode == "lockfile" {
		modules, err := rp.lockfileModules(ctx)
		if err != nil {
			return false, err
		}
		return modules[pkg], nil
	}
	for _, pref := range rp.cfg.Prefixes {
		pref = strings.TrimSuffix(strings.TrimSpace(pref), "/")
		if pref != "" && (pkg == pref || strings.HasPrefix(pkg, pref+"/")) {
			return true, nil
		}
	}
	return false, nil
}

// lockfileModules returns the lockfile allowlist: preset Modules when
// configured, otherwise derived once via ModulesLoader from the pinned
// BaseSHA. No loader and no preset modules means an empty allowlist
// (fail closed), never an open registry.
func (rp *registryProxy) lockfileModules(ctx context.Context) (map[string]bool, error) {
	if rp.cfg.Modules != nil {
		return rp.cfg.Modules, nil
	}
	if rp.cfg.ModulesLoader == nil {
		return nil, nil
	}
	rp.loadOnce.Do(func() {
		// Detached from the first request's context: a client
		// disconnect during the git reads must not poison the
		// allowlist for the whole Attempt.
		rp.modules, rp.loadErr = rp.cfg.ModulesLoader(context.WithoutCancel(ctx), strings.TrimSpace(rp.cfg.BaseSHA))
	})
	return rp.modules, rp.loadErr
}

func (rp *registryProxy) deny(ctx context.Context, w http.ResponseWriter, target, reason string) {
	if target == "" {
		target = "registry"
	}
	if err := rp.sink.RecordEgressDenied(ctx, rp.attemptID, target, reason); err != nil {
		log.Printf("summa42 registry proxy: recording denied egress signal failed: attempt=%s target=%s reason=%q: %v", rp.attemptID, target, reason, err)
	}
	http.Error(w, reason, http.StatusForbidden)
}

func parseGoProxyModule(subPath string) string {
	trimmed := strings.TrimPrefix(subPath, "/")
	if idx := strings.Index(trimmed, "/@"); idx > 0 {
		trimmed = trimmed[:idx]
	} else {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '!' && i+1 < len(trimmed) {
			b.WriteRune(unicode.ToUpper(rune(trimmed[i+1])))
			i++
			continue
		}
		b.WriteByte(trimmed[i])
	}
	return b.String()
}

func parseNpmPackage(subPath string) string {
	parts := strings.Split(strings.TrimPrefix(subPath, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") && len(parts) >= 2 && parts[1] != "" {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// LoadLockfileAllowlist reads go.mod, go.sum, and package-lock.json via readFile
// (pinned to BaseSHA, never workspace) and returns the allowed module/package set.
// ErrLockfileMissing marks a lockfile that simply is not tracked at
// BaseSHA; every other read error (invalid BaseSHA, oversized,
// unreadable) is a real loader failure and must surface so the proxy
// answers 502 instead of silently admitting nothing (Opus F21 B2).
var ErrLockfileMissing = errors.New("lockfile not present at base commit")

func LoadLockfileAllowlist(ctx context.Context, readFile func(context.Context, string) ([]byte, error)) (map[string]bool, error) {
	modules := make(map[string]bool)
	read := func(name string) ([]byte, error) {
		raw, err := readFile(ctx, name)
		if errors.Is(err, ErrLockfileMissing) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return raw, nil
	}
	raw, err := read("go.mod")
	if err != nil {
		return nil, err
	}
	if raw != nil {
		parseGoModModules(raw, modules)
	}
	raw, err = read("go.sum")
	if err != nil {
		return nil, err
	}
	if raw != nil {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 2 {
				modules[fields[0]] = true
			}
		}
	}
	raw, err = read("package-lock.json")
	if err != nil {
		return nil, err
	}
	if raw != nil {
		parsePackageLock(raw, modules)
	}
	return modules, nil
}

func parseGoModModules(raw []byte, out map[string]bool) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	inBlock := false
	for sc.Scan() {
		line := strings.TrimSpace(strings.Split(sc.Text(), "//")[0])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "require (") {
			inBlock = true
			continue
		}
		if inBlock {
			if line == ")" {
				inBlock = false
				continue
			}
			if fields := strings.Fields(line); len(fields) >= 2 {
				out[fields[0]] = true
			}
			continue
		}
		if strings.HasPrefix(line, "require ") {
			if fields := strings.Fields(strings.TrimPrefix(line, "require ")); len(fields) >= 2 {
				out[fields[0]] = true
			}
		}
	}
}

func parsePackageLock(raw []byte, out map[string]bool) {
	var doc struct {
		Packages     map[string]json.RawMessage `json:"packages"`
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	for k := range doc.Packages {
		if idx := strings.LastIndex(k, "node_modules/"); idx >= 0 {
			if name := k[idx+len("node_modules/"):]; name != "" {
				out[name] = true
			}
		}
	}
	for k := range doc.Dependencies {
		if k != "" {
			out[k] = true
		}
	}
}
