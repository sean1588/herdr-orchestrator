package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// timeLayout is the on-disk representation of every stored time. RFC3339Nano
// preserves nanosecond precision, so times round-trip faithfully (compare with
// time.Time.Equal, which ignores the monotonic clock reading stripped here).
const timeLayout = time.RFC3339Nano

// tasksColumns is the current tasks table. key is TEXT, not INTEGER: an
// integer-affinity column would turn a key like 1e5 into 100000.
const tasksColumns = `
    id            TEXT PRIMARY KEY,
    key           TEXT NOT NULL,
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
    updated_at    TEXT NOT NULL`

const schema = `
CREATE TABLE IF NOT EXISTS tasks (` + tasksColumns + `);

CREATE TABLE IF NOT EXISTS audit (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id    TEXT NOT NULL,
    ts         TEXT NOT NULL,
    from_state TEXT NOT NULL,
    to_state   TEXT NOT NULL,
    trigger    TEXT NOT NULL,
    result     TEXT NOT NULL,
    note       TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_audit_task ON audit(task_id, id);
`

// Store persists task state and an append-only audit log in SQLite. It is the
// single writer of task state: writes are serialized through one connection.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (creating if needed) the SQLite database at path and applies the
// schema idempotently. MaxOpenConns is pinned to 1 so writes are serialized and
// cannot corrupt under the engine's single-writer contract.
func Open(ctx context.Context, path string) (*Store, error) {
	// busy_timeout makes a momentarily-locked DB wait rather than fail fast.
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: create schema: %w", err)
	}
	if err := applyMigrations(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, now: time.Now}, nil
}

// applyMigrations idempotently adds columns introduced after the initial schema.
// SQLite lacks ADD COLUMN IF NOT EXISTS, so the duplicate-column error (the column
// already exists on a freshly-created table) is tolerated.
func applyMigrations(ctx context.Context, db *sql.DB) error {
	const addPaneSpawnState = `ALTER TABLE tasks ADD COLUMN pane_spawn_state TEXT NOT NULL DEFAULT ''`
	if _, err := db.ExecContext(ctx, addPaneSpawnState); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("store: migrate pane_spawn_state: %w", err)
	}
	const addSnapshot = `ALTER TABLE tasks ADD COLUMN workflow_snapshot TEXT NOT NULL DEFAULT ''`
	if _, err := db.ExecContext(ctx, addSnapshot); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("store: migrate workflow_snapshot: %w", err)
	}
	const addStateEntryHead = `ALTER TABLE tasks ADD COLUMN state_entry_head TEXT NOT NULL DEFAULT ''`
	if _, err := db.ExecContext(ctx, addStateEntryHead); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("store: migrate state_entry_head: %w", err)
	}
	// Liveness columns: what the agent was last observed doing, when that was
	// observed, and when the task entered its current state. The last one is
	// distinct from updated_at because updated_at moves on every write (including
	// an agent-status write), which would make "time in state" meaningless.
	for _, m := range []struct{ name, stmt string }{
		{"agent_status", `ALTER TABLE tasks ADD COLUMN agent_status TEXT NOT NULL DEFAULT ''`},
		{"agent_status_at", `ALTER TABLE tasks ADD COLUMN agent_status_at TEXT NOT NULL DEFAULT ''`},
		{"state_entered_at", `ALTER TABLE tasks ADD COLUMN state_entered_at TEXT NOT NULL DEFAULT ''`},
	} {
		if _, err := db.ExecContext(ctx, m.stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("store: migrate %s: %w", m.name, err)
		}
	}
	// Decision feedback rides on the audit row of the transition it caused.
	// A database created before the column has the table and not the column;
	// ADD COLUMN backfills existing rows with ''.
	const addAuditNote = `ALTER TABLE audit ADD COLUMN note TEXT NOT NULL DEFAULT ''`
	if _, err := db.ExecContext(ctx, addAuditNote); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("store: migrate audit note: %w", err)
	}
	return migrateIssueToKey(ctx, db)
}

