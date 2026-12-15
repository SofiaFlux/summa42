package climodel

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAutoApproveRefusedOutsideSandbox(t *testing.T) {
	p, err := FindProfile("claude", "")
	if err != nil {
		t.Fatalf("FindProfile(claude) failed: %v", err)
	}
	if p.CostControl != CostControlPrepaidQuota || p.Agentic == nil {
		t.Fatalf("claude profile missing prepaid/agentic spec: %+v", p)
	}

	// Normal Args still refuse dangerous write/auto-approve flags.
	badArgs := p
	badArgs.Args = append(append([]string(nil), p.Args...), "--dangerously-skip-permissions")
	if err := badArgs.Validate(); err == nil {
		t.Fatal("Profile.Args must still reject dangerous auto-approve flags")
	}

	// Unlisted harness write flags or arbitrary non-allowlisted flags are refused.
	badWrite := p
	badWrite.Agentic = &AgenticSpec{
		Harness:   "claude",
		WriteArgs: []string{"-p", "--model", "{model}", "--yolo-anything"},
	}
	if err := badWrite.Validate(); err == nil {
		t.Fatal("non-allowlisted Agentic.WriteArgs must be refused")
	}

	// Non-PREPAID_QUOTA cost control cannot unlock write args even in sandbox.
	noQuota := p
	noQuota.CostControl = ""
	if _, err := noQuota.AgenticWriteArgs("claude-sonnet-4-5", true, true); err == nil {
		t.Fatal("expected paid/non-prepaid profile to be refused for agentic write args")
	}

	// Outside sandbox (inspect or egress unverified), AgenticWriteArgs MUST fail closed.
	if _, err := p.AgenticWriteArgs("claude-sonnet-4-5", false, true); err == nil {
		t.Fatal("expected unverified sandbox inspect to refuse AgenticWriteArgs")
	}
	if _, err := p.AgenticWriteArgs("claude-sonnet-4-5", true, false); err == nil {
		t.Fatal("expected unverified egress assessment to refuse AgenticWriteArgs")
	}

	// Only inside verified ENFORCED sandbox with PREPAID_QUOTA do write_args resolve cleanly.
	argv, err := p.AgenticWriteArgs("claude-sonnet-4-5", true, true)
	if err != nil {
		t.Fatalf("verified sandbox AgenticWriteArgs failed: %v", err)
	}
	joined := strings.Join(argv, " ")
	if !strings.Contains(joined, "--dangerously-skip-permissions") || strings.Contains(joined, "--permission-mode plan") {
		t.Fatalf("unexpected resolved WriteArgs: %v", argv)
	}
	// argv[0] is the harness binary: s42-entrypoint execs argv directly.
	if len(argv) < 2 || argv[0] != "claude" || argv[1] != "-p" {
		t.Fatalf("resolved WriteArgs must start with the harness binary, got %v", argv)
	}

	// DraftProfile unconditionally refuses agentic or cost_control fields.
	draftJSON := `{"name":"mytool","binaries":["mytool"],"args":["-p","{model}"],"model_required":true,"read_only":["-p"],"input":{"format":"stdin"},"output":{"format":"text"},"cost_control":"PREPAID_QUOTA","agentic":{"harness":"claude","write_args":["-p","--model","{model}","--output-format","json","--dangerously-skip-permissions","--no-session-persistence","--disable-slash-commands","--strict-mcp-config"]}}`
	fakeAdapter := &Adapter{
		timeout: time.Minute,
	}
	_ = fakeAdapter
	if _, err := parseDraftedProfile([]byte(draftJSON)); err == nil {
		t.Fatal("expected DraftProfile parser to reject agentic/cost_control in drafted profile")
	}
	_ = context.Background()
}

func TestClimodelAdapterRefusesAgenticMode(t *testing.T) {
	if _, err := New(Config{
		RunAsUser:    "summa42-model",
		Binary:       "sh",
		Timeout:      time.Minute,
		Profile:      "claude",
		ProfileModel: "claude-sonnet-4-5",
		Agentic:      true,
	}); err == nil {
		t.Fatal("expected host climodel.New to fail closed when Config.Agentic is true")
	}
}
