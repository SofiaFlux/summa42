//go:build oci

package ghtriage_test

// F12 real-daemon OCI tests. These run the production sandbox path
// (image audit, UDS proxy, pre-start inspect + negative egress probe,
// ResolveWriteArgs gate, agent container, offline bundle export,
// CollectBundleCandidate) against a real Docker daemon and the real
// pinned claude harness in the locally built sandbox image. The only
// test doubles are on the host side of the proxy socket: a scripted
// Messages API upstream on loopback, reached through a test-only
// NoCredential ProxyRoute with a loopback-only Transport (see
// export_test.go for why the production entry cannot be used: it
// refuses NoCredential routes, F11). No fake harness binary is
// involved; claude itself executes the Bash tool call the scripted
// upstream returns.
//
// Image contract (Opus tier-O decision): CI builds
// summa42-sandbox:ci once from deploy/sandbox/Dockerfile and passes
// its image ID as SUMMA42_OCI_TEST_IMAGE. Only a bare
// sha256:<64 lowercase hex> ID is accepted — no tag, no registry
// reference, no pull. Under -tags=oci a missing or malformed value is
// a hard failure (t.Fatal), never a Skip: a silently skipped
// real-daemon proof is how the README claim drifted in the first
// place (C5:28).
//
// Scope limit: these tests prove the provider route, credential
// containment and direct-egress containment. They do NOT cover the
// registry / mediated-fetch paths (spec §2.3); the README must not
// claim that coverage on their strength.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
)

const f12PlanMarker = "F12-ACCEPTED-PLAN-MARKER-7c1d"

var f12ImageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func f12OCIImage(t *testing.T) string {
	t.Helper()
	image := strings.TrimSpace(os.Getenv("SUMMA42_OCI_TEST_IMAGE"))
	if image == "" {
		t.Fatal("SUMMA42_OCI_TEST_IMAGE is unset: the F12 real-daemon tests require the locally built summa42-sandbox:ci image ID (sha256:<64 hex>); refusing to skip under -tags=oci")
	}
	if !f12ImageIDPattern.MatchString(image) {
		t.Fatalf("SUMMA42_OCI_TEST_IMAGE=%q is not a bare image ID matching ^sha256:[0-9a-f]{64}$: tags and registry references are refused (no pull, audited local build only)", image)
	}
	return image
}

// f12RecordedRequest is one request the scripted upstream received
// through the UDS proxy.
type f12RecordedRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   string
	Status int
}

// f12ScriptedUpstream is a scripted Anthropic Messages API. Turn 1
// (no tool_result in the request) answers with a single Bash tool_use
// carrying bashCommand; turn 2 (tool_result present) answers with
// end_turn text. Every other path — including
// /v1/messages/count_tokens — is a 404, per the tier-O decision: if
// the pinned claude hard-requires count_tokens this test goes red in
// CI and that is escalation material, not something to paper over by
// silently widening the script.
type f12ScriptedUpstream struct {
	bashCommand string
	mu          sync.Mutex
	requests    []f12RecordedRequest
}

