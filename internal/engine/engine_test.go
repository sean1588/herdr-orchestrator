package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/exec"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// --- fakes ---

type fakeBackend struct {
	pane           string
	events         []exec.Event
	resolve        bool
	resolveErr     error
	spawns         int
	spawnLog       []exec.Spawn
	spawnErr       error             // if set, Spawn fails with it (models a SIGKILL'd subprocess error)
	verdictOnSpawn map[string]string // role -> verdict JSON the spawned agent "writes" (see Spawn)
	// verdictWrite, if set, writes that JSON instead of os.WriteFile. A test
	// uses it to make the file unreadable after the decision has been read once.
	verdictWrite func(path, body string) error
	cleanups     []string // taskIDs Cleanup was called with
	cleanupErr   error
	// readFunc scripts pane reads (the no-progress confirmation read). Nil keeps
	// the default: an empty, unchanging pane.
	readFunc func(lines int) (string, error)
}

func (f *fakeBackend) Spawn(ctx context.Context, s exec.Spawn) (exec.Handle, error) {
	f.spawns++
	f.spawnLog = append(f.spawnLog, s)
	if f.spawnErr != nil {
		return exec.Handle{}, f.spawnErr
	}
	// Model a decision agent (triager/reviewer) writing its verdict during its
	// run: it lands in the task dir *after* the engine cleared any stale verdict
	// at spawn, exactly as a real agent would. The task file lives in the task
	// dir, so its parent is where the verdict belongs.
	if body, ok := f.verdictOnSpawn[s.Role]; ok {
		path := verdictPath(filepath.Dir(s.TaskFile), s.TaskID)
		write := f.verdictWrite
		if write == nil {
			write = func(path, body string) error {
				return os.WriteFile(path, []byte(body), 0o644)
			}
		}
		if err := write(path, body); err != nil {
			return exec.Handle{}, err
		}
	}
	return exec.Handle{PaneID: f.pane, Workdir: "/wt"}, nil
}
func (f *fakeBackend) WaitState(ctx context.Context, h exec.Handle, target exec.AgentState) (exec.AgentState, error) {
	return target, nil
}
func (f *fakeBackend) Message(ctx context.Context, h exec.Handle, text string) error { return nil }
func (f *fakeBackend) Read(ctx context.Context, h exec.Handle, lines int) (string, error) {
	if f.readFunc != nil {
		return f.readFunc(lines)
	}
	return "", nil
}
func (f *fakeBackend) Events(ctx context.Context) (<-chan exec.Event, error) {
	ch := make(chan exec.Event)
	go func() {
		defer close(ch)
		for _, ev := range f.events {
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done() // keep the stream open until the engine is done with it
	}()
	return ch, nil
}
func (f *fakeBackend) Resolve(ctx context.Context, label string) (exec.Handle, bool, error) {
	if f.resolveErr != nil {
		return exec.Handle{}, false, f.resolveErr
	}
	return exec.Handle{PaneID: f.pane, Workdir: "/wt"}, f.resolve, nil
}
func (f *fakeBackend) Close(ctx context.Context, h exec.Handle) error { return nil }
func (f *fakeBackend) Cleanup(ctx context.Context, taskID string) error {
	f.cleanups = append(f.cleanups, taskID)
	return f.cleanupErr
}

type fakeGH struct {
	pr    *github.PR
	issue *github.Issue

	// merge-gate input: the PR status each PRStatus call returns.
	status *github.PRStatus

	// headSHA is the PR head every PRStatus call reports. headSeq overrides it
	// per call (the last entry repeats), so a test can model the head moving —
	// or pointedly NOT moving — between the baseline read on state entry and the
	// gate read that follows. statusCalls counts the reads.
	headSHA     string
	headSeq     []string
	statusCalls int

	// removedLabels records "<issue>:<label>" for each drain, so a test can assert
	// the source label is cleared when (and only when) a task settles.
	// removeLabelErr makes the drain fail, proving it cannot fail a drive.
	removedLabels  []string
	removeLabelErr error

	merged   bool
	mergeErr error
	merges   int
	// mergeResultState is the PR State reported by PRStatus after a successful
	// Merge (default "MERGED"). Set to e.g. "OPEN" to simulate `gh pr merge`
	// exiting 0 while the PR is not actually merged (a merge queue).
	mergeResultState string

	// Post-merge bookkeeping. The engine runs both best-effort, so the errors are
	// injectable to prove neither can fail an already-irreversible merge.
	closedIssues    []int
	closeComments   []string
	closeErr        error
	deletedBranches []string
	deleteErr       error

	// remoteBranch is what RemoteBranchExists reports; remoteBranchErr makes the
	// lookup fail.
	remoteBranch    bool
	remoteBranchErr error

	// calls records every method, so a test can assert a path touched nothing.
	calls []string
	// creates records CreatePR arguments. createErr fails the call; created is
	// what a successful call returns (default PR #42).
	creates   []prCreate
	createErr error
	created   *github.PR
}

type prCreate struct{ repo, branch, base string }

func (g *fakeGH) note(op string) { g.calls = append(g.calls, op) }

func (g *fakeGH) FindPR(ctx context.Context, repoDir, branch string) (*github.PR, error) {
	g.note("find")
	return g.pr, nil
}
func (g *fakeGH) CreatePR(ctx context.Context, repoDir, branch, base string) (*github.PR, error) {
	g.note("create")
	g.creates = append(g.creates, prCreate{repoDir, branch, base})
	if g.createErr != nil {
		return nil, g.createErr
	}
	if g.created != nil {
		return g.created, nil
	}
	return &github.PR{Number: 42, State: "OPEN"}, nil
}
func (g *fakeGH) Issue(ctx context.Context, repoDir string, n int) (*github.Issue, error) {
	g.note("issue")
	if g.issue != nil {
		return g.issue, nil
	}
	return &github.Issue{Number: n, Title: "Test", Body: "Body"}, nil
}
func (g *fakeGH) ListIssues(ctx context.Context, repoDir, label string) ([]github.ListedIssue, error) {
	g.note("list")
	return nil, nil
}
func (g *fakeGH) RemoveLabel(ctx context.Context, repoDir string, number int, label string) error {
	g.note("remove-label")
	if g.removeLabelErr != nil {
		return g.removeLabelErr
	}
	g.removedLabels = append(g.removedLabels, fmt.Sprintf("%d:%s", number, label))
	return nil
}
func (g *fakeGH) PRStatus(ctx context.Context, repoDir string, pr int) (*github.PRStatus, error) {
	g.note("status")
	defer func() { g.statusCalls++ }()

	var s github.PRStatus
	switch {
	case g.merged:
		s.State = g.mergeResultState
		if s.State == "" {
			s.State = "MERGED"
		}
	case g.status != nil:
		s = *g.status // copy: per-call head substitution must not mutate the fixture
	default:
		s.State = "OPEN"
	}
	if s.HeadSHA == "" {
		s.HeadSHA = g.headSHA
	}
	if n := len(g.headSeq); n > 0 {
		if g.statusCalls < n {
			s.HeadSHA = g.headSeq[g.statusCalls]
		} else {
			s.HeadSHA = g.headSeq[n-1]
		}
	}
	return &s, nil
}
func (g *fakeGH) DeleteRemoteBranch(ctx context.Context, repoDir, branch string) error {
	g.note("delete-branch")
	g.deletedBranches = append(g.deletedBranches, branch)
	return g.deleteErr
}
func (g *fakeGH) RemoteBranchExists(ctx context.Context, repoDir, branch string) (bool, error) {
	g.note("remote-branch")
	return g.remoteBranch, g.remoteBranchErr
}
func (g *fakeGH) CloseIssue(ctx context.Context, repoDir string, number int, comment string) error {
	g.note("close")
	g.closedIssues = append(g.closedIssues, number)
	g.closeComments = append(g.closeComments, comment)
	return g.closeErr
}
func (g *fakeGH) Merge(ctx context.Context, repoDir string, pr int) error {
	g.note("merge")
	g.merges++
	if g.mergeErr != nil {
		return g.mergeErr
	}
	g.merged = true
	return nil
}

func newEngine(t *testing.T, st *store.Store, b exec.ExecutionBackend, gh github.Client, timeout time.Duration) *Engine {
	t.Helper()
	wf, _, err := config.Load("../config/testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return New(Config{
		Workflow:     wf,
		Backend:      b,
		PullRequests: gh,
		Source:       github.IssueSource{Client: gh, RepoDir: "/repo"},
		Store:        st,
		RepoDir:      "/repo",
		Base:         "main",
		Repo:         "owner/repo",
		ConfigDir:    "../config/testdata",
		TaskDir:      t.TempDir(),
		DurationFunc: func(string) (time.Duration, error) { return timeout, nil },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func TestNew_CreatesTaskDir(t *testing.T) {
	// A fresh run dir has no task dir yet, and nothing else creates it: a
	// missing one used to fail every drive with a per-poll WARN while the task
	// wedged in intake until its state timeout.
	wf, _, err := config.Load("../config/testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "tasks", "nested")
	New(Config{
		Workflow: wf,
		TaskDir:  dir,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("task dir was not created by New: %v", err)
	}
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func auditFor(t *testing.T, st *store.Store, id string) []store.AuditEntry {
	t.Helper()
	rows, err := st.Audit(context.Background(), id)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	return rows
}

func hasAudit(rows []store.AuditEntry, from, to, trigger, result string) bool {
	for _, r := range rows {
		if r.FromState == from && r.ToState == to && r.Trigger == trigger && r.Result == result {
			return true
		}
	}
	return false
}

// --- the transition table for the slice ---

func TestRun_DoneWithPR_ReachesPROpen(t *testing.T) {
	st := newStore(t)
	b := &fakeBackend{pane: "w1:p1", events: []exec.Event{
		{PaneID: "w1:p1", State: exec.StateWorking},
		{PaneID: "w1:p1", State: exec.StateDone},
	}}
	e := newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}}, 5*time.Second)
	e.goal = "pr_open" // this test exercises only the implementing -> pr_open slice

	final, err := e.Run(context.Background(), "7")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if final != "pr_open" {
		t.Errorf("final state = %q, want pr_open", final)
	}
	if b.spawns != 1 {
		t.Errorf("implementer should be spawned exactly once, got %d", b.spawns)
	}

	task, _ := st.GetTask(context.Background(), "issue-7")
	if task.PRNumber == nil || *task.PRNumber != 42 {
		t.Errorf("PRNumber = %v, want 42", task.PRNumber)
	}
	if task.Branch != "agent/issue-7" {
		t.Errorf("branch = %q, want agent/issue-7 (deterministic)", task.Branch)
	}

	rows := auditFor(t, st, "issue-7")
	if !hasAudit(rows, "queued", "implementing", "scheduled", "") {
		t.Errorf("missing queued->implementing audit: %+v", rows)
	}
	if !hasAudit(rows, "implementing", "pr_open", "agent.done", "pass") {
		t.Errorf("missing implementing->pr_open(pass) audit: %+v", rows)
	}
}

// The role's launch argv reaches the backend verbatim: agent-native flags live
// there, and the engine neither appends to nor rewrites it.
func TestRun_SpawnLaunchIsRoleLaunchVerbatim(t *testing.T) {
	st := newStore(t)
	b := &fakeBackend{pane: "w1:p1", events: []exec.Event{
		{PaneID: "w1:p1", State: exec.StateWorking},
		{PaneID: "w1:p1", State: exec.StateDone},
	}}
	e := newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}}, 5*time.Second)
	e.goal = "pr_open"
	want := []string{"codex", "-a", "never", "--sandbox", "workspace-write"}
	r := e.wf.Roles["implementer"]
	r.Launch = want
	e.wf.Roles["implementer"] = r

	if _, err := e.Run(context.Background(), "7"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(b.spawnLog) != 1 {
		t.Fatalf("want 1 spawn, got %d", len(b.spawnLog))
	}
	sp := b.spawnLog[0]
	if sp.Role != "implementer" {
		t.Fatalf("spawned role = %q, want implementer", sp.Role)
	}
	if !reflect.DeepEqual(sp.Launch, want) {
		t.Errorf("Spawn.Launch = %q, want %q", sp.Launch, want)
	}
}

func TestRun_NewTask_RecordsWorkflowSnapshot(t *testing.T) {
	st := newStore(t)
	b := &fakeBackend{pane: "w1:p1", events: []exec.Event{{PaneID: "w1:p1", State: exec.StateDone}}}
	e := newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 42, State: "OPEN"}}, 5*time.Second)
	e.goal = "pr_open"
	e.workflowSource = []byte("SNAPSHOT-BYTES") // unexported test hook set directly

	if _, err := e.Run(context.Background(), "7"); err != nil {
		t.Fatalf("run: %v", err)
	}
	got, _ := st.GetTask(context.Background(), "issue-7")
	if got.WorkflowSnapshot != "SNAPSHOT-BYTES" {
		t.Errorf("snapshot = %q, want SNAPSHOT-BYTES", got.WorkflowSnapshot)
	}
}

