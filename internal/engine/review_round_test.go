package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// roundFeedback is the first review's feedback. A re-review's task file has to
// carry it verbatim, including the trailing newline.
const roundFeedback = "1. Severity: Minor\nFile: latch.go:12\nIssue: the comparison is off by one\n"

func verdictJSON(verdict, feedback string) string {
	return fmt.Sprintf(`{"verdict":%q,"feedback":%q}`, verdict, feedback)
}

func prPointer(branch string, n int) string {
	return fmt.Sprintf("## PR under review\n\nPR #%d on branch %s. Read the changes with `gh pr diff %d`.", n, branch, n)
}

func branchPointer(branch, base string) string {
	return fmt.Sprintf("## Change under review\n\nThere is no pull request. The work is the commits on %s that are not on origin/%s. Read it with `git diff origin/%s...HEAD` and `git log origin/%s..HEAD`. Use those wherever the rubric says `gh pr view`, `gh pr diff` or `gh pr checks`. There are no CI results, so build and run the tests yourself.",
		branch, base, base, base)
}

func testRubric(t *testing.T, e *Engine) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.configDir, "prompts/review.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// reviewFileBody is the task file main writes: rubric, change pointer, task
// text. feedback adds the previous-round section between the pointer and the
// task; empty feedback is the file with no such section.
func reviewFileBody(rubric, pointer, feedback string) string {
	change := pointer
	if feedback != "" {
		change += "\n\n" + PreviousRoundHeading + "\n\n" + feedback
	}
	return fmt.Sprintf("%s\n\n%s\n\n## Task under review\n\n# %s\n\n%s\n",
		rubric, change, "Test", "Body")
}

func readReviewFile(t *testing.T, b *fakeBackend) string {
	t.Helper()
	rev := spawnsOf(b, "reviewer")
	if len(rev) == 0 {
		t.Fatal("no reviewer spawn")
	}
	body, err := os.ReadFile(rev[len(rev)-1].TaskFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The first review of a drive has no previous round, and the task file is the
// one main writes for the same rubric, pointer, and task text.
func TestReviewRound_FirstReviewMatchesUnchangedFile(t *testing.T) {
	for _, art := range []string{"pr", "branch"} {
		t.Run(art, func(t *testing.T) {
			st := newStore(t)
			b := fullLoopBackend()
			b.verdictOnSpawn = map[string]string{"reviewer": verdictJSON("request_changes", roundFeedback)}
			var e *Engine
			var task *store.Task
			var pointer string
			if art == "pr" {
				e = newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}}, 5*time.Second)
				task = seedPROpen(t, st, 42)
				pointer = prPointer(task.Branch, 42)
			} else {
				e = newBranchEngine(t, st, b, errFindPR{&fakeGH{}}, &fakeGit{heads: []string{"aaa"}})
				task = seedNoPR(t, st, "pr_open", "")
				pointer = branchPointer(task.Branch, e.base)
			}
			e.goal = "changes_requested"

			final, err := e.drive(context.Background(), task)
			if err != nil {
				t.Fatalf("drive: %v", err)
			}
			if final != "changes_requested" {
				t.Fatalf("final = %q, want changes_requested", final)
			}
			if len(spawnsOf(b, "reviewer")) != 1 {
				t.Fatalf("reviewer spawns = %d, want 1", len(spawnsOf(b, "reviewer")))
			}
			got := readReviewFile(t, b)
			want := reviewFileBody(testRubric(t, e), pointer, "")
			if got != want {
				t.Fatalf("first review file =\n%s\nwant\n%s", got, want)
			}
			if strings.Contains(got, PreviousRoundHeading) {
				t.Fatalf("first review contains %s:\n%s", PreviousRoundHeading, got)
			}
		})
	}
}

