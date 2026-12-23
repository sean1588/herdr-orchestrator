package engine

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/exec"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// The feedback text an approving review left in the last batch. The audit row
// has to carry it exactly; on main the column does not exist and this fails.
const nitFeedback = "- Severity: Nit ..."

func TestDecisionAudit_RecordsFeedback(t *testing.T) {
	tests := []struct {
		name, state, role, verdict, from, to, goal, feedback string
		pr                                                   int
	}{
		{
			name: "approve", state: "pr_open", role: "reviewer", verdict: "approve",
			from: "pr_open", to: "approved", goal: "approved", feedback: nitFeedback, pr: 42,
		},
		{
			name: "request_changes", state: "pr_open", role: "reviewer", verdict: "request_changes",
			from: "pr_open", to: "changes_requested", goal: "changes_requested",
			feedback: "fix the off-by-one", pr: 42,
		},
		{
			name: "triage reject", state: "intake", role: "triager", verdict: "reject",
			from: "intake", to: "closed", goal: "merged", feedback: "out of scope",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newStore(t)
			b := agentDoneBackend()
			b.verdictOnSpawn = map[string]string{
				tt.role: fmt.Sprintf(`{"verdict":%q,"feedback":%q}`, tt.verdict, tt.feedback),
			}
			e := newEngine(t, st, b, &fakeGH{}, 5*time.Second)
			e.goal = tt.goal
			task := &store.Task{
				ID: "issue-5", Key: "5", Branch: "agent/issue-5", CurrentState: tt.state,
			}
			if tt.pr != 0 {
				n := tt.pr
				task.PRNumber = &n
			}
			if err := st.CreateTask(context.Background(), task); err != nil {
				t.Fatal(err)
			}

			final, err := e.drive(context.Background(), task)
			if err != nil {
				t.Fatalf("drive: %v", err)
			}
			if final != tt.to {
				t.Fatalf("final = %q, want %q", final, tt.to)
			}
			if got := auditNote(t, auditFor(t, st, task.ID), tt.from, tt.to, "agent.done", tt.verdict); got != tt.feedback {
				t.Errorf("note = %q, want %q", got, tt.feedback)
			}
		})
	}
}

