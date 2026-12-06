package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/backlog"
	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/doctor"
	"github.com/sean1588/herdr-orchestrator/internal/engine"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/proc"
	"github.com/sean1588/herdr-orchestrator/internal/scheduler"
	"github.com/sean1588/herdr-orchestrator/internal/source"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

func TestSourceKinds(t *testing.T) {
	ctx := context.Background()

	t.Run("github_issues", func(t *testing.T) {
		wf, _, err := config.Load(goodFixture)
		if err != nil {
			t.Fatal(err)
		}
		kind, err := kindOf(wf)
		if err != nil {
			t.Fatal(err)
		}
		got := kind.build(sourceBuild{wf: wf, repoDir: t.TempDir(), gh: &fakeGH{}, log: discardLogger()})
		if _, ok := got.(github.IssueSource); !ok {
			t.Fatalf("build = %T, want github.IssueSource", got)
		}
		if url := kind.itemURL("o/r", "117"); url != "https://github.com/o/r/issues/117" {
			t.Fatalf("itemURL = %q", url)
		}

		bare := &config.Workflow{Sources: []config.Source{{Type: "github_issues"}}}
		bareKind, err := kindOf(bare)
		if err != nil {
			t.Fatal(err)
		}
		err = bareKind.discoverable(sourceBuild{wf: bare})
		if err == nil || err.Error() != "no github_issues source with select.label declared" {
			t.Fatalf("discoverable = %v", err)
		}
	})

	t.Run("local_backlog", func(t *testing.T) {
		root := t.TempDir()
		wf := &config.Workflow{Sources: []config.Source{{
			ID: "backlog", Type: "local_backlog", Path: "backlog", Repo: "o/r",
		}}}
		kind, err := kindOf(wf)
		if err != nil {
			t.Fatal(err)
		}
		b := sourceBuild{wf: wf, configDir: root, gh: &fakeGH{}, log: discardLogger()}
		if err := kind.discoverable(b); err == nil {
			t.Fatal("discoverable succeeded for a missing backlog directory")
		}
		if url := kind.itemURL("o/r", "ship-login"); url != "" {
			t.Fatalf("itemURL = %q, want empty", url)
		}

		dir := filepath.Join(root, "backlog")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		// A ready file beside the config must not be listed. Only the resolved
		// backlog directory is the source root.
		writeBacklog(t, root, "decoy", "ready")
		writeBacklog(t, dir, "ship-login", "ready")

		got := kind.build(b)
		bs, ok := got.(*backlog.Source)
		if !ok {
			t.Fatalf("build = %T, want *backlog.Source", got)
		}
		keys, err := bs.List(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != 1 || keys[0] != "ship-login" {
			t.Fatalf("List = %v, want [ship-login]", keys)
		}
	})
}

func TestDaemonLocalBacklogListsReadyAndHoldsOnEscalate(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "backlog")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeBacklog(t, dir, "ship-login", "ready")
	writeBacklog(t, dir, "scratch", "draft")

	wf := &config.Workflow{
		Sources: []config.Source{{
			ID: "backlog", Type: "local_backlog", Path: "backlog",
			Repo: "owner/name", EmitsTo: "intake",
		}},
		States: map[string]config.State{
			"escalated": {Terminal: "needs_human", Alert: true},
		},
	}
	kind, err := kindOf(wf)
	if err != nil {
		t.Fatal(err)
	}
	src := kind.build(sourceBuild{
		wf: wf, configDir: root, gh: &fakeGH{}, log: discardLogger(),
	})
	st := newStore(t)
	sel := source.Selector(wf.SourceSelect())
	dc := doneChecker{
		source: src, store: st, wf: wf,
		settled:  map[string]bool{"escalated": true},
		selector: sel,
		log:      discardLogger(),
	}
	sched := scheduler.Scheduler{
		List: func(ctx context.Context) ([]string, error) {
			return src.List(ctx, sel)
		},
		Disposition: dc.disposition,
	}

	keys, err := sched.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] != "ship-login" {
		t.Fatalf("List = %v, want [ship-login]", keys)
	}

	if err := st.CreateTask(ctx, &store.Task{
		ID:           engine.TaskID("ship-login"),
		Key:          "ship-login",
		CurrentState: "escalated",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.disposition(ctx, "ship-login"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "ship-login.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "status: held") {
		t.Fatalf("ship-login.md = %s, want status: held", data)
	}
}

func TestRepoSlug_FirstSourceWhateverType(t *testing.T) {
	wf := &config.Workflow{Sources: []config.Source{{
		Type: "local_backlog", Repo: "owner/name", Path: "backlog",
	}}}
	if got := repoSlug(wf); got != "owner/name" {
		t.Fatalf("repoSlug = %q, want owner/name", got)
	}
}

const localDoctorWorkflow = `
version: 0
name: test-pipeline
entry_state: intake
policies:
  max_concurrent_tasks: 1
sources:
  - id: backlog
    type: local_backlog
    path: backlog
    repo: owner/name
    emits_to: intake
roles:
  implementer:
    launch: ["claude"]
  reviewer:
    launch: ["claude"]
gates:
  pr_exists: { type: github_pr, head: "{branch}" }
states:
  intake:
    transitions:
      - when: { event: scheduled }
        to: implementing
  implementing:
    entry: { spawn: implementer }
    transitions:
      - when: { event: agent.done }
        evaluate: { gate: pr_exists }
        branch: { pass: merged, fail: escalated }
      - when: { timeout: 45m }
        to: escalated
  merged: { terminal: success }
  escalated: { terminal: needs_human, alert: true }
`

func TestDoctorEnv_LocalBacklogRepoRunsGHRepo(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "pipeline.yaml")
	if err := os.WriteFile(cfg, []byte(localDoctorWorkflow), 0o644); err != nil {
		t.Fatal(err)
	}
	cf := commonFlags{config: cfg, repo: dir, commandTimeout: time.Second}
	env, err := cf.doctorEnv()
	if err != nil {
		t.Fatal(err)
	}
	if env.RepoSlug != "owner/name" {
		t.Fatalf("RepoSlug = %q, want owner/name", env.RepoSlug)
	}
	env.Runner = &proc.Fake{Responder: func(c proc.Call) ([]byte, error) {
		if c.Name == "gh" && len(c.Args) > 0 && c.Args[0] == "repo" {
			return []byte(`{"nameWithOwner":"owner/name"}`), nil
		}
		return nil, errors.New("unexpected " + c.Name)
	}}
	env.LookPath = func(bin string) (string, error) { return "/usr/bin/" + bin, nil }
	env.Getenv = func(string) string { return "" }

	var ghRepo doctor.Result
	found := false
	for _, r := range doctor.Run(context.Background(), env, false) {
		if r.Name == "gh-repo" {
			ghRepo = r
			found = true
		}
	}
	if !found {
		t.Fatal("gh-repo check did not run")
	}
	if ghRepo.Status == doctor.StatusSkip {
		t.Fatalf("gh-repo skipped: %s", ghRepo.Detail)
	}
	if ghRepo.Status != doctor.StatusPass {
		t.Fatalf("gh-repo = %s (%s)", ghRepo.Status, ghRepo.Detail)
	}
}

func writeBacklog(t *testing.T, dir, key, status string) {
	t.Helper()
	body := "---\ntitle: " + key + "\nstatus: " + status + "\n---\n\nWork.\n"
	if err := os.WriteFile(filepath.Join(dir, key+".md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
