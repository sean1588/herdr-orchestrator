package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/exec"
	"github.com/sean1588/herdr-orchestrator/internal/proc"
)

const testConfig = `
version: 0
name: test-pipeline
entry_state: intake
policies:
  max_concurrent_tasks: 1
sources:
  - id: gh_issues
    type: github_issues
    repo: owner/name
    select: { label: agent-ready }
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

type fakeSmoker struct {
	err       error
	fail      func(launch []string) error // if set, decides the error per call
	calls     int
	launch    []string
	launches  [][]string
	dir       string
	dirs      []string
	dirExists bool // whether dir existed when the smoke test ran in it
}

func (f *fakeSmoker) SmokeKickoff(ctx context.Context, dir string, launch []string, kickoff string) error {
	f.calls++
	f.launch = slices.Clone(launch)
	f.launches = append(f.launches, f.launch)
	f.dir = dir
	f.dirs = append(f.dirs, dir)
	_, err := os.Stat(dir)
	f.dirExists = err == nil
	if f.fail != nil {
		return f.fail(launch)
	}
	return f.err
}

// healthyEnv is an environment where every check passes: every command the
// checks run succeeds, every binary resolves, the base is current.
func healthyEnv(t *testing.T) (Env, *proc.Fake) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "pipeline.yaml")
	if err := os.WriteFile(cfgPath, []byte(testConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	wf, _, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatalf("fixture config must be valid: %v", err)
	}

	f := &proc.Fake{Responder: func(c proc.Call) ([]byte, error) {
		switch {
		case c.Name == "herdr" && c.Args[0] == "--version":
			return []byte("herdr 0.8.2\n"), nil
		case c.Name == "gh" && c.Args[0] == "auth":
			return []byte(authStatus("'gist', 'read:org', 'repo', 'workflow'")), nil
		case c.Name == "gh" && c.Args[0] == "label":
			return []byte(`[{"name":"agent-ready"},{"name":"bug"}]`), nil
		case c.Name == "git" && c.Args[0] == "rev-list":
			return []byte("0\n"), nil
		case c.Name == "git" && c.Args[0] == "remote":
			return []byte("https://github.com/owner/name.git\n"), nil
		case c.Name == "git" && c.Args[0] == "config":
			return []byte("\n!/usr/local/bin/gh auth git-credential\n"), nil
		case c.Name == "gh" && c.Args[0] == "api":
			return ghAPI(repoSquashAllowed, rulesNone, protectionNone)(c)
		}
		return nil, nil
	}}

	return Env{
		Runner:       f,
		Smoker:       &fakeSmoker{},
		ConfigPath:   cfgPath,
		ConfigSource: []byte(testConfig),
		Workflow:     wf,
		RepoDir:      dir,
		RepoSlug:     "owner/name",
		Base:         "main",
		Label:        "agent-ready",
		WorktreesDir: filepath.Join(dir, "wt"),
		TaskDir:      filepath.Join(dir, "tasks"),
		DBPath:       filepath.Join(dir, "test.db"),
		TempDir:      dir,
		Getenv:       func(string) string { return "" },
		LookPath:     func(c string) (string, error) { return "/usr/local/bin/" + c, nil },
	}, f
}

func byName(results []Result, name string) Result {
	for _, r := range results {
		if r.Name == name {
			return r
		}
	}
	return Result{Name: name, Status: "missing"}
}

func TestRun_HealthyEnvironmentPassesEverything(t *testing.T) {
	env, _ := healthyEnv(t)
	results := Run(context.Background(), env, true)

	if len(results) != len(Checks()) {
		t.Fatalf("got %d results for %d checks", len(results), len(Checks()))
	}
	for _, r := range results {
		// A github_issues workflow has no backlog directory. That check skips;
		// a skip is not a failure.
		if r.Name == "source-backlog" {
			if r.Status != StatusSkip {
				t.Errorf("source-backlog = %s (%s), want skip", r.Status, r.Detail)
			}
			continue
		}
		if r.Status != StatusPass {
			t.Errorf("check %q = %s (%s)", r.Name, r.Status, r.Detail)
		}
	}
	if Failed(results) {
		t.Error("a healthy environment must not report failure")
	}
}

// Every non-passing result has to carry a fix. A preflight that reports a
// symptom without a remedy is just a slower way to be confused.
func TestEveryNonPassingResultCarriesAFix(t *testing.T) {
	env, f := healthyEnv(t)
	f.Responder = func(c proc.Call) ([]byte, error) { return nil, errors.New("boom") }
	env.LookPath = func(c string) (string, error) { return "", errors.New("not found") }
	env.Getenv = func(string) string { return "tok" }
	env.DBPath = filepath.Join(t.TempDir(), "nonexistent-dir", "x.db")

	for _, r := range Run(context.Background(), env, true) {
		if (r.Status == StatusWarn || r.Status == StatusFail) && r.Fix == "" {
			t.Errorf("check %q is %s with no fix: %s", r.Name, r.Status, r.Detail)
		}
	}
}

func TestChecks_FailureModes(t *testing.T) {
	tests := []struct {
		name       string
		check      string
		mutate     func(*Env, *proc.Fake)
		wantStatus Status
		wantDetail string
	}{
		{
			name:  "gh not authenticated",
			check: "gh-auth",
			mutate: func(e *Env, f *proc.Fake) {
				f.Responder = func(c proc.Call) ([]byte, error) {
					if c.Name == "gh" && c.Args[0] == "auth" {
						return nil, errors.New("not logged in")
					}
					return nil, nil
				}
			},
			wantStatus: StatusFail,
			wantDetail: "not authenticated",
		},
		{
			name:       "a token in the environment is a warning, not a failure",
			check:      "gh-token-env",
			mutate:     func(e *Env, f *proc.Fake) { e.Getenv = func(v string) string { return "ghp_secret" } },
			wantStatus: StatusWarn,
			wantDetail: "GITHUB_TOKEN",
		},
		{
			name:  "base branch behind origin",
			check: "repo-base-current",
			mutate: func(e *Env, f *proc.Fake) {
				f.Responder = func(c proc.Call) ([]byte, error) {
					if c.Name == "git" && c.Args[0] == "rev-list" {
						return []byte("7\n"), nil
					}
					return nil, nil
				}
			},
			wantStatus: StatusWarn,
			wantDetail: "7 commit(s) behind",
		},
		{
			name:  "source label missing",
			check: "gh-label",
			mutate: func(e *Env, f *proc.Fake) {
				f.Responder = func(c proc.Call) ([]byte, error) {
					if c.Name == "gh" && c.Args[0] == "label" {
						return []byte(`[{"name":"bug"}]`), nil
					}
					return nil, nil
				}
			},
			wantStatus: StatusWarn,
			wantDetail: "does not exist",
		},
		{
			name:  "task dir not given is a skip, not a silent pass",
			check: "task-dir",
			mutate: func(e *Env, f *proc.Fake) {
				e.TaskDir = ""
			},
			wantStatus: StatusSkip,
			wantDetail: "temp dir",
		},
		{
			name:  "task dir cannot be created",
			check: "task-dir",
			mutate: func(e *Env, f *proc.Fake) {
				// A path below an existing FILE cannot be MkdirAll'd.
				e.TaskDir = filepath.Join(e.ConfigPath, "tasks")
			},
			wantStatus: StatusFail,
			wantDetail: "cannot create",
		},
		{
			name:  "herdr server unreachable",
			check: "herdr-server",
			mutate: func(e *Env, f *proc.Fake) {
				f.Responder = func(c proc.Call) ([]byte, error) {
					if c.Name == "herdr" && c.Args[0] == "pane" {
						return nil, errors.New("connection refused")
					}
					return []byte("herdr 0.8.2"), nil
				}
			},
			wantStatus: StatusFail,
			wantDetail: "cannot reach the herdr server",
		},
		{
			name:  "agent binary missing",
			check: "agent-binary",
			mutate: func(e *Env, f *proc.Fake) {
				e.LookPath = func(c string) (string, error) {
					if c == "claude" {
						return "", errors.New("not found")
					}
					return "/usr/local/bin/" + c, nil
				}
			},
			wantStatus: StatusFail,
			wantDetail: "not on PATH: claude",
		},
		{
			name:       "kickoff not accepted",
			check:      "kickoff-delivery",
			mutate:     func(e *Env, f *proc.Fake) { e.Smoker = &fakeSmoker{err: errors.New("agent still idle")} },
			wantStatus: StatusFail,
			wantDetail: "did not accept a kickoff",
		},
		{
			name:  "unparseable config",
			check: "config",
			mutate: func(e *Env, f *proc.Fake) {
				e.ConfigSource = []byte("version: 0\nname: broken\nstates: {}\n")
			},
			wantStatus: StatusFail,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, f := healthyEnv(t)
			tc.mutate(&env, f)
			got := byName(Run(context.Background(), env, true), tc.check)
			if got.Status != tc.wantStatus {
				t.Fatalf("check %q = %s (%s), want %s", tc.check, got.Status, got.Detail, tc.wantStatus)
			}
			if tc.wantDetail != "" && !strings.Contains(got.Detail, tc.wantDetail) {
				t.Errorf("detail = %q, want it to mention %q", got.Detail, tc.wantDetail)
			}
		})
	}
}

// The token check must never echo the value it found — doctor output gets pasted
// into issues and chat logs.
func TestGHTokenEnvNeverPrintsTheValue(t *testing.T) {
	const secret = "ghp_thisisasecretvalue"
	env, _ := healthyEnv(t)
	env.Getenv = func(v string) string {
		if v == "GITHUB_TOKEN" {
			return secret
		}
		return ""
	}
	r := byName(Run(context.Background(), env, true), "gh-token-env")
	if strings.Contains(r.Detail+r.Fix, secret) {
		t.Fatalf("the token value leaked into the report: %+v", r)
	}
}

// authStatus is a synthetic `gh auth status` for one logged-in account. An empty
// scopes argument omits the scopes line, as gh does for a fine-grained PAT.
func authStatus(scopes string) string {
	s := "github.com\n" +
		"  ✓ Logged in to github.com account someone (keyring)\n" +
		"  - Active account: true\n" +
		"  - Git operations protocol: https\n" +
		"  - Token: gho_************************************\n"
	if scopes != "" {
		s += "  - Token scopes: " + scopes + "\n"
	}
	return s
}

// withAuthStatus scripts `gh auth status` over the healthy responder.
func withAuthStatus(f *proc.Fake, status string) {
	healthy := f.Responder
	f.Responder = func(c proc.Call) ([]byte, error) {
		if c.Name == "gh" && c.Args[0] == "auth" {
			return []byte(status), nil
		}
		return healthy(c)
	}
}

func TestGHTokenScopes(t *testing.T) {
	tests := []struct {
		name       string
		status     string
		wantStatus Status
		wantDetail string
		wantFix    string
	}{
		{
			name:       "repo and workflow",
			status:     authStatus("'gist', 'read:org', 'repo', 'workflow'"),
			wantStatus: StatusPass,
			wantDetail: "token can push code and workflow files",
		},
		{
			name:       "repo without workflow warns with the one-line fix",
			status:     authStatus("'gist', 'read:org', 'repo'"),
			wantStatus: StatusWarn,
			wantDetail: "cannot push files under .github/workflows/",
			wantFix:    "gh auth refresh -h github.com -s workflow",
		},
		{
			name:       "no repo scope fails",
			status:     authStatus("'gist', 'read:org'"),
			wantStatus: StatusFail,
			wantDetail: "cannot push branches",
			wantFix:    "gh auth refresh -h github.com -s repo",
		},
		{
			name:       "no scopes line is unreadable, not a failure",
			status:     authStatus(""),
			wantStatus: StatusWarn,
			wantDetail: "unreadable",
			wantFix:    "check the token's permissions",
		},
		{
			name: "only the active account's scopes count",
			status: authStatus("'repo'") +
				"\n  ✓ Logged in to github.com account other (keyring)\n" +
				"  - Active account: false\n" +
				"  - Token scopes: 'repo', 'workflow'\n",
			wantStatus: StatusWarn,
			wantFix:    "-s workflow",
		},
		{
			name: "an inactive account listed first is skipped",
			status: "github.com\n" +
				"  ✓ Logged in to github.com account other (keyring)\n" +
				"  - Active account: false\n" +
				"  - Token scopes: 'gist'\n" +
				"\n  ✓ Logged in to github.com account someone (keyring)\n" +
				"  - Active account: true\n" +
				"  - Token scopes: 'repo', 'workflow'\n",
			wantStatus: StatusPass,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, f := healthyEnv(t)
			withAuthStatus(f, tc.status)
			got := byName(Run(context.Background(), env, true), "gh-token-scopes")
			if got.Status != tc.wantStatus {
				t.Fatalf("gh-token-scopes = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			if !strings.Contains(got.Detail, tc.wantDetail) {
				t.Errorf("detail = %q, want it to mention %q", got.Detail, tc.wantDetail)
			}
			if !strings.Contains(got.Fix, tc.wantFix) {
				t.Errorf("fix = %q, want it to mention %q", got.Fix, tc.wantFix)
			}
		})
	}
}

// A token missing only `workflow` is the stock `gh auth login` token: it must
// not stop the daemon. A token missing `repo` cannot push anything and must.
func TestFailed_TokenScopes(t *testing.T) {
	tests := []struct {
		name   string
		scopes string
		want   bool
	}{
		{"repo only", "'gist', 'read:org', 'repo'", false},
		{"no repo", "'gist', 'read:org'", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, f := healthyEnv(t)
			withAuthStatus(f, authStatus(tc.scopes))
			if got := Failed(Run(context.Background(), env, true)); got != tc.want {
				t.Errorf("Failed() = %v, want %v", got, tc.want)
			}
		})
	}
}

// withHerdrVersion scripts `herdr --version` over the healthy responder.
func withHerdrVersion(f *proc.Fake, line string) {
	healthy := f.Responder
	f.Responder = func(c proc.Call) ([]byte, error) {
		if c.Name == "herdr" && c.Args[0] == "--version" {
			return []byte(line + "\n"), nil
		}
		return healthy(c)
	}
}

func TestHerdrVersion(t *testing.T) {
	tests := []struct {
		name       string
		line       string
		wantStatus Status
		wantDetail string
		wantFix    string
	}{
		{"below the range fails", "herdr 0.7.9", StatusFail, "older than the oldest version this build was tested with (0.8.2)", "herdr update"},
		{"the tested min passes", "herdr 0.8.2", StatusPass, "within the tested range 0.8.2–0.9.3", ""},
		{"the tested max passes", "herdr 0.9.3", StatusPass, "within the tested range", ""},
		{"above the range warns", "herdr 0.9.4", StatusWarn, "newer than the last version this build was tested with (0.9.3)", "full doctor"},
		{"compared as integers, not strings", "herdr 0.10.0", StatusWarn, "herdr 0.10.0 is newer", "full doctor"},
		{"unparseable warns and names the line", "herdr dev", StatusWarn, `cannot parse herdr version from "herdr dev"`, "0.8.2–0.9.3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, f := healthyEnv(t)
			withHerdrVersion(f, tc.line)
			got := byName(Run(context.Background(), env, true), "herdr-version")
			if got.Status != tc.wantStatus {
				t.Fatalf("herdr-version = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			if !strings.Contains(got.Detail, tc.wantDetail) {
				t.Errorf("detail = %q, want it to mention %q", got.Detail, tc.wantDetail)
			}
			if !strings.Contains(got.Fix, tc.wantFix) {
				t.Errorf("fix = %q, want it to mention %q", got.Fix, tc.wantFix)
			}
		})
	}
}

// A herdr newer than the tested range must not stop the daemon; one older than
// it must.
func TestFailed_HerdrVersion(t *testing.T) {
	tests := []struct {
		line string
		want bool
	}{
		{"herdr 0.10.0", false},
		{"herdr 0.7.9", true},
	}
	for _, tc := range tests {
		t.Run(tc.line, func(t *testing.T) {
			env, f := healthyEnv(t)
			withHerdrVersion(f, tc.line)
			if got := Failed(Run(context.Background(), env, true)); got != tc.want {
				t.Errorf("Failed() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The check ignores the constants' parse error, so this is what guarantees a
// bumped constant is well-formed and the range is not inverted.
func TestHerdrTestedRangeParsesAndIsOrdered(t *testing.T) {
	lo, ok := parseVersion(exec.HerdrTestedMin)
	if !ok {
		t.Fatalf("HerdrTestedMin %q is not X.Y.Z", exec.HerdrTestedMin)
	}
	hi, ok := parseVersion(exec.HerdrTestedMax)
	if !ok {
		t.Fatalf("HerdrTestedMax %q is not X.Y.Z", exec.HerdrTestedMax)
	}
	if slices.Compare(lo[:], hi[:]) > 0 {
		t.Errorf("HerdrTestedMin %s is above HerdrTestedMax %s", exec.HerdrTestedMin, exec.HerdrTestedMax)
	}
}

// withGit scripts origin's url and the credential.helper lookup over the healthy
// responder. A nil helper is `git config` exiting 1: nothing set.
func withGit(f *proc.Fake, remote string, helper []byte) {
	healthy := f.Responder
	f.Responder = func(c proc.Call) ([]byte, error) {
		switch {
		case c.Name == "git" && c.Args[0] == "remote":
			return []byte(remote + "\n"), nil
		case c.Name == "git" && c.Args[0] == "config":
			if helper == nil {
				return nil, errors.New("exit status 1")
			}
			return helper, nil
		}
		return healthy(c)
	}
}

// gh-token-scopes reads gh's token; git pushes with its credential helper's.
// Only a helper that asks gh carries a scope added with `gh auth refresh`.
func TestGitCredentialHelper(t *testing.T) {
	tests := []struct {
		name       string
		remote     string
		helper     []byte
		wantStatus Status
		wantDetail string
	}{
		{"keychain helper warns", "https://github.com/o/r.git", []byte("osxkeychain\n"), StatusWarn, "helper: osxkeychain"},
		{"gh after a clearing line passes", "https://github.com/o/r.git", []byte("\n!/usr/local/bin/gh auth git-credential\n"), StatusPass, "git pushes with gh's credential"},
		{"scp-like ssh remote passes", "git@github.com:o/r.git", nil, StatusPass, "pushes use ssh"},
		{"ssh url passes", "ssh://git@github.com/o/r.git", nil, StatusPass, "pushes use ssh"},
		{"no helper warns with none", "https://github.com/o/r.git", nil, StatusWarn, "helper: none"},
		{"gh listed before another helper still passes", "https://github.com/o/r.git", []byte("!/usr/local/bin/gh auth git-credential\nstore\n"), StatusPass, "gh's credential"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, f := healthyEnv(t)
			withGit(f, tc.remote, tc.helper)
			got := byName(Run(context.Background(), env, true), "git-credential-helper")
			if got.Status != tc.wantStatus {
				t.Fatalf("git-credential-helper = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			if !strings.Contains(got.Detail, tc.wantDetail) {
				t.Errorf("detail = %q, want it to mention %q", got.Detail, tc.wantDetail)
			}
			if got.Status == StatusWarn && !strings.Contains(got.Fix, "gh auth setup-git") {
				t.Errorf("fix = %q, want it to name gh auth setup-git", got.Fix)
			}
		})
	}
}

// The helper lookup is keyed on origin's scheme and host, which is what git's
// credential config matches on, and runs in the repo so its local config counts.
func TestGitCredentialHelperLooksUpOriginsHost(t *testing.T) {
	env, f := healthyEnv(t)
	withGit(f, "https://github.com/o/r.git", []byte("osxkeychain\n"))
	Run(context.Background(), env, true)
	for _, c := range f.Snapshot() {
		if c.Name == "git" && c.Args[0] == "config" {
			if want := "config --get-urlmatch credential.helper https://github.com/"; strings.Join(c.Args, " ") != want {
				t.Errorf("lookup = %q, want %q", strings.Join(c.Args, " "), want)
			}
			if c.Dir != env.RepoDir {
				t.Errorf("lookup ran in %q, want %q", c.Dir, env.RepoDir)
			}
			return
		}
	}
	t.Fatal("no credential.helper lookup was made")
}

// A keychain helper may well work today; it must not stop the daemon.
func TestFailed_KeychainHelperDoesNotRefuseStart(t *testing.T) {
	env, f := healthyEnv(t)
	withGit(f, "https://github.com/o/r.git", []byte("osxkeychain\n"))
	if Failed(Run(context.Background(), env, false)) {
		t.Error("an osxkeychain helper must warn, not fail")
	}
}

// Starting the daemon must never launch an agent, so the expensive check is
// skipped — and skipped visibly, not silently dropped from the report.
func TestQuickModeSkipsTheExpensiveCheckWithoutRunningIt(t *testing.T) {
	env, _ := healthyEnv(t)
	smoker := &fakeSmoker{}
	env.Smoker = smoker

	results := Run(context.Background(), env, false)
	r := byName(results, "kickoff-delivery")
	if r.Status != StatusSkip {
		t.Errorf("kickoff-delivery = %s, want skip", r.Status)
	}
	if smoker.calls != 0 {
		t.Errorf("quick mode launched an agent %d time(s)", smoker.calls)
	}
	if len(results) != len(Checks()) {
		t.Errorf("skipped checks must still appear in the report: %d of %d", len(results), len(Checks()))
	}
	if Failed(results) {
		t.Error("a skipped check must not fail the run")
	}
}

// Warnings are things worth saying, not reasons to refuse to start.
func TestFailedIgnoresWarnings(t *testing.T) {
	if Failed([]Result{{Status: StatusWarn}, {Status: StatusPass}, {Status: StatusSkip}}) {
		t.Error("warnings and skips must not count as failure")
	}
	if !Failed([]Result{{Status: StatusPass}, {Status: StatusFail}}) {
		t.Error("a failure must be reported")
	}
}

// Two roles that share an argv are one line. A third role with a different argv
// is a second smoke, and the passing message names both lines.
func TestKickoffDeliverySmokesEachDistinctLine(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Workflow = &config.Workflow{Roles: map[string]config.Role{
		"implementer": {Launch: []string{"grok", "--always-approve"}},
		"reviewer":    {Launch: []string{"claude", "--model", "opus"}},
		"triager":     {Launch: []string{"claude", "--model", "opus"}},
	}}
	smoker := &fakeSmoker{}
	env.Smoker = smoker

	got := checkKickoffDelivery(context.Background(), env)

	if got.Status != StatusPass {
		t.Fatalf("kickoff-delivery = %s (%s), want pass", got.Status, got.Detail)
	}
	want := [][]string{{"grok", "--always-approve"}, {"claude", "--model", "opus"}}
	if !slices.EqualFunc(smoker.launches, want, slices.Equal) {
		t.Fatalf("smoked %v, want one call per distinct argv %v", smoker.launches, want)
	}
	for _, line := range []string{"grok --always-approve", "claude --model opus"} {
		if !strings.Contains(got.Detail, line) {
			t.Errorf("detail = %q, want it to name %q", got.Detail, line)
		}
	}
	if len(smoker.dirs) != 2 || smoker.dirs[0] != env.TempDir || smoker.dirs[1] != env.TempDir {
		t.Errorf("smoke dirs = %v, want both in the one scratch dir %s", smoker.dirs, env.TempDir)
	}
}

// Three roles with one argv are one line: a single smoke, and a pass.
func TestKickoffDeliverySharedLaunchSmokesOnce(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Workflow = &config.Workflow{Roles: map[string]config.Role{
		"implementer": {Launch: []string{"claude"}},
		"reviewer":    {Launch: []string{"claude"}},
		"triager":     {Launch: []string{"claude"}},
	}}
	smoker := &fakeSmoker{}
	env.Smoker = smoker

	got := checkKickoffDelivery(context.Background(), env)

	if got.Status != StatusPass {
		t.Fatalf("kickoff-delivery = %s (%s), want pass", got.Status, got.Detail)
	}
	if smoker.calls != 1 {
		t.Fatalf("smoker calls = %d, want 1", smoker.calls)
	}
	if !strings.Contains(got.Detail, "claude accepted a kickoff") {
		t.Errorf("detail = %q, want it to name the line", got.Detail)
	}
}

// A line that accepts a kickoff does not excuse one that does not, and a failure
// does not stop the remaining lines. The result stays one row: it names each
// broken line, the roles that use it, and the error.
func TestKickoffDeliveryReportsEveryBrokenLine(t *testing.T) {
	claude := []string{"claude", "--model", "opus", "--effort", "high"}
	grok := []string{"grok", "--always-approve"}
	wf := &config.Workflow{Roles: map[string]config.Role{
		"implementer": {Launch: grok},
		"reviewer":    {Launch: claude},
		"triager":     {Launch: claude},
	}}
	claudeErr := errors.New("agent still unknown")
	grokErr := errors.New("grok refused")

	t.Run("later line fails", func(t *testing.T) {
		env, _ := healthyEnv(t)
		env.Workflow = wf
		smoker := &fakeSmoker{fail: func(launch []string) error {
			if slices.Equal(launch, claude) {
				return claudeErr
			}
			return nil
		}}
		env.Smoker = smoker

		got := checkKickoffDelivery(context.Background(), env)

		if got.Status != StatusFail {
			t.Fatalf("kickoff-delivery = %s (%s), want fail", got.Status, got.Detail)
		}
		want := [][]string{grok, claude}
		if !slices.EqualFunc(smoker.launches, want, slices.Equal) {
			t.Fatalf("smoked %v, want both lines even though the second failed", smoker.launches)
		}
		wantDetail := fmt.Sprintf("claude --model opus --effort high (reviewer, triager) did not accept a kickoff in %s: %v",
			env.TempDir, claudeErr)
		if got.Detail != wantDetail {
			t.Errorf("detail = %q, want %q", got.Detail, wantDetail)
		}
		if !strings.Contains(got.Fix, "first-launch dialog") {
			t.Errorf("fix = %q, want today's fix text", got.Fix)
		}
	})

	t.Run("every line fails", func(t *testing.T) {
		env, _ := healthyEnv(t)
		env.Workflow = wf
		smoker := &fakeSmoker{fail: func(launch []string) error {
			switch {
			case slices.Equal(launch, grok):
				return grokErr
			case slices.Equal(launch, claude):
				return claudeErr
			default:
				return errors.New("unexpected launch")
			}
		}}
		env.Smoker = smoker

		got := checkKickoffDelivery(context.Background(), env)

		if got.Status != StatusFail {
			t.Fatalf("kickoff-delivery = %s (%s), want fail", got.Status, got.Detail)
		}
		want := [][]string{grok, claude}
		if !slices.EqualFunc(smoker.launches, want, slices.Equal) {
			t.Fatalf("smoked %v, want both lines", smoker.launches)
		}
		wantDetail := fmt.Sprintf(
			"grok --always-approve (implementer) did not accept a kickoff in %s: %v; claude --model opus --effort high (reviewer, triager) did not accept a kickoff in %s: %v",
			env.TempDir, grokErr, env.TempDir, claudeErr)
		if got.Detail != wantDetail {
			t.Errorf("detail = %q, want %q", got.Detail, wantDetail)
		}
	})
}

// The smoke order follows the alphabetically-first role of each line, every
// run. Map iteration must not decide it. A shared argv is one line; a shorter
// argv that shares a prefix is another.
func TestKickoffDeliverySmokeOrderIsStable(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Workflow = &config.Workflow{Roles: map[string]config.Role{
		"zulu":        {Launch: []string{"zulu-agent"}},
		"implementer": {Launch: []string{"claude", "--flag"}},
		"reviewer":    {Launch: []string{"claude", "--flag"}},
		"triager":     {Launch: []string{"claude"}},
		"skipped":     {},
	}}
	want := [][]string{{"claude", "--flag"}, {"claude"}, {"zulu-agent"}}
	var detail string
	for i := 0; i < 20; i++ {
		smoker := &fakeSmoker{}
		env.Smoker = smoker
		got := checkKickoffDelivery(context.Background(), env)
		if got.Status != StatusPass {
			t.Fatalf("iteration %d: kickoff-delivery = %s (%s), want pass", i, got.Status, got.Detail)
		}
		if !slices.EqualFunc(smoker.launches, want, slices.Equal) {
			t.Fatalf("iteration %d: smoked %v, want %v", i, smoker.launches, want)
		}
		if i == 0 {
			detail = got.Detail
			continue
		}
		if got.Detail != detail {
			t.Fatalf("iteration %d detail = %q, want %q", i, got.Detail, detail)
		}
	}
	if detail != "claude --flag accepted a kickoff; claude accepted a kickoff; zulu-agent accepted a kickoff" {
		t.Errorf("detail = %q, want the lines in role order", detail)
	}
}

// No declared launch is a skip, with the same message as before, and nothing
// is launched. --quick never reaches the check; that is covered separately.
func TestKickoffDeliverySkipsWhenNoRoleLaunches(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Workflow = &config.Workflow{Roles: map[string]config.Role{
		"implementer": {},
		"reviewer":    {Launch: nil},
	}}
	smoker := &fakeSmoker{}
	env.Smoker = smoker

	got := checkKickoffDelivery(context.Background(), env)

	if got.Status != StatusSkip || got.Detail != "no role declares a launch command" {
		t.Fatalf("kickoff-delivery = %s (%s), want skip with today's message", got.Status, got.Detail)
	}
	if smoker.calls != 0 {
		t.Errorf("smoker calls = %d, want 0", smoker.calls)
	}
}

// The smoke test must launch the agent where real spawns launch it: the agent's
// behavior depends on its directory (a folder-trust dialog appears only where no
// ancestor is trusted), so a scratch dir under $TMPDIR tests the wrong thing. The
// scratch dir must also be gone afterwards, pass or fail.
func TestKickoffSmokeRunsInsideTheWorktreesDir(t *testing.T) {
	tests := []struct {
		name string
		err  error
		// worktreesDir is --worktrees-dir; false exercises the backend's default,
		// <repo>/.orchestrator/worktrees.
		worktreesDir bool
		wantStatus   Status
	}{
		{name: "accepted", worktreesDir: true, wantStatus: StatusPass},
		{name: "not accepted", worktreesDir: true, err: errors.New("agent still unknown"), wantStatus: StatusFail},
		{name: "default worktrees dir", worktreesDir: false, wantStatus: StatusPass},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := healthyEnv(t)
			root := t.TempDir()
			env.TempDir = ""
			env.RepoDir = filepath.Join(root, "repo")
			env.WorktreesDir = ""
			parent := filepath.Join(env.RepoDir, ".orchestrator", "worktrees")
			if tc.worktreesDir {
				env.WorktreesDir = filepath.Join(root, "wt")
				parent = env.WorktreesDir
			}
			if err := os.MkdirAll(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(parent, "existing"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			before := dirEntries(t, parent)
			smoker := &fakeSmoker{err: tc.err}
			env.Smoker = smoker

			got := checkKickoffDelivery(context.Background(), env)

			if got.Status != tc.wantStatus {
				t.Fatalf("kickoff-delivery = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			rel, err := filepath.Rel(parent, smoker.dir)
			if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
				t.Errorf("smoke test ran in %s, want a scratch dir inside %s", smoker.dir, parent)
			}
			if !smoker.dirExists {
				t.Errorf("scratch dir %s did not exist when the agent launched", smoker.dir)
			}
			if _, err := os.Stat(smoker.dir); !os.IsNotExist(err) {
				t.Errorf("scratch dir %s still exists after the check (stat err %v)", smoker.dir, err)
			}
			if after := dirEntries(t, parent); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("%s left behind: before %v, after %v", parent, before, after)
			}
		})
	}
}

// spawnsDir mirrors the backend's worktreeDir: inside the checkout by default,
// so the folder trust the user granted the repo covers every spawn.
func TestSpawnsDir(t *testing.T) {
	tests := []struct {
		name         string
		repoDir      string
		worktreesDir string
		want         string
	}{
		{name: "default is inside the repo", repoDir: "/home/u/repo", want: "/home/u/repo/.orchestrator/worktrees"},
		{name: "explicit dir wins", repoDir: "/home/u/repo", worktreesDir: "/elsewhere", want: "/elsewhere"},
		{name: "nothing known", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := spawnsDir(Env{RepoDir: tc.repoDir, WorktreesDir: tc.worktreesDir}); got != tc.want {
				t.Errorf("spawnsDir = %q, want %q", got, tc.want)
			}
		})
	}
}

// The default worktrees dir sits inside the checkout, so the check keeps it out
// of `git status` through the local info/exclude — once, however often doctor
// runs — and leaves the repo alone when --worktrees-dir points elsewhere.
func TestWorktreesDirExcludesTheDefaultFromGit(t *testing.T) {
	tests := []struct {
		name      string
		outside   bool
		wantLines int
	}{
		{name: "default dir is excluded exactly once", wantLines: 1},
		{name: "explicit dir outside the repo leaves exclude alone", outside: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			runner := proc.New()
			repo := t.TempDir()
			if _, err := runner.Run(ctx, "", "git", "init", "-q", repo); err != nil {
				t.Fatalf("git init: %v", err)
			}
			exclude := filepath.Join(repo, ".git", "info", "exclude")
			before, _ := os.ReadFile(exclude)

			env, _ := healthyEnv(t)
			env.Runner = runner
			env.RepoDir = repo
			env.WorktreesDir = ""
			if tc.outside {
				env.WorktreesDir = filepath.Join(t.TempDir(), "wt")
			}
			for range 2 {
				if got := checkWorktreesDir(ctx, env.withDefaults()); got.Status != StatusPass {
					t.Fatalf("worktrees-dir = %s (%s), want pass", got.Status, got.Detail)
				}
			}

			after, _ := os.ReadFile(exclude)
			if tc.outside && string(after) != string(before) {
				t.Errorf("exclude changed with --worktrees-dir outside the repo:\nbefore %q\nafter  %q", before, after)
			}
			lines := 0
			for _, l := range strings.Split(string(after), "\n") {
				if l == ".orchestrator/" {
					lines++
				}
			}
			if lines != tc.wantLines {
				t.Errorf("exclude has %d .orchestrator/ lines, want %d:\n%s", lines, tc.wantLines, after)
			}
		})
	}
}

// apiReply is one scripted `gh api` response. stderr non-empty means the call
// failed the way gh fails: the body still on stdout, the message on stderr, and
// proc's runner folding stderr into the error.
type apiReply struct{ body, stderr string }

// Real response shapes. The unprotected trio is what this repo returns today
// (criterion 1 of the issue); the 403 is GitHub's reply to a non-admin reading
// classic protection; the "Not Found" 404 is what a repo the account cannot
// push to returns for the same read.
var (
	repoSquashAllowed  = apiReply{body: `{"full_name":"owner/name","allow_squash_merge":true,"allow_merge_commit":true,"allow_rebase_merge":true}`}
	repoSquashDisabled = apiReply{body: `{"full_name":"owner/name","allow_squash_merge":false,"allow_merge_commit":true,"allow_rebase_merge":true}`}

	rulesNone            = apiReply{body: `[]`}
	rulesRequireApproval = apiReply{body: `[{"type":"pull_request","parameters":{"required_approving_review_count":1,"dismiss_stale_reviews_on_push":false,"require_code_owner_review":false,"require_last_push_approval":false,"required_review_thread_resolution":false,"allowed_merge_methods":["merge","squash","rebase"]},"ruleset_source_type":"Repository","ruleset_source":"owner/name","ruleset_id":42}]`}
	rulesNoSquash        = apiReply{body: `[{"type":"pull_request","parameters":{"required_approving_review_count":0,"dismiss_stale_reviews_on_push":false,"require_code_owner_review":false,"require_last_push_approval":false,"required_review_thread_resolution":false,"allowed_merge_methods":["merge","rebase"]},"ruleset_source_type":"Repository","ruleset_source":"owner/name","ruleset_id":43}]`}
	rulesUnrelated       = apiReply{body: `[{"type":"deletion","ruleset_source_type":"Repository","ruleset_source":"owner/name","ruleset_id":44},{"type":"non_fast_forward","ruleset_source_type":"Repository","ruleset_source":"owner/name","ruleset_id":44}]`}

	protectionNone = apiReply{
		body:   `{"message":"Branch not protected","documentation_url":"https://docs.github.com/rest/branches/branch-protection#get-branch-protection","status":"404"}`,
		stderr: "gh: Branch not protected (HTTP 404)",
	}
	protectionNoAdmin = apiReply{
		body:   `{"message":"Must have admin rights to Repository.","documentation_url":"https://docs.github.com/rest/branches/branch-protection#get-branch-protection","status":"403"}`,
		stderr: "gh: Must have admin rights to Repository. (HTTP 403)",
	}
	protectionHidden = apiReply{
		body:   `{"message":"Not Found","documentation_url":"https://docs.github.com/rest/branches/branch-protection#get-branch-protection","status":"404"}`,
		stderr: "gh: Not Found (HTTP 404)",
	}
	protectionRequireApproval = apiReply{body: `{"url":"https://api.github.com/repos/owner/name/branches/main/protection","required_pull_request_reviews":{"url":"https://api.github.com/repos/owner/name/branches/main/protection/required_pull_request_reviews","dismiss_stale_reviews":false,"require_code_owner_reviews":false,"require_last_push_approval":false,"required_approving_review_count":1},"enforce_admins":{"url":"https://api.github.com/repos/owner/name/branches/main/protection/enforce_admins","enabled":false}}`}
)

// ghAPI routes `gh api <path>` to the reply for the endpoint the path names.
func ghAPI(repo, rules, protection apiReply) func(proc.Call) ([]byte, error) {
	return func(c proc.Call) ([]byte, error) {
		path := c.Args[1]
		r := repo
		switch {
		case strings.HasSuffix(path, "/protection"):
			r = protection
		case strings.Contains(path, "/rules/branches/"):
			r = rules
		}
		if r.stderr != "" {
			return []byte(r.body), fmt.Errorf("gh api %s: exit status 1: %s", path, r.stderr)
		}
		return []byte(r.body), nil
	}
}

// mergeEnv is the healthy environment with the merge-permission reads scripted
// and dry_run set as given. Every other command keeps its healthy reply, so a
// Failed() verdict speaks for this check alone.
func mergeEnv(t *testing.T, dryRun bool, repo, rules, protection apiReply) Env {
	t.Helper()
	env, f := healthyEnv(t)
	healthy := f.Responder
	f.Responder = func(c proc.Call) ([]byte, error) {
		if c.Name == "gh" && c.Args[0] == "api" {
			return ghAPI(repo, rules, protection)(c)
		}
		return healthy(c)
	}
	env.Workflow.Policies.DryRun = &dryRun
	return env
}

// Each row of the issue's warn/fail table. A blocker fails only when the daemon
// would actually merge; everything else is said, not refused.
func TestGHMergeAllowed(t *testing.T) {
	tests := []struct {
		name                    string
		dryRun                  bool
		repo, rules, protection apiReply
		wantStatus              Status
		wantDetail              string
	}{
		{"unprotected base passes", false, repoSquashAllowed, rulesNone, protectionNone, StatusPass, "nothing blocks"},
		{"rules unrelated to merging pass", false, repoSquashAllowed, rulesUnrelated, protectionNone, StatusPass, "nothing blocks"},
		{"ruleset approvals, merging for real", false, repoSquashAllowed, rulesRequireApproval, protectionNone, StatusFail, "ruleset 42 requires 1 approving review"},
		{"ruleset approvals under dry_run", true, repoSquashAllowed, rulesRequireApproval, protectionNone, StatusWarn, "dry_run is on"},
		{"ruleset excludes squash, merging for real", false, repoSquashAllowed, rulesNoSquash, protectionNone, StatusFail, "does not allow squash"},
		{"classic approvals, merging for real", false, repoSquashAllowed, rulesNone, protectionRequireApproval, StatusFail, "branch protection requires 1 approving review"},
		{"classic approvals under dry_run", true, repoSquashAllowed, rulesNone, protectionRequireApproval, StatusWarn, "dry_run is on"},
		{"protection unreadable without admin", false, repoSquashAllowed, rulesNone, protectionNoAdmin, StatusWarn, "HTTP 403"},
		{"protection hidden behind a 404", false, repoSquashAllowed, rulesNone, protectionHidden, StatusWarn, "unreadable"},
		{"squash disabled, merging for real", false, repoSquashDisabled, rulesNone, protectionNone, StatusFail, "allow_squash_merge: false"},
		{"squash disabled under dry_run", true, repoSquashDisabled, rulesNone, protectionNone, StatusWarn, "allow_squash_merge: false"},
		{"a blocker outranks unreadable protection", false, repoSquashAllowed, rulesRequireApproval, protectionNoAdmin, StatusFail, "ruleset 42"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := mergeEnv(t, tc.dryRun, tc.repo, tc.rules, tc.protection)
			got := byName(Run(context.Background(), env, false), "gh-merge-allowed")
			if got.Status != tc.wantStatus {
				t.Fatalf("gh-merge-allowed = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			if !strings.Contains(got.Detail, tc.wantDetail) {
				t.Errorf("detail = %q, want it to mention %q", got.Detail, tc.wantDetail)
			}
			if got.Status != StatusPass && !strings.Contains(got.Fix, "dry_run: true") {
				t.Errorf("fix must name both remedies, got %q", got.Fix)
			}
			// A bypass actor clears neither this check (the rules endpoint lists
			// every active rule) nor the merge (plain --squash, no --admin).
			if strings.Contains(got.Fix, "bypass") {
				t.Errorf("fix must not offer a bypass actor as a remedy, got %q", got.Fix)
			}
		})
	}
}

func TestSourceBacklog(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "present"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(root, "pipeline.yaml")
	missing := filepath.Join(root, "missing")
	tests := []struct {
		name       string
		src        config.Source
		wantStatus Status
		wantFix    string
	}{
		{
			name:       "directory exists",
			src:        config.Source{Type: "local_backlog", Path: "present", Repo: "owner/name"},
			wantStatus: StatusPass,
		},
		{
			name:       "directory missing",
			src:        config.Source{Type: "local_backlog", Path: "missing", Repo: "owner/name"},
			wantStatus: StatusFail,
			wantFix:    "mkdir -p " + missing,
		},
		{
			name:       "github source skips",
			src:        config.Source{Type: "github_issues", Repo: "owner/name"},
			wantStatus: StatusSkip,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := Env{
				ConfigPath: cfg,
				Workflow:   &config.Workflow{Sources: []config.Source{tc.src}},
			}
			got := checkSourceBacklog(context.Background(), env)
			if got.Status != tc.wantStatus {
				t.Fatalf("source-backlog = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			if got.Fix != tc.wantFix {
				t.Errorf("fix = %q, want %q", got.Fix, tc.wantFix)
			}
		})
	}
}

// An operator who hits the folder-trust dialog needs to be told it is the likely
// cause, not sent to debug the agent CLI's input handling.
func TestKickoffFailureNamesFirstLaunchDialog(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Smoker = &fakeSmoker{err: errors.New("agent still unknown")}
	got := checkKickoffDelivery(context.Background(), env)
	if got.Status != StatusFail || !strings.Contains(got.Fix, "first-launch dialog") {
		t.Errorf("fix = %q, want it to name a first-launch dialog", got.Fix)
	}
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

// The warn/fail split, pinned at the level that matters: a blocked base under
// dry_run must not make the daemon refuse to start, and the same base with
// dry_run off must.
func TestFailed_BlockedBaseRefusesStartOnlyWhenMergingForReal(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		env := mergeEnv(t, dryRun, repoSquashAllowed, rulesRequireApproval, protectionNone)
		if got := Failed(Run(context.Background(), env, false)); got == dryRun {
			t.Errorf("dry_run=%v: Failed = %v, want %v", dryRun, got, !dryRun)
		}
	}
}
