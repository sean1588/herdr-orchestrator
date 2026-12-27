package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/exec"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// fakeGit is a git.Local whose branch head walks heads (the last entry repeats)
// and whose commit count is a fixed ahead.
type fakeGit struct {
	ahead    int
	aheadErr error
	heads    []string
	headN    int
	headErr  error
	pushErr  error
	ops      []string
}

func (g *fakeGit) BranchHead(context.Context, string, string) (string, error) {
	g.ops = append(g.ops, "head")
	if g.headErr != nil {
		return "", g.headErr
	}
	if len(g.heads) == 0 {
		return "", nil
	}
	i := g.headN
	if i >= len(g.heads) {
		i = len(g.heads) - 1
	}
	g.headN++
	return g.heads[i], nil
}

func (g *fakeGit) CommitsAhead(context.Context, string, string, string) (int, error) {
	g.ops = append(g.ops, "ahead")
	return g.ahead, g.aheadErr
}

func (g *fakeGit) Push(_ context.Context, repoDir, branch string) error {
	g.ops = append(g.ops, "push "+repoDir+" "+branch)
	return g.pushErr
}

// errFindPR is a GitHub client whose FindPR fails. A branch drive must not ask.
type errFindPR struct{ *fakeGH }

func (errFindPR) FindPR(context.Context, string, string) (*github.PR, error) {
	return nil, errors.New("FindPR must not be called at stop_after: branch")
}

func newBranchEngine(t *testing.T, st *store.Store, b exec.ExecutionBackend, gh github.Client, g *fakeGit) *Engine {
	t.Helper()
	e := newEngine(t, st, b, gh, 5*time.Second)
	e.wf.Policies.StopAfter = config.StopAtBranch
	e.wf.Policies.DryRun = nil
	e.git = g
	e.bindDelivery()
	return e
}

func seedNoPR(t *testing.T, st *store.Store, state, head string) *store.Task {
	t.Helper()
	task := &store.Task{
		ID: "issue-5", Key: "5", Branch: "agent/issue-5",
		CurrentState: state, StateEntryHead: head,
	}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	return task
}

func spawnsOf(b *fakeBackend, role string) []exec.Spawn {
	var out []exec.Spawn
	for _, s := range b.spawnLog {
		if s.Role == role {
			out = append(out, s)
		}
	}
	return out
}

