package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// branchStopSnapshot is the shipped pipeline halted before a pull request.
func branchStopSnapshot(t *testing.T) string {
	t.Helper()
	s := shippedConfig(t)
	out := strings.Replace(s, "dry_run: true", "stop_after: branch", 1)
	if out == s {
		t.Fatal("fixture has no dry_run: true to replace")
	}
	return out
}

// promoteEngine drives against a live config that would merge. The task's own
// snapshot is what must withhold the PR and, after promotion, the merge.
func promoteEngine(t *testing.T, st *store.Store, gh *fakeGH, g *fakeGit) *Engine {
	t.Helper()
	e := newEngine(t, st, &fakeBackend{}, gh, 30*time.Minute)
	e.wf.Policies.StopAfter = config.StopAtMerge
	e.wf.Policies.DryRun = nil
	e.git = g
	e.bindDelivery()
	return e
}

func seedHalt(t *testing.T, st *store.Store, key, state string, pr *int) {
	t.Helper()
	task := &store.Task{
		ID: TaskID(key), Key: key, Branch: branchName(key),
		CurrentState: state, PRNumber: pr,
		WorkflowSnapshot: branchStopSnapshot(t),
	}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
}

func TestPromote_OpenPR_PendingChecksBlock(t *testing.T) {
	st := newStore(t)
	pending := &github.PRStatus{
		State: "OPEN", ChecksTotal: 1, ChecksPending: 1,
		ApprovedReviews: 1, Mergeable: "MERGEABLE",
	}
	gh := &fakeGH{status: pending, created: &github.PR{Number: 77, State: "OPEN"}}
	g := &fakeGit{}
	e := promoteEngine(t, st, gh, g)
	seedHalt(t, st, "5", "approved", nil)

	final, err := e.Promote(context.Background(), "5")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if final != "blocked_on_gate" {
		t.Fatalf("final = %q, want blocked_on_gate", final)
	}
	if got := g.ops; len(got) != 1 || got[0] != "push /repo agent/issue-5" {
		t.Errorf("git ops = %v, want one push of agent/issue-5", got)
	}
	if len(gh.creates) != 1 || gh.creates[0] != (prCreate{"/repo", "agent/issue-5", "main"}) {
		t.Errorf("CreatePR calls = %+v, want one for agent/issue-5 onto main", gh.creates)
	}
	if gh.merges != 0 {
		t.Errorf("Merge calls = %d, want 0", gh.merges)
	}
	task, err := st.GetTask(context.Background(), "issue-5")
	if err != nil {
		t.Fatal(err)
	}
	if task.PRNumber == nil || *task.PRNumber != 77 {
		t.Errorf("PRNumber = %v, want 77", task.PRNumber)
	}
	if task.CurrentState != "blocked_on_gate" {
		t.Errorf("state = %q, want blocked_on_gate", task.CurrentState)
	}
	rows := auditFor(t, st, task.ID)
	if !hasAudit(rows, "approved", "approved", "operator.promote", "pr_opened") {
		t.Errorf("missing operator.promote/pr_opened audit: %+v", rows)
	}
	withheld, err := e.Withheld(task)
	if err != nil {
		t.Fatal(err)
	}
	if withheld != "" {
		t.Errorf("Withheld = %q, want empty once the PR is open", withheld)
	}
}

func TestPromote_OpenPR_GatesPassHaltBeforeMerge(t *testing.T) {
	st := newStore(t)
	gh := &fakeGH{status: greenStatus(), created: &github.PR{Number: 77, State: "OPEN"}}
	g := &fakeGit{}
	e := promoteEngine(t, st, gh, g)
	seedHalt(t, st, "5", "approved", nil)

	final, err := e.Promote(context.Background(), "5")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if final != "merging" {
		t.Fatalf("final = %q, want merging", final)
	}
	if gh.merges != 0 {
		t.Errorf("Merge calls = %d, want 0", gh.merges)
	}
	if len(g.ops) != 1 || len(gh.creates) != 1 {
		t.Errorf("push ops %v, creates %+v, want one of each", g.ops, gh.creates)
	}
	task, err := st.GetTask(context.Background(), "issue-5")
	if err != nil {
		t.Fatal(err)
	}
	if task.PRNumber == nil || *task.PRNumber != 77 {
		t.Errorf("PRNumber = %v, want 77", task.PRNumber)
	}
	rows := auditFor(t, st, task.ID)
	if !hasAudit(rows, "approved", "approved", "operator.promote", "pr_opened") {
		t.Errorf("missing operator.promote/pr_opened audit: %+v", rows)
	}
	if !hasAudit(rows, "merging", "merging", "dry_run", "would_merge") {
		t.Errorf("missing dry_run/would_merge audit: %+v", rows)
	}
	withheld, err := e.Withheld(task)
	if err != nil {
		t.Fatal(err)
	}
	if withheld != "merge" {
		t.Errorf("Withheld = %q, want merge", withheld)
	}
}

