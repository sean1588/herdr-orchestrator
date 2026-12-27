package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// verdict is what a reviewer agent writes for an `llm` decision: one of the
// decision's declared verdicts plus optional feedback the engine forwards to a
// resumed implementer on request_changes.
type verdict struct {
	Verdict  string `json:"verdict"`
	Feedback string `json:"feedback"`
}

// verdictPath is where a reviewer writes (and the engine reads) the verdict for a
// task's decision. One per task; a later review round overwrites the prior one.
func verdictPath(taskDir, taskID string) string {
	return filepath.Join(taskDir, "verdict-"+taskID+".json")
}

// clearVerdict removes any verdict left from a prior round before a fresh
// decision agent (triager/reviewer) is spawned. Without it, a reviewer that
// reaches herdr's heuristic "done" WITHOUT writing (a dead pane) would let
// evaluateDecision silently re-consume the previous round's verdict — a wrong
// branch with legitimate-looking audit rows. Clearing turns that into a loud
// read error instead. A missing file is success (the common first-round case).
func clearVerdict(taskDir, taskID string) error {
	if err := os.Remove(verdictPath(taskDir, taskID)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear stale verdict: %w", err)
	}
	return nil
}

func readVerdict(taskDir, taskID string) (*verdict, error) {
	b, err := os.ReadFile(verdictPath(taskDir, taskID))
	if err != nil {
		return nil, fmt.Errorf("read verdict file: %w", err)
	}
	var v verdict
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("parse verdict file: %w", err)
	}
	return &v, nil
}

// evaluateDecision resolves a decision to one of its declared verdicts. For an
// `llm` decision the verdict comes from the file the reviewer agent wrote and is
// validated against the closed verdict set — the engine reads a verdict, it never
// judges. `exec` decisions are out of Phase 2a scope.
func (e *Engine) evaluateDecision(task *store.Task, name string) (string, error) {
	v, found, err := e.tryDecisionVerdict(task, name)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("decision %q: read verdict file: %w", name, os.ErrNotExist)
	}
	return v, nil
}

// tryDecisionVerdict is the found-aware core of evaluateDecision. found=false with
// a nil error means the verdict file is not present yet — the agent reported
// done/idle but hasn't written it, so the caller should keep waiting rather than
// fail the drive. A non-nil error means the file is present but malformed or names
// an undeclared verdict (a hard failure). This lets the wait loop (a) re-read after
// a "done" that narrowly preceded the file write, and (b) treat a decision agent
// that finished at an idle prompt (verdict present) as done.
func (e *Engine) tryDecisionVerdict(task *store.Task, name string) (string, bool, error) {
	d, ok := e.wf.Decisions[name]
	if !ok {
		return "", false, fmt.Errorf("decision %q not declared", name)
	}
	if d.Impl.Type != "llm" {
		return "", false, fmt.Errorf("decision %q: impl type %q not supported (Phase 2a implements llm)", name, d.Impl.Type)
	}
	v, err := readVerdict(e.taskDir, task.ID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("decision %q: %w", name, err)
	}
	if !contains(d.Verdicts, v.Verdict) {
		return "", false, fmt.Errorf("decision %q: verdict %q is not one of the declared verdicts %v", name, v.Verdict, d.Verdicts)
	}
	e.log.Info("decision", "task", task.ID, "decision", name, "verdict", v.Verdict)
	return v.Verdict, true, nil
}

// decisionForState returns the decision a state's agent.done transition evaluates
// (empty if it gate-evaluates or has no such transition). This links the state's
// spawned agent (the reviewer) to the verdict it must produce.
func decisionForState(st config.State) string {
	if t := findEventTransition(st, "agent.done"); t != nil {
		return t.DecisionRef()
	}
	return ""
}

// PreviousRoundHeading is the section a re-review's task file uses to quote
// the previous round's feedback. The review rubric names this same heading;
// the embedded-rubric test asserts it still contains it.
const PreviousRoundHeading = "## Previous round"

// decisionNote is the feedback recorded on the audit row of a transition.
// Only agent.done leaving a state that evaluates a decision has any: that
// file is the verdict evaluateDecision just accepted, and it is still on
// disk — the next round clears it when its agent is spawned. Any other
// transition records nothing. A read failure is logged and stored as empty.
// The verdict already chose the branch, so a missing file must not fail the drive.
func (e *Engine) decisionNote(task *store.Task, trigger string) string {
	if trigger != "agent.done" {
		return ""
	}
	if decisionForState(e.wf.States[task.CurrentState]) == "" {
		return ""
	}
	v, err := readVerdict(e.taskDir, task.ID)
	if err != nil {
		e.log.Warn("recording decision feedback: verdict unreadable", "task", task.ID, "err", err)
		return ""
	}
	return v.Feedback
}

// previousRound is the feedback the last review in this drive left while
// leaving the state the reviewer is about to be spawned in. The note is the
// audit copy of that feedback: the verdict file is deleted when this spawn
// starts, and the row survives it. A redrive starts a new drive, so rows at
// or before the latest operator.redrive do not count, and a row with an empty
// note never does. No such row means a first review, and the task file stays
// as it is without one.
func (e *Engine) previousRound(ctx context.Context, task *store.Task) (string, error) {
	rows, err := e.store.Audit(ctx, task.ID)
	if err != nil {
		return "", err
	}
	start := 0
	for i, r := range rows {
		if r.Trigger == "operator.redrive" {
			start = i + 1
		}
	}
	note := ""
	for _, r := range rows[start:] {
		if r.FromState == task.CurrentState && r.Note != "" {
			note = r.Note
		}
	}
	return note, nil
}

