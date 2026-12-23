package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sean1588/herdr-orchestrator/internal/exec"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

var (
	keySchema = json.RawMessage(`{"type":"object","properties":{` +
		`"key":{"type":"string","description":"Source key (the GitHub issue number for a github_issues source)"},` +
		`"issue":{"type":"integer","description":"deprecated, use key"}` +
		`}}`)
	noArgsSchema  = json.RawMessage(`{"type":"object","properties":{}}`)
	messageSchema = json.RawMessage(`{"type":"object","properties":{` +
		`"key":{"type":"string","description":"Source key (the GitHub issue number for a github_issues source)"},` +
		`"issue":{"type":"integer","description":"deprecated, use key"},` +
		`"text":{"type":"string","description":"One line to submit at the agent's prompt. No newlines: put multi-line content in a file and reference its path."}` +
		`},"required":["text"]}`)
)

func toolDefs() []toolDef {
	const byKey = "by its source key (the GitHub issue number for a github_issues source)"
	return []toolDef{
		{"list_tasks", "List all orchestrator tasks and their current states.", noArgsSchema},
		{"get_task", "Get one task " + byKey + ".", keySchema},
		{"get_audit", "Get a task's audit trail (state transitions) " + byKey + ".", keySchema},
		{"cancel_task", "Cancel the running drive for a task " + byKey + "; it settles to 'cancelled'.", keySchema},
		{"enqueue_task", "Re-drive a task " + byKey + ". A cancelled or escalated task starts over from the entry state, unless its remote branch or an open PR from the earlier attempt still exists (delete the branch, close the PR, then enqueue again); a running one is left alone; a merged or closed one is refused.", keySchema},
		{"promote_task", "Push the branch and open the pull request for a task halted before that step " + byKey + ", then continue through its merge gates. Refuses a task that is not waiting on that step.", keySchema},
		{"message_task", "Send one line to a running task's agent, addressed " + byKey + ", delivered and verified like its kickoff. Use only when the agent's pane shows an idle prompt, never a dialog.", messageSchema},
	}
}

// TaskView is the stable serialized shape of a task. Volatile/internal fields
// (pane id, pane spawn state, workflow snapshot) are omitted; a nil PR and empty
// retry map are omitted rather than rendered null/{}.
type TaskView struct {
	ID  string `json:"id"`
	Key string `json:"key"`

	// Issue is the deprecated numeric alias of Key, filled from LegacyIssue.
	// Omitted when the key is not a canonical positive decimal integer.
	Issue int `json:"issue,omitempty"`

	// IssueURL is where Key links. Omitted when the source has no item URL,
	// so a local backlog key renders as plain text.
	IssueURL string `json:"issue_url,omitempty"`

	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	State  string `json:"state"`
	// Awaiting is the step a halted task is waiting on a person to perform:
	// "open_pr" or "merge". Omitted when the task is not halted that way.
	Awaiting    string         `json:"awaiting,omitempty"`
	PRNumber    *int           `json:"pr_number,omitempty"`
	RetryCounts map[string]int `json:"retry_counts,omitempty"`
	CreatedAt   string         `json:"created_at"`
	UpdatedAt   string         `json:"updated_at"`

	// Liveness. State answers "where is this task"; these answer "is it moving,
	// and what is it racing" — which state alone cannot, because blocking does
	// not change state. AgentStatus is "" when no pane event has been observed
	// yet (a queued task, or one whose agent has not started).
	AgentStatus string `json:"agent_status,omitempty"`
	// Seconds the agent has held AgentStatus, and seconds since the task entered
	// State. Omitted when unknown (an old row predating these columns) rather
	// than reported as 0, which would read as "just now".
	AgentStatusFor *int `json:"agent_status_for_seconds,omitempty"`
	StateFor       *int `json:"state_for_seconds,omitempty"`
	// The bounds this task is racing in its current state, as configured.
	// Comparing them against StateFor is the whole "is anything wedged" question.
	StateTimeout   string `json:"state_timeout,omitempty"`
	BlockedTimeout string `json:"blocked_timeout,omitempty"`
}

// Deadlines reports the bounds a task sitting in `state` is racing: the state's
// own timeout transition and the global blocked bound. Injected rather than read
// from config here so this package stays free of the workflow types. Either may
// be "" when not configured.
type Deadlines func(state string) (stateTimeout, blockedTimeout string)

// Awaiting reports the withheld step a task is halted on: "open_pr", "merge",
// or "" when it is not halted that way. Injected the same way as Deadlines.
// The daemon passes (*engine.Engine).Withheld.
type Awaiting func(*store.Task) (string, error)

// IssueURL reports where a task key links. Empty means there is no link.
// Injected the same way as Deadlines, so this package stays free of the workflow types.
type IssueURL func(repo, key string) string

