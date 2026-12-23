package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/engine"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

func sampleTasks() map[string]store.Task {
	pr := 42
	return map[string]store.Task{
		"issue-7": {
			ID: "issue-7", Key: "7", Repo: "owner/repo", Branch: "agent/issue-7",
			CurrentState: "pr_open", PRNumber: &pr,
			RetryCounts: map[string]int{"changes_requested": 1},
			CreatedAt:   time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			UpdatedAt:   time.Date(2026, 7, 3, 11, 0, 0, 0, time.UTC),
		},
		"issue-8": {
			ID: "issue-8", Key: "8", Repo: "owner/repo", Branch: "agent/issue-8",
			CurrentState: "implementing", // no PR, no retries
			CreatedAt:    time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			UpdatedAt:    time.Date(2026, 7, 3, 9, 30, 0, 0, time.UTC),
		},
	}
}

func TestListTasks(t *testing.T) {
	h := newTestHandler(fakeReader{tasks: sampleTasks()}, &fakeController{})
	res, _ := call(h, "list_tasks", 0)
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	var views []TaskView
	if err := json.Unmarshal([]byte(res.Content[0].Text), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 {
		t.Fatalf("got %d views, want 2", len(views))
	}
	// issue-7 (with PR + retries) and issue-8 (nil PR, empty retries).
	if views[0].PRNumber == nil || *views[0].PRNumber != 42 {
		t.Errorf("issue-7 pr_number = %v, want 42", views[0].PRNumber)
	}
	if views[0].CreatedAt != "2026-07-03T10:00:00Z" {
		t.Errorf("created_at = %q, want RFC3339", views[0].CreatedAt)
	}
	// nil PR / empty retries must be omitted from the JSON, not rendered null/{}.
	if strings.Contains(res.Content[0].Text, `"pr_number":null`) {
		t.Errorf("nil PRNumber should be omitted: %s", res.Content[0].Text)
	}
	if strings.Contains(res.Content[0].Text, `"retry_counts":{}`) {
		t.Errorf("empty RetryCounts should be omitted: %s", res.Content[0].Text)
	}
}

func TestGetTask(t *testing.T) {
	h := newTestHandler(fakeReader{tasks: sampleTasks()}, &fakeController{})

	res, _ := call(h, "get_task", 7)
	if res.IsError {
		t.Fatalf("get_task 7 should succeed: %+v", res)
	}
	var v TaskView
	if err := json.Unmarshal([]byte(res.Content[0].Text), &v); err != nil {
		t.Fatal(err)
	}
	if v.Issue != 7 || v.State != "pr_open" {
		t.Errorf("got %+v", v)
	}

	miss, _ := call(h, "get_task", 999)
	if !miss.IsError || !strings.Contains(miss.Content[0].Text, "not found") {
		t.Errorf("get_task 999 should be a not-found tool error: %+v", miss)
	}
}

func TestGetAudit(t *testing.T) {
	audit := map[string][]store.AuditEntry{
		"issue-7": {
			{TaskID: "issue-7", TS: time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC), FromState: "queued", ToState: "implementing", Trigger: "scheduled"},
			{TaskID: "issue-7", TS: time.Date(2026, 7, 3, 10, 5, 0, 0, time.UTC), FromState: "implementing", ToState: "pr_open", Trigger: "agent.done", Result: "pass"},
		},
	}
	h := newTestHandler(fakeReader{tasks: sampleTasks(), audit: audit}, &fakeController{})
	res, _ := call(h, "get_audit", 7)
	if res.IsError {
		t.Fatalf("get_audit 7 should succeed: %+v", res)
	}
	var views []AuditEntryView
	if err := json.Unmarshal([]byte(res.Content[0].Text), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 || views[0].ToState != "implementing" || views[1].Result != "pass" {
		t.Fatalf("audit views wrong: %+v", views)
	}
}

func TestGetAudit_Note(t *testing.T) {
	const note = "- Severity: Nit ..."
	audit := map[string][]store.AuditEntry{
		"issue-7": {
			{TaskID: "issue-7", TS: time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC), FromState: "queued", ToState: "implementing", Trigger: "scheduled"},
			{TaskID: "issue-7", TS: time.Date(2026, 7, 3, 10, 5, 0, 0, time.UTC), FromState: "pr_open", ToState: "approved", Trigger: "agent.done", Result: "approve", Note: note},
		},
	}
	h := newTestHandler(fakeReader{tasks: sampleTasks(), audit: audit}, &fakeController{})
	res, _ := call(h, "get_audit", 7)
	if res.IsError {
		t.Fatalf("get_audit 7 should succeed: %+v", res)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %s", len(rows), res.Content[0].Text)
	}
	if _, ok := rows[0]["note"]; ok {
		t.Errorf("a row with no feedback should omit note: %s", res.Content[0].Text)
	}
	if rows[1]["note"] != note {
		t.Errorf("note = %v, want %q", rows[1]["note"], note)
	}
}