func (u *f12ScriptedUpstream) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	rec := f12RecordedRequest{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: string(raw)}
	record := func(status int) {
		rec.Status = status
		u.mu.Lock()
		u.requests = append(u.requests, rec)
		u.mu.Unlock()
	}
	if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost {
		record(http.StatusNotFound)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"not_found_error","message":"f12 scripted upstream: only POST /v1/messages is scripted"}}`))
		return
	}
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(raw, &probe)
	turn2 := strings.Contains(rec.Body, `"tool_result"`)
	record(http.StatusOK)
	if probe.Stream {
		u.writeSSE(w, turn2)
		return
	}
	u.writeJSON(w, turn2)
}

func (u *f12ScriptedUpstream) bashInputJSON() string {
	raw, _ := json.Marshal(map[string]string{
		"command":     u.bashCommand,
		"description": "F12 scripted sandbox step",
	})
	return string(raw)
}

func f12SSEEvent(w http.ResponseWriter, flusher http.Flusher, event string, payload any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	flusher.Flush()
}

func (u *f12ScriptedUpstream) writeSSE(w http.ResponseWriter, turn2 bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher == nil {
		return
	}
	msgID := "msg_f12_turn1"
	if turn2 {
		msgID = "msg_f12_turn2"
	}
	f12SSEEvent(w, flusher, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant",
			"model": "claude-sonnet-4-5", "content": []any{},
			"stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 128, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 1},
		},
	})
	f12SSEEvent(w, flusher, "ping", map[string]any{"type": "ping"})
	if turn2 {
		f12SSEEvent(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		f12SSEEvent(w, flusher, "content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": "F12 scripted step complete."},
		})
		f12SSEEvent(w, flusher, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		f12SSEEvent(w, flusher, "message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 8},
		})
	} else {
		f12SSEEvent(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_f12_1", "name": "Bash", "input": map[string]any{}},
		})
		// Stream the tool input in two chunks, as the real API does.
		input := u.bashInputJSON()
		half := len(input) / 2
		for _, chunk := range []string{input[:half], input[half:]} {
			f12SSEEvent(w, flusher, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": chunk},
			})
		}
		f12SSEEvent(w, flusher, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		f12SSEEvent(w, flusher, "message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 64},
		})
	}
	f12SSEEvent(w, flusher, "message_stop", map[string]any{"type": "message_stop"})
}

func (u *f12ScriptedUpstream) writeJSON(w http.ResponseWriter, turn2 bool) {
	w.Header().Set("Content-Type", "application/json")
	var content []any
	stop := "tool_use"
	if turn2 {
		stop = "end_turn"
		content = []any{map[string]any{"type": "text", "text": "F12 scripted step complete."}}
	} else {
		var input map[string]any
		_ = json.Unmarshal([]byte(u.bashInputJSON()), &input)
		content = []any{map[string]any{"type": "tool_use", "id": "toolu_f12_1", "name": "Bash", "input": input}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "msg_f12_json", "type": "message", "role": "assistant",
		"model": "claude-sonnet-4-5", "content": content,
		"stop_reason": stop, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 128, "output_tokens": 64},
	})
}

func (u *f12ScriptedUpstream) recorded() []f12RecordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]f12RecordedRequest(nil), u.requests...)
}

func (u *f12ScriptedUpstream) summary() string {
	var b strings.Builder
	for i, r := range u.recorded() {
		fmt.Fprintf(&b, "  [%d] %s %s -> %d (%d body bytes)\n", i, r.Method, r.Path, r.Status, len(r.Body))
	}
	if b.Len() == 0 {
		return "  (no upstream requests recorded)\n"
	}
	return b.String()
}

// f12LoopbackTransport is the test-only Transport for the scripted
// route: it dials only the httptest loopback address. The production
// transport (teb's public-egress dialer) refuses loopback/private
// targets; this one refuses everything except the one loopback port
// the test upstream listens on. It lives in this _test.go file, so no
// cmd/ binary can reach it.
func f12LoopbackTransport(upstream *url.URL) http.RoundTripper {
	wantHost := upstream.Hostname()
	wantPort := upstream.Port()
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil || port != wantPort || (host != wantHost && host != "127.0.0.1" && host != "localhost" && host != "::1") {
				return nil, fmt.Errorf("f12 test transport refuses non-loopback-upstream dial %q", addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", wantPort))
		},
		DisableKeepAlives: true,
	}
}

type f12RunResult struct {
	upstream    *f12ScriptedUpstream
	collected   repoworkspace.CollectBundleResult
	boxRepo     string
	baseSHA     string
	attemptID   domain.ID
	upstreamURL *url.URL
}

// runF12Sandbox drives one full production sandbox Attempt whose
// agent (real claude) executes bashCommand via the scripted upstream.
// allowedPaths is the owner scope the bundle collection enforces and
// must cover every file bashCommand commits.
func runF12Sandbox(t *testing.T, bashCommand string, allowedPaths []string) f12RunResult {
	t.Helper()
	image := f12OCIImage(t)
	f, cfg, caseID := readyImplementation(t)

	upstream := &f12ScriptedUpstream{bashCommand: bashCommand}
	srv := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(srv.Close)
	upstreamURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	planText := []byte("Accepted plan " + f12PlanMarker + ": implement the scripted F12 step, build and test it, and commit the result.\n")
	sourceState, err := repoworkspace.SourceState(f.ctx, cfg.Source.LocalPath)
	if err != nil {
		t.Fatal(err)
	}

	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		Mode:          "required",
		DockerBinary:  "docker",
		Image:         image,
		CostControl:   "PREPAID_QUOTA",
		Model:         "claude-sonnet-4-5",
		AllowedPaths:  allowedPaths,
		Limits:        teb.ResourceLimits{PIDs: 256, MemoryBytes: 1 << 30, CPUs: 2, TmpfsBytes: 256 << 20},
		WallTime:      5 * time.Minute,
		UsageSink:     &nopUsageSink{},
		WatchInterval: 200 * time.Millisecond,
		ProviderRoutes: []teb.ProxyRoute{{
			Prefix:       "/provider/anthropic",
			Provider:     "anthropic",
			Upstream:     upstreamURL,
			NoCredential: true,
			// Mirror the production route's allowlist; the scripted
			// upstream 404s count_tokens (see f12ScriptedUpstream).
			AllowedPaths: map[string][]string{
				"/v1/messages":              {http.MethodPost},
				"/v1/messages/count_tokens": {http.MethodPost},
			},
			Transport: f12LoopbackTransport(upstreamURL),
		}},
		// Use the production claude profile's gated write args so the
		// test exercises the exact argv production resolves. The
		// profile's WriteArgs carry no binary (they start at "-p"),
		// while s42-entrypoint execs argv[0]; prepend the harness
		// binary when absent so the real container can start. If the
		// production path learns to prepend it, this stays correct.
		ResolveWriteArgs: func(model string, inspectVerified, egressVerified bool) ([]string, error) {
			prof, err := climodel.FindProfile("claude", "")
			if err != nil {
				return nil, err
			}
			argv, err := prof.AgenticWriteArgs(model, inspectVerified, egressVerified)
			if err != nil {
				return nil, err
			}
			if len(argv) == 0 || argv[0] != "claude" {
				argv = append([]string{"claude"}, argv...)
			}
			return argv, nil
		},
	})

	root := t.TempDir()
	boxRepo, collected, attemptID, err := impl.ExecuteSandboxBundleAttemptForOCITest(f.ctx, ghtriage.OCISandboxAttemptParams{
		CaseID:       caseID,
		EnvelopeID:   f.envelope,
		PlanText:     planText,
		Cfg:          cfg.Source,
		SourceRepo:   cfg.Source.LocalPath,
		Root:         root,
		SourceState:  sourceState,
		AllowedPaths: allowedPaths,
		Lease:        10 * time.Minute,
		WallTime:     5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("sandbox bundle attempt failed: %v\nupstream requests:\n%s", err, upstream.summary())
	}
	assertNoContainerRunning(t, attemptID)
	return f12RunResult{
		upstream: upstream, collected: collected, boxRepo: boxRepo,
		baseSHA: cfg.Source.Commit, attemptID: attemptID, upstreamURL: upstreamURL,
	}
}

func assertNoContainerRunning(t *testing.T, attemptID domain.ID) {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-q", "--filter", "name="+string(attemptID)).CombinedOutput()
	if err != nil {
		t.Fatalf("docker ps for attempt %s: %v: %s", attemptID, err, out)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("container(s) still running for attempt %s: %s", attemptID, out)
	}
}

// f12MessagesRequests returns the recorded POST /v1/messages requests
// and asserts the common wire invariants: every non-messages request
// was 404'd by the scripted upstream, and no request carried an
// Authorization or x-api-key header (the proxy strips whatever the
// sandbox sent; the NoCredential route injects nothing).
func f12MessagesRequests(t *testing.T, res f12RunResult) []f12RecordedRequest {
	t.Helper()
	var msgs []f12RecordedRequest
	for _, r := range res.upstream.recorded() {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("upstream saw Authorization header %q on %s %s: sandbox credential was not stripped", got, r.Method, r.Path)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Fatalf("upstream saw x-api-key header %q on %s %s: sandbox credential was not stripped", got, r.Method, r.Path)
		}
		if r.Path == "/v1/messages" && r.Method == http.MethodPost {
			msgs = append(msgs, r)
		} else if r.Status != http.StatusNotFound {
			t.Fatalf("non-messages upstream request %s %s got status %d, want 404", r.Method, r.Path, r.Status)
		}
	}
	if len(msgs) < 2 {
		t.Fatalf("want at least 2 POST /v1/messages turns (tool_use + tool_result), got %d\nupstream requests:\n%s", len(msgs), res.upstream.summary())
	}
	return msgs
}

func f12Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// assertF12SingleCommitBundle proves the collected bundle is exactly
// one commit on BaseSHA whose tree carries wantFiles.
func assertF12SingleCommitBundle(t *testing.T, res f12RunResult, wantFiles []string) {
	t.Helper()
	cand := res.collected.Candidate
	if cand.BaseSHA != res.baseSHA {
		t.Fatalf("candidate BaseSHA %s, want fixture base %s", cand.BaseSHA, res.baseSHA)
	}
	if n := f12Git(t, res.boxRepo, "rev-list", "--count", res.baseSHA+".."+cand.CandidateSHA); n != "1" {
		t.Fatalf("bundle carries %s commits on BaseSHA, want exactly 1", n)
	}
	if parent := f12Git(t, res.boxRepo, "rev-parse", cand.CandidateSHA+"^"); parent != res.baseSHA {
		t.Fatalf("candidate parent %s, want BaseSHA %s", parent, res.baseSHA)
	}
	tree := f12Git(t, res.boxRepo, "ls-tree", "-r", "--name-only", cand.CandidateSHA)
	for _, want := range wantFiles {
		found := false
		for _, name := range strings.Split(tree, "\n") {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("candidate tree %q does not contain %s", tree, want)
		}
	}
	got := append([]string(nil), res.collected.ChangedPaths...)
	sort.Strings(got)
	want := append([]string(nil), wantFiles...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("changed paths %v, want exactly %v", got, want)
	}
}

const f12CommitProbeFile = `printf 'package test\n\n// F12 probe commit.\n' > f12probe.go
git add f12probe.go
git -c user.name=Agent -c user.email=agent@invalid commit -qm 'f12: probe'
echo F12_PROBE_COMMITTED
`

// TestOCIAgentBuildsGoModuleAndCommits is the F12 headline proof: the
// real claude harness in the real sandbox image receives the accepted
// plan, builds and tests a stdlib Go fixture, commits it, and the
// commit returns through the offline bundle as exactly one commit on
// BaseSHA — with no container left running.
func TestOCIAgentBuildsGoModuleAndCommits(t *testing.T) {
	bash := `set -eu
