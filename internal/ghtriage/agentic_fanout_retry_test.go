package ghtriage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/wake"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

// F61: every test drives fan-out through Implementer.Prepare.

// retryStep records each child sandbox run in runs.<index>, runs body with
// $child set, and by default commits the child's file.
func retryStep(body string) string {
	return `
      child=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      echo run >> "$STATE/runs.$child"
      commit() {
        mkdir -p "$ws_src/$(dirname "$1")"
        printf 'package x\n// %s\n' "$2" >> "$ws_src/$1"
        git -C "$ws_src" add "$1"
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "$2"
      }
` + body + `
      if [ "$child" = "0" ]; then commit pkg/alpha/a.go "child 0"; else commit pkg/beta/b.go "child 1"; fi
`
}

func retryStage(t *testing.T, body string, commands ...[]string) (*fanoutStage, *Implementer) {
	t.Helper()
	s := readyFanOutStageWithPlanPaths(t, fanoutTwoSubTasks(), retryStep(body), []string{"README.md", "pkg/alpha/a.go", "pkg/beta/b.go"}, commands...)
	return s, s.implementer(t, teb.NewWatcherRegistry(), 40*time.Millisecond)
}

func (s *fanoutStage) runs(t *testing.T, child string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.stateDir, "runs."+child))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "run")
}

func (s *fanoutStage) control(t *testing.T, name string, on bool) {
	t.Helper()
	path := filepath.Join(s.stateDir, name)
	var err error
	if on {
		err = os.WriteFile(path, nil, 0o600)
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (s *fanoutStage) taskState(t *testing.T, id domain.ID) domain.TaskState {
	t.Helper()
	task, err := s.f.execSvc.Task(s.f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task.State
}

func (s *fanoutStage) failures(t *testing.T, id domain.ID) []string {
	t.Helper()
	rows, err := s.f.store.DB().Query(`SELECT signature FROM attempt_failures WHERE task_id = ? ORDER BY rowid`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var signature string
		if err := rows.Scan(&signature); err != nil {
			t.Fatal(err)
		}
		out = append(out, signature)
	}
	return out
}

func mustFailPrepare(t *testing.T, s *fanoutStage, impl *Implementer, root string) error {
	t.Helper()
	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, root)
	if err == nil {
		t.Fatalf("Prepare passed, want a failure: %+v", res)
	}
	return err
}

func mustPassPrepare(t *testing.T, s *fanoutStage, impl *Implementer, root string) ImplementationResult {
	t.Helper()
	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, root)
	if err != nil || res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("Prepare: %+v %v", res, err)
	}
	return res
}

const failChild0 = `
      if [ "$child" = "0" ] && [ -f "$STATE/fail0" ]; then echo "child 0 fails" >&2; exit 9; fi
`

// child 0 waits for child 1's export, so child 1 is complete when child 0 fails.
const failChild0Late = `
      if [ "$child" = "0" ] && [ -f "$STATE/fail0" ]; then
        i=0; while [ ! -f "$STATE/export.done" ] && [ "$i" -lt 200 ]; do sleep 0.05; i=$((i+1)); done
        sleep 3; echo "child 0 fails" >&2; exit 9
      fi
`

func TestParentRetryReusesChildTasks(t *testing.T) {
	s, impl := retryStage(t, failChild0)
	s.control(t, "fail0", true)
	mustFailPrepare(t, s, impl, t.TempDir())
	first := fanoutChildIDs(t, s)
	if len(first) != 2 {
		t.Fatalf("children after the first attempt: %v", first)
	}
	s.control(t, "fail0", false)
	res := mustPassPrepare(t, s, impl, t.TempDir())
	if got := fanoutChildIDs(t, s); len(got) != 2 || res.ChildTaskIDs[0] != first[0] || res.ChildTaskIDs[1] != first[1] {
		t.Fatalf("children: %v then %v, result %v", first, got, res.ChildTaskIDs)
	}
	for _, id := range first {
		if got := s.taskState(t, id); got != domain.TaskSucceeded {
			t.Errorf("child %s is %s", id, got)
		}
	}
}