// TestStopAfterBranch_ApproveHaltsBeforePR drives a task from queued under
// stop_after: branch. An approving review halts in the approve state. The
// implementer is not told to push or open a PR, the reviewer reads the local
// branch, merge is never called, and the worktree is removed once.
func TestStopAfterBranch_ApproveHaltsBeforePR(t *testing.T) {
	st := newStore(t)
	gh := &fakeGH{}
	b := fullLoopBackend()
	b.verdictOnSpawn = map[string]string{"reviewer": `{"verdict":"approve","feedback":""}`}
	g := &fakeGit{ahead: 1, heads: []string{"sha-local"}}
	e := newBranchEngine(t, st, b, errFindPR{gh}, g)

	final, err := e.Run(context.Background(), "7")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	want := e.doneBranchTarget("pr_open", "approve")
	if want == "" {
		t.Fatal("pr_open approve branch is empty")
	}
	if final != want {
		t.Fatalf("final = %q, want %q", final, want)
	}

	task, err := st.GetTask(context.Background(), "issue-7")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if task.PRNumber != nil {
		t.Errorf("PRNumber = %d, want none", *task.PRNumber)
	}
	if gh.merges != 0 {
		t.Errorf("Merge calls = %d, want 0", gh.merges)
	}
	rows := auditFor(t, st, "issue-7")
	if !hasAudit(rows, want, want, "stop_after", "would_open_pr") {
		t.Errorf("missing audit %s->%s stop_after/would_open_pr: %+v", want, want, rows)
	}

	impl := spawnsOf(b, "implementer")
	rev := spawnsOf(b, "reviewer")
	if len(impl) != 1 || len(rev) != 1 {
		t.Fatalf("spawns: implementer %d, reviewer %d, want 1 and 1", len(impl), len(rev))
	}
	wantKick := fmt.Sprintf(
		"Read the task in %s and implement it on this branch (%s). Commit your work to this branch. Do not push it and do not open a pull request. Stop when everything is committed.",
		impl[0].TaskFile, impl[0].Branch)
	if impl[0].Kickoff != wantKick {
		t.Errorf("implementer kickoff = %q, want %q", impl[0].Kickoff, wantKick)
	}
	if strings.Contains(impl[0].Kickoff, "gh pr create") || strings.Contains(impl[0].Kickoff, "git push") {
		t.Errorf("implementer kickoff pushes or opens a PR: %q", impl[0].Kickoff)
	}
	if impl[0].PreserveBranch {
		t.Error("implementer spawn PreserveBranch = true, want false")
	}
	if !rev[0].PreserveBranch {
		t.Error("reviewer spawn PreserveBranch = false, want true")
	}

	body, err := os.ReadFile(rev[0].TaskFile)
	if err != nil {
		t.Fatalf("read review file: %v", err)
	}
	rubric, err := os.ReadFile(filepath.Join(e.configDir, "prompts/review.md"))
	if err != nil {
		t.Fatalf("read rubric: %v", err)
	}
	if strings.Contains(string(body), "PR #0") {
		t.Errorf("review file contains PR #0:\n%s", body)
	}
	rest, ok := strings.CutPrefix(string(body), string(rubric))
	if !ok {
		t.Fatal("review file does not start with the rubric")
	}
	for _, needle := range []string{
		"## Change under review",
		"git diff origin/main...HEAD",
		"git log origin/main..HEAD",
		"Use those wherever the rubric says `gh pr view`, `gh pr diff` or `gh pr checks`",
	} {
		if !strings.Contains(rest, needle) {
			t.Errorf("review section missing %q:\n%s", needle, rest)
		}
	}
	if strings.Contains(rest, "gh pr diff ") || strings.Contains(rest, "PR #") {
		t.Errorf("review section still points at a PR:\n%s", rest)
	}
	if strings.Contains(rest, "git diff origin/main..HEAD") {
		t.Errorf("review section uses a two-dot diff:\n%s", rest)
	}

	if len(b.cleanups) != 1 || b.cleanups[0] != "issue-7" {
		t.Errorf("cleanups = %v, want [issue-7]", b.cleanups)
	}

	withheld, err := e.Withheld(task)
	if err != nil {
		t.Fatalf("Withheld: %v", err)
	}
	if withheld != "open_pr" {
		t.Errorf("Withheld = %q, want open_pr", withheld)
	}
	settled, err := e.Settled(task)
	if err != nil {
		t.Fatalf("Settled: %v", err)
	}
	if !settled {
		t.Error("Settled = false, want true")
	}

	n := 42
	withPR := &store.Task{
		ID: "issue-8", Key: "8", Branch: "agent/issue-8",
		CurrentState: want, PRNumber: &n,
	}
	if err := st.CreateTask(context.Background(), withPR); err != nil {
		t.Fatal(err)
	}
	if got, err := e.Withheld(withPR); err != nil || got != "" {
		t.Errorf("Withheld(with PR) = %q, %v; want empty", got, err)
	}
	if got, err := e.Settled(withPR); err != nil || got {
		t.Errorf("Settled(with PR) = %v, %v; want false", got, err)
	}
}

