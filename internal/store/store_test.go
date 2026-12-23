package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func intptr(n int) *int { return &n }

// newStore opens a fresh file-backed store in a temp dir.
func newStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tasks.db")
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return st
}

func sampleTask(id string) *Task {
	return &Task{
		ID:           id,
		Key:          "5",
		Repo:         "sean1588/minicode",
		Branch:       "agent/" + id,
		CurrentState: "implementing",
		PaneID:       "%3",
		PRNumber:     nil,
		RetryCounts:  map[string]int{"changes_requested": 2},
	}
}

func TestCreateGetRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	in := sampleTask("issue-5")
	if err := st.CreateTask(ctx, in); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if in.CreatedAt.IsZero() || in.UpdatedAt.IsZero() {
		t.Fatalf("CreateTask did not set timestamps: created=%v updated=%v", in.CreatedAt, in.UpdatedAt)
	}

	got, err := st.GetTask(ctx, "issue-5")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}

	if got.ID != in.ID || got.Key != in.Key || got.Repo != in.Repo ||
		got.Branch != in.Branch || got.CurrentState != in.CurrentState || got.PaneID != in.PaneID {
		t.Errorf("scalar mismatch:\n got=%+v\nwant=%+v", got, in)
	}
	if got.PRNumber != nil {
		t.Errorf("PRNumber = %v, want nil", *got.PRNumber)
	}
	if !reflect.DeepEqual(got.RetryCounts, in.RetryCounts) {
		t.Errorf("RetryCounts = %v, want %v", got.RetryCounts, in.RetryCounts)
	}
	if !got.CreatedAt.Equal(in.CreatedAt) {
		t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, in.CreatedAt)
	}
	if !got.UpdatedAt.Equal(in.UpdatedAt) {
		t.Errorf("UpdatedAt = %v, want %v", got.UpdatedAt, in.UpdatedAt)
	}
}

func TestTask_WorkflowSnapshot_RoundTrips(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	want := "version: 0\nname: x\nstates: {}\n"
	in := &Task{ID: "issue-1", Key: "1", Repo: "o/r", Branch: "agent/issue-1",
		CurrentState: "queued", WorkflowSnapshot: want}
	if err := st.CreateTask(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetTask(ctx, "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkflowSnapshot != want {
		t.Errorf("snapshot = %q, want %q", got.WorkflowSnapshot, want)
	}
	// Snapshot is immutable: a state change must not drop it.
	got.CurrentState = "implementing"
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, _ := st.GetTask(ctx, "issue-1")
	if again.WorkflowSnapshot != want {
		t.Errorf("snapshot lost after update: %q", again.WorkflowSnapshot)
	}
}

func TestGetTaskNotFound(t *testing.T) {
	st := newStore(t)
	_, err := st.GetTask(context.Background(), "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetTask(missing) err = %v, want ErrNotFound", err)
	}
}

func TestUpdateTask(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	// Pin time so UpdatedAt strictly advances on update.
	t0 := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return t0 }

	in := sampleTask("issue-7")
	if err := st.CreateTask(ctx, in); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	createdAt := in.CreatedAt

	st.now = func() time.Time { return t0.Add(time.Minute) }
	in.CurrentState = "pr_open"
	in.PaneID = "%9"
	in.PRNumber = intptr(42)
	in.RetryCounts = map[string]int{"changes_requested": 3}
	if err := st.UpdateTask(ctx, in); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}

	got, err := st.GetTask(ctx, "issue-7")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.CurrentState != "pr_open" {
		t.Errorf("CurrentState = %q, want pr_open", got.CurrentState)
	}
	if got.PaneID != "%9" {
		t.Errorf("PaneID = %q, want %%9", got.PaneID)
	}
	if got.PRNumber == nil || *got.PRNumber != 42 {
		t.Errorf("PRNumber = %v, want 42", got.PRNumber)
	}
	if !reflect.DeepEqual(got.RetryCounts, map[string]int{"changes_requested": 3}) {
		t.Errorf("RetryCounts = %v", got.RetryCounts)
	}
	if !got.CreatedAt.Equal(createdAt) {
		t.Errorf("CreatedAt changed: %v != %v", got.CreatedAt, createdAt)
	}
	if !got.UpdatedAt.After(createdAt) {
		t.Errorf("UpdatedAt %v did not advance past CreatedAt %v", got.UpdatedAt, createdAt)
	}
}

func TestUpdateTaskNotFound(t *testing.T) {
	st := newStore(t)
	err := st.UpdateTask(context.Background(), sampleTask("ghost"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateTask(missing) err = %v, want ErrNotFound", err)
	}
}

func TestList(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	ids := []string{"issue-3", "issue-1", "issue-2"}
	for _, id := range ids {
		if err := st.CreateTask(ctx, sampleTask(id)); err != nil {
			t.Fatalf("CreateTask(%s): %v", id, err)
		}
	}

	got, err := st.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []string{"issue-1", "issue-2", "issue-3"}
	if len(got) != len(want) {
		t.Fatalf("List len = %d, want %d", len(got), len(want))
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("List[%d].ID = %q, want %q", i, got[i].ID, id)
		}
	}
}

