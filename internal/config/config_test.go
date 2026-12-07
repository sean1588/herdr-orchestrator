package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mustParse parses inline YAML and fails the test on a non-validation error.
func mustParse(t *testing.T, yaml string) (*Workflow, []string, error) {
	t.Helper()
	wf, warnings, err := parse([]byte(yaml))
	return wf, warnings, err
}

// semErrors returns the semantic error strings from err, or fails if err is not
// a *ValidationErrors at the semantic stage.
func semErrors(t *testing.T, err error) []string {
	t.Helper()
	var ve *ValidationErrors
	if err == nil {
		return nil
	}
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationErrors, got %T: %v", err, err)
	}
	if ve.Stage != "semantic" {
		t.Fatalf("expected semantic-stage errors, got stage %q: %v", ve.Stage, ve.Errors)
	}
	return ve.Errors
}

func containsSubstr(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// --- Golden tests: the two fixtures are the validator's acceptance bar. ---

// The shipped pipeline must validate CLEAN. pr_open and changes_requested
// declare no timeout of their own and used to warn about it on every startup —
// a warning the config could do nothing about, on a config that was in fact
// bounded. The global no-progress bound covers them now, so silence here is the
// assertion: a validator that cries wolf about its own default trains operators
// to ignore the warnings that matter.
func TestLoad_DefaultPipeline_ValidWithNoWarnings(t *testing.T) {
	wf, warnings, err := Load("testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("default-pipeline.yaml should be valid, got error: %v", err)
	}
	if wf.Name != "default-pipeline" {
		t.Errorf("name = %q, want default-pipeline", wf.Name)
	}
	if len(warnings) != 0 {
		t.Fatalf("want no warnings, got %d: %v", len(warnings), warnings)
	}
}

func TestLoad_DefaultPipeline_DecodesStructure(t *testing.T) {
	wf, _, err := Load("testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if wf.Version != 0 || wf.EntryState == nil || *wf.EntryState != "intake" {
		t.Errorf("version/entry = %d/%v", wf.Version, wf.EntryState)
	}
	if len(wf.States) != 11 {
		t.Errorf("want 11 states, got %d", len(wf.States))
	}
	impl, ok := wf.States["implementing"]
	if !ok || impl.Entry == nil || impl.Entry.Spawn != "implementer" {
		t.Fatalf("implementing.entry.spawn not decoded: %+v", impl)
	}
	if len(impl.Transitions) != 3 {
		t.Fatalf("implementing should have 3 transitions, got %d", len(impl.Transitions))
	}
	// transition[0]: when event agent.done, evaluate gate pr_exists, branch pass/fail.
	t0 := impl.Transitions[0]
	if t0.When.Event != "agent.done" {
		t.Errorf("t0 event = %q", t0.When.Event)
	}
	if t0.Evaluate == nil || len(t0.Evaluate.Gate) != 1 || t0.Evaluate.Gate[0] != "pr_exists" {
		t.Errorf("t0 evaluate gate = %+v", t0.Evaluate)
	}
	if t0.Branch["pass"] != "pr_open" || t0.Branch["fail"] != "escalated" {
		t.Errorf("t0 branch = %v", t0.Branch)
	}
	// transition[2]: timeout 45m -> escalated.
	if impl.Transitions[2].When.Timeout != "45m" || impl.Transitions[2].To != "escalated" {
		t.Errorf("t2 = %+v", impl.Transitions[2])
	}
	// dry_run default tracked as *bool, set to true in the fixture.
	if wf.Policies.DryRun == nil || *wf.Policies.DryRun != true {
		t.Errorf("dry_run = %v", wf.Policies.DryRun)
	}
	if wf.Policies.Execution.RunAs != "non_root" {
		t.Errorf("run_as = %q", wf.Policies.Execution.RunAs)
	}
}

// intake is executable: it spawns a triager and branches on the triage verdict.
func TestLoad_DefaultPipeline_IntakeSpawnsTriagerAndBranchesTriage(t *testing.T) {
	wf, warnings, err := Load("testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("want no warnings, got %d: %v", len(warnings), warnings)
	}
	if _, ok := wf.Roles["triager"]; !ok {
		t.Fatal("triager role not declared")
	}
	intake := wf.States["intake"]
	if intake.Entry == nil || intake.Entry.Spawn != "triager" {
		t.Fatalf("intake.entry.spawn = %+v, want triager", intake.Entry)
	}
	if len(intake.Transitions) < 2 {
		t.Fatalf("intake: want >=2 transitions, got %d", len(intake.Transitions))
	}
	t0 := intake.Transitions[0]
	if t0.When.Event != "agent.done" || t0.Evaluate == nil || t0.Evaluate.Decision != "triage" {
		t.Fatalf("intake t0 = %+v, want agent.done/evaluate triage", t0)
	}
	if t0.Branch["accept"] != "queued" || t0.Branch["reject"] != "closed" || t0.Branch["needs_human"] != "escalated" {
		t.Errorf("intake branch = %v", t0.Branch)
	}
	if intake.Transitions[1].When.Timeout != "15m" || intake.Transitions[1].To != "escalated" {
		t.Errorf("intake t1 = %+v, want timeout 15m -> escalated", intake.Transitions[1])
	}
}

func TestLoad_BrokenPipeline_FailsInvariants1256(t *testing.T) {
	_, _, err := Load("testdata/broken-pipeline.yaml")
	errs := semErrors(t, err)
	if len(errs) != 4 {
		t.Fatalf("broken-pipeline should produce exactly 4 semantic errors, got %d:\n%s",
			len(errs), strings.Join(errs, "\n"))
	}
	checks := map[string]string{
		"invariant 1 (unknown role ref)":  "unknown role",
		"invariant 2 (decision totality)": "must exactly cover verdicts",
		"invariant 5 (ungated merge)":     "without a gate",
		"invariant 6 (non-terminating)":   "non-terminating loop",
	}
	for name, sub := range checks {
		if !containsSubstr(errs, sub) {
			t.Errorf("%s: expected an error containing %q, got:\n%s", name, sub, strings.Join(errs, "\n"))
		}
	}
}

// --- GateRef: string-or-array decoding. ---

func TestGateRef_ScalarAndSequence(t *testing.T) {
	yaml := `
version: 0
name: gateref
entry_state: a
gates:
  g1: { type: github_pr }
  g2: { type: github_checks }
states:
  a:
    transitions:
      - when: { gate: g1 }
        branch: { pass: b, fail: b }
  b:
    transitions:
      - when: { gate: [g1, g2] }
        branch: { pass: a, fail: a }
`
	wf, _, err := mustParse(t, yaml)
	if err != nil {
		// This config has an uncapped cycle (a<->b) so it will carry a semantic
		// error; we only assert the decode shape here.
		if semErrors(t, err) == nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if got := wf.States["a"].Transitions[0].When.Gate; len(got) != 1 || got[0] != "g1" {
		t.Errorf("scalar gate decoded as %v", got)
	}
	if got := wf.States["b"].Transitions[0].When.Gate; len(got) != 2 || got[0] != "g1" || got[1] != "g2" {
		t.Errorf("sequence gate decoded as %v", got)
	}
}

// --- The `when` not `on` gotcha: `on:` must be rejected by the schema. ---

func TestSchema_RejectsOnInsteadOfWhen(t *testing.T) {
	yaml := `
version: 0
name: on-key
entry_state: a
states:
  a:
    transitions:
      - on: { event: x }
        to: a
`
	_, _, err := mustParse(t, yaml)
	var ve *ValidationErrors
	if !errors.As(err, &ve) || ve.Stage != "schema" {
		t.Fatalf("expected a schema-stage validation error for `on:`, got %v", err)
	}
}

// --- Invariants in isolation. ---

func TestInvariant1_UnknownRefs(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		sub  string
	}{
		{
			name: "unknown role",
			yaml: `
version: 0
name: t
entry_state: a
states:
  a:
    entry: { spawn: nobody }
    transitions: [ { when: { event: e }, to: a } ]`,
			sub: `entry.spawn references unknown role "nobody"`,
		},
		{
			name: "unknown decision",
			yaml: `
version: 0
name: t
entry_state: a
states:
  a:
    transitions:
      - when: { decision: missing }
        branch: { x: a }`,
			sub: `references unknown decision "missing"`,
		},
		{
			name: "unknown gate",
			yaml: `
version: 0
name: t
entry_state: a
states:
  a:
    transitions:
      - when: { gate: ghost }
        branch: { pass: a, fail: a }`,
			sub: `references unknown gate "ghost"`,
		},
		{
			name: "unknown target state",
			yaml: `
version: 0
name: t
entry_state: a
states:
  a:
    transitions: [ { when: { event: e }, to: nowhere } ]`,
			sub: `targets unknown state "nowhere"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := mustParse(t, tc.yaml)
			if !containsSubstr(semErrors(t, err), tc.sub) {
				t.Errorf("want error containing %q, got %v", tc.sub, err)
			}
		})
	}
}

func TestInvariant2_DecisionMustBeTotal(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
decisions:
  d: { impl: { type: llm }, verdicts: [yes, no] }
states:
  a:
    transitions:
      - when: { decision: d }
        branch: { yes: a }`
	_, _, err := mustParse(t, yaml)
	if !containsSubstr(semErrors(t, err), "must exactly cover verdicts") {
		t.Errorf("want totality error, got %v", err)
	}
}

func TestInvariant3_GateBranchMustBePassFail(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
gates:
  g: { type: github_pr }
states:
  a:
    transitions:
      - when: { gate: g }
        branch: { pass: a, maybe: a }`
	_, _, err := mustParse(t, yaml)
	if !containsSubstr(semErrors(t, err), "gate branch keys") {
		t.Errorf("want gate branch error, got %v", err)
	}
}

func TestInvariant4_GateMustBeAuthoritative(t *testing.T) {
	// The JSON Schema enum already blocks non-authoritative gate types, so this
	// invariant can only fire when bypassing the schema. Exercise the check
	// directly against a hand-built workflow.
	entry := "a"
	wf := &Workflow{
		EntryState: &entry,
		Gates:      map[string]Gate{"sketchy": {Type: "agent_self_report"}},
		States: map[string]State{
			"a": {Terminal: "success"},
		},
	}
	_, errs := semanticChecks(wf)
	if !containsSubstr(errs, "is not an authoritative source") {
		t.Errorf("want authoritative-source error, got %v", errs)
	}
}

func TestInvariant5_MergeIsGateOnly(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
decisions:
  d: { impl: { type: llm }, verdicts: [go, stop] }
states:
  a:
    transitions:
      - when: { decision: d }
        branch: { go: m, stop: done }
  m:
    entry: { action: merge_pr }
    transitions: [ { when: { event: pr.merged }, to: done } ]
  done: { terminal: success }`
	_, _, err := mustParse(t, yaml)
	if !containsSubstr(semErrors(t, err), "without a gate") {
		t.Errorf("want ungated-merge error, got %v", err)
	}
}

func TestInvariant5_MergeWithGateIsOK(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
gates:
  ci: { type: github_checks }
states:
  a:
    transitions:
      - when: { event: status.changed }
        evaluate: { gate: ci }
        branch: { pass: m, fail: done }
  m:
    entry: { action: merge_pr }
    transitions: [ { when: { event: pr.merged }, to: done } ]
  done: { terminal: success }`
	_, _, err := mustParse(t, yaml)
	if err != nil {
		t.Errorf("gate-evaluated merge should be valid, got %v", err)
	}
}

func TestInvariant6_UncappedCycleRejected(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
states:
  a:
    transitions: [ { when: { event: e }, to: b } ]
  b:
    transitions: [ { when: { event: e }, to: a } ]`
	_, _, err := mustParse(t, yaml)
	if !containsSubstr(semErrors(t, err), "non-terminating loop") {
		t.Errorf("want loop error, got %v", err)
	}
}

func TestInvariant6_CycleCappedByTimeout(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
states:
  a:
    transitions:
      - when: { event: e }
        to: b
  b:
    transitions:
      - when: { event: e }
        to: a
      - when: { timeout: 5m }
        to: done
  done: { terminal: success }`
	_, _, err := mustParse(t, yaml)
	if err != nil {
		t.Errorf("timeout-capped cycle should be valid, got %v", err)
	}
}

func TestInvariant6_CycleCappedByRetryCap(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
policies:
  retry_caps: { b: 3 }
states:
  a:
    transitions: [ { when: { event: e }, to: b } ]
  b:
    transitions: [ { when: { event: e }, to: a } ]`
	_, _, err := mustParse(t, yaml)
	if err != nil {
		t.Errorf("retry-cap-capped cycle should be valid, got %v", err)
	}
}

func TestInvariant7_NonTerminalNeedsExit(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
states:
  a: {}`
	_, _, err := mustParse(t, yaml)
	if !containsSubstr(semErrors(t, err), "has no exit") {
		t.Errorf("want no-exit error, got %v", err)
	}
}

// Fidelity with validate_workflow.py: an absent entry_state is a warning, but an
// explicit empty (or otherwise undeclared) entry_state is a hard error.
func TestEntryState_AbsentIsWarning(t *testing.T) {
	yaml := `
version: 0
name: x
states:
  a: { terminal: success }`
	_, warnings, err := mustParse(t, yaml)
	if err != nil {
		t.Fatalf("absent entry_state should be valid (warning only), got %v", err)
	}
	if !containsSubstr(warnings, "no entry_state declared") {
		t.Errorf("want no-entry_state warning, got %v", warnings)
	}
}

func TestEntryState_ExplicitEmptyIsError(t *testing.T) {
	yaml := `
version: 0
name: x
entry_state: ""
states:
  a: { terminal: success }`
	_, _, err := mustParse(t, yaml)
	if !containsSubstr(semErrors(t, err), `entry_state "" is not a declared state`) {
		t.Errorf("explicit empty entry_state must error (match reference validator), got %v", err)
	}
}

func TestWarning_UnreachableState(t *testing.T) {
	yaml := `
version: 0
name: t
entry_state: a
states:
  a: { terminal: success }
  orphan: { terminal: success }`
	_, warnings, err := mustParse(t, yaml)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !containsSubstr(warnings, `state "orphan" is unreachable`) {
		t.Errorf("want unreachable warning, got %v", warnings)
	}
}

// allowed_tools is not a role field: agent-native flags live in the launch argv.
// A config that still sets it is rejected by the schema, naming the field, rather
// than silently dropped for non-claude agents.
func TestLoad_RoleAllowedTools_Rejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workflow.yaml")
	if err := os.WriteFile(path, []byte(`
version: 0
name: t
entry_state: s
roles:
  reviewer:
    launch: [claude]
    allowed_tools: ["Read"]
states:
  s: { terminal: success }
`), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, _, err := Load(path)
	if err == nil {
		t.Fatal("Load accepted a role with allowed_tools, want a validation error")
	}
	if !strings.Contains(err.Error(), "allowed_tools") {
		t.Errorf("error = %v, want it to name allowed_tools", err)
	}
}

const localBacklogWorkflow = `
version: 0
name: local
entry_state: intake
sources:
  - id: backlog
    type: local_backlog
    path: backlog
    repo: owner/name
    emits_to: intake
states:
  intake:
    transitions:
      - when: { event: scheduled }
        to: done
  done: { terminal: success }
`

// A local_backlog source is a valid workflow. The same entry without path is
// rejected by the schema, and the error names the missing field.
func TestLoad_LocalBacklogSource(t *testing.T) {
	wf, _, err := mustParse(t, localBacklogWorkflow)
	if err != nil {
		t.Fatalf("local_backlog workflow: %v", err)
	}
	got := wf.Sources[0]
	if got.Type != "local_backlog" || got.Path != "backlog" || got.Repo != "owner/name" {
		t.Fatalf("source = %+v", got)
	}
	missing := strings.Replace(localBacklogWorkflow, "    path: backlog\n", "", 1)
	_, _, err = mustParse(t, missing)
	if err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("missing path: got %v, want a validation error naming path", err)
	}
}

func TestSourceSelect(t *testing.T) {
	wf, _, err := Load("testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	got := wf.SourceSelect()
	if len(got) != 1 || got["label"] != "agent-ready" {
		t.Fatalf("SourceSelect() = %#v, want map[label:agent-ready]", got)
	}
}

// Analyze classifies the default pipeline: merging is side-effecting, merged is
// terminal, and the request_changes loop (pr_open <-> changes_requested) is a
// real multi-node SCC.
func TestAnalyze_DefaultPipeline_ClassifiesNodesAndCycle(t *testing.T) {
	wf, _, err := Load("testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	a := Analyze(wf)
	if !contains(a.SideEffecting, "merging") {
		t.Errorf("SideEffecting = %v, want to include merging", a.SideEffecting)
	}
	if !contains(a.Terminal, "merged") {
		t.Errorf("Terminal = %v, want to include merged", a.Terminal)
	}
	var cyc []string
	for _, comp := range a.SCCs {
		if contains(comp, "pr_open") {
			cyc = comp
		}
	}
	if len(cyc) < 2 || !contains(cyc, "changes_requested") {
		t.Errorf("SCC for pr_open = %v, want multi-node incl. changes_requested", cyc)
	}
}

// stop_after is the ordered setting; dry_run is its deprecated alias. A workflow
// that names only stop_after: merge must load — the schema used to reject the key.
func TestLoad_StopAfterMerge(t *testing.T) {
	wf, _, err := mustParse(t, `
version: 0
name: t
entry_state: done
policies:
  stop_after: merge
states:
  done: { terminal: success }
`)
	if err != nil {
		t.Fatalf("stop_after: merge should load, got %v", err)
	}
	if wf.Policies.StopLevel() != StopAtMerge {
		t.Errorf("StopLevel() = %q, want %q", wf.Policies.StopLevel(), StopAtMerge)
	}
	if wf.Policies.WithholdsMerge() {
		t.Error("WithholdsMerge() = true, want false")
	}
}

func TestStopLevel(t *testing.T) {
	dryTrue := true
	dryFalse := false
	cases := []struct {
		name string
		p    Policies
		want string
	}{
		{"neither key", Policies{}, StopAtPR},
		{"dry_run true", Policies{DryRun: &dryTrue}, StopAtPR},
		{"dry_run false", Policies{DryRun: &dryFalse}, StopAtMerge},
		{"stop_after branch", Policies{StopAfter: StopAtBranch}, StopAtBranch},
		{"stop_after pr", Policies{StopAfter: StopAtPR}, StopAtPR},
		{"stop_after merge", Policies{StopAfter: StopAtMerge}, StopAtMerge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.StopLevel(); got != tc.want {
				t.Errorf("StopLevel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStopAfter_RejectsBothKeys(t *testing.T) {
	const want = "policies: set stop_after or dry_run, not both (dry_run: true is stop_after: pr; dry_run: false is stop_after: merge)"
	cases := []struct {
		name      string
		stopAfter string
		dryRun    string
	}{
		{"agree on pr", "pr", "true"},
		{"agree on merge", "merge", "false"},
		{"disagree, stop at pr", "pr", "false"},
		{"disagree, stop at merge", "merge", "true"},
		{"branch with dry_run", "branch", "true"},
		{"branch with dry_run false", "branch", "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			yaml := `
version: 0
name: t
entry_state: done
policies:
  stop_after: ` + tc.stopAfter + `
  dry_run: ` + tc.dryRun + `
states:
  done: { terminal: success }
`
			_, _, err := mustParse(t, yaml)
			errs := semErrors(t, err)
			if !containsSubstr(errs, want) {
				t.Errorf("errors = %v, want %q", errs, want)
			}
			for _, key := range []string{"stop_after", "dry_run"} {
				if !containsSubstr(errs, key) {
					t.Errorf("error should name %s, got %v", key, errs)
				}
			}
		})
	}
}

func TestStopAfter_RejectsUnknownValues(t *testing.T) {
	for _, v := range []string{"halt", "nonsense"} {
		t.Run(v, func(t *testing.T) {
			yaml := `
version: 0
name: t
entry_state: done
policies:
  stop_after: ` + v + `
states:
  done: { terminal: success }
`
			_, _, err := mustParse(t, yaml)
			var ve *ValidationErrors
			if !errors.As(err, &ve) || ve.Stage != "schema" {
				t.Fatalf("stop_after: %s: expected a schema error, got %v", v, err)
			}
			if !strings.Contains(err.Error(), "stop_after") {
				t.Errorf("error = %v, want it to name stop_after", err)
			}
		})
	}
}

func TestLoad_StopAfterBranch(t *testing.T) {
	wf, _, err := mustParse(t, `
version: 0
name: t
entry_state: done
policies:
  stop_after: branch
states:
  done: { terminal: success }
`)
	if err != nil {
		t.Fatalf("stop_after: branch should load, got %v", err)
	}
	if wf.Policies.StopLevel() != StopAtBranch {
		t.Errorf("StopLevel() = %q, want %q", wf.Policies.StopLevel(), StopAtBranch)
	}
	if !wf.Policies.WithholdsPR() {
		t.Error("WithholdsPR() = false, want true")
	}
	if !wf.Policies.WithholdsMerge() {
		t.Error("WithholdsMerge() = false, want true")
	}
}

func TestWithholdsPR(t *testing.T) {
	dryTrue := true
	dryFalse := false
	cases := []struct {
		name string
		p    Policies
		want bool
	}{
		{"branch", Policies{StopAfter: StopAtBranch}, true},
		{"pr", Policies{StopAfter: StopAtPR}, false},
		{"merge", Policies{StopAfter: StopAtMerge}, false},
		{"dry_run true", Policies{DryRun: &dryTrue}, false},
		{"dry_run false", Policies{DryRun: &dryFalse}, false},
		{"unset", Policies{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.WithholdsPR(); got != tc.want {
				t.Errorf("WithholdsPR() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeliveredStates_DefaultPipeline(t *testing.T) {
	wf, _, err := Load("../../examples/default-pipeline.yaml")
	if err != nil {
		t.Fatalf("load examples/default-pipeline.yaml: %v", err)
	}
	got := wf.DeliveredStates()
	for _, name := range []string{"pr_open", "changes_requested", "approved", "blocked_on_gate", "merging"} {
		if !got[name] {
			t.Errorf("DeliveredStates missing %q: %v", name, got)
		}
	}
	for _, name := range []string{"intake", "queued", "implementing"} {
		if got[name] {
			t.Errorf("DeliveredStates contains %q", name)
		}
	}
}