// reviewerTask builds the reviewer's context file (the decision rubric, a
// pointer at the handed-over change, and the task title and body) and a
// single-line kickoff instructing it to write the verdict file. A re-review
// also quotes the previous round's feedback between the change pointer and
// the task text. The task text comes from the source, the same way triageTask
// gets it, so review does not depend on `gh issue view`.
func (e *Engine) reviewerTask(ctx context.Context, task *store.Task, decisionName string) (taskFile, kickoff string, err error) {
	d := e.wf.Decisions[decisionName]
	rubric, err := e.readRubric(d.Impl.Rubric)
	if err != nil {
		return "", "", fmt.Errorf("decision %q: %w", decisionName, err)
	}
	item, err := e.sourceItem(ctx, task)
	if err != nil {
		return "", "", fmt.Errorf("review: fetch source item %q: %w", task.Key, err)
	}
	prev, err := e.previousRound(ctx, task)
	if err != nil {
		return "", "", fmt.Errorf("decision %q: previous round: %w", decisionName, err)
	}
	art := e.artifactOf(task)
	change := art.reviewPointer()
	if prev != "" {
		change += "\n\n" + PreviousRoundHeading + "\n\n" + prev
	}
	path := filepath.Join(e.taskDir, "review-task-"+task.ID+".md")
	body := fmt.Sprintf("%s\n\n%s\n\n## Task under review\n\n# %s\n\n%s\n",
		rubric, change, item.Title, item.Body)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return "", "", fmt.Errorf("write review task file: %w", err)
	}
	if err := clearVerdict(e.taskDir, task.ID); err != nil {
		return "", "", fmt.Errorf("decision %q: %w", decisionName, err)
	}
	vp := verdictPath(e.taskDir, task.ID)
	return path, art.reviewKickoff(path, d.Verdicts, vp), nil
}

// triageTask builds the triager's context file (the decision rubric + the issue
// title/body) and a single-line kickoff to write the verdict file. Unlike
// reviewerTask it references the ISSUE, not a PR: triage runs at the pipeline
// entry, before any PR exists.
func (e *Engine) triageTask(ctx context.Context, task *store.Task, decisionName string) (taskFile, kickoff string, err error) {
	d := e.wf.Decisions[decisionName]
	rubric, err := e.readRubric(d.Impl.Rubric)
	if err != nil {
		return "", "", fmt.Errorf("decision %q: %w", decisionName, err)
	}
	issue, err := e.sourceItem(ctx, task)
	if err != nil {
		return "", "", fmt.Errorf("triage: fetch source item %q: %w", task.Key, err)
	}
	path := filepath.Join(e.taskDir, "triage-task-"+task.ID+".md")
	body := fmt.Sprintf("%s\n\n## Issue under triage\n\n# %s\n\n%s\n", rubric, issue.Title, issue.Body)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return "", "", fmt.Errorf("write triage task file: %w", err)
	}
	if err := clearVerdict(e.taskDir, task.ID); err != nil {
		return "", "", fmt.Errorf("decision %q: %w", decisionName, err)
	}
	vp := verdictPath(e.taskDir, task.ID)
	kickoff = fmt.Sprintf(
		"Triage the issue %s described in %s. When done, write your verdict as JSON {\"verdict\": one of %v, \"feedback\": \"...\"} to %s. Stop when the verdict file is written.",
		task.Key, path, d.Verdicts, vp)
	return path, kickoff, nil
}

// feedbackTask builds the context file + kickoff for a resumed implementer. With
// "review_feedback" it carries the reviewer's feedback (from the verdict file) so
// the implementer addresses the requested changes and updates the handed-over
// change. The file also points at the original task and tells the implementer
// how to decline a finding. By the time a task reaches changes_requested the
// original implementer pane is gone (the reviewer replaced the per-task
// workspace), so this is a fresh implementer spawn.
func (e *Engine) feedbackTask(task *store.Task, with string) (taskFile, kickoff string, err error) {
	feedback := ""
	if with == "review_feedback" {
		if v, verr := readVerdict(e.taskDir, task.ID); verr == nil {
			feedback = v.Feedback
		} else {
			// evaluateDecision read this file moments ago, so a failure here is
			// anomalous. Resume with empty feedback rather than wedge the loop, but
			// log it — otherwise it's the one silent swallow in the drive path.
			e.log.Warn("resuming implementer with empty feedback: verdict unreadable", "task", task.ID, "err", verr)
		}
	}
	art := e.artifactOf(task)
	path := filepath.Join(e.taskDir, "feedback-task-"+task.ID+".md")
	body := art.reworkBody(feedback)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return "", "", fmt.Errorf("write feedback task file: %w", err)
	}
	// The PR kickoff spells `git push -u origin <branch>`, not a bare `git push`:
	// task branches are created --no-track (so a bare push can never retarget the
	// base branch), which leaves an agent that skipped the implementer kickoff's
	// -u with no upstream at all. The branch kickoff does not push.
	return path, art.reworkKickoff(path), nil
}

// readRubric reads a decision rubric, resolving a relative path against the
// config dir (so a workflow ships its prompts/ alongside its yaml).
func (e *Engine) readRubric(rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("decision has no rubric")
	}
	p := rel
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.configDir, rel)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("read rubric %s: %w", p, err)
	}
	return string(b), nil
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