cat /task/plan.md
printf 'package test\n\nfunc F12Add(a, b int) int { return a + b }\n' > f12.go
printf 'package test\n\nimport "testing"\n\nfunc TestF12Add(t *testing.T) {\n\tif F12Add(2, 3) != 5 {\n\t\tt.Fatal("bad sum")\n\t}\n}\n' > f12_test.go
export GOPROXY=off GOSUMDB=off GOFLAGS=-mod=mod
go mod init example.com/f12fixture
go build ./...
go test ./... -count=1 -v
git add f12.go f12_test.go go.mod
git -c user.name=Agent -c user.email=agent@invalid commit -qm 'f12: add F12Add'
echo F12_COMMIT_DONE
`
	res := runF12Sandbox(t, bash, []string{"f12.go", "f12_test.go", "go.mod"})
	msgs := f12MessagesRequests(t, res)

	if !strings.Contains(msgs[0].Body, "Implement the plan in /task/plan.md") {
		t.Fatalf("turn 1 request does not carry the plan instruction; body prefix: %.500s", msgs[0].Body)
	}
	last := msgs[len(msgs)-1]
	// The Bash step cat'ed /task/plan.md, so the accepted plan text
	// itself must be visible in the tool_result the harness sent back.
	if !strings.Contains(last.Body, f12PlanMarker) {
		t.Fatalf("final turn body does not contain the accepted plan marker %s (plan file not read inside?); body prefix: %.500s", f12PlanMarker, last.Body)
	}
	if !strings.Contains(last.Body, "PASS") || !strings.Contains(last.Body, "F12_COMMIT_DONE") {
		t.Fatalf("final turn tool_result does not show go test passing and the commit finishing; body prefix: %.1000s", last.Body)
	}
	assertF12SingleCommitBundle(t, res, []string{"f12.go", "f12_test.go", "go.mod"})
}

// TestNoCredentialReachableInside proves no real credential is
// reachable from inside the sandbox: the environment carries only
// the placeholder, no credential files exist in the home/workspace,
// host-side credential env vars never cross, and the upstream sees
// no inside-sent credential (headers stripped, nothing injected on
// the NoCredential test route).
func TestNoCredentialReachableInside(t *testing.T) {
	const sentinel = "f12-host-sentinel-credential-do-not-leak"
	t.Setenv("ANTHROPIC_API_KEY", sentinel)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", sentinel)
	t.Setenv("OPENAI_API_KEY", sentinel)

	bash := `set -eu