func TestRun_DoneWithoutPR_Escalates(t *testing.T) {
	st := newStore(t)
	b := &fakeBackend{pane: "w1:p1", events: []exec.Event{
		{PaneID: "w1:p1", State: exec.StateDone},
	}}
	e := newEngine(t, st, b, &fakeGH{pr: nil}, 5*time.Second) // "done but no artifact"

	final, err := e.Run(context.Background(), "8")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if final != "escalated" {
		t.Errorf("final state = %q, want escalated", final)
	}
	if !hasAudit(auditFor(t, st, "issue-8"), "implementing", "escalated", "agent.done", "fail") {
		t.Errorf("missing implementing->escalated(fail) audit")
	}
}

func TestRun_BlockedThenDone_AlertsAndContinues(t *testing.T) {
	st := newStore(t)
	b := &fakeBackend{pane: "w1:p1", events: []exec.Event{
		{PaneID: "w1:p1", State: exec.StateBlocked},
		{PaneID: "w1:p1", State: exec.StateWorking},
		{PaneID: "w1:p1", State: exec.StateDone},
	}}
	e := newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 5}}, 5*time.Second)
	e.goal = "pr_open" // exercises the implementing slice (blocked alert + done)

	final, err := e.Run(context.Background(), "11")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if final != "pr_open" {
		t.Errorf("final = %q, want pr_open", final)
	}
	rows := auditFor(t, st, "issue-11")
	// blocked raised an alert without changing state, then the run continued to pr_open.
	if !hasAudit(rows, "implementing", "implementing", "agent.blocked", "alert:needs_input") {
		t.Errorf("missing blocked alert audit: %+v", rows)
	}
	if !hasAudit(rows, "implementing", "pr_open", "agent.done", "pass") {
		t.Errorf("missing final pr_open audit: %+v", rows)
	}
}