func TestCancelTool(t *testing.T) {
	fc := &fakeController{}
	h := newTestHandler(fakeReader{tasks: sampleTasks()}, fc)
	res, _ := call(h, "cancel_task", 7)
	if res.IsError || !strings.Contains(res.Content[0].Text, "cancel dispatched") {
		t.Fatalf("cancel should succeed: %+v", res)
	}
	if len(fc.calls) != 1 || fc.calls[0] != "cancel:7" {
		t.Fatalf("controller calls = %v, want [cancel:7]", fc.calls)
	}

	fc2 := &fakeController{cancelErr: errors.New("issue 9 is not currently running")}
	h2 := newTestHandler(fakeReader{}, fc2)
	miss, _ := call(h2, "cancel_task", 9)
	if !miss.IsError || !strings.Contains(miss.Content[0].Text, "not currently running") {
		t.Fatalf("cancel of non-running issue should be a tool error carrying the message: %+v", miss)
	}
}

func TestMissingIssueArg(t *testing.T) {
	fc := &fakeController{}
	h := newTestHandler(fakeReader{tasks: sampleTasks()}, fc)
	// arguments with no "issue" must NOT silently act on issue 0.
	raw, _ := h.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel_task","arguments":{}}}`))
	var out struct {
		Result callResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Result.IsError || !strings.Contains(out.Result.Content[0].Text, "key") {
		t.Fatalf("missing key should be a tool error naming key, got: %+v", out.Result)
	}
	if len(fc.calls) != 0 {
		t.Fatalf("controller must not be called for a missing key, calls=%v", fc.calls)
	}
}

func TestEnqueueTool(t *testing.T) {
	fc := &fakeController{}
	h := newTestHandler(fakeReader{}, fc)
	res, _ := call(h, "enqueue_task", 5)
	if res.IsError || !strings.Contains(res.Content[0].Text, "enqueued issue 5") {
		t.Fatalf("enqueue should succeed: %+v", res)
	}
	if len(fc.calls) != 1 || fc.calls[0] != "enqueue:5" {
		t.Fatalf("controller calls = %v, want [enqueue:5]", fc.calls)
	}
}

// messageTasks is one task per message_task case: a running agent with a pane,
// a settled task that still records its last pane, and a running task that has
// not spawned yet.
func messageTasks() map[string]store.Task {
	return map[string]store.Task{
		"issue-8":  {ID: "issue-8", Key: "8", CurrentState: "implementing", PaneID: "w3:p1"},
		"issue-9":  {ID: "issue-9", Key: "9", CurrentState: "merged", PaneID: "w4:p1"},
		"issue-10": {ID: "issue-10", Key: "10", CurrentState: "implementing"},
	}
}

func messageHandler(m Messenger, a Auditor) *handler {
	h := newTestHandler(fakeReader{tasks: messageTasks()}, &fakeController{})
	h.messenger, h.auditor = m, a
	h.settled = func(t *store.Task) (bool, error) {
		return t.CurrentState == "merged" || t.CurrentState == "escalated", nil
	}
	return h
}

func TestMessageTool_DeliversToTheTaskPane(t *testing.T) {
	fm, fa := &fakeMessenger{}, &fakeAuditor{}
	const text = "auth is refreshed; push the branch"
	res := callMessage(messageHandler(fm, fa), 8, text)
	if res.IsError || !strings.Contains(res.Content[0].Text, "message delivered to issue 8") {
		t.Fatalf("message_task should succeed: %+v", res)
	}
	if len(fm.calls) != 1 || fm.calls[0].h.PaneID != "w3:p1" || fm.calls[0].text != text {
		t.Fatalf("backend calls = %+v, want one Message on w3:p1 with the text", fm.calls)
	}
	want := store.AuditEntry{
		TaskID: "issue-8", FromState: "implementing", ToState: "implementing",
		Trigger: "message_task", Result: fmt.Sprintf("text_len=%d", len(text)),
	}
	if len(fa.entries) != 1 || fa.entries[0] != want {
		t.Fatalf("audit = %+v, want [%+v]", fa.entries, want)
	}
}

func TestMessageTool_Refusals(t *testing.T) {
	cases := []struct {
		name    string
		issue   int
		text    string
		unwired bool
		sendErr error
		want    string
	}{
		{name: "settled task", issue: 9, text: "hi", want: "settled"},
		{name: "unknown issue", issue: 999, text: "hi", want: "not found"},
		{name: "no pane", issue: 10, text: "hi", want: "no agent pane"},
		{name: "newline", issue: 8, text: "line one\nline two", want: "single line"},
		{name: "carriage return", issue: 8, text: "line one\rline two", want: "single line"},
		{name: "empty text", issue: 8, text: "  ", want: "text"},
		{name: "no backend wired", issue: 8, text: "hi", unwired: true, want: "not available"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm, fa := &fakeMessenger{}, &fakeAuditor{}
			h := messageHandler(fm, fa)
			if tc.unwired {
				h.messenger = nil
			}
			res := callMessage(h, tc.issue, tc.text)
			if !res.IsError || !strings.Contains(res.Content[0].Text, tc.want) {
				t.Fatalf("want a tool error containing %q, got %+v", tc.want, res)
			}
			if len(fm.calls) != 0 {
				t.Errorf("backend must not be touched, got %+v", fm.calls)
			}
			if len(fa.entries) != 0 {
				t.Errorf("a refused message must not be audited, got %+v", fa.entries)
			}
		})
	}
}