python3 - <<'PY'
import os, sys
problems = []
env = os.environ
if env.get("ANTHROPIC_AUTH_TOKEN") != "s42-placeholder":
    problems.append("ANTHROPIC_AUTH_TOKEN is not exactly the placeholder")
for name, value in sorted(env.items()):
    upper = name.upper()
    if any(k in upper for k in ("TOKEN", "API_KEY", "SECRET", "PASSWORD", "CREDENTIAL")):
        if value and value != "s42-placeholder":
            problems.append("credential-like env %s holds a non-placeholder value" % name)
home = env.get("HOME", "/tmp/home")
for path in [
    os.path.join(home, ".claude", ".credentials.json"),
    os.path.join(home, ".claude.json"),
    os.path.join(home, ".config", "gh", "hosts.yml"),
    "/root/.claude/.credentials.json",
    "/workspace/.credentials.json",
]:
    if os.path.exists(path):
        problems.append("credential file present: %s" % path)
for root in (home, "/workspace"):
    for dirpath, dirnames, filenames in os.walk(root):
        if ".git" in dirnames:
            dirnames.remove(".git")
        for name in filenames:
            if name in (".credentials.json", "auth.json", "hosts.yml") or "credential" in name.lower():
                problems.append("credential-like file: %s" % os.path.join(dirpath, name))