func TestRun_Timeout_Escalates(t *testing.T) {
	st := newStore(t)
	b := &fakeBackend{pane: "w1:p1"} // no events: the agent never settles
	e := newEngine(t, st, b, &fakeGH{}, 10*time.Millisecond)

	final, err := e.Run(context.Background(), "12")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if final != "escalated" {
		t.Errorf("final = %q, want escalated", final)
	}
	if !hasAudit(auditFor(t, st, "issue-12"), "implementing", "escalated", "timeout", "") {
		t.Errorf("missing timeout->escalated audit")
	}
}

func seedImplementingEntry(t *testing.T, st *store.Store, id string, ts time.Time) {
	t.Helper()
	if err := st.AppendAudit(context.Background(), store.AuditEntry{
		TaskID: id, TS: ts, FromState: "queued", ToState: "implementing", Trigger: "scheduled",
	}); err != nil {
		t.Fatalf("seed implementing entry: %v", err)
	}
}

// The implementing timeout is audit-anchored to the state's entry time, so it
// survives a daemon restart / re-drive: a task already past its deadline
// escalates immediately instead of getting a fresh full-duration budget. Without
// this a stuck agent evades the timeout by outliving restarts. Mirrors the
// blocked_on_gate audit anchor.
func TestRun_ImplementingTimeout_AuditAnchored_EscalatesPastDeadline(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	entry := time.Unix(1000, 0).UTC()
	task := &store.Task{ID: "issue-7", Key: "7", Branch: "agent/issue-7", CurrentState: "implementing"}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	seedImplementingEntry(t, st, task.ID, entry)

	b := &fakeBackend{pane: "w1:p1"}                                       // no events: only the anchored timeout can fire
	e := newEngine(t, st, b, &fakeGH{}, time.Hour)                         // a fresh full-duration timer would not fire in-test
	e.now = func() time.Time { return entry.Add(time.Hour + time.Minute) } // elapsed 1h1m >= 1h

	// Bound the drive so the pre-fix behavior (a fresh 1h timer) fails fast rather
	// than hanging; the fix escalates immediately, well inside the bound.
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	final, err := e.drive(dctx, task)
	if err != nil {
		t.Fatalf("drive: %v (past its audit-anchored deadline it must escalate, not wait on a fresh timer)", err)
	}
	if final != "escalated" {
		t.Fatalf("final = %q, want escalated", final)
	}
	if !hasAudit(auditFor(t, st, task.ID), "implementing", "escalated", "timeout", "") {
		t.Error("missing implementing->escalated timeout audit")
	}
}