// TestStopAfterBranch_RequestChanges covers both head_moved outcomes on the
// local branch: an unchanged head escalates, a moved head returns to review.
func TestStopAfterBranch_RequestChanges(t *testing.T) {
	t.Run("unchanged head escalates", func(t *testing.T) {
		st := newStore(t)
		b := fullLoopBackend()
		b.verdictOnSpawn = map[string]string{"reviewer": `{"verdict":"request_changes","feedback":"needs a test"}`}
		g := &fakeGit{ahead: 1, heads: []string{"aaa"}}
		e := newBranchEngine(t, st, b, errFindPR{&fakeGH{}}, g)
		task := seedNoPR(t, st, "pr_open", "")

		final, err := e.drive(context.Background(), task)
		if err != nil {
			t.Fatalf("drive: %v", err)
		}
		if final != "escalated" {
			t.Fatalf("final = %q, want escalated", final)
		}
		rows := auditFor(t, st, task.ID)
		if !hasAudit(rows, "pr_open", "changes_requested", "agent.done", "request_changes") {
			t.Errorf("missing pr_open->changes_requested request_changes: %+v", rows)
		}
		if !hasAudit(rows, "changes_requested", "escalated", "agent.done", "fail") {
			t.Errorf("missing changes_requested->escalated agent.done fail: %+v", rows)
		}
		impl := spawnsOf(b, "implementer")
		if len(impl) != 1 {
			t.Fatalf("rework spawns = %d, want 1", len(impl))
		}
		assertNoPush(t, impl[0].Kickoff)
		body, err := os.ReadFile(impl[0].TaskFile)
		if err != nil {
			t.Fatalf("read rework file: %v", err)
		}
		text := string(body)
		if !strings.Contains(text, "The reviewer requested changes on branch "+task.Branch) ||
			!strings.Contains(text, "needs a test") || strings.Contains(text, "PR #") {
			t.Errorf("rework file = %q", text)
		}
		if len(b.cleanups) != 0 {
			t.Errorf("escalation must not clean the worktree, got %v", b.cleanups)
		}
	})

	t.Run("moved head returns to review", func(t *testing.T) {
		st := newStore(t)
		b := fullLoopBackend()
		g := &fakeGit{ahead: 1, heads: []string{"bbb"}}
		e := newBranchEngine(t, st, b, errFindPR{&fakeGH{}}, g)
		e.goal = e.doneBranchTarget("changes_requested", "pass")
		task := seedNoPR(t, st, "changes_requested", "aaa")
		writeVerdict(t, e.taskDir, task.ID, `{"verdict":"request_changes","feedback":"needs a test"}`)

		final, err := e.drive(context.Background(), task)
		if err != nil {
			t.Fatalf("drive: %v", err)
		}
		if final != "pr_open" {
			t.Fatalf("final = %q, want pr_open", final)
		}
		if !hasAudit(auditFor(t, st, task.ID), "changes_requested", "pr_open", "agent.done", "pass") {
			t.Error("missing changes_requested->pr_open agent.done pass")
		}
		if g.headN != 1 {
			t.Errorf("BranchHead calls = %d, want 1 (the gate, not a second baseline)", g.headN)
		}
		impl := spawnsOf(b, "implementer")
		if len(impl) != 1 {
			t.Fatalf("rework spawns = %d, want 1", len(impl))
		}
		assertNoPush(t, impl[0].Kickoff)
	})
}

func assertNoPush(t *testing.T, kickoff string) {
	t.Helper()
	if strings.Contains(kickoff, "git push") {
		t.Errorf("rework kickoff contains %q: %q", "git push", kickoff)
	}
	stripped := strings.ReplaceAll(kickoff, "Do not push", "")
	if strings.Contains(stripped, "push") {
		t.Errorf("rework kickoff still says push after removing the refusal: %q", kickoff)
	}
}

// TestStopAfterBranch_NoCommitsFailsEvenIfPRExists proves the gate answers
// from the branch. FindPR would report a PR; zero commits ahead still fails.
func TestStopAfterBranch_NoCommitsFailsEvenIfPRExists(t *testing.T) {
	st := newStore(t)
	gh := &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}}
	b := fullLoopBackend()
	e := newBranchEngine(t, st, b, gh, &fakeGit{ahead: 0, heads: []string{"sha"}})

	final, err := e.Run(context.Background(), "7")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if final != "escalated" {
		t.Fatalf("final = %q, want escalated", final)
	}
	if len(b.spawnLog) != 1 || b.spawnLog[0].Role != "implementer" {
		t.Fatalf("spawns = %+v, want one implementer", b.spawnLog)
	}
	if !hasAudit(auditFor(t, st, "issue-7"), "implementing", "escalated", "agent.done", "fail") {
		t.Error("missing implementing->escalated agent.done fail")
	}
	task, err := st.GetTask(context.Background(), "issue-7")
	if err != nil {
		t.Fatal(err)
	}
	if task.PRNumber != nil {
		t.Errorf("PRNumber = %d, want none (a found PR must not count as delivery)", *task.PRNumber)
	}
}