func TestChildResumesFromItsCheckpointOnParentRetry(t *testing.T) {
	s, impl := retryStage(t, `
      if [ "$child" = "0" ]; then
        if [ -f "$STATE/fail0" ]; then commit pkg/alpha/a.go "checkpointed"; sleep 3; exit 9; fi
        grep -o 'SUMMA42_CHECKPOINT_COMMIT=[0-9a-f]*' "$argsfile" > "$STATE/resumed" || true
        cp "$ws_src/pkg/alpha/a.go" "$STATE/resumed.a.go" || true
        if [ -f "$STATE/idle0" ]; then exit 0; fi
      fi
`)
	impl.agentic.CheckpointInterval = 100 * time.Millisecond
	s.control(t, "fail0", true)
	mustFailPrepare(t, s, impl, t.TempDir())
	child0 := fanoutChildIDs(t, s)[0]
	var want string
	if _, _, found, err := s.f.evidenceStore.FindByKind(s.f.ctx, KindAgenticCheckpoint, 128, func(_ evidence.EvidenceObject, raw []byte) bool {
		var rec AgenticCheckpointRecord
		if json.Unmarshal(raw, &rec) != nil || rec.TaskID != child0 {
			return false
		}
		want = rec.CheckpointSHA
		return true
	}); err != nil || !found {
		t.Fatalf("child 0 checkpoint: found=%v err=%v", found, err)
	}
	s.control(t, "fail0", false)

	// A resumed child that adds nothing is refused (F23).
	s.control(t, "idle0", true)
	mustFailPrepare(t, s, impl, t.TempDir())
	if got := s.taskState(t, child0); got != domain.TaskEligible {
		t.Fatalf("idle resumed child is %s, want ELIGIBLE", got)
	}
	resumed, _ := os.ReadFile(filepath.Join(s.stateDir, "resumed"))
	if strings.TrimSpace(string(resumed)) != "SUMMA42_CHECKPOINT_COMMIT="+want {
		t.Fatalf("child 0 resumed from %q, want %s", resumed, want)
	}
	if content, _ := os.ReadFile(filepath.Join(s.stateDir, "resumed.a.go")); !strings.Contains(string(content), "checkpointed") {
		t.Fatalf("the checkpointed change is not in the resumed workspace: %q", content)
	}
	s.control(t, "idle0", false)

	mustPassPrepare(t, s, impl, t.TempDir())
}