func TestAppendAuditOrder(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	if err := st.CreateTask(ctx, sampleTask("issue-9")); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	entries := []AuditEntry{
		{TaskID: "issue-9", TS: time.Unix(1, 0).UTC(), FromState: "queued", ToState: "implementing", Trigger: "scheduled", Result: ""},
		{TaskID: "issue-9", TS: time.Unix(2, 0).UTC(), FromState: "implementing", ToState: "pr_open", Trigger: "agent.done", Result: "pass"},
		{TaskID: "issue-9", TS: time.Unix(3, 0).UTC(), FromState: "pr_open", ToState: "escalated", Trigger: "agent.done", Result: "fail", Note: "- Severity: Nit ..."},
	}
	// Append for a different task too, to ensure Audit filters by task.
	if err := st.AppendAudit(ctx, AuditEntry{TaskID: "other", TS: time.Unix(5, 0).UTC(), FromState: "a", ToState: "b", Trigger: "x"}); err != nil {
		t.Fatalf("AppendAudit(other): %v", err)
	}
	for _, e := range entries {
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	got, err := st.Audit(ctx, "issue-9")
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if len(got) != len(entries) {
		t.Fatalf("Audit len = %d, want %d", len(got), len(entries))
	}
	for i, want := range entries {
		g := got[i]
		if g.TaskID != want.TaskID || g.FromState != want.FromState || g.ToState != want.ToState ||
			g.Trigger != want.Trigger || g.Result != want.Result || g.Note != want.Note {
			t.Errorf("Audit[%d] = %+v, want %+v", i, g, want)
		}
		if !g.TS.Equal(want.TS) {
			t.Errorf("Audit[%d].TS = %v, want %v", i, g.TS, want.TS)
		}
	}
}

// StateEntryTime returns when a task genuinely entered a state (the most recent
// transition INTO it from a different state), ignoring self-loop rows so a
// blocked_on_gate resuspend does not reset the wait clock.
func TestStateEntryTime(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.CreateTask(ctx, sampleTask("issue-7")); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// The genuine entry comes first; a LATER self-loop (higher id, so the most
	// recent row) must be ignored — otherwise an unfiltered ORDER BY id DESC would
	// return the self-loop and reset the wait clock.
	rows := []AuditEntry{
		{TaskID: "issue-7", TS: time.Unix(100, 0).UTC(), FromState: "approved", ToState: "blocked_on_gate", Trigger: "status.changed", Result: "fail"},
		{TaskID: "issue-7", TS: time.Unix(200, 0).UTC(), FromState: "blocked_on_gate", ToState: "blocked_on_gate", Trigger: "status.changed", Result: "fail"}, // later self-loop: must be ignored
	}
	// A different task at the same state must not leak in.
	if err := st.AppendAudit(ctx, AuditEntry{TaskID: "other", TS: time.Unix(999, 0).UTC(), FromState: "approved", ToState: "blocked_on_gate", Trigger: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range rows {
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	got, ok, err := st.StateEntryTime(ctx, "issue-7", "blocked_on_gate")
	if err != nil {
		t.Fatalf("StateEntryTime: %v", err)
	}
	if !ok {
		t.Fatal("want ok=true for a recorded entry")
	}
	if !got.Equal(time.Unix(100, 0).UTC()) {
		t.Errorf("entry = %v, want the genuine entry (100), not the more recent self-loop (200)", got)
	}
}

func TestStateEntryTime_NotFound(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.CreateTask(ctx, sampleTask("issue-8")); err != nil {
		t.Fatal(err)
	}
	// Only a self-loop row exists — no genuine entry.
	if err := st.AppendAudit(ctx, AuditEntry{TaskID: "issue-8", TS: time.Unix(1, 0).UTC(), FromState: "blocked_on_gate", ToState: "blocked_on_gate", Trigger: "status.changed"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.StateEntryTime(ctx, "issue-8", "blocked_on_gate"); err != nil {
		t.Fatalf("StateEntryTime: %v", err)
	} else if ok {
		t.Error("want ok=false when only self-loop rows exist (no genuine entry)")
	}
}

func TestRetryCountsNilAndEmpty(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	cases := []struct {
		id string
		rc map[string]int
	}{
		{"nil-rc", nil},
		{"empty-rc", map[string]int{}},
		{"full-rc", map[string]int{"changes_requested": 2, "review": 1}},
	}
	for _, c := range cases {
		in := sampleTask(c.id)
		in.RetryCounts = c.rc
		if err := st.CreateTask(ctx, in); err != nil {
			t.Fatalf("CreateTask(%s): %v", c.id, err)
		}
		got, err := st.GetTask(ctx, c.id)
		if err != nil {
			t.Fatalf("GetTask(%s): %v", c.id, err)
		}
		if !reflect.DeepEqual(got.RetryCounts, c.rc) {
			t.Errorf("%s: RetryCounts = %#v, want %#v", c.id, got.RetryCounts, c.rc)
		}
	}
}

func TestLegacyIssue(t *testing.T) {
	for _, tc := range []struct {
		key string
		n   int
		ok  bool
	}{
		{"117", 117, true},
		{"0117", 0, false},
		{"-3", 0, false},
		{"1e5", 0, false},
		{"PROJ-12", 0, false},
	} {
		got, ok := (Task{Key: tc.key}).LegacyIssue()
		if got != tc.n || ok != tc.ok {
			t.Errorf("LegacyIssue(%q) = %d, %v; want %d, %v", tc.key, got, ok, tc.n, tc.ok)
		}
	}
}

func TestOpen_MigratesIssueColumnToKey(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	const oldSchema = `
CREATE TABLE tasks (
    id            TEXT PRIMARY KEY,
    issue         INTEGER NOT NULL,
    repo          TEXT NOT NULL,
    branch        TEXT NOT NULL,
    current_state TEXT NOT NULL,
    pane_id       TEXT NOT NULL,
    pane_spawn_state TEXT NOT NULL DEFAULT '',
    workflow_snapshot TEXT NOT NULL DEFAULT '',
    state_entry_head TEXT NOT NULL DEFAULT '',
    agent_status  TEXT NOT NULL DEFAULT '',
    agent_status_at TEXT NOT NULL DEFAULT '',
    state_entered_at TEXT NOT NULL DEFAULT '',
    pr_number     INTEGER,
    retry_counts  TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tasks
		(id, issue, repo, branch, current_state, pane_id, retry_counts, created_at, updated_at)
		VALUES ('issue-117', 117, 'o/r', 'agent/issue-117', 'implementing', '', 'null', '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.GetTask(ctx, "issue-117")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != "117" {
		t.Fatalf("Key = %q, want 117", got.Key)
	}
	assertKeyColumn(t, st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	got, err = again.GetTask(ctx, "issue-117")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != "117" {
		t.Fatalf("second open Key = %q, want 117", got.Key)
	}
	tasks, err := again.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("second open listed %d tasks, want 1", len(tasks))
	}
	assertKeyColumn(t, again)
}

// A database created before audit.note opens, reads the old rows back with an
// empty Note, and a second open is a no-op: the column is added once.
func TestOpen_MigratesAuditNote(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE audit (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id    TEXT NOT NULL,
    ts         TEXT NOT NULL,
    from_state TEXT NOT NULL,
    to_state   TEXT NOT NULL,
    trigger    TEXT NOT NULL,
    result     TEXT NOT NULL
)`); err != nil {
		t.Fatal(err)
	}
	const ts = "2026-01-02T03:04:05Z"
	if _, err := db.Exec(`INSERT INTO audit (task_id, ts, from_state, to_state, trigger, result)
		VALUES ('issue-1', ?, 'pr_open', 'approved', 'agent.done', 'approve')`, ts); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.Audit(ctx, "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Note != "" || got[0].FromState != "pr_open" || got[0].ToState != "approved" || got[0].Result != "approve" {
		t.Fatalf("migrated row = %+v, want the pre-column row with an empty Note", got)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	got, err = again.Audit(ctx, "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Note != "" {
		t.Fatalf("second open row = %+v, want the same single row with an empty Note", got)
	}
	assertAuditNoteColumn(t, again)
}

func assertAuditNoteColumn(t *testing.T, st *Store) {
	t.Helper()
	rows, err := st.db.QueryContext(context.Background(), `PRAGMA table_info(audit)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "note" {
			n++
			if notnull != 1 {
				t.Errorf("note notnull = %d, want 1", notnull)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("note columns = %d, want 1", n)
	}
}

func TestCreateTask_OpaqueKeyRoundTrip(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"PROJ-12", "1e5"} {
		t.Run(key, func(t *testing.T) {
			st := newStore(t)
			in := sampleTask("issue-" + key)
			in.Key = key
			if err := st.CreateTask(ctx, in); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetTask(ctx, in.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Key != key {
				t.Fatalf("Key = %q, want %q", got.Key, key)
			}
		})
	}
}

func assertKeyColumn(t *testing.T, st *Store) {
	t.Helper()
	rows, err := st.db.QueryContext(context.Background(), `PRAGMA table_info(tasks)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		if name == "key" && typ != "TEXT" {
			t.Errorf("key type = %q, want TEXT", typ)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	hasKey, hasIssue := false, false
	for _, n := range names {
		switch n {
		case "key":
			hasKey = true
		case "issue":
			hasIssue = true
		}
	}
	if !hasKey || hasIssue {
		t.Fatalf("columns = %v, want key and not issue", names)
	}
}
