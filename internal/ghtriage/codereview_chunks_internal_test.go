package ghtriage

import (
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

func chunkedPlanForTest() repoworkspace.ReviewPlan {
	return repoworkspace.ReviewPlan{
		TotalBytes: repoworkspace.MaxCandidateBytes + 1,
		Manifest: repoworkspace.ReviewManifest{
			CandidateSHA: "c", TreeSHA: "t", DiffHash: "d",
			Chunks: []repoworkspace.ReviewChunk{{Index: 0, Paths: []string{"a.go"}}, {Index: 1, Paths: []string{"b.go"}}},
		},
	}
}

func TestChunkedReviewRecordTamperRefused(t *testing.T) {
	plan := chunkedPlanForTest()
	good := CodeReviewRecord{
		PlanReviewOutput: PlanReviewOutput{Verdict: "REVISE", Reason: "chunked review: REVISE in 1 of 2 chunks [chunk 1] fix it"},
		Chunked: &ChunkedReviewRecord{
			Manifest: plan.Manifest,
			Chunks: []ChunkVerdict{
				{Index: 0, Verdict: "REVISE", Reason: "fix it"},
				{Index: 1, Verdict: "ACCEPT", Reason: "ok"},
			},
		},
	}
	if err := validateChunked(good, plan); err != nil {
		t.Fatalf("good record refused: %v", err)
	}
	tamper := map[string]func(*CodeReviewRecord){
		"missing chunked": func(r *CodeReviewRecord) { r.Chunked = nil },
		"missing chunk": func(r *CodeReviewRecord) {
			r.Chunked.Chunks = r.Chunked.Chunks[:1]
		},
		"reordered chunks": func(r *CodeReviewRecord) {
			r.Chunked.Chunks[0], r.Chunked.Chunks[1] = r.Chunked.Chunks[1], r.Chunked.Chunks[0]
		},
		"changed manifest": func(r *CodeReviewRecord) { r.Chunked.Manifest.DiffHash = "other" },
		"wrong aggregation": func(r *CodeReviewRecord) {
			r.PlanReviewOutput = PlanReviewOutput{Verdict: "ACCEPT", Reason: "fine"}
		},
		"integration after revise": func(r *CodeReviewRecord) {
			r.Chunked.Integration = &PlanReviewOutput{Verdict: "ACCEPT", Reason: "ok"}
		},
	}
	for name, mutate := range tamper {
		record := good
		chunked := *good.Chunked
		chunked.Chunks = append([]ChunkVerdict(nil), good.Chunked.Chunks...)
		record.Chunked = &chunked
		mutate(&record)
		if err := validateChunked(record, plan); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// A chunked member below the threshold is refused, and its absence
	// there is the unchanged one-call record.
	small := plan
	small.TotalBytes = repoworkspace.MaxCandidateBytes
	if err := validateChunked(good, small); err == nil {
		t.Fatal("chunked member on one-call candidate accepted")
	}
	oneCall := CodeReviewRecord{PlanReviewOutput: PlanReviewOutput{Verdict: "ACCEPT", Reason: "ok"}}
	if err := validateChunked(oneCall, small); err != nil {
		t.Fatalf("one-call record refused: %v", err)
	}
}

func TestChunkedReasonBounded(t *testing.T) {
	manifest := chunkedPlanForTest().Manifest
	chunks := []ChunkVerdict{
		{Index: 0, Verdict: "REVISE", Reason: strings.Repeat("a", 1000)},
		{Index: 1, Verdict: "REVISE", Reason: strings.Repeat("b", 1000)},
	}
	out, err := aggregateChunked(manifest, chunks, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(out.Reason)) > 1000 {
		t.Fatalf("reason %d runes", len([]rune(out.Reason)))
	}
	if !strings.Contains(out.Reason, "[chunk 1]") || !strings.Contains(out.Reason, "[chunk 2]") {
		t.Fatalf("reason lacks marked shares: %q", out.Reason)
	}
}

func TestPipelineCodeReviewStageTimeoutCoversChunks(t *testing.T) {
	if got, want := CodeReviewStageTimeout(0), 16*CodeReviewLease(0); got != want {
		t.Fatalf("stage timeout %s want %s", got, want)
	}
	if got, want := CodeReviewStageTimeout(10*time.Minute), 16*(12*time.Minute); got != want {
		t.Fatalf("stage timeout %s want %s", got, want)
	}
}