// Rows that do not come from a decision carry an empty note: a gate result,
// a timeout, an operator cancel, and an operator redrive. The gate case keeps
// a verdict file on disk on purpose — the review that requested changes is
// still there when the implementer finishes — so a note read that ignored
// "this state evaluates a decision" would copy it onto the gate row.
func TestDecisionAudit_NonDecisionRowsHaveEmptyNote(t *testing.T) {
	t.Run("gate", func(t *testing.T) {
		st := newStore(t)
		b := &fakeBackend{pane: "w1:p1", events: []exec.Event{
			{PaneID: "w1:p1", State: exec.StateWorking},
			{PaneID: "w1:p1", State: exec.StateDone},
		}}
		e := newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}}, 5*time.Second)
		e.goal = "pr_open"
		if _, err := e.Run(context.Background(), "7"); err != nil {
			t.Fatal(err)
		}
		if got := auditNote(t, auditFor(t, st, "issue-7"), "implementing", "pr_open", "agent.done", "pass"); got != "" {
			t.Errorf("gate note = %q, want empty", got)
		}
	})

	t.Run("gate with a stale verdict", func(t *testing.T) {
		st := newStore(t)
		b := &fakeBackend{pane: "w1:p1", events: []exec.Event{
			{PaneID: "w1:p1", State: exec.StateWorking},
			{PaneID: "w1:p1", State: exec.StateDone},
		}}
		gh := &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}, headSHA: "sha-after-fix"}
		e := newEngine(t, st, b, gh, 5*time.Second)
		e.goal = "pr_open"
		task := seedAt(t, st, "changes_requested", 42, nil)
		task.StateEntryHead = "sha-as-reviewed"
		if err := st.UpdateTask(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		writeVerdict(t, e.taskDir, task.ID, `{"verdict":"request_changes","feedback":"`+nitFeedback+`"}`)

		if _, err := e.drive(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		if got := auditNote(t, auditFor(t, st, task.ID), "changes_requested", "pr_open", "agent.done", "pass"); got != "" {
			t.Errorf("gate note = %q, want empty; the stale verdict must not be copied", got)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		st := newStore(t)
		b := &fakeBackend{pane: "w1:p1"}
		e := newEngine(t, st, b, &fakeGH{}, 10*time.Millisecond)
		if _, err := e.Run(context.Background(), "12"); err != nil {
			t.Fatal(err)
		}
		if got := auditNote(t, auditFor(t, st, "issue-12"), "implementing", "escalated", "timeout", ""); got != "" {
			t.Errorf("timeout note = %q, want empty", got)
		}
	})

	t.Run("operator.cancel", func(t *testing.T) {
		st := newStore(t)
		b := &fakeBackend{pane: "w1:p1"}
		e := newEngine(t, st, b, &fakeGH{}, 5*time.Second)
		bg := context.Background()
		if err := st.CreateTask(bg, &store.Task{
			ID: "issue-7", Key: "7", Repo: "owner/repo",
			Branch: "agent/issue-7", CurrentState: "implementing",
		}); err != nil {
			t.Fatal(err)
		}
		task, _ := st.GetTask(bg, "issue-7")
		ctx, cancel := context.WithCancelCause(bg)
		done := make(chan struct{})
		go func() {
			_, _ = e.drive(ctx, task)
			close(done)
		}()
		time.Sleep(50 * time.Millisecond)
		cancel(ErrOperatorCancel)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("drive did not return after cancel")
		}
		if got := auditNote(t, auditFor(t, st, "issue-7"), "implementing", CancelState, "operator.cancel", ""); got != "" {
			t.Errorf("cancel note = %q, want empty", got)
		}
	})

	t.Run("operator.redrive", func(t *testing.T) {
		st := newStore(t)
		b := &fakeBackend{pane: "w0:p9", resolve: true, spawnErr: fmt.Errorf("spawn halted by test")}
		e := newEngine(t, st, b, &fakeGH{}, 5*time.Second)
		if err := st.CreateTask(context.Background(), &store.Task{
			ID: "issue-9", Key: "9", Repo: "owner/repo", Branch: "agent/issue-9",
			CurrentState: CancelState, PaneID: "w0:p9", PaneSpawnState: "intake",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Run(context.Background(), "9"); err == nil {
			t.Fatal("run: want the test's spawn error, got nil")
		}
		if got := auditNote(t, auditFor(t, st, "issue-9"), CancelState, "intake", "operator.redrive", ""); got != "" {
			t.Errorf("redrive note = %q, want empty", got)
		}
	})
}

// The decision is evaluated, then the drive records the note from a second
// read of the same file. That second read failing must not fail the drive:
// the branch was already chosen, and the row is stored with an empty note.
func TestDecisionAudit_UnreadableVerdictDoesNotFailTheDrive(t *testing.T) {
	st := newStore(t)
	b := agentDoneBackend()
	b.verdictOnSpawn = map[string]string{
		"reviewer": fmt.Sprintf(`{"verdict":"approve","feedback":%q}`, nitFeedback),
	}
	// The two reads are back-to-back on the drive goroutine, so the file has
	// to change while the first read is still blocked in it. A FIFO does that:
	// the writer closes only after the path has been replaced, and the second
	// open then fails.
	b.verdictWrite = func(path, body string) error {
		if err := syscall.Mkfifo(path, 0o644); err != nil {
			return err
		}
		go func() {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return
			}
			defer f.Close()
			_, _ = f.Write([]byte(body))
			_ = os.Remove(path)
			if err := os.Mkdir(path, 0o755); err != nil {
				_ = os.WriteFile(path, []byte("x"), 0o600)
				_ = os.Chmod(path, 0)
			}
		}()
		return nil
	}
	e := newEngine(t, st, b, &fakeGH{}, 5*time.Second)
	e.goal = "approved"
	var buf bytes.Buffer
	e.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	task := seedPROpen(t, st, 42)

	final, err := e.drive(context.Background(), task)
	if err != nil {
		t.Fatalf("drive: %v", err)
	}
	if final != "approved" {
		t.Fatalf("final = %q, want approved", final)
	}
	if got := auditNote(t, auditFor(t, st, task.ID), "pr_open", "approved", "agent.done", "approve"); got != "" {
		t.Errorf("note = %q, want empty", got)
	}
	if !bytes.Contains(buf.Bytes(), []byte("verdict unreadable")) {
		t.Errorf("expected a warning about the unreadable verdict; logs: %q", buf.String())
	}
}

func auditNote(t *testing.T, rows []store.AuditEntry, from, to, trigger, result string) string {
	t.Helper()
	for _, r := range rows {
		if r.FromState == from && r.ToState == to && r.Trigger == trigger && r.Result == result {
			return r.Note
		}
	}
	t.Fatalf("no audit %s -> %s (%s/%q) in %+v", from, to, trigger, result, rows)
	return ""
}
