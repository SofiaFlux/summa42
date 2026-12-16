package teb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"unicode"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// RegistryConfig configures /registry/go and /registry/npm proxy endpoints.
type RegistryConfig struct {
	DataClass   string
	Mode        string // "none" | "lockfile" | "prefixes"
	Prefixes    []string
	Modules     map[string]bool
	GoUpstream  *url.URL
	NpmUpstream *url.URL
	Transport   http.RoundTripper
}

type registryProxy struct {
	attemptID domain.ID
	costCtrl  string
	sink      ProxyUsageSink
	cfg       RegistryConfig
}

func newRegistryProxy(attemptID domain.ID, costCtrl string, sink ProxyUsageSink, cfg RegistryConfig) (*registryProxy, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		if strings.EqualFold(strings.TrimSpace(cfg.DataClass), "private") {
			mode = "none"
		} else {
			mode = "lockfile"
		}
	}
	switch mode {
	case "none", "lockfile", "prefixes":
	default:
		return nil, errors.New("invalid registry_allowlist mode")
	}
	cfg.Mode = mode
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
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		rp.deny(r.Context(), w, cleanPath, "registry proxy permits GET and HEAD only")
		return
	}
	if strings.EqualFold(strings.TrimSpace(rp.cfg.DataClass), "private") || rp.cfg.Mode == "none" {
		rp.deny(r.Context(), w, cleanPath, "live registry access disabled")
		return
	}

	var kind string
	var upstream *url.URL
	var subPath, pkg string
	switch {
	case strings.HasPrefix(cleanPath, "/registry/go/"):
		kind, upstream = "registry_go", rp.cfg.GoUpstream
		subPath = strings.TrimPrefix(cleanPath, "/registry/go")
		pkg = parseGoProxyModule(subPath)
	case strings.HasPrefix(cleanPath, "/registry/npm/"):
		kind, upstream = "registry_npm", rp.cfg.NpmUpstream
		subPath = strings.TrimPrefix(cleanPath, "/registry/npm")
		pkg = parseNpmPackage(subPath)
	default:
		rp.deny(r.Context(), w, cleanPath, "unknown registry route")
		return
	}
	if pkg == "" || !rp.allowedPackage(pkg) {
		rp.deny(r.Context(), w, pkg, "package outside registry_allowlist")
		return
	}

	resID, err := rp.sink.ReserveRequest(r.Context(), rp.attemptID, kind, rp.costCtrl)
	if err != nil {
		code := http.StatusForbidden
		if errors.Is(err, domain.ErrBudgetExceeded) {
			code = http.StatusTooManyRequests
		}
		http.Error(w, "request blocked by active lease or budget gate", code)
		return
	}

	// F19: same ErrAbortHandler safety net as the agentic proxy: a
	// client disconnect during the body copy panics out of
	// ReverseProxy.ServeHTTP, skipping the settle below and leaving
	// the reservation HELD. The deferred settle records UNKNOWN and
	// lets the panic continue to the HTTP server.
	settled := false
	defer func() {
		if settled {
			return
		}
		log.Printf("summa42 registry proxy stream aborted before settlement: attempt=%s reservation=%s kind=%s; settling UNKNOWN",
			rp.attemptID, resID, kind)
		settleProxyRequest(r.Context(), rp.sink, rp.attemptID, resID, kind, 0, 0, "UNKNOWN")
	}()

	capW := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	var transportFailed bool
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
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			transportFailed = true
			http.Error(rw, "registry upstream failed", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(capW, r)

	status := "OK"
	if transportFailed {
		status = "UNKNOWN"
	} else if capW.status >= 400 {
		status = "UPSTREAM_ERROR"
	}
	settleProxyRequest(r.Context(), rp.sink, rp.attemptID, resID, kind, 0, 0, status)
	settled = true
}

func (rp *registryProxy) allowedPackage(pkg string) bool {
	if rp.cfg.Mode == "lockfile" {
		return rp.cfg.Modules[pkg]
	}
	for _, pref := range rp.cfg.Prefixes {
		pref = strings.TrimSuffix(strings.TrimSpace(pref), "/")
		if pref != "" && (pkg == pref || strings.HasPrefix(pkg, pref+"/")) {
			return true
		}
	}
	return false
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
func LoadLockfileAllowlist(ctx context.Context, readFile func(context.Context, string) ([]byte, error)) (map[string]bool, error) {
	modules := make(map[string]bool)
	if raw, err := readFile(ctx, "go.mod"); err == nil {
		parseGoModModules(raw, modules)
	}
	if raw, err := readFile(ctx, "go.sum"); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 2 {
				modules[fields[0]] = true
			}
		}
	}
	if raw, err := readFile(ctx, "package-lock.json"); err == nil {
		parsePackageLock(raw, modules)
	}
	return modules, nil
}

func parseGoModModules(raw []byte, out map[string]bool) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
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