// TestDeliveryText_PRAndMergeUnchanged locks the implementer kickoff, the
// reviewer context, and the rework text at stop_after pr and merge.
func TestDeliveryText_PRAndMergeUnchanged(t *testing.T) {
	for _, stop := range []string{config.StopAtPR, config.StopAtMerge} {
		t.Run(stop, func(t *testing.T) {
			e := newEngine(t, newStore(t), &fakeBackend{}, &fakeGH{}, 5*time.Second)
			e.wf.Policies.StopAfter = stop
			e.wf.Policies.DryRun = nil
			e.bindDelivery()

			n := 42
			task := &store.Task{
				ID: "issue-7", Key: "7", Branch: "agent/issue-7",
				CurrentState: "pr_open", PRNumber: &n,
			}
			file := filepath.Join(e.taskDir, "task.md")
			got := e.kickoff(config.Role{}, task, file)
			want := fmt.Sprintf(
				"Read the task in %s and implement it on this branch (%s). Then commit, run 'git push -u origin %s', and open a PR with 'gh pr create --fill --base %s'. Stop when the PR is open.",
				file, task.Branch, task.Branch, e.base)
			if got != want {
				t.Errorf("kickoff = %q, want %q", got, want)
			}

			path, kick, err := e.reviewerTask(context.Background(), task, "review")
			if err != nil {
				t.Fatalf("reviewerTask: %v", err)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			rubric, err := os.ReadFile(filepath.Join(e.configDir, "prompts/review.md"))
			if err != nil {
				t.Fatal(err)
			}
			pointer := fmt.Sprintf("## PR under review\n\nPR #%d on branch %s. Read the changes with `gh pr diff %d`.", n, task.Branch, n)
			wantBody := fmt.Sprintf("%s\n\n%s\n\n## Task under review\n\n# %s\n\n%s\n", rubric, pointer, "Test", "Body")
			if string(body) != wantBody {
				t.Errorf("review file =\n%s\nwant\n%s", body, wantBody)
			}
			vp := verdictPath(e.taskDir, task.ID)
			wantKick := fmt.Sprintf(
				"Review PR #%d (branch %s) following the rubric in %s. When done, write your verdict as JSON {\"verdict\": one of %v, \"feedback\": \"...\"} to %s. Stop when the verdict file is written.",
				n, task.Branch, path, e.wf.Decisions["review"].Verdicts, vp)
			if kick != wantKick {
				t.Errorf("review kickoff = %q, want %q", kick, wantKick)
			}

			writeVerdict(t, e.taskDir, task.ID, `{"verdict":"request_changes","feedback":"do X"}`)
			fbPath, fbKick, err := e.feedbackTask(task, "review_feedback")
			if err != nil {
				t.Fatalf("feedbackTask: %v", err)
			}
			fb, err := os.ReadFile(fbPath)
			if err != nil {
				t.Fatal(err)
			}
			intro := fmt.Sprintf("The reviewer requested changes on PR #%d (branch %s).", n, task.Branch)
			taskFile, err := e.writeTaskFile(context.Background(), task)
			if err != nil {
				t.Fatalf("writeTaskFile: %v", err)
			}
			wantFB := wantReworkFile(intro, taskFile, "do X")
			if string(fb) != wantFB {
				t.Errorf("rework file = %q, want %q", fb, wantFB)
			}
			if strings.Index(string(fb), "## How to respond") > strings.Index(string(fb), "## Findings") {
				t.Errorf("rework file puts findings before how to respond:\n%s", fb)
			}
			wantFBKick := fmt.Sprintf(
				"Respond to the review feedback in %s on branch %s the way that file describes, then commit and run 'git push -u origin %s' so PR #%d updates. Stop when pushed.",
				fbPath, task.Branch, task.Branch, n)
			if fbKick != wantFBKick {
				t.Errorf("rework kickoff = %q, want %q", fbKick, wantFBKick)
			}
		})
	}
}

// TestReworkFile_NoPR is the branch artifact: the same file as a PR rework
// except the first sentence, which does not mention a pull request.
func TestReworkFile_NoPR(t *testing.T) {
	e := newEngine(t, newStore(t), &fakeBackend{}, &fakeGH{}, 5*time.Second)
	task := &store.Task{
		ID: "issue-7", Key: "7", Branch: "agent/issue-7",
		CurrentState: "changes_requested",
	}
	writeVerdict(t, e.taskDir, task.ID, `{"verdict":"request_changes","feedback":"do X"}`)
	fbPath, fbKick, err := e.feedbackTask(task, "review_feedback")
	if err != nil {
		t.Fatalf("feedbackTask: %v", err)
	}
	fb, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	intro := fmt.Sprintf("The reviewer requested changes on branch %s.", task.Branch)
	taskFile, err := e.writeTaskFile(context.Background(), task)
	if err != nil {
		t.Fatalf("writeTaskFile: %v", err)
	}
	want := wantReworkFile(intro, taskFile, "do X")
	if string(fb) != want {
		t.Errorf("rework file = %q, want %q", fb, want)
	}
	if strings.Contains(string(fb), "PR #") {
		t.Errorf("branch rework file mentions a PR:\n%s", fb)
	}
	wantKick := fmt.Sprintf(
		"Respond to the review feedback in %s on branch %s the way that file describes, then commit. Do not push and do not open a pull request. Stop when everything is committed.",
		fbPath, task.Branch)
	if fbKick != wantKick {
		t.Errorf("rework kickoff = %q, want %q", fbKick, wantKick)
	}
}

// wantReworkFile is the rework context file from the issue, with the artifact's
// first sentence and the original task path filled in.
func wantReworkFile(intro, taskFile, feedback string) string {
	return fmt.Sprintf("# Address review feedback\n"+
		"\n"+
		"%s The findings are\n"+
		"at the end of this file. The original task, with its acceptance criteria, is in\n"+
		"%s. Read it first.\n"+
		"\n"+
		"## How to respond\n"+
		"\n"+
		"For each finding, do one of two things:\n"+
		"\n"+
		"- **Fix it.** Fix the problem the finding describes. The Suggestion is one way\n"+
		"  to do that; a different change that solves the same problem is fine.\n"+
		"- **Decline it.** Only with evidence: the code at a `file:line` that shows the\n"+
		"  claim is wrong, a test that fails when the suggestion is applied, an\n"+
		"  acceptance criterion the finding contradicts, or a concrete cost of making\n"+
		"  the change: what it adds, what it breaks, or how it goes beyond the task.\n"+
		"  Name the cost. Disagreeing without one is not a reason.\n"+
		"\n"+
		"Say what you did with each finding in a commit message, by its number:\n"+
		"`1: fixed`, `2: fixed another way, because ...`, `3: declined, because ...`.\n"+
		"The next reviewer reads that message and nothing else from you.\n"+
		"\n"+
		"If you decline every finding there is nothing to commit. Record your reasons\n"+
		"with `git commit --allow-empty` so the reviewer still gets them.\n"+
		"\n"+
		"## Findings\n"+
		"\n"+
		"%s\n", intro, taskFile, feedback)
}

// TestKickoff_RoleOverridesDelivery: a role kickoff wins at every stop level.
func TestKickoff_RoleOverridesDelivery(t *testing.T) {
	task := &store.Task{Branch: "agent/issue-7"}
	file := "/tmp/task-issue-7.md"
	custom := config.Role{Kickoff: "follow the role line"}
	for _, stop := range []string{config.StopAtBranch, config.StopAtPR, config.StopAtMerge} {
		t.Run(stop, func(t *testing.T) {
			e := newEngine(t, newStore(t), &fakeBackend{}, &fakeGH{}, 5*time.Second)
			e.wf.Policies.StopAfter = stop
			e.wf.Policies.DryRun = nil
			e.git = &fakeGit{}
			e.bindDelivery()
			if got := e.kickoff(custom, task, file); got != custom.Kickoff {
				t.Errorf("role kickoff = %q, want %q", got, custom.Kickoff)
			}
			got := e.kickoff(config.Role{}, task, file)
			var want string
			if stop == config.StopAtBranch {
				want = fmt.Sprintf(
					"Read the task in %s and implement it on this branch (%s). Commit your work to this branch. Do not push it and do not open a pull request. Stop when everything is committed.",
					file, task.Branch)
			} else {
				want = fmt.Sprintf(
					"Read the task in %s and implement it on this branch (%s). Then commit, run 'git push -u origin %s', and open a PR with 'gh pr create --fill --base %s'. Stop when the PR is open.",
					file, task.Branch, task.Branch, e.base)
			}
			if got != want {
				t.Errorf("default kickoff = %q, want %q", got, want)
			}
		})
	}
}
