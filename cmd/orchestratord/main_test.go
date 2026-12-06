package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sean1588/herdr-orchestrator/internal/classify"
	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/doctor"
	"github.com/sean1588/herdr-orchestrator/internal/engine"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/scheduler"
	"github.com/sean1588/herdr-orchestrator/internal/source"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// fakeGH is a github.Client that records RemoveLabel calls and otherwise does
// nothing, so the daemon's settled-issue label drain can be tested in isolation.
type fakeGH struct {
	removed   []removeCall
	removeErr error
}

type removeCall struct {
	repoDir string
	number  int
	label   string
}

func (f *fakeGH) FindPR(ctx context.Context, repoDir, branch string) (*github.PR, error) {
	return nil, nil
}
func (f *fakeGH) Issue(ctx context.Context, repoDir string, number int) (*github.Issue, error) {
	return nil, nil
}
func (f *fakeGH) ListIssues(ctx context.Context, repoDir, label string) ([]github.ListedIssue, error) {
	return nil, nil
}
func (f *fakeGH) RemoveLabel(ctx context.Context, repoDir string, number int, label string) error {
	f.removed = append(f.removed, removeCall{repoDir: repoDir, number: number, label: label})
	return f.removeErr
}
func (f *fakeGH) PRStatus(ctx context.Context, repoDir string, pr int) (*github.PRStatus, error) {
	return nil, nil
}
func (f *fakeGH) Merge(ctx context.Context, repoDir string, pr int) error { return nil }
func (f *fakeGH) DeleteRemoteBranch(ctx context.Context, repoDir, branch string) error {
	return nil
}
func (f *fakeGH) RemoteBranchExists(ctx context.Context, repoDir, branch string) (bool, error) {
	return false, nil
}
func (f *fakeGH) CloseIssue(ctx context.Context, repoDir string, number int, comment string) error {
	return nil
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const (
	goodFixture   = "../../internal/config/testdata/default-pipeline.yaml"
	brokenFixture = "../../internal/config/testdata/broken-pipeline.yaml"
)

func TestRun_Dispatch(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"no args", nil, 2},
		{"unknown command", []string{"bogus"}, 2},
		{"help", []string{"--help"}, 0},
		{"validate good", []string{"validate", goodFixture}, 0},
		{"validate broken", []string{"validate", brokenFixture}, 1},
		{"validate missing arg", []string{"validate"}, 2},
		{"run missing flags", []string{"run"}, 2},
		{"run missing issue", []string{"run", "--config", goodFixture, "--repo", "."}, 2},
		{"recover missing flags", []string{"recover"}, 2},
		{"daemon missing flags", []string{"daemon"}, 2},
		{"version", []string{"version"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.args); got != tc.want {
				t.Errorf("run(%v) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestCmdVersion(t *testing.T) {
	var buf bytes.Buffer
	if got := cmdVersion(&buf); got != 0 {
		t.Errorf("cmdVersion = %d, want 0", got)
	}
	out := strings.TrimSpace(buf.String())
	if out == "" {
		t.Fatal("cmdVersion wrote no output")
	}
	if strings.Count(buf.String(), "\n") != 1 {
		t.Errorf("cmdVersion should write a single line, got %q", buf.String())
	}
	if !strings.Contains(out, version) {
		t.Errorf("cmdVersion output %q does not contain version %q", out, version)
	}
}

// TestVersionStampedByLdflags pins the contract .github/workflows/release.yml
// relies on: -ldflags "-X main.version=<tag>" stamps what `orchestratord version`
// prints. -X on a variable that does not exist is silently ignored, so renaming
// `version` would leave release binaries printing "dev"; this test fails instead.
func TestVersionStampedByLdflags(t *testing.T) {
	const want = "v9.9.9-test"
	bin := filepath.Join(t.TempDir(), "orchestratord")
	build := exec.Command("go", "build", "-o", bin, "-ldflags", "-X main.version="+want, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "version").Output()
	if err != nil {
		t.Fatalf("orchestratord version: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "orchestratord "+want {
		t.Errorf("orchestratord version = %q, want %q", got, "orchestratord "+want)
	}
}

func TestRepoSlug(t *testing.T) {
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	if got := repoSlug(wf); got != "sean1588/minicode" {
		t.Errorf("repoSlug = %q, want sean1588/minicode", got)
	}
}

func TestRun_Plan_Dispatches(t *testing.T) {
	if got := run([]string{"plan", goodFixture}); got != 0 {
		t.Errorf("run(plan good) = %d, want 0", got)
	}
	if got := run([]string{"plan"}); got != 2 {
		t.Errorf("run(plan) with no path = %d, want 2", got)
	}
	// Fail-closed: refuse to render an invalid config (same posture as run).
	if got := run([]string{"plan", brokenFixture}); got != 1 {
		t.Errorf("run(plan broken) = %d, want 1", got)
	}
}

func TestWritePlan_MarksSideEffectingTerminalAndCycle(t *testing.T) {
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	writePlan(&buf, wf)
	out := buf.String()
	for _, want := range []string{"merging  [side-effecting]", "merged  [terminal:success]"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan output missing %q:\n%s", want, out)
		}
	}
	// The request_changes loop must render as a real SCC line (not just the
	// section header) with its bounded annotation.
	if !strings.Contains(out, "{changes_requested, pr_open}  retry-capped or timeout-bounded") {
		t.Errorf("plan output missing the request_changes cycle line:\n%s", out)
	}
}

func TestSourceLabel(t *testing.T) {
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	got, err := sourceLabel(wf)
	if err != nil {
		t.Fatalf("sourceLabel(goodFixture): unexpected error: %v", err)
	}
	if got != "agent-ready" {
		t.Errorf("sourceLabel = %q, want %q", got, "agent-ready")
	}

	_, err = sourceLabel(&config.Workflow{})
	if err == nil {
		t.Error("sourceLabel(empty workflow): expected error, got nil")
	}

	wfNoLabel := &config.Workflow{Sources: []config.Source{{Type: "github_issues"}}}
	if _, err := sourceLabel(wfNoLabel); err == nil {
		t.Error("sourceLabel(github_issues without select.label): expected error, got nil")
	}
}

func TestTerminalStates(t *testing.T) {
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	ts := terminalStates(wf)
	for _, want := range []string{"merged", "closed", "escalated"} {
		if !ts[want] {
			t.Errorf("terminalStates: want %q to be true, got false", want)
		}
	}
	for _, notWant := range []string{"intake", "queued"} {
		if ts[notWant] {
			t.Errorf("terminalStates: want %q to be absent/false, got true", notWant)
		}
	}
}

func TestSettledStates(t *testing.T) {
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	// default pipeline has dry_run: true, so the merge_pr state ("merging") is
	// settled alongside the terminal states.
	settled := settledStates(wf)
	for _, s := range []string{"merged", "closed", "escalated", "merging"} {
		if !settled[s] {
			t.Errorf("settledStates under dry_run: want %q settled", s)
		}
	}
	for _, s := range []string{"intake", "queued", "implementing", "pr_open"} {
		if settled[s] {
			t.Errorf("settledStates: %q must not be settled", s)
		}
	}
	// dry_run OFF: the engine drives merging -> merged, so "merging" is NOT settled.
	off := false
	wf.Policies.DryRun = &off
	settled = settledStates(wf)
	if settled["merging"] {
		t.Error(`settledStates with dry_run off: "merging" must not be settled`)
	}
	if !settled["merged"] {
		t.Error(`settledStates: "merged" must stay settled`)
	}
}

func TestDoneChecker_DrainsLabelOnSettled(t *testing.T) {
	ctx := context.Background()
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	settled := settledStates(wf)

	// Both settled dispositions drain the label: a stopped task must not
	// auto-restart on the next poll any more than a finished one may.
	cases := []struct {
		name        string
		state       string // task's CurrentState; "" => no task in the store (missing)
		want        scheduler.Disposition
		wantRemoved bool
	}{
		{"dry-run merge halt is finished", "merging", scheduler.Finished, true},
		{"merged is finished", "merged", scheduler.Finished, true},
		{"escalated is stopped", "escalated", scheduler.Stopped, true},
		{"operator cancel is stopped", engine.CancelState, scheduler.Stopped, true},
		{"in-flight task keeps its label", "implementing", scheduler.Open, false},
		{"missing task removes nothing", "", scheduler.Open, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			const key = "7"
			if tc.state != "" {
				if err := st.CreateTask(ctx, &store.Task{
					ID: engine.TaskID(key), Key: key, Repo: "o/r",
					Branch: "agent/issue-7", CurrentState: tc.state,
				}); err != nil {
					t.Fatalf("CreateTask: %v", err)
				}
			}
			gh := &fakeGH{}
			dc := doneChecker{source: github.IssueSource{Client: gh, RepoDir: "/repo"}, store: st, wf: wf, settled: settled, selector: source.Selector{"label": "agent-ready"}, log: discardLogger()}

			got, err := dc.disposition(ctx, key)
			if err != nil {
				t.Fatalf("disposition: unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("disposition = %d, want %d", got, tc.want)
			}
			if gotRemoved := len(gh.removed) > 0; gotRemoved != tc.wantRemoved {
				t.Errorf("label removed = %v, want %v (calls=%+v)", gotRemoved, tc.wantRemoved, gh.removed)
			}
			if tc.wantRemoved {
				if len(gh.removed) != 1 {
					t.Fatalf("want exactly 1 RemoveLabel call, got %d", len(gh.removed))
				}
				want := removeCall{repoDir: "/repo", number: 7, label: "agent-ready"}
				if gh.removed[0] != want {
					t.Errorf("RemoveLabel called with %+v, want %+v", gh.removed[0], want)
				}
			}
		})
	}
}

// Label removal must never fail or block the poll: a gh error is logged and the
// issue is still reported settled, so the worker pool is not wedged.
func TestDoneChecker_LabelRemovalFailureDoesNotBlock(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	const key = "7"
	if err := st.CreateTask(ctx, &store.Task{
		ID: engine.TaskID(key), Key: key, Repo: "o/r",
		Branch: "agent/issue-7", CurrentState: "merging",
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	gh := &fakeGH{removeErr: errors.New("gh offline")}
	wf, _, err := config.Load(goodFixture)
	if err != nil {
		t.Fatal(err)
	}
	dc := doneChecker{source: github.IssueSource{Client: gh, RepoDir: "/repo"}, store: st, wf: wf, settled: map[string]bool{"merging": true}, selector: source.Selector{"label": "agent-ready"}, log: discardLogger()}

	got, err := dc.disposition(ctx, key)
	if err != nil {
		t.Fatalf("disposition must swallow label-removal errors, got: %v", err)
	}
	if got != scheduler.Finished {
		t.Errorf("settled issue must still report Finished even when label removal fails, got %d", got)
	}
	if len(gh.removed) != 1 {
		t.Errorf("want RemoveLabel attempted once, got %d", len(gh.removed))
	}
}

// The UNCAPPED branch is unreachable via cmdPlan (which refuses invalid configs),
// so exercise writePlan directly on an in-memory uncapped self-loop. This also
// pins cycleBounded's parity with the validator (a cycle with no cap/timeout).
func TestWritePlan_UncappedCycleAnnotated(t *testing.T) {
	wf := &config.Workflow{
		Name: "x",
		States: map[string]config.State{
			"loop": {Transitions: []config.Transition{{To: "loop"}}},
		},
	}
	var buf bytes.Buffer
	writePlan(&buf, wf)
	out := buf.String()
	if !strings.Contains(out, "{loop}") || !strings.Contains(out, "UNCAPPED") {
		t.Errorf("uncapped self-loop should render {loop} ... UNCAPPED:\n%s", out)
	}
}

// The report has to be readable when everything is fine and actionable when it
// is not: a fix line under every non-passing check, and a summary that names the
// failure count.
func TestReportDoctor_ShowsFixesForNonPassingChecks(t *testing.T) {
	var buf bytes.Buffer
	reportDoctor(&buf, []doctor.Result{
		{Name: "gh-auth", Status: doctor.StatusPass, Detail: "authenticated"},
		{Name: "herdr-server", Status: doctor.StatusFail, Detail: "connection refused", Fix: "run `herdr server`"},
		{Name: "gh-token-env", Status: doctor.StatusWarn, Detail: "GITHUB_TOKEN set", Fix: "unset it"},
		{Name: "kickoff-delivery", Status: doctor.StatusSkip, Detail: "not run"},
	})
	got := buf.String()

	for _, want := range []string{
		"ok", "FAIL", "WARN", "skip",
		"run `herdr server`", "unset it",
		"1 passed, 1 warning(s), 1 failed, 1 skipped",
		"FAIL: fix the failures above",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report is missing %q:\n%s", want, got)
		}
	}
	// A passing check must not print an empty fix line.
	if strings.Contains(got, "→ \n") {
		t.Errorf("report has an empty fix line:\n%s", got)
	}
}

// doctor without a config cannot check anything; it must say so rather than
// report a vacuous pass.
func TestCmdDoctor_RequiresAConfig(t *testing.T) {
	if code := cmdDoctor(nil); code != 2 {
		t.Errorf("cmdDoctor with no --config = %d, want 2", code)
	}
}

// --pane-classifier off must mean no classifier at all — the engine then skips
// the arm, so no network call can happen. heuristic needs no key and makes no
// call. A URL must reach the endpoint it names; without a key, it is refused at
// startup.
func TestPaneClassifierFor(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"answers":{"activity":{"choice":"working","probabilities":{"working":0.99}}}}`))
	}))
	defer srv.Close()
	key := func(string) string { return "sk-test" }

	off, err := paneClassifierFor("", key)
	if err != nil || off != nil {
		t.Fatalf("flag off: got (%v, %v), want (nil, nil)", off, err)
	}
	if hits != 0 {
		t.Fatalf("flag off made %d requests, want 0", hits)
	}

	// heuristic needs no key and never touches the network: with no key set it
	// still starts, and classifying a permission prompt reaches no endpoint.
	noKey := func(string) string { return "" }
	h, err := paneClassifierFor("heuristic", noKey)
	if err != nil || h == nil {
		t.Fatalf("heuristic without a key: got (%v, %v), want a classifier", h, err)
	}
	prompt := "────\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
	if r, err := h.Classify(context.Background(), prompt); err != nil || r.Activity != classify.AwaitingPermission {
		t.Fatalf("heuristic on a permission prompt = (%+v, %v)", r, err)
	}
	if hits != 0 {
		t.Fatalf("heuristic made %d requests, want 0", hits)
	}

	if _, err := paneClassifierFor(srv.URL, noKey); err == nil ||
		!strings.Contains(err.Error(), classify.KeyEnv) {
		t.Fatalf("flag on without a key: err = %v, want one naming %s", err, classify.KeyEnv)
	}

	on, err := paneClassifierFor(srv.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := on.Classify(context.Background(), "tail"); err != nil {
		t.Fatal(err)
	}
	if hits != 1 {
		t.Fatalf("flag on made %d requests, want 1", hits)
	}
}