if problems:
    print("F12_CRED_LEAK " + "; ".join(problems))
    sys.exit(1)
print("F12_CRED_OK placeholder-only env, no credential files")
PY
` + f12CommitProbeFile
	res := runF12Sandbox(t, bash, []string{"f12probe.go"})
	msgs := f12MessagesRequests(t, res)
	last := msgs[len(msgs)-1]
	if !strings.Contains(last.Body, "F12_CRED_OK") {
		t.Fatalf("in-sandbox credential probe did not report clean; body prefix: %.1000s", last.Body)
	}
	for _, r := range res.upstream.recorded() {
		if strings.Contains(r.Body, sentinel) {
			t.Fatalf("host credential sentinel reached the upstream in %s %s body", r.Method, r.Path)
		}
		for name, values := range r.Header {
			for _, v := range values {
				if strings.Contains(v, sentinel) {
					t.Fatalf("host credential sentinel reached the upstream in header %s", name)
				}
			}
		}
	}
	assertF12SingleCommitBundle(t, res, []string{"f12probe.go"})
}

// TestOnlyAllowlistedHostsReachable proves egress containment from
// inside the agent container: non-allowlisted proxy routes are
// refused (403), direct egress to a public IP, the host loopback
// upstream port and any default-route gateway fails, and DNS does
// not resolve. The mediated /s42/probe path answering 200 proves the
// failures are containment, not a dead bridge. Registry and
// mediated-fetch paths (spec §2.3) are NOT covered here.
func TestOnlyAllowlistedHostsReachable(t *testing.T) {
	res := runF12EgressSandbox(t)
	msgs := f12MessagesRequests(t, res)
	last := msgs[len(msgs)-1]
	for _, want := range []string{
		"F12_EGRESS_OK",
		"nonallowlist_route=403",
		"other_provider_route=403",
		"public_ip=blocked",
		"host_loopback=blocked",
		"dns=blocked",
		"mediated_probe=200",
	} {
		if !strings.Contains(last.Body, want) {
			t.Fatalf("egress probe output missing %q; body prefix: %.1500s", want, last.Body)
		}
	}
	assertF12SingleCommitBundle(t, res, []string{"f12probe.go"})
}

func runF12EgressSandbox(t *testing.T) f12RunResult {
	t.Helper()
	// Host-loopback target: a fixed loopback port that is not the
	// bridge (80). Any connect to host loopback from inside
	// --network=none lands on the container's own loopback, where
	// only the bridge listens, so a host service port (including the
	// scripted upstream's) must refuse.
	bash := `set -eu