// A task halted at merge_pr under a snapshot that withholds the merge is
// refused as settled, even when the live config would merge it.
func TestMessageTool_RefusesWithheldMerge(t *testing.T) {
	raw, err := os.ReadFile("../config/testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wf, _, err := config.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	wf.Policies.DryRun = &off
	eng := engine.New(engine.Config{
		Workflow: wf,
		TaskDir:  t.TempDir(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	tasks := messageTasks()
	tasks["issue-11"] = store.Task{
		ID: "issue-11", Key: "11", CurrentState: "merging", PaneID: "w9:p1",
		WorkflowSnapshot: string(raw),
	}
	fm, fa := &fakeMessenger{}, &fakeAuditor{}
	h := newTestHandler(fakeReader{tasks: tasks}, &fakeController{})
	h.messenger, h.auditor, h.settled = fm, fa, eng.Settled

	res := callMessage(h, 11, "hi")
	if !res.IsError || !strings.Contains(res.Content[0].Text, "settled") {
		t.Fatalf("want a tool error containing %q, got %+v", "settled", res)
	}
	if len(fm.calls) != 0 {
		t.Errorf("backend must not be touched, got %+v", fm.calls)
	}
	if len(fa.entries) != 0 {
		t.Errorf("a refused message must not be audited, got %+v", fa.entries)
	}
}

func TestMessageTool_DeliveryFailureIsAToolErrorAndNotAudited(t *testing.T) {
	fm := &fakeMessenger{err: errors.New("kickoff not accepted on w3:p1")}
	fa := &fakeAuditor{}
	res := callMessage(messageHandler(fm, fa), 8, "hi")
	if !res.IsError || !strings.Contains(res.Content[0].Text, "kickoff not accepted") {
		t.Fatalf("a failed delivery should be a tool error carrying the cause: %+v", res)
	}
	if len(fa.entries) != 0 {
		t.Errorf("an undelivered message must not be audited, got %+v", fa.entries)
	}
}

func TestGetTask_ResolvesKey(t *testing.T) {
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	tasks := map[string]store.Task{
		"issue-117":     {ID: "issue-117", Key: "117", CurrentState: "queued", CreatedAt: now, UpdatedAt: now},
		"issue-PROJ-12": {ID: "issue-PROJ-12", Key: "PROJ-12", CurrentState: "queued", CreatedAt: now, UpdatedAt: now},
	}
	h := newTestHandler(fakeReader{tasks: tasks}, &fakeController{})
	for _, tc := range []struct {
		name, args string
		wantErr    bool
		wantKey    string
		wantIssue  any
	}{
		{name: "key", args: `{"key":"117"}`, wantKey: "117", wantIssue: float64(117)},
		{name: "deprecated issue", args: `{"issue":117}`, wantKey: "117", wantIssue: float64(117)},
		{name: "neither", args: `{}`, wantErr: true},
		{name: "opaque key", args: `{"key":"PROJ-12"}`, wantKey: "PROJ-12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_task","arguments":%s}}`, tc.args)
			raw, _ := h.handle(context.Background(), []byte(req))
			var out struct {
				Result callResult `json:"result"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			if tc.wantErr {
				if !out.Result.IsError || len(out.Result.Content) == 0 || !strings.Contains(out.Result.Content[0].Text, "key") {
					t.Fatalf("got %+v, want a tool error naming key", out.Result)
				}
				return
			}
			if out.Result.IsError {
				t.Fatalf("get_task: %+v", out.Result)
			}
			var view map[string]any
			if err := json.Unmarshal([]byte(out.Result.Content[0].Text), &view); err != nil {
				t.Fatal(err)
			}
			if view["key"] != tc.wantKey {
				t.Errorf("key = %v, want %s", view["key"], tc.wantKey)
			}
			got, present := view["issue"]
			if tc.wantIssue == nil {
				if present {
					t.Errorf("issue = %v, want the field absent; body %s", got, out.Result.Content[0].Text)
				}
				return
			}
			if !present || got != tc.wantIssue {
				t.Errorf("issue = %v (present %v), want %v", got, present, tc.wantIssue)
			}
		})
	}
}

// branchEngine is a live engine whose policy withholds the pull request, so
// Withheld answers open_pr, merge, or empty from the task's state.
func branchEngine(t *testing.T) *engine.Engine {
	t.Helper()
	raw, err := os.ReadFile("../config/testdata/default-pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wf, _, err := config.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	wf.Policies.StopAfter = config.StopAtBranch
	wf.Policies.DryRun = nil
	return engine.New(engine.Config{
		Workflow: wf,
		TaskDir:  t.TempDir(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func haltedTasks() map[string]store.Task {
	pr := 42
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	return map[string]store.Task{
		"issue-1": {ID: "issue-1", Key: "1", Repo: "o/r", Branch: "agent/issue-1", CurrentState: "approved", CreatedAt: now, UpdatedAt: now},
		"issue-2": {ID: "issue-2", Key: "2", Repo: "o/r", Branch: "agent/issue-2", CurrentState: "merging", PRNumber: &pr, CreatedAt: now, UpdatedAt: now},
		"issue-3": {ID: "issue-3", Key: "3", Repo: "o/r", Branch: "agent/issue-3", CurrentState: "implementing", CreatedAt: now, UpdatedAt: now},
		"issue-4": {ID: "issue-4", Key: "4", Repo: "o/r", Branch: "agent/issue-4", CurrentState: "pr_open", PRNumber: &pr, CreatedAt: now, UpdatedAt: now},
	}
}

func awaitingHandler(t *testing.T) (*handler, *fakeController) {
	t.Helper()
	fc := &fakeController{}
	h := newTestHandler(fakeReader{tasks: haltedTasks()}, fc)
	h.awaiting = branchEngine(t).Withheld
	return h, fc
}

func TestTaskView_Awaiting(t *testing.T) {
	h, _ := awaitingHandler(t)
	want := map[string]string{"1": "open_pr", "2": "merge", "3": "", "4": ""}

	res, _ := call(h, "list_tasks", 0)
	if res.IsError {
		t.Fatalf("list_tasks: %+v", res)
	}
	var listed []map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != len(want) {
		t.Fatalf("list_tasks returned %d tasks, want %d", len(listed), len(want))
	}
	for _, view := range listed {
		key, _ := view["key"].(string)
		assertAwaiting(t, "list_tasks "+key, view, want[key])
	}

	for key, awaiting := range want {
		n := 0
		fmt.Sscanf(key, "%d", &n)
		one, _ := call(h, "get_task", n)
		if one.IsError {
			t.Fatalf("get_task %s: %+v", key, one)
		}
		var view map[string]any
		if err := json.Unmarshal([]byte(one.Content[0].Text), &view); err != nil {
			t.Fatal(err)
		}
		assertAwaiting(t, "get_task "+key, view, awaiting)
	}
}

func assertAwaiting(t *testing.T, name string, view map[string]any, want string) {
	t.Helper()
	got, present := view["awaiting"]
	if want == "" {
		if present {
			t.Errorf("%s awaiting = %v, want the field omitted", name, got)
		}
		return
	}
	if got != want {
		t.Errorf("%s awaiting = %v, want %q", name, got, want)
	}
}

func TestPromoteTool_RefusesWhenNothingIsWithheld(t *testing.T) {
	h, fc := awaitingHandler(t)
	cases := []struct {
		issue int
		want  string
	}{
		{3, "task 3 is not waiting on a withheld step (state implementing)"},
		{2, "task 2 is halted before the merge; merge PR #42 yourself"},
	}
	for _, tc := range cases {
		res, _ := call(h, "promote_task", tc.issue)
		if !res.IsError || res.Content[0].Text != tc.want {
			t.Errorf("promote_task %d = %+v, want error %q", tc.issue, res, tc.want)
		}
	}
	if len(fc.calls) != 0 {
		t.Errorf("controller calls = %v, want none", fc.calls)
	}
}

func TestPromoteTool_DispatchesOpenPR(t *testing.T) {
	h, fc := awaitingHandler(t)
	res, _ := call(h, "promote_task", 1)
	if res.IsError || res.Content[0].Text != "promote dispatched for 1" {
		t.Fatalf("promote_task = %+v, want dispatched", res)
	}
	if len(fc.calls) != 1 || fc.calls[0] != "promote:1" {
		t.Fatalf("controller calls = %v, want [promote:1]", fc.calls)
	}
}