type AuditEntryView struct {
	TS        string `json:"ts"`
	FromState string `json:"from_state"`
	ToState   string `json:"to_state"`
	Trigger   string `json:"trigger"`
	Result    string `json:"result,omitempty"`
	Note      string `json:"note,omitempty"`
}

func (h *handler) toTaskView(t store.Task) TaskView {
	rc := t.RetryCounts
	if len(rc) == 0 {
		rc = nil
	}
	v := TaskView{
		ID: t.ID, Key: t.Key, Repo: t.Repo, Branch: t.Branch,
		State: t.CurrentState, PRNumber: t.PRNumber, RetryCounts: rc,
		CreatedAt: t.CreatedAt.Format(time.RFC3339), UpdatedAt: t.UpdatedAt.Format(time.RFC3339),
		AgentStatus:    t.AgentStatus,
		AgentStatusFor: secondsSince(h.clock(), t.AgentStatusAt),
		StateFor:       secondsSince(h.clock(), t.StateEnteredAt),
	}
	if n, ok := t.LegacyIssue(); ok {
		v.Issue = n
	}
	if h.deadlines != nil {
		v.StateTimeout, v.BlockedTimeout = h.deadlines(t.CurrentState)
	}
	if h.awaiting != nil {
		a, err := h.awaiting(&t)
		if err != nil {
			h.log.Warn("task view: withheld step", "task", t.ID, "err", err)
		} else {
			v.Awaiting = a
		}
	}
	if h.issueURL != nil {
		v.IssueURL = h.issueURL(t.Repo, t.Key)
	}
	return v
}

// secondsSince returns whole seconds between then and now, or nil when `then` is
// unset — an unknown age must stay absent rather than render as 0, which an
// operator would read as "just now". A clock that has gone backwards clamps to 0.
func secondsSince(now, then time.Time) *int {
	if then.IsZero() {
		return nil
	}
	n := int(now.Sub(then).Seconds())
	if n < 0 {
		n = 0
	}
	return &n
}

func toAuditView(a store.AuditEntry) AuditEntryView {
	return AuditEntryView{
		TS: a.TS.Format(time.RFC3339), FromState: a.FromState,
		ToState: a.ToState, Trigger: a.Trigger, Result: a.Result, Note: a.Note,
	}
}

type callParams struct {
	Name      string `json:"name"`
	Arguments struct {
		Key   string `json:"key"`
		Issue *int   `json:"issue"` // deprecated; read only when key is absent
		Text  string `json:"text"`
	} `json:"arguments"`
}

// resolveKey is the one place a tool call's arguments become a source key.
// key wins. The deprecated issue integer is used only when key is absent.
func resolveKey(key string, issue *int) (string, error) {
	if key != "" {
		return key, nil
	}
	if issue != nil {
		return strconv.Itoa(*issue), nil
	}
	return "", fmt.Errorf("missing required argument: key")
}

// callTool dispatches a tools/call. Tool-execution problems (not found, not
// running, a missing required arg) return a successful result with isError:true
// carrying a message; only malformed params are a JSON-RPC protocol error.
func (h *handler) callTool(ctx context.Context, req request) response {
	var p callParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return errResp(req.ID, codeInvalidPar, "invalid params: "+err.Error())
	}

	// list_tasks is the only tool without an issue argument.
	if p.Name == "list_tasks" {
		tasks, err := h.reader.List(ctx)
		if err != nil {
			return okResp(req.ID, h.toolErr("list tasks: "+err.Error()))
		}
		views := make([]TaskView, 0, len(tasks))
		for _, t := range tasks {
			views = append(views, h.toTaskView(t))
		}
		return okResp(req.ID, h.toolJSON(views))
	}

	key, err := resolveKey(p.Arguments.Key, p.Arguments.Issue)
	if err != nil {
		return okResp(req.ID, h.toolErr(err.Error()))
	}

	switch p.Name {
	case "get_task":
		t, err := h.reader.GetTask(ctx, h.taskID(key))
		if err != nil {
			return okResp(req.ID, h.toolErr(fmt.Sprintf("key %s not found", key)))
		}
		return okResp(req.ID, h.toolJSON(h.toTaskView(*t)))
	case "get_audit":
		aud, err := h.reader.Audit(ctx, h.taskID(key))
		if err != nil {
			return okResp(req.ID, h.toolErr(fmt.Sprintf("key %s audit: %s", key, err.Error())))
		}
		views := make([]AuditEntryView, 0, len(aud))
		for _, a := range aud {
			views = append(views, toAuditView(a))
		}
		return okResp(req.ID, h.toolJSON(views))
	case "cancel_task":
		if err := h.ctrl.Cancel(ctx, key); err != nil {
			return okResp(req.ID, h.toolErr(err.Error()))
		}
		return okResp(req.ID, h.toolText(fmt.Sprintf("cancel dispatched for issue %s", key)))
	case "enqueue_task":
		if err := h.ctrl.Enqueue(ctx, key); err != nil {
			return okResp(req.ID, h.toolErr(err.Error()))
		}
		return okResp(req.ID, h.toolText(fmt.Sprintf("enqueued issue %s", key)))
	case "promote_task":
		return okResp(req.ID, h.promoteTask(ctx, key))
	case "message_task":
		return okResp(req.ID, h.messageTask(ctx, key, p.Arguments.Text))
	default:
		return okResp(req.ID, h.toolErr("unknown tool: "+p.Name))
	}
}

