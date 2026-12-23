// Package store persists orchestrator task state and an append-only audit log
// in a single-writer SQLite database. The engine is the single writer of task
// state; the store stays workflow-agnostic (it never interprets state names).
package store

import (
	"errors"
	"strconv"
	"time"
)

// Task is the persisted state of one unit of work flowing through the workflow.
type Task struct {
	ID           string // deterministic, e.g. "issue-5" or "issue-PROJ-12"
	Key          string // opaque source key, preserved verbatim ("117", "PROJ-12")
	Repo         string // e.g. "sean1588/minicode"
	Branch       string // deterministic, e.g. "agent/issue-5"
	CurrentState string // workflow state name, e.g. "implementing"
	PaneID       string // VOLATILE herdr pane id; best-effort, may be re-resolved on restart
	// PaneSpawnState is the state PaneID's agent was spawned for. The engine
	// reuses a live pane only when re-entering that same state (crash recovery);
	// entering a new state spawns a fresh agent for that state's role.
	PaneSpawnState string
	// WorkflowSnapshot is the exact config the task started under (raw bytes).
	// Every drive of an existing task resumes against this — the daemon's poll
	// loop as well as `orchestratord recover` — never a possibly-edited --config.
	// Policies pin along with the graph, so stop_after (aliased by dry_run) keeps
	// applying to work already in flight. Set once at create; never rewritten.
	// Empty for tasks created before this column, which fall back to the current
	// --config.
	WorkflowSnapshot string
	// AgentStatus is the agent's last observed pane status ("working", "idle",
	// "blocked", "done"); "" before any observation. AgentStatusAt is when that
	// status was first seen. Together they answer "is this task actually moving?"
	// — a question the state alone cannot answer, because blocking does not
	// change state, so a task parked on an unanswerable prompt looks identical to
	// one making progress.
	AgentStatus   string
	AgentStatusAt time.Time
	// StateEnteredAt is when the task entered CurrentState. Distinct from
	// UpdatedAt, which moves on every write (an agent-status observation included)
	// and so cannot measure time-in-state.
	StateEnteredAt time.Time
	// StateEntryHead is the PR head commit SHA observed when the task entered
	// CurrentState. It is the baseline the github_commits gate compares against,
	// so "did the implementer respond to the review?" becomes a question about the
	// artifact rather than about the agent's self-report. Empty means "unknown"
	// (no PR yet, a read that failed, or a task predating this column).
	StateEntryHead string
	PRNumber       *int           // nil until a PR is detected
	RetryCounts    map[string]int // keyed by retry-cap key, may be nil/empty
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// AuditEntry is one immutable row in a task's transition history.
type AuditEntry struct {
	TaskID    string
	TS        time.Time
	FromState string
	ToState   string
	Trigger   string // the trigger that fired, e.g. "agent.done", "timeout"
	Result    string // gate/verdict outcome, e.g. "pass", "fail", ""
	// Note is the decision agent's feedback on the transition that verdict
	// caused. Empty when the transition did not come from a decision.
	Note string
}

// ErrNotFound is returned when a task id has no row.
var ErrNotFound = errors.New("store: task not found")

// LegacyIssue reports Key as a number when it is a canonical positive decimal
// integer ("117", not "0117", not "PROJ-12"). It is the single definition of
// "this key is also an old-style issue number".
func (t Task) LegacyIssue() (int, bool) {
	if t.Key == "" || t.Key[0] < '1' || t.Key[0] > '9' {
		return 0, false
	}
	for _, c := range t.Key[1:] {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(t.Key)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