// migrateIssueToKey rebuilds a pre-key tasks table so the source key is TEXT.
// ADD COLUMN cannot do this: an INTEGER-affinity column silently rewrites a
// key like 1e5 into 100000, and the old issue column must not survive. A table
// that already has key is left alone, so a second open is a no-op.
func migrateIssueToKey(ctx context.Context, db *sql.DB) error {
	hasKey, err := tasksHaveColumn(ctx, db, "key")
	if err != nil {
		return err
	}
	if hasKey {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: migrate key: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `CREATE TABLE tasks_new (`+tasksColumns+`)`); err != nil {
		return fmt.Errorf("store: migrate key: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks_new (
			id, key, repo, branch, current_state, pane_id, pane_spawn_state,
			workflow_snapshot, state_entry_head, agent_status, agent_status_at,
			state_entered_at, pr_number, retry_counts, created_at, updated_at)
		SELECT
			id, CAST(issue AS TEXT), repo, branch, current_state, pane_id, pane_spawn_state,
			workflow_snapshot, state_entry_head, agent_status, agent_status_at,
			state_entered_at, pr_number, retry_counts, created_at, updated_at
		FROM tasks`); err != nil {
		return fmt.Errorf("store: migrate key: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE tasks`); err != nil {
		return fmt.Errorf("store: migrate key: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks_new RENAME TO tasks`); err != nil {
		return fmt.Errorf("store: migrate key: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: migrate key: %w", err)
	}
	return nil
}

func tasksHaveColumn(ctx context.Context, db *sql.DB, name string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(tasks)`)
	if err != nil {
		return false, fmt.Errorf("store: table info: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			col     string
			typ     string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &col, &typ, &notnull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("store: table info: %w", err)
		}
		if col == name {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("store: table info: %w", err)
	}
	return false, nil
}

// Close releases the underlying database handle.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("store: close: %w", err)
	}
	return nil
}

// CreateTask inserts a new task, populating CreatedAt/UpdatedAt if unset.
func (s *Store) CreateTask(ctx context.Context, t *Task) error {
	now := s.now()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = now
	}

	rc, err := marshalRetryCounts(t.RetryCounts)
	if err != nil {
		return err
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tasks
			(id, key, repo, branch, current_state, pane_id, pane_spawn_state, workflow_snapshot, state_entry_head, agent_status, agent_status_at, state_entered_at, pr_number, retry_counts, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Key, t.Repo, t.Branch, t.CurrentState, t.PaneID, t.PaneSpawnState, t.WorkflowSnapshot,
		t.StateEntryHead, t.AgentStatus, formatTime(t.AgentStatusAt), formatTime(t.StateEnteredAt),
		prNumberArg(t.PRNumber), rc,
		t.CreatedAt.Format(timeLayout), t.UpdatedAt.Format(timeLayout),
	)
	if err != nil {
		return fmt.Errorf("store: insert task %q: %w", t.ID, err)
	}
	return nil
}

// GetTask returns the task with the given id, or ErrNotFound.
func (s *Store) GetTask(ctx context.Context, id string) (*Task, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, key, repo, branch, current_state, pane_id, pane_spawn_state, workflow_snapshot, state_entry_head, agent_status, agent_status_at, state_entered_at, pr_number, retry_counts, created_at, updated_at
		FROM tasks WHERE id = ?`, id)

	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: get task %q: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("store: get task %q: %w", id, err)
	}
	return t, nil
}

// UpdateTask updates the mutable columns of an existing task and bumps
// UpdatedAt. It returns ErrNotFound if the row is missing.
func (s *Store) UpdateTask(ctx context.Context, t *Task) error {
	t.UpdatedAt = s.now()

	rc, err := marshalRetryCounts(t.RetryCounts)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET
			repo = ?, branch = ?, current_state = ?, pane_id = ?, pane_spawn_state = ?,
			state_entry_head = ?, agent_status = ?, agent_status_at = ?, state_entered_at = ?,
			pr_number = ?, retry_counts = ?, updated_at = ?
		WHERE id = ?`,
		t.Repo, t.Branch, t.CurrentState, t.PaneID, t.PaneSpawnState,
		t.StateEntryHead, t.AgentStatus, formatTime(t.AgentStatusAt), formatTime(t.StateEnteredAt),
		prNumberArg(t.PRNumber), rc, t.UpdatedAt.Format(timeLayout), t.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update task %q: %w", t.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update task %q: %w", t.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("store: update task %q: %w", t.ID, ErrNotFound)
	}
	return nil
}

// List returns all tasks ordered by id. The store is workflow-agnostic; callers
// filter terminal states themselves.
func (s *Store) List(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, key, repo, branch, current_state, pane_id, pane_spawn_state, workflow_snapshot, state_entry_head, agent_status, agent_status_at, state_entered_at, pr_number, retry_counts, created_at, updated_at
		FROM tasks ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list tasks: %w", err)
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list tasks: %w", err)
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list tasks: %w", err)
	}
	return out, nil
}

// AppendAudit appends one row to the task's transition history.
func (s *Store) AppendAudit(ctx context.Context, e AuditEntry) error {
	ts := e.TS
	if ts.IsZero() {
		ts = s.now()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit (task_id, ts, from_state, to_state, trigger, result, note)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.TaskID, ts.Format(timeLayout), e.FromState, e.ToState, e.Trigger, e.Result, e.Note,
	)
	if err != nil {
		return fmt.Errorf("store: append audit for %q: %w", e.TaskID, err)
	}
	return nil
}

// StateEntryTime returns the timestamp of the most recent transition INTO state
// from a DIFFERENT state — i.e. when the task genuinely entered it. Self-loop rows
// (from == to, e.g. a blocked_on_gate resuspend) are excluded so they cannot reset
// the wait clock. The bool is false when no such transition is recorded.
func (s *Store) StateEntryTime(ctx context.Context, taskID, state string) (time.Time, bool, error) {
	var tsStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT ts FROM audit
		WHERE task_id = ? AND to_state = ? AND from_state != ?
		ORDER BY id DESC LIMIT 1`, taskID, state, state).Scan(&tsStr)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: state entry time for %q/%q: %w", taskID, state, err)
	}
	ts, err := time.Parse(timeLayout, tsStr)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: state entry time for %q/%q: parse ts %q: %w", taskID, state, tsStr, err)
	}
	return ts, true, nil
}