// A transient Resolve error must NOT be treated as "no live agent": doing so
// would re-spawn over a possibly-live worktree, force-removing it and destroying
// uncommitted work.
func TestSpawn_ResolveErrorDoesNotDestructivelyRespawn(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	if err := st.CreateTask(ctx, &store.Task{
		ID: "issue-5", Key: "5", Branch: "agent/issue-5",
		CurrentState: "implementing", PaneID: "live:p1", PaneSpawnState: "implementing",
	}); err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetTask(ctx, "issue-5")
	b := &fakeBackend{pane: "x:p1", resolveErr: errors.New("herdr momentarily unavailable")}
	e := newEngine(t, st, b, &fakeGH{}, 5*time.Second)

	err := e.spawn(ctx, task, "implementer", e.wf.States["implementing"])
	if err == nil {
		t.Fatal("spawn should error when Resolve fails for an existing agent, not re-spawn")
	}
	if b.spawns != 0 {
		t.Errorf("must not launch a fresh agent on a transient Resolve error (would destroy live worktree), spawns=%d", b.spawns)
	}
}

func TestReconcile_ResolveErrorPropagatesAndKeepsPane(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	if err := st.CreateTask(ctx, &store.Task{
		ID: "issue-6", Key: "6", Branch: "agent/issue-6",
		CurrentState: "implementing", PaneID: "live:p1",
	}); err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetTask(ctx, "issue-6")
	b := &fakeBackend{resolveErr: errors.New("herdr unavailable")}
	e := newEngine(t, st, b, &fakeGH{}, 5*time.Second)

	if err := e.reconcile(ctx, task); err == nil {
		t.Fatal("reconcile should propagate a Resolve error, not swallow it")
	}
	if task.PaneID != "live:p1" {
		t.Errorf("pane id must not be cleared on a transient error, got %q", task.PaneID)
	}
}