// Driving pr_open -> changes_requested -> pr_open puts the first review's
// feedback under the previous-round heading, before the task text. The same
// holds when the artifact is the local branch.
func TestReviewRound_SecondReviewQuotesPreviousFeedback(t *testing.T) {
	for _, art := range []string{"pr", "branch"} {
		t.Run(art, func(t *testing.T) {
			st := newStore(t)
			b := fullLoopBackend()
			rounds := 0
			b.verdictOnSpawn = map[string]string{"reviewer": verdictJSON("approve", "")}
			b.verdictWrite = func(path, body string) error {
				rounds++
				if rounds == 1 {
					body = verdictJSON("request_changes", roundFeedback)
				}
				return os.WriteFile(path, []byte(body), 0o644)
			}
			var e *Engine
			var task *store.Task
			var pointer string
			if art == "pr" {
				gh := &fakeGH{
					pr:      &github.PR{Number: 42, State: "OPEN"},
					headSeq: []string{"sha-as-reviewed", "sha-after-fix"},
				}
				e = newEngine(t, st, b, gh, 5*time.Second)
				task = seedPROpen(t, st, 42)
				pointer = prPointer(task.Branch, 42)
			} else {
				e = newBranchEngine(t, st, b, errFindPR{&fakeGH{}}, &fakeGit{ahead: 1, heads: []string{"aaa", "bbb"}})
				task = seedNoPR(t, st, "pr_open", "")
				pointer = branchPointer(task.Branch, e.base)
			}
			e.goal = "approved"

			final, err := e.drive(context.Background(), task)
			if err != nil {
				t.Fatalf("drive: %v", err)
			}
			if final != "approved" {
				t.Fatalf("final = %q, want approved", final)
			}
			if len(spawnsOf(b, "reviewer")) != 2 {
				t.Fatalf("reviewer spawns = %d, want 2", len(spawnsOf(b, "reviewer")))
			}
			got := readReviewFile(t, b)
			want := reviewFileBody(testRubric(t, e), pointer, roundFeedback)
			if got != want {
				t.Fatalf("second review file =\n%s\nwant\n%s", got, want)
			}
			head := strings.Index(got, PreviousRoundHeading)
			taskAt := strings.Index(got, "## Task under review")
			if head < 0 || taskAt < 0 || head > taskAt {
				t.Fatalf("%s is not before the task text:\n%s", PreviousRoundHeading, got)
			}
		})
	}
}

// scriptedFindPR returns a fixed sequence of FindPR results. The last entry
// repeats, so a drive that looks up one more time than the test counted still
// sees a deliberate value.
type scriptedFindPR struct {
	*fakeGH
	seq []*github.PR
	n   int
}

func (s *scriptedFindPR) FindPR(context.Context, string, string) (*github.PR, error) {
	s.note("find")
	if s.n >= len(s.seq) {
		return s.seq[len(s.seq)-1], nil
	}
	pr := s.seq[s.n]
	s.n++
	return pr, nil
}

