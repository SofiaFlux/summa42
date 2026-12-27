package climodel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// A chunked call that returns invalid JSON is retried with the same
// full prompt, never the repair prompt that cuts the input (F26-O2
// decision 12).
func TestChunkedReviewInvalidJSONRetriesFullPrompt(t *testing.T) {
	dir := t.TempDir()
	prompts := filepath.Join(dir, "prompts")
	script := "#!/bin/sh\n" +
		"cat >> " + prompts + "\n" +
		"printf '\\n@@CALL@@\\n' >> " + prompts + "\n" +
		"n=$(grep -c '@@CALL@@' " + prompts + ")\n" +
		"if [ \"$n\" = 1 ]; then echo 'not json'; else echo '{\"verdict\":\"ACCEPT\",\"reason\":\"ok\"}'; fi\n"
	bin := filepath.Join(dir, "model.sh")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{RunAsUser: testUser, Binary: bin, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 40000)
	out, err := a.ReviewCode(t.Context(), ghtriage.CodeReviewInput{
		Schema:  ghtriage.CodeReviewVersion,
		Changes: []repoworkspace.FileChange{{Path: "big.go", After: &repoworkspace.ReviewFile{Mode: "100644", Content: big}}},
		Chunk:   &ghtriage.CodeReviewChunkRef{Index: 0, Count: 2},
	})
	if err != nil || out.Verdict != "ACCEPT" {
		t.Fatalf("%+v %v", out, err)
	}
	raw, err := os.ReadFile(prompts)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(string(raw), "\n@@CALL@@\n")
	if len(calls) != 3 {
		t.Fatalf("calls=%d", len(calls)-1)
	}
	if calls[0] != calls[1] {
		t.Fatal("retry prompt differs from the full first prompt")
	}
	if !strings.Contains(calls[1], big) {
		t.Fatal("retry prompt truncated the chunk contents")
	}
}

func TestCheckReviewCodeRefusesOversizedPrompt(t *testing.T) {
	bin, _ := writeNamed(t, "agy", `{"verdict":"ACCEPT","reason":"ok"}`)
	a, err := New(Config{RunAsUser: testUser, Binary: bin, Timeout: time.Second, Profile: "agy", ProfileModel: "m", ProfileDir: tempDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	small := ghtriage.CodeReviewInput{Schema: ghtriage.CodeReviewVersion}
	if err := a.CheckReviewCode(small); err != nil {
		t.Fatalf("small prompt refused: %v", err)
	}
	big := ghtriage.CodeReviewInput{
		Schema:  ghtriage.CodeReviewVersion,
		Changes: []repoworkspace.FileChange{{Path: "big.go", After: &repoworkspace.ReviewFile{Mode: "100644", Content: strings.Repeat("x", 600000)}}},
	}
	err = a.CheckReviewCode(big)
	if err == nil || !strings.Contains(err.Error(), "agy") {
		t.Fatalf("oversized prompt check: %v", err)
	}
}
