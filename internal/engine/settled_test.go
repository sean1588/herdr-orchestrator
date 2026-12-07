package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// Settled and Withheld answer from the task's snapshot. The live config is
// flipped against that snapshot so a pass cannot come from reading the wrong one.
func TestSettledAndWithheld(t *testing.T) {
	shipped := shippedConfig(t)
	allows := strings.Replace(shipped, "dry_run: true", "dry_run: false", 1)
	if allows == shipped {
		t.Fatal("fixture has no dry_run: true to flip")
	}

	cases := []struct {
		name         string
		state        string
		snapshot     string
		currentAllow bool // live config performs the merge
		wantSettled  bool
		wantWithheld string
	}{
		{name: "terminal", state: "merged", snapshot: shipped, wantSettled: true},
		{name: "cancelled", state: CancelState, snapshot: shipped, wantSettled: true},
		{name: "merge withheld", state: "merging", snapshot: shipped, currentAllow: true, wantSettled: true, wantWithheld: "merge"},
		{name: "merge allowed", state: "merging", snapshot: allows, wantSettled: false},
		{name: "in flight", state: "implementing", snapshot: shipped, wantSettled: false},
		// No snapshot: engineForTask falls back to the live config, which withholds.
		{name: "empty snapshot", state: "merging", snapshot: "", wantSettled: true, wantWithheld: "merge"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t, nil, &fakeBackend{}, &fakeGH{}, time.Second)
			if tc.currentAllow {
				off := false
				e.wf.Policies.DryRun = &off
			}
			task := &store.Task{
				ID: "issue-5", Key: "5", CurrentState: tc.state,
				WorkflowSnapshot: tc.snapshot,
			}

			settled, err := e.Settled(task)
			if err != nil {
				t.Fatalf("Settled: %v", err)
			}
			if settled != tc.wantSettled {
				t.Errorf("Settled = %v, want %v", settled, tc.wantSettled)
			}
			withheld, err := e.Withheld(task)
			if err != nil {
				t.Fatalf("Withheld: %v", err)
			}
			if withheld != tc.wantWithheld {
				t.Errorf("Withheld = %q, want %q", withheld, tc.wantWithheld)
			}
		})
	}
}