// A drive that already used one rework round, once stopped and re-driven, has
// a first review with no previous round. The earlier feedback is still in the
// audit; the redrive row is what puts it outside this drive.
func TestReviewRound_RedriveStartsClean(t *testing.T) {
	st := newStore(t)
	b := fullLoopBackend()
	reviewers := 0
	b.verdictOnSpawn = map[string]string{
		"reviewer": verdictJSON("approve", ""),
		"triager":  verdictJSON("accept", ""),
	}
	b.verdictWrite = func(path, body string) error {
		if strings.Contains(body, `"accept"`) {
			return os.WriteFile(path, []byte(body), 0o644)
		}
		reviewers++
		switch reviewers {
		case 1:
			body = verdictJSON("request_changes", roundFeedback)
		case 2:
			body = verdictJSON("escalate", "")
		default:
			body = verdictJSON("approve", "")
		}
		return os.WriteFile(path, []byte(body), 0o644)
	}
	open := &github.PR{Number: 42, State: "OPEN"}
	gh := &scriptedFindPR{
		fakeGH: &fakeGH{headSeq: []string{"sha-as-reviewed", "sha-after-fix"}},
		// First drive's rework gate, the redrive's "no open PR" check, then the
		// new drive's implementing gate.
		seq: []*github.PR{open, nil, open},
	}
	e := newEngine(t, st, b, gh, 5*time.Second)
	e.goal = "approved"
	task := seedPROpen(t, st, 42)

	final, err := e.drive(context.Background(), task)
	if err != nil {
		t.Fatalf("drive: %v", err)
	}
	if final != "escalated" {
		t.Fatalf("final = %q, want escalated", final)
	}
	rows := auditFor(t, st, task.ID)
	noted := false
	for _, r := range rows {
		if r.Note == roundFeedback {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("first drive did not record the review feedback: %+v", rows)
	}

	final, err = e.Run(context.Background(), task.Key)
	if err != nil {
		t.Fatalf("redrive: %v", err)
	}
	if final != "approved" {
		t.Fatalf("after redrive final = %q, want approved", final)
	}
	rows = auditFor(t, st, task.ID)
	if !hasAudit(rows, "escalated", "intake", "operator.redrive", "") {
		t.Fatalf("missing operator.redrive: %+v", rows)
	}
	if len(spawnsOf(b, "reviewer")) != 3 {
		t.Fatalf("reviewer spawns = %d, want 3 (two in the first drive, one after redrive)", len(spawnsOf(b, "reviewer")))
	}
	got := readReviewFile(t, b)
	want := reviewFileBody(testRubric(t, e), prPointer(task.Branch, 42), "")
	if got != want {
		t.Fatalf("first review after redrive =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, roundFeedback) || strings.Contains(got, PreviousRoundHeading) {
		t.Fatalf("redriven review still carries the previous drive:\n%s", got)
	}
}

// The previous-round note is the most recent non-empty one that left the
// state the reviewer is spawned in, and only from rows after the latest
// operator.redrive. Seeded rows, no verdict file: the text comes from the audit.
func TestReviewerTask_PreviousRoundSelection(t *testing.T) {
	const keep = "fix the latch"
	const newer = "fix the latch again"
	redrive := store.AuditEntry{FromState: "escalated", ToState: "intake", Trigger: "operator.redrive"}
	note := func(from, text string) store.AuditEntry {
		return store.AuditEntry{FromState: from, ToState: "changes_requested", Trigger: "agent.done", Result: "request_changes", Note: text}
	}
	tests := []struct {
		name string
		rows []store.AuditEntry
		want string
	}{
		{name: "no audit"},
		{name: "note from this state", rows: []store.AuditEntry{note("pr_open", keep)}, want: keep},
		{name: "empty note does not hide an earlier one", rows: []store.AuditEntry{note("pr_open", keep), note("pr_open", "")}, want: keep},
		{name: "most recent non-empty", rows: []store.AuditEntry{note("pr_open", keep), note("pr_open", newer)}, want: newer},
		{name: "other state ignored", rows: []store.AuditEntry{note("pr_open", keep), note("intake", "out of scope")}, want: keep},
		{name: "only another state", rows: []store.AuditEntry{note("intake", "out of scope")}},
		{name: "whitespace counts", rows: []store.AuditEntry{note("pr_open", " ")}, want: " "},
		{name: "redrive drops earlier notes", rows: []store.AuditEntry{note("pr_open", keep), redrive}},
		{name: "note after redrive counts", rows: []store.AuditEntry{note("pr_open", keep), redrive, note("pr_open", newer)}, want: newer},
		{name: "latest redrive wins", rows: []store.AuditEntry{redrive, note("pr_open", keep), redrive}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newStore(t)
			e := newEngine(t, st, &fakeBackend{}, &fakeGH{}, 5*time.Second)
			n := 42
			task := &store.Task{
				ID: "issue-5", Key: "5", Branch: "agent/issue-5",
				CurrentState: "pr_open", PRNumber: &n,
			}
			if err := st.CreateTask(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			for i, row := range tt.rows {
				row.TaskID = task.ID
				row.TS = time.Unix(int64(i+1), 0).UTC()
				if err := st.AppendAudit(context.Background(), row); err != nil {
					t.Fatal(err)
				}
			}

			path, _, err := e.reviewerTask(context.Background(), task, "review")
			if err != nil {
				t.Fatalf("reviewerTask: %v", err)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := reviewFileBody(testRubric(t, e), prPointer(task.Branch, n), tt.want)
			if string(body) != want {
				t.Fatalf("review file =\n%s\nwant\n%s", body, want)
			}
		})
	}
}
