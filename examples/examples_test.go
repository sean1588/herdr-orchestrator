package examples

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/engine"
)

// writeFS materializes the embedded example into dir and returns the config path.
func writeFS(t *testing.T, dir string) string {
	t.Helper()
	for _, name := range []string{"default-pipeline.yaml", "prompts/triage.md", "prompts/review.md"} {
		data, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("embedded file %s: %v", name, err)
		}
		dst := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "default-pipeline.yaml")
}

func TestEmbeddedExampleIsValidAndExecutable(t *testing.T) {
	path := writeFS(t, t.TempDir())
	wf, warnings, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, w := range warnings {
		t.Logf("warning: %s", w)
	}
	if errs := engine.CheckExecutable(wf); len(errs) > 0 {
		t.Fatalf("CheckExecutable: %v", errs)
	}
}

// The example names stop_after itself. On the old file, pr is reached only
// through dry_run: true, which leaves StopAfter empty and DryRun set.
func TestEmbeddedExampleSetsStopAfter(t *testing.T) {
	path := writeFS(t, t.TempDir())
	wf, _, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if wf.Policies.StopAfter != config.StopAtPR {
		t.Errorf("StopAfter = %q, want %q", wf.Policies.StopAfter, config.StopAtPR)
	}
	if wf.Policies.DryRun != nil {
		t.Errorf("DryRun = %v, want nil", *wf.Policies.DryRun)
	}
}

// The engine writes PreviousRoundHeading into a re-review's task file. The
// rubric names that section without the markdown heading, so a search for the
// heading does not treat the rubric itself as a re-review.
func TestEmbeddedReviewRubricNamesPreviousRoundHeading(t *testing.T) {
	data, err := FS.ReadFile("prompts/review.md")
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	name := strings.TrimPrefix(engine.PreviousRoundHeading, "## ")
	if !strings.Contains(body, name) {
		t.Errorf("prompts/review.md does not contain %q", name)
	}
	if strings.Contains(body, engine.PreviousRoundHeading) {
		t.Errorf("prompts/review.md contains the heading %q", engine.PreviousRoundHeading)
	}
}

// Each finding is checked before the verdict. The three headings stay in that
// order, and the lines that preferred request_changes when in doubt or called
// a Minor "not blocking" stay out of the rubric.
func TestEmbeddedReviewRubricVerifiesFindingsBeforeVerdict(t *testing.T) {
	data, err := FS.ReadFile("prompts/review.md")
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	findings := strings.Index(body, "\n## Findings\n")
	verify := strings.Index(body, "\n## Verify every finding\n")
	verdict := strings.Index(body, "\n## Verdict\n")
	if findings < 0 || verify < 0 || verdict < 0 || findings >= verify || verify >= verdict {
		t.Errorf("prompts/review.md section order = Findings %d, Verify %d, Verdict %d; want Findings, then Verify every finding, then Verdict", findings, verify, verdict)
	}
	for _, gone := range []string{
		"Prefer `request_changes` over `approve`",
		"not blocking",
	} {
		if strings.Contains(body, gone) {
			t.Errorf("prompts/review.md still contains %q", gone)
		}
	}
}

// A re-review judges a declined finding on the reason, and a request_changes
// item says what is wrong. The phrases wrap, so compare them with the
// whitespace collapsed.
func TestEmbeddedReviewRubricJudgesADecline(t *testing.T) {
	data, err := FS.ReadFile("prompts/review.md")
	if err != nil {
		t.Fatal(err)
	}
	collapsed := strings.Join(strings.Fields(string(data)), " ")
	for _, phrase := range []string{
		"Declined with a reason",
		"addressed or withdrawn",
		"who reads that text and the task",
	} {
		if !strings.Contains(collapsed, phrase) {
			t.Errorf("prompts/review.md does not contain %q", phrase)
		}
	}
	if strings.Contains(collapsed, "who reads only that text") {
		t.Error(`prompts/review.md still contains "who reads only that text"`)
	}
}

func TestEmbeddedExampleContainsPlaceholders(t *testing.T) {
	data, err := FS.ReadFile("default-pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{PlaceholderRepo, DefaultLabel} {
		if !strings.Contains(string(data), tok) {
			t.Errorf("default-pipeline.yaml missing token %q that init substitutes", tok)
		}
	}
}

func TestEmbeddedExampleDefaultGateOmitsApprovals(t *testing.T) {
	path := writeFS(t, t.TempDir())
	wf, _, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := wf.Gates["approvals"]; !ok {
		t.Fatal("approvals gate should stay defined for team repos to opt into")
	}
	for _, state := range []string{"approved", "blocked_on_gate"} {
		for _, tr := range wf.States[state].Transitions {
			for _, g := range tr.GateRefs() {
				if g == "approvals" {
					t.Errorf("state %s references approvals; default must merge without it (issue #36)", state)
				}
			}
		}
	}
}

// The launch line each verified agent runs under, as RUNBOOK.md "Agents other than Claude Code"
// and the comment above roles: in default-pipeline.yaml give it.
func TestEmbeddedExampleValidatesWithEachAgentLaunch(t *testing.T) {
	data, err := FS.ReadFile("default-pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const shipped = `launch: ["claude"]`
	tests := []struct {
		agent  string
		launch string
		want   []string
	}{
		{"claude", `["claude"]`, []string{"claude"}},
		{"codex", `["codex", "-a", "never", "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.network_access=true"]`,
			[]string{"codex", "-a", "never", "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.network_access=true"}},
		{"grok", `["grok", "--always-approve"]`, []string{"grok", "--always-approve"}},
	}
	for _, tt := range tests {
		t.Run(tt.agent, func(t *testing.T) {
			line := "launch: " + tt.launch
			documented := false
			for _, l := range strings.Split(string(data), "\n") {
				l = strings.TrimSpace(l)
				documented = documented || (strings.HasPrefix(l, "#") && strings.HasSuffix(l, line))
			}
			if !documented {
				t.Fatalf("default-pipeline.yaml has no comment carrying %q", line)
			}
			path := writeFS(t, t.TempDir())
			substituted := strings.ReplaceAll(string(data), shipped, line)
			if err := os.WriteFile(path, []byte(substituted), 0o644); err != nil {
				t.Fatal(err)
			}
			wf, _, err := config.Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if errs := engine.CheckExecutable(wf); len(errs) > 0 {
				t.Fatalf("CheckExecutable: %v", errs)
			}
			if len(wf.Roles) == 0 {
				t.Fatal("no roles")
			}
			for name, role := range wf.Roles {
				if !slices.Equal(role.Launch, tt.want) {
					t.Errorf("role %s launch = %q, want %q", name, role.Launch, tt.want)
				}
			}
		})
	}
}