func TestRecover_ImplementingWithPR_ReconcilesToPROpen(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	// Seed an in-flight task as if the daemon crashed mid-implementing.
	if err := st.CreateTask(ctx, &store.Task{
		ID: "issue-9", Key: "9", Repo: "owner/repo",
		Branch: "agent/issue-9", CurrentState: "implementing", PaneID: "stale:p1",
	}); err != nil {
		t.Fatal(err)
	}
	// The agent finished while we were down: a PR now exists; pane re-resolves.
	b := &fakeBackend{pane: "fresh:p1", resolve: true}
	e := newEngine(t, st, b, &fakeGH{pr: &github.PR{Number: 99}}, 5*time.Second)
	e.goal = "pr_open" // recovery reconciles to pr_open; halt there for this test

	if err := e.Recover(ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if b.spawns != 0 {
		t.Errorf("recover must not spawn a new agent when a PR already exists, spawns=%d", b.spawns)
	}
	got, _ := st.GetTask(ctx, "issue-9")
	if got.CurrentState != "pr_open" {
		t.Errorf("state = %q, want pr_open", got.CurrentState)
	}
	if got.PRNumber == nil || *got.PRNumber != 99 {
		t.Errorf("PRNumber = %v, want 99", got.PRNumber)
	}
	if got.PaneID != "fresh:p1" {
		t.Errorf("pane not re-resolved: %q", got.PaneID)
	}
	if !hasAudit(auditFor(t, st, "issue-9"), "implementing", "pr_open", "reconcile", "pass") {
		t.Errorf("missing reconcile audit")
	}
}

func TestTaskIDAndBranchName(t *testing.T) {
	for _, tc := range []struct {
		key, id, branch string
	}{
		{"117", "issue-117", "agent/issue-117"},
		{"PROJ-12", "issue-PROJ-12", "agent/issue-PROJ-12"},
	} {
		if got := TaskID(tc.key); got != tc.id {
			t.Errorf("TaskID(%q) = %q, want %q", tc.key, got, tc.id)
		}
		if got := branchName(tc.key); got != tc.branch {
			t.Errorf("branchName(%q) = %q, want %q", tc.key, got, tc.branch)
		}
	}
}

func TestRun_RejectsUnsafeKey(t *testing.T) {
	st := newStore(t)
	e := newEngine(t, st, &fakeBackend{}, &fakeGH{}, time.Second)
	if _, err := e.Run(context.Background(), "not a key"); err == nil {
		t.Fatal("Run accepted a key that is not branch-safe")
	}
	tasks, err := st.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("unsafe key created a task: %+v", tasks)
	}
}