func TestPromote_ExistingPRSkipsPushAndCreate(t *testing.T) {
	st := newStore(t)
	pending := &github.PRStatus{
		State: "OPEN", ChecksTotal: 1, ChecksPending: 1,
		ApprovedReviews: 1, Mergeable: "MERGEABLE",
	}
	gh := &fakeGH{
		pr:     &github.PR{Number: 15, State: "OPEN"},
		status: pending,
	}
	g := &fakeGit{}
	e := promoteEngine(t, st, gh, g)
	seedHalt(t, st, "5", "approved", nil)

	final, err := e.Promote(context.Background(), "5")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if final != "blocked_on_gate" {
		t.Fatalf("final = %q, want blocked_on_gate", final)
	}
	if len(g.ops) != 0 || len(gh.creates) != 0 {
		t.Errorf("git ops %v, creates %+v, want neither push nor create", g.ops, gh.creates)
	}
	task, err := st.GetTask(context.Background(), "issue-5")
	if err != nil {
		t.Fatal(err)
	}
	if task.PRNumber == nil || *task.PRNumber != 15 {
		t.Errorf("PRNumber = %v, want 15", task.PRNumber)
	}
	rows := auditFor(t, st, task.ID)
	if !hasAudit(rows, "approved", "approved", "operator.promote", "pr_opened") {
		t.Errorf("missing operator.promote/pr_opened audit: %+v", rows)
	}
}

func TestPromote_RefusesWithoutTouchingGitOrGitHub(t *testing.T) {
	pr := 42
	tests := []struct {
		name string
		key  string
		seed bool
		st   string
		pr   *int
		want string
	}{
		{
			name: "halted before the merge",
			key:  "5", seed: true, st: "merging", pr: &pr,
			want: "task 5 is halted before the merge; merge PR #42 yourself",
		},
		{
			name: "in flight",
			key:  "6", seed: true, st: "implementing",
			want: "task 6 is not waiting on a withheld step (state implementing)",
		},
		{
			name: "unknown key",
			key:  "99",
			want: "unknown task 99",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			gh := &fakeGH{}
			g := &fakeGit{}
			e := promoteEngine(t, st, gh, g)
			if tc.seed {
				seedHalt(t, st, tc.key, tc.st, tc.pr)
			}
			_, err := e.Promote(context.Background(), tc.key)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if len(g.ops) != 0 || len(gh.calls) != 0 {
				t.Errorf("git ops %v, github calls %v, want none", g.ops, gh.calls)
			}
		})
	}
}

func TestPromote_PushOrCreateFailureLeavesTheHalt(t *testing.T) {
	pushErr := errors.New("push rejected")
	createErr := errors.New("create rejected")
	tests := []struct {
		name      string
		pushErr   error
		createErr error
	}{
		{name: "push", pushErr: pushErr},
		{name: "create", createErr: createErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			pending := &github.PRStatus{
				State: "OPEN", ChecksTotal: 1, ChecksPending: 1,
				ApprovedReviews: 1, Mergeable: "MERGEABLE",
			}
			gh := &fakeGH{
				status:    pending,
				createErr: tc.createErr,
				created:   &github.PR{Number: 77, State: "OPEN"},
			}
			g := &fakeGit{pushErr: tc.pushErr}
			e := promoteEngine(t, st, gh, g)
			seedHalt(t, st, "5", "approved", nil)

			_, err := e.Promote(context.Background(), "5")
			cause := tc.pushErr
			if cause == nil {
				cause = tc.createErr
			}
			if !errors.Is(err, cause) {
				t.Fatalf("first Promote err = %v, want %v", err, cause)
			}
			task, err := st.GetTask(context.Background(), "issue-5")
			if err != nil {
				t.Fatal(err)
			}
			if task.PRNumber != nil {
				t.Errorf("PRNumber = %v, want none", task.PRNumber)
			}
			if task.CurrentState != "approved" {
				t.Errorf("state = %q, want approved", task.CurrentState)
			}
			rows := auditFor(t, st, task.ID)
			if hasAudit(rows, "approved", "approved", "operator.promote", "pr_opened") {
				t.Errorf("failure recorded operator.promote: %+v", rows)
			}

			g.pushErr = nil
			gh.createErr = nil
			final, err := e.Promote(context.Background(), "5")
			if err != nil {
				t.Fatalf("second Promote: %v", err)
			}
			if final != "blocked_on_gate" {
				t.Fatalf("final = %q, want blocked_on_gate", final)
			}
			task, err = st.GetTask(context.Background(), "issue-5")
			if err != nil {
				t.Fatal(err)
			}
			if task.PRNumber == nil || *task.PRNumber != 77 {
				t.Errorf("PRNumber = %v, want 77", task.PRNumber)
			}
			rows = auditFor(t, st, task.ID)
			if !hasAudit(rows, "approved", "approved", "operator.promote", "pr_opened") {
				t.Errorf("missing operator.promote/pr_opened audit: %+v", rows)
			}
		})
	}
}