// promoteTask dispatches the open-PR step for a branch-halted task. A task
// that is not waiting on that step is refused here, before the scheduler is
// touched, so the caller hears it on this request.
func (h *handler) promoteTask(ctx context.Context, key string) map[string]any {
	t, err := h.reader.GetTask(ctx, h.taskID(key))
	if err != nil {
		return h.toolErr(fmt.Sprintf("key %s not found", key))
	}
	var awaiting string
	if h.awaiting != nil {
		awaiting, err = h.awaiting(t)
		if err != nil {
			return h.toolErr(fmt.Sprintf("key %s: %s", key, err.Error()))
		}
	}
	if msg := promoteRefusalText(key, awaiting, t.CurrentState, t.PRNumber); msg != "" {
		return h.toolErr(msg)
	}
	if err := h.ctrl.Promote(ctx, key); err != nil {
		return h.toolErr(err.Error())
	}
	return h.toolText(fmt.Sprintf("promote dispatched for %s", key))
}

// promoteRefusalText is the step-2 refusal Promote returns, rendered for the
// tool result. Empty means the task is waiting on open_pr.
func promoteRefusalText(key, awaiting, state string, pr *int) string {
	switch awaiting {
	case "open_pr":
		return ""
	case "merge":
		n := 0
		if pr != nil {
			n = *pr
		}
		return fmt.Sprintf("task %s is halted before the merge; merge PR #%d yourself", key, n)
	default:
		return fmt.Sprintf("task %s is not waiting on a withheld step (state %s)", key, state)
	}
}

// messageTask types one line into a running task's agent prompt.
//
// The engine needs no part in this. A delivered message makes the pane report
// working, then idle or done, and the drive's wait loop decides from the
// authoritative artifact exactly as it does for any other agent activity — a
// message is just more agent activity, not a transition.
func (h *handler) messageTask(ctx context.Context, key, text string) map[string]any {
	// The kickoff's rule: a prompt takes one line, anything longer goes in a file.
	if strings.TrimSpace(text) == "" {
		return h.toolErr("missing required argument: text")
	}
	if strings.ContainsAny(text, "\r\n") {
		return h.toolErr("text must be a single line: put multi-line content in a file and reference its path")
	}
	if h.messenger == nil {
		return h.toolErr("message_task is not available: no execution backend wired")
	}
	t, err := h.reader.GetTask(ctx, h.taskID(key))
	if err != nil {
		return h.toolErr(fmt.Sprintf("key %s not found", key))
	}
	if h.settled != nil {
		ok, err := h.settled(t)
		if err != nil {
			return h.toolErr(fmt.Sprintf("key %s: %s", key, err.Error()))
		}
		if ok {
			return h.toolErr(fmt.Sprintf("key %s is settled (%s): no running agent to message", key, t.CurrentState))
		}
	}
	if t.PaneID == "" {
		return h.toolErr(fmt.Sprintf("key %s has no agent pane (never spawned, or its pane is gone)", key))
	}
	if err := h.messenger.Message(ctx, exec.Handle{PaneID: t.PaneID}, text); err != nil {
		return h.toolErr(fmt.Sprintf("message key %s: %s", key, err.Error()))
	}
	// The length, not the text: the audit trail is not a transcript. A failed
	// write is logged, not returned — the agent already has the message, and an
	// error here would invite a retry that delivers it twice.
	entry := store.AuditEntry{
		TaskID: t.ID, FromState: t.CurrentState, ToState: t.CurrentState,
		Trigger: "message_task", Result: fmt.Sprintf("text_len=%d", len(text)),
	}
	if err := h.auditor.AppendAudit(ctx, entry); err != nil {
		h.log.Warn("message_task: could not record audit entry", "task", t.ID, "err", err)
	}
	return h.toolText(fmt.Sprintf("message delivered to issue %s", key))
}

// An MCP tool result is a list of typed content blocks; isError flags a
// tool-level failure (distinct from a JSON-RPC protocol error).
func (h *handler) toolText(s string) map[string]any {
	return map[string]any{"content": []map[string]string{{"type": "text", "text": s}}}
}

func (h *handler) toolErr(s string) map[string]any {
	r := h.toolText(s)
	r["isError"] = true
	return r
}

func (h *handler) toolJSON(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return h.toolErr("marshal: " + err.Error())
	}
	return h.toolText(string(b))
}
