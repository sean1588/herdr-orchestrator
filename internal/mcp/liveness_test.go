package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/store"
)

var testNow = time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)

// livenessHandler builds a handler with a frozen clock and a fixed deadline
// reporter, so age fields are exact rather than racing the wall clock.
func livenessHandler(tasks map[string]store.Task) *handler {
	h := newTestHandler(fakeReader{tasks: tasks}, &fakeController{})
	h.now = func() time.Time { return testNow }
	h.deadlines = func(state string) (string, string) {
		if state == "implementing" {
			return "45m", "10m"
		}
		return "", ""
	}
	return h
}

// The core of #56: state says where a task is, not whether it is moving. A task
// parked on a permission prompt looks identical to a working one unless the view
// carries agent status and how long it has been that way.
func TestTaskView_CarriesLiveness(t *testing.T) {
	tasks := map[string]store.Task{
		"issue-8": {
			ID: "issue-8", Key: "8", Repo: "owner/repo", Branch: "agent/issue-8",
			CurrentState:   "implementing",
			AgentStatus:    "blocked",
			AgentStatusAt:  testNow.Add(-40 * time.Minute),
			StateEnteredAt: testNow.Add(-50 * time.Minute),
			CreatedAt:      testNow.Add(-time.Hour),
			UpdatedAt:      testNow.Add(-time.Minute),
		},
	}
	res, _ := call(livenessHandler(tasks), "get_task", 8)
	if res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	var v TaskView
	if err := json.Unmarshal([]byte(res.Content[0].Text), &v); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if v.AgentStatus != "blocked" {
		t.Errorf("AgentStatus = %q, want blocked", v.AgentStatus)
	}
	if v.AgentStatusFor == nil || *v.AgentStatusFor != 2400 {
		t.Errorf("AgentStatusFor = %v, want 2400 (40m blocked)", v.AgentStatusFor)
	}
	if v.StateFor == nil || *v.StateFor != 3000 {
		t.Errorf("StateFor = %v, want 3000 (50m in state)", v.StateFor)
	}
	// Without the bounds an operator cannot tell 40m blocked from fine.
	if v.StateTimeout != "45m" || v.BlockedTimeout != "10m" {
		t.Errorf("deadlines = (%q, %q), want (45m, 10m)", v.StateTimeout, v.BlockedTimeout)
	}
}

// An unknown age must be absent, not 0 — a supervisor reading "0 seconds in
// state" would conclude the task just moved when in fact nothing is known.
func TestTaskView_UnknownAgesAreOmitted(t *testing.T) {
	tasks := map[string]store.Task{
		"issue-9": {
			ID: "issue-9", Key: "9", CurrentState: "queued",
			CreatedAt: testNow, UpdatedAt: testNow,
		},
	}
	res, _ := call(livenessHandler(tasks), "get_task", 9)
	var raw map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"agent_status", "agent_status_for_seconds", "state_for_seconds"} {
		if _, present := raw[k]; present {
			t.Errorf("%s should be omitted when unknown, got %v", k, raw[k])
		}
	}
}

// A handler with no deadline reporter still serves a valid view.
func TestTaskView_WithoutDeadlinesStillWorks(t *testing.T) {
	tasks := map[string]store.Task{
		"issue-9": {ID: "issue-9", Key: "9", CurrentState: "implementing", CreatedAt: testNow, UpdatedAt: testNow},
	}
	h := newTestHandler(fakeReader{tasks: tasks}, &fakeController{})
	res, _ := call(h, "get_task", 9)
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	var v TaskView
	if err := json.Unmarshal([]byte(res.Content[0].Text), &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.StateTimeout != "" || v.BlockedTimeout != "" {
		t.Errorf("deadlines should be empty without a reporter, got (%q, %q)", v.StateTimeout, v.BlockedTimeout)
	}
}

// A GitHub task links its key. A local task has no item URL, so the field is
// absent and the dashboard shows the key as text.
func TestTaskView_IssueURL(t *testing.T) {
	base := store.Task{
		Repo: "o/r", CurrentState: "implementing",
		CreatedAt: testNow, UpdatedAt: testNow,
	}
	githubTask := base
	githubTask.ID, githubTask.Key = "issue-117", "117"
	localTask := base
	localTask.ID, localTask.Key = "issue-add-login", "add-login"
	tasks := map[string]store.Task{githubTask.ID: githubTask, localTask.ID: localTask}

	t.Run("github", func(t *testing.T) {
		h := newTestHandler(fakeReader{tasks: tasks}, &fakeController{})
		h.issueURL = func(repo, key string) string {
			return "https://github.com/" + repo + "/issues/" + key
		}
		res, _ := call(h, "get_task", 117)
		if res.IsError {
			t.Fatal(res)
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(res.Content[0].Text), &raw); err != nil {
			t.Fatal(err)
		}
		if raw["issue_url"] != "https://github.com/o/r/issues/117" {
			t.Fatalf("issue_url = %v", raw["issue_url"])
		}
	})

	t.Run("local", func(t *testing.T) {
		h := newTestHandler(fakeReader{tasks: tasks}, &fakeController{})
		h.issueURL = func(string, string) string { return "" }
		res := callKey(h, "get_task", "add-login")
		if res.IsError {
			t.Fatal(res)
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(res.Content[0].Text), &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["issue_url"]; ok {
			t.Fatalf("local task should omit issue_url, got %v", raw["issue_url"])
		}
	})
}

func callKey(h *handler, name, key string) callResult {
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"key":%q}}}`, name, key)
	raw, _ := h.handle(context.Background(), []byte(req))
	var out struct {
		Result callResult `json:"result"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Result
}

// A clock that has gone backwards must clamp rather than report a negative age.
func TestSecondsSince_ClampsNegative(t *testing.T) {
	got := secondsSince(testNow, testNow.Add(time.Minute))
	if got == nil || *got != 0 {
		t.Errorf("secondsSince(now, future) = %v, want 0", got)
	}
	if secondsSince(testNow, time.Time{}) != nil {
		t.Error("a zero timestamp must yield nil, not 0")
	}
}
