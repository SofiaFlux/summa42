package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/resources"
)

func TestBenchmarkUsageSinkMetersAndCapsRequests(t *testing.T) {
	sink := newBenchmarkUsageSink(2)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		id, err := sink.ReserveRequest(ctx, domain.ID("benchmark_bare"), "anthropic", string(resources.CostPrepaidQuota))
		if err != nil {
			t.Fatalf("reserve %d: %v", i, err)
		}
		if id == "" {
			t.Fatal("reserve returned empty reservation id")
		}
		if err := sink.SettleRequest(ctx, domain.ID("benchmark_bare"), id, "anthropic", 100, 25, "OK"); err != nil {
			t.Fatalf("settle %d: %v", i, err)
		}
	}
	if _, err := sink.ReserveRequest(ctx, domain.ID("benchmark_bare"), "anthropic", string(resources.CostPrepaidQuota)); !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("reserve beyond cap = %v, want ErrBudgetExceeded", err)
	}
	if err := sink.RecordEgressDenied(ctx, domain.ID("benchmark_bare"), "evil.example", "not_allowlisted"); err != nil {
		t.Fatalf("record denied: %v", err)
	}

	snapshot := sink.snapshot()
	if snapshot["requests"] != 2 || snapshot["reserved_requests"] != 2 {
		t.Fatalf("requests/reserved = %v/%v, want 2/2", snapshot["requests"], snapshot["reserved_requests"])
	}
	if snapshot["input_tokens"] != int64(200) || snapshot["output_tokens"] != int64(50) {
		t.Fatalf("token totals = %v/%v, want 200/50", snapshot["input_tokens"], snapshot["output_tokens"])
	}
	refused, ok := snapshot["refused"].(map[string]int)
	if !ok {
		t.Fatalf("refused = %T, want map[string]int", snapshot["refused"])
	}
	if refused["request_cap"] != 1 || refused["evil.example:not_allowlisted"] != 1 {
		t.Fatalf("refused = %#v", refused)
	}
}

func TestBenchmarkUsageSinkRejectsNonPrepaidCostControl(t *testing.T) {
	sink := newBenchmarkUsageSink(0)
	if _, err := sink.ReserveRequest(context.Background(), domain.ID("benchmark_bare"), "anthropic", "PAY_PER_TOKEN"); !errors.Is(err, resources.ErrHardCapUnavailable) {
		t.Fatalf("reserve with pay-per-token = %v, want ErrHardCapUnavailable", err)
	}
}

func TestAgenticProxyServeValidatesFlags(t *testing.T) {
	ctx := context.Background()
	if err := executeAgenticProxyServe(ctx, nil, io.Discard); err == nil {
		t.Fatal("expected --socket requirement")
	}
	if err := executeAgenticProxyServe(ctx, []string{"--socket", t.TempDir() + "/proxy.sock", "--upstream", "http://insecure.example"}, io.Discard); err == nil {
		t.Fatal("expected non-HTTPS upstream to be refused")
	}
}

// F11 (C4.md:21): the benchmark proxy forwards real model traffic, so it
// refuses to start without the OAuth credential instead of running a
// no-credential provider route.
func TestAgenticProxyServeRequiresOAuthCredFile(t *testing.T) {
	err := executeAgenticProxyServe(context.Background(), []string{"--socket", t.TempDir() + "/proxy.sock"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--oauth-cred-file") {
		t.Fatalf("executeAgenticProxyServe without --oauth-cred-file = %v, want refusal naming the flag", err)
	}
}