func TestChangedPlanGetsNewChildTasks(t *testing.T) {
	a, _ := json.Marshal(fanoutTwoSubTasks()[0])
	b, _ := json.Marshal(fanoutTwoSubTasks()[1])
	key := fanOutChildKey("task-1", 0, a)
	for name, other := range map[string]string{
		"parent": fanOutChildKey("task-2", 0, a), "index": fanOutChildKey("task-1", 1, a), "sub-task": fanOutChildKey("task-1", 0, b),
	} {
		if other == key {
			t.Errorf("a different %s keeps the key %s", name, key)
		}
	}
	if fanOutChildKey("task-1", 0, a) != key {
		t.Error("the key is not stable")
	}

	s, impl := retryStage(t, failChild0)
	s.control(t, "fail0", true)
	mustFailPrepare(t, s, impl, t.TempDir())
	// The stored tasks carry that key, so a changed sub-task cannot match them.
	for idx, id := range fanoutChildIDs(t, s) {
		task, err := s.f.execSvc.Task(s.f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(fanoutTwoSubTasks()[idx])
		if want := fanOutChildKey(s.parentTask.ID, idx, raw); task.IdempotencyKey != want {
			t.Errorf("child %d key %q, want %q", idx, task.IdempotencyKey, want)
		}
	}
}

func TestTerminalFanOutLeavesNoEligibleChild(t *testing.T) {
	s, impl := retryStage(t, failChild0)
	s.control(t, "fail0", true)
	var err error
	for attempt := 1; s.taskState(t, s.parentTask.ID) == domain.TaskEligible; attempt++ {
		c, getErr := s.f.cases.Get(s.f.ctx, s.c.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if c.State != workflowcase.Active {
			break
		}
		if attempt > maxTransientFailures {
			t.Fatalf("the parent is still retried after %d attempts: %v", attempt, err)
		}
		if attempt > 1 {
			for _, id := range fanoutChildIDs(t, s) {
				if got := s.taskState(t, id); got == domain.TaskCancelled {
					t.Fatalf("child %s cancelled while the parent can still run", id)
				}
			}
		}
		err = mustFailPrepare(t, s, impl, t.TempDir())
	}
	cancelled := 0
	for _, id := range fanoutChildIDs(t, s) {
		switch got := s.taskState(t, id); got {
		case domain.TaskCancelled:
			cancelled++
		case domain.TaskAwaitingVerification:
		default:
			t.Errorf("child %s is %s after the parent ended", id, got)
		}
	}
	if cancelled == 0 {
		t.Fatal("no child was cancelled")
	}
}

func TestSiblingCancellationIsNotAChildFailure(t *testing.T) {
	s, impl := retryStage(t, `
      if [ "$child" = "1" ]; then touch "$STATE/up1"; sleep 20; fi
      i=0; while [ ! -f "$STATE/up1" ] && [ "$i" -lt 200 ]; do sleep 0.05; i=$((i+1)); done
      rm -f "$STATE/up1"; exit 9
`)
	for range 2 {
		mustFailPrepare(t, s, impl, t.TempDir())
	}
	ids := fanoutChildIDs(t, s)
	own := s.failures(t, ids[0])
	if len(own) != 2 || own[0] == own[1] || !strings.HasPrefix(own[0], "child:") || !strings.HasSuffix(own[0], ":#1") || !strings.HasSuffix(own[1], ":#2") {
		t.Errorf("child 0 failures: %v, want two numbered ones", own)
	}
	if got := s.failures(t, ids[1]); len(got) != 0 || s.runs(t, "1") != 2 {
		t.Errorf("child 1 failures: %v after %d runs, want none after 2", got, s.runs(t, "1"))
	}
	for _, id := range ids {
		if got := s.taskState(t, id); got == domain.TaskBlocked || got == domain.TaskExecuting {
			t.Errorf("child %s is %s", id, got)
		}
	}
}

// finishedChildStage leaves child 1 completed and child 0 failed.
func finishedChildStage(t *testing.T) (*fanoutStage, *Implementer, []domain.ID) {
	t.Helper()
	s, impl := retryStage(t, failChild0Late)
	s.control(t, "fail0", true)
	root := t.TempDir()
	mustFailPrepare(t, s, impl, root)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	ids := fanoutChildIDs(t, s)
	if got := s.taskState(t, ids[1]); got != domain.TaskAwaitingVerification {
		t.Fatalf("child 1 is %s, want AWAITING_VERIFICATION", got)
	}
	s.control(t, "fail0", false)
	return s, impl, ids
}

func TestFinishedChildReusedFromBundle(t *testing.T) {
	s, impl, ids := finishedChildStage(t)
	res := mustPassPrepare(t, s, impl, t.TempDir())
	if got := s.runs(t, "1"); got != 1 {
		t.Errorf("child 1 ran %d times, want 1", got)
	}
	if got := strings.Join(res.Record.ChangedPaths, ","); got != "pkg/alpha/a.go,pkg/beta/b.go" {
		t.Errorf("merged paths: %s", got)
	}
	for _, id := range ids {
		if got := s.taskState(t, id); got != domain.TaskSucceeded {
			t.Errorf("child %s is %s", id, got)
		}
	}
}

func TestTamperedChildBundleFailsParent(t *testing.T) {
	s, impl, ids := finishedChildStage(t)
	child, err := s.f.execSvc.Task(s.f.ctx, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	obj, _, found, err := s.f.evidenceStore.FindBySubject(s.f.ctx, KindAgenticChildCandidate, string(child.CurrentAttemptID))
	if err != nil || !found {
		t.Fatalf("child record: %v %v", found, err)
	}
	// Point the child's record at another record that names a different tree.
	_, raw, err := s.f.evidenceStore.Get(s.f.ctx, obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	var rec childCandidateRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec.Candidate.TreeSHA = strings.Repeat("0", 40)
	forged, _ := json.Marshal(rec)
	forgedObj, err := s.f.evidenceStore.Put(s.f.ctx, strings.NewReader(string(forged)), evidence.Metadata{Kind: KindAgenticChildCandidate, MediaType: "application/json"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.f.store.DB().Exec(`UPDATE evidence_subjects SET evidence_id = ? WHERE kind = ? AND subject_id = ?`, forgedObj.ID, KindAgenticChildCandidate, child.CurrentAttemptID); err != nil {
		t.Fatal(err)
	}
	err = mustFailPrepare(t, s, impl, t.TempDir())
	if !strings.Contains(err.Error(), "does not match") || failureClass(err) != "validation" {
		t.Fatalf("error: %v (class %s)", err, failureClass(err))
	}
	if s.runs(t, "0") != 1 || s.runs(t, "1") != 1 {
		t.Fatalf("a sandbox started: child 0 ran %d times, child 1 %d", s.runs(t, "0"), s.runs(t, "1"))
	}
}

func TestChildWithLiveLeaseMakesParentBusy(t *testing.T) {
	s, impl := retryStage(t, failChild0)
	s.control(t, "fail0", true)
	mustFailPrepare(t, s, impl, t.TempDir())
	s.control(t, "fail0", false)
	child0 := fanoutChildIDs(t, s)[0]
	if _, err := s.f.execSvc.StartAttempt(s.f.ctx, child0, "github-issue-agentic-child", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	before, runs := len(s.failures(t, s.parentTask.ID)), s.runs(t, "0")
	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
	if err != nil || !res.Busy {
		t.Fatalf("Prepare: %+v %v, want Busy", res, err)
	}
	if len(s.failures(t, s.parentTask.ID)) != before || s.runs(t, "0") != runs || s.taskState(t, s.parentTask.ID) != domain.TaskEligible {
		t.Fatalf("parent is %s with failures %v", s.taskState(t, s.parentTask.ID), s.failures(t, s.parentTask.ID))
	}
	// The crashed Attempt's lease runs out and the work goes on.
	s.f.clock.Advance(10*time.Minute + time.Second)
	if _, err := wake.New(s.f.store, s.f.clock, nil).RecoverExpiredLeases(s.f.ctx); err != nil {
		t.Fatal(err)
	}
	mustPassPrepare(t, s, impl, t.TempDir())
}

func TestChildAttemptEndsWhenEvidenceStoreFails(t *testing.T) {
	s, impl := retryStage(t, "")
	if _, err := s.f.store.DB().Exec(`CREATE TRIGGER no_child_bundle BEFORE INSERT ON evidence_objects WHEN NEW.kind = '` + KindAgenticChildBundle + `' BEGIN SELECT RAISE(ABORT, 'no room'); END`); err != nil {
		t.Fatal(err)
	}
	if err := mustFailPrepare(t, s, impl, t.TempDir()); !strings.Contains(err.Error(), "no room") {
		t.Fatalf("error: %v", err)
	}
	for _, id := range fanoutChildIDs(t, s) {
		if got := s.taskState(t, id); got != domain.TaskEligible {
			t.Errorf("child %s is %s, want ELIGIBLE", id, got)
		}
	}
	if _, err := s.f.store.DB().Exec(`DROP TRIGGER no_child_bundle`); err != nil {
		t.Fatal(err)
	}
	mustPassPrepare(t, s, impl, t.TempDir())
}

func TestRecoverRetiresChildrenOfSupersededParent(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *fanoutStage)
	}{
		{"newer revision", func(t *testing.T, s *fanoutStage) { s.f.registerNewerRevision(t) }},
		{"case held", func(t *testing.T, s *fanoutStage) {
			if err := moveCase(context.Background(), s.f.cases, s.c, workflow.Unknown, "test-hold", s.planObj); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, impl := retryStage(t, failChild0)
			s.control(t, "fail0", true)
			mustFailPrepare(t, s, impl, t.TempDir())
			child0 := fanoutChildIDs(t, s)[0]
			if n, err := RetireFanOutChildren(s.f.ctx, s.f.cases, s.f.execSvc, "", ""); err != nil || n != 0 {
				t.Fatalf("a live parent lost %d children: %v", n, err)
			}
			tc.end(t, s)
			if n, err := RetireFanOutChildren(s.f.ctx, s.f.cases, s.f.execSvc, "", "project-other"); err != nil || n == 0 {
				t.Fatalf("a Project pass retires project-less children too: %d %v", n, err)
			}
			if got := s.taskState(t, child0); got != domain.TaskCancelled {
				t.Fatalf("child 0 is %s", got)
			}
		})
	}
}