// Audit returns the task's audit rows in chronological (insertion) order.
func (s *Store) Audit(ctx context.Context, taskID string) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT task_id, ts, from_state, to_state, trigger, result, note
		FROM audit WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("store: audit for %q: %w", taskID, err)
	}
	defer rows.Close()

	var out []AuditEntry
	for rows.Next() {
		var (
			e     AuditEntry
			tsStr string
		)
		if err := rows.Scan(&e.TaskID, &tsStr, &e.FromState, &e.ToState, &e.Trigger, &e.Result, &e.Note); err != nil {
			return nil, fmt.Errorf("store: audit for %q: %w", taskID, err)
		}
		if e.TS, err = time.Parse(timeLayout, tsStr); err != nil {
			return nil, fmt.Errorf("store: audit for %q: parse ts %q: %w", taskID, tsStr, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: audit for %q: %w", taskID, err)
	}
	return out, nil
}

// scanner is the common surface of *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

func scanTask(sc scanner) (*Task, error) {
	var (
		t         Task
		pr        sql.NullInt64
		rc        string
		created   string
		updated   string
		statusAt  string
		enteredAt string
	)
	if err := sc.Scan(&t.ID, &t.Key, &t.Repo, &t.Branch, &t.CurrentState, &t.PaneID, &t.PaneSpawnState,
		&t.WorkflowSnapshot, &t.StateEntryHead, &t.AgentStatus, &statusAt, &enteredAt,
		&pr, &rc, &created, &updated); err != nil {
		return nil, err
	}
	t.AgentStatusAt = parseTimeOrZero(statusAt)
	t.StateEnteredAt = parseTimeOrZero(enteredAt)

	if pr.Valid {
		n := int(pr.Int64)
		t.PRNumber = &n
	}
	if err := json.Unmarshal([]byte(rc), &t.RetryCounts); err != nil {
		return nil, fmt.Errorf("decode retry_counts: %w", err)
	}

	var err error
	if t.CreatedAt, err = time.Parse(timeLayout, created); err != nil {
		return nil, fmt.Errorf("parse created_at %q: %w", created, err)
	}
	if t.UpdatedAt, err = time.Parse(timeLayout, updated); err != nil {
		return nil, fmt.Errorf("parse updated_at %q: %w", updated, err)
	}
	return &t, nil
}

// marshalRetryCounts serializes the map as JSON. nil marshals to "null" and a
// non-nil empty map to "{}", so the nil/empty distinction round-trips.
func marshalRetryCounts(m map[string]int) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("store: encode retry_counts: %w", err)
	}
	return string(b), nil
}

func prNumberArg(pr *int) any {
	if pr == nil {
		return nil
	}
	return *pr
}

// formatTime renders an optional timestamp; the zero time round-trips as "",
// so a row that has never observed an agent status is distinguishable from one
// observed at the Unix epoch.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(timeLayout)
}

// parseTimeOrZero is formatTime's inverse. An unparseable value degrades to the
// zero time rather than failing the read: these columns are diagnostics, and a
// corrupt one must not make a task unreadable.
func parseTimeOrZero(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