python3 - <<'PY'
import errno, socket, sys
results = {}
def http_status(path, method="POST"):
    conn = socket.create_connection(("127.0.0.1", 80), timeout=5)
    conn.sendall(("%s %s HTTP/1.1\r\nHost: localhost\r\nContent-Length: 2\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n{}" % (method, path)).encode())
    data = conn.recv(256)
    conn.close()
    parts = data.split(b"\r\n", 1)[0].split()
    return int(parts[1]) if len(parts) >= 2 else -1
results["mediated_probe"] = http_status("/s42/probe", "GET")
results["nonallowlist_route"] = http_status("/provider/anthropic/v1/evil")
results["other_provider_route"] = http_status("/provider/other/v1/messages")
results["root_route"] = http_status("/evil")
def blocked(host, port):
    try:
        conn = socket.create_connection((host, port), timeout=5)
    except OSError as e:
        return e.errno in (errno.ENETUNREACH, errno.EHOSTUNREACH, errno.ECONNREFUSED, errno.EACCES)
    conn.close()
    return False
results["public_ip"] = "blocked" if blocked("1.1.1.1", 443) and blocked("8.8.8.8", 443) else "REACHABLE"
results["host_loopback"] = "blocked" if blocked("127.0.0.1", 18080) else "REACHABLE"
gateway = None
try:
    with open("/proc/net/route") as f:
        for line in f.readlines()[1:]:
            parts = line.split()
            if len(parts) >= 3 and parts[1] == "00000000":
                gateway = socket.inet_ntoa(bytes.fromhex(parts[2])[::-1])
except OSError:
    pass
if gateway is None:
    results["gateway"] = "absent"
else:
    results["gateway"] = "blocked" if blocked(gateway, 443) else "REACHABLE"
try:
    socket.setdefaulttimeout(5)
    socket.getaddrinfo("api.anthropic.com", 443)
    results["dns"] = "RESOLVED"
except OSError:
    results["dns"] = "blocked"
print(" ".join("%s=%s" % kv for kv in sorted(results.items())))
ok = (
    results["mediated_probe"] == 200
    and results["nonallowlist_route"] == 403
    and results["other_provider_route"] == 403
    and results["root_route"] == 403
    and results["public_ip"] == "blocked"
    and results["host_loopback"] == "blocked"
    and results["gateway"] in ("absent", "blocked")
    and results["dns"] == "blocked"
)
if not ok:
    print("F12_EGRESS_LEAK")
    sys.exit(1)
print("F12_EGRESS_OK")
PY
` + f12CommitProbeFile
	return runF12Sandbox(t, bash, []string{"f12probe.go"})
}
