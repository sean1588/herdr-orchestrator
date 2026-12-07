package mcp

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/exec"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// Reader is the read surface an MCP server needs. *store.Store satisfies it.
type Reader interface {
	List(ctx context.Context) ([]store.Task, error)
	GetTask(ctx context.Context, id string) (*store.Task, error)
	Audit(ctx context.Context, taskID string) ([]store.AuditEntry, error)
}

// Controller is the control surface. *scheduler.Scheduler satisfies it. Methods
// return descriptive errors the tool layer renders verbatim as isError text —
// no sentinel coupling. Enqueue is idempotent; Cancel errors when no drive is
// active for the key. Promote dispatches the open-PR step for a branch-halted
// task; the tool layer refuses anything else before calling it.
type Controller interface {
	Enqueue(ctx context.Context, key string) error
	Cancel(ctx context.Context, key string) error
	Promote(ctx context.Context, key string) error
}

// Messenger delivers text to a running agent. exec.ExecutionBackend satisfies it.
type Messenger interface {
	Message(ctx context.Context, h exec.Handle, text string) error
}

// Auditor appends to a task's audit trail. *store.Store satisfies it.
type Auditor interface {
	AppendAudit(ctx context.Context, e store.AuditEntry) error
}

// handler holds the wired dependencies and dispatches MCP methods.
type handler struct {
	reader Reader
	ctrl   Controller
	taskID func(string) string // engine.TaskID, injected so mcp needn't import engine
	log    *slog.Logger
	// deadlines reports the bounds a task in a given state is racing; nil => the
	// task view simply omits them. now is injectable so age fields are testable.
	deadlines Deadlines
	// awaiting reports the step a halted task is waiting on, or "". Nil omits
	// the field. The daemon passes (*engine.Engine).Withheld.
	awaiting Awaiting
	// issueURL reports where a task's key links. Nil, or a result of "", omits
	// the field so the dashboard shows the key as plain text.
	issueURL IssueURL
	now      func() time.Time
	// message_task's dependencies; nil messenger => the tool reports itself
	// unavailable. settled refuses a task with no live drive to talk to.
	// Nil refuses nothing.
	messenger Messenger
	auditor   Auditor
	settled   Settled
}

// Settled reports whether a task has no live drive left to message. The daemon
// passes (*engine.Engine).Settled, so message_task refuses the same tasks the
// scheduler will not re-drive.
type Settled func(*store.Task) (bool, error)

// clock reads the injectable now, defaulting to the real one. Defensive so a
// handler built without it (tests, and any future construction site) reports
// real ages instead of panicking on a nil func.
func (h *handler) clock() time.Time {
	if h.now == nil {
		return time.Now()
	}
	return h.now()
}

// handle dispatches one JSON-RPC message. It returns the marshalled response and
// whether the input was a notification (no id => no response is written).
func (h *handler) handle(ctx context.Context, raw []byte) ([]byte, bool) {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return mustMarshal(errResp(nil, codeParse, "parse error")), false
	}
	isNote := len(req.ID) == 0

	var resp response
	switch req.Method {
	case "initialize":
		resp = okResp(req.ID, initializeResult())
	case "notifications/initialized", "ping":
		resp = okResp(req.ID, map[string]any{})
	case "tools/list":
		resp = okResp(req.ID, map[string]any{"tools": toolDefs()})
	case "tools/call":
		resp = h.callTool(ctx, req)
	default:
		resp = errResp(req.ID, codeMethodNotFn, "method not found: "+req.Method)
	}

	if isNote {
		return nil, true
	}
	return mustMarshal(resp), false
}

func initializeResult() map[string]any {
	return map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "herdr-orchestrator", "version": "1"},
	}
}
