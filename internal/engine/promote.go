package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// Promote performs the step a branch-halted task is waiting on: push its
// branch, open the pull request, and drive. The task is driven against the
// snapshot it started under, so a task that halted at stop_after: branch still
// halts before the merge once its gates pass.
//
// A task halted before the merge, a task that is not waiting, and an unknown
// key each return an error before any git or GitHub call. A push or create
// failure returns the error and leaves the task halted, so a later Promote
// can finish the step.
func (e *Engine) Promote(ctx context.Context, key string) (string, error) {
	task, err := e.store.GetTask(ctx, TaskID(key))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("unknown task %s", key)
		}
		return "", fmt.Errorf("load task %s: %w", key, err)
	}
	eng, err := e.engineForTask(task)
	if err != nil {
		return "", err
	}
	return eng.promote(ctx, task)
}

func (e *Engine) promote(ctx context.Context, task *store.Task) (string, error) {
	if err := promoteRefusal(task, e.withheld(task)); err != nil {
		return "", err
	}
	pr, err := e.pullRequestForPromote(ctx, task)
	if err != nil {
		return "", err
	}
	n := pr.Number
	task.PRNumber = &n
	if err := e.store.AppendAudit(ctx, store.AuditEntry{
		TaskID: task.ID, FromState: task.CurrentState, ToState: task.CurrentState,
		Trigger: "operator.promote", Result: "pr_opened",
	}); err != nil {
		task.PRNumber = nil
		return "", fmt.Errorf("audit promote: %w", err)
	}
	if err := e.store.UpdateTask(ctx, task); err != nil {
		return "", fmt.Errorf("persist promote: %w", err)
	}
	e.log.Info("promoted task", "task", task.ID, "pr", n, "branch", task.Branch)
	return e.drive(ctx, task)
}

// promoteRefusal is the error Promote returns when the task is not waiting on
// a pull request. nil means it is, and the push may proceed.
func promoteRefusal(task *store.Task, withheld string) error {
	switch withheld {
	case "open_pr":
		return nil
	case "merge":
		return fmt.Errorf("task %s is halted before the merge; merge PR #%d yourself", task.Key, prNum(task))
	default:
		return fmt.Errorf("task %s is not waiting on a withheld step (state %s)", task.Key, task.CurrentState)
	}
}

// pullRequestForPromote returns the open PR for the task's branch. An existing
// PR is reused, so a retry after a partial failure does not open a second one.
func (e *Engine) pullRequestForPromote(ctx context.Context, task *store.Task) (*github.PR, error) {
	pr, err := e.gh.FindPR(ctx, e.repoDir, task.Branch)
	if err != nil {
		return nil, fmt.Errorf("find PR for %s: %w", task.Branch, err)
	}
	if pr != nil {
		return pr, nil
	}
	if e.git == nil {
		return nil, fmt.Errorf("push %s: local git is not configured", task.Branch)
	}
	if err := e.git.Push(ctx, e.repoDir, task.Branch); err != nil {
		return nil, fmt.Errorf("push %s: %w", task.Branch, err)
	}
	pr, err = e.gh.CreatePR(ctx, e.repoDir, task.Branch, e.base)
	if err != nil {
		return nil, fmt.Errorf("create PR for %s: %w", task.Branch, err)
	}
	if pr == nil {
		return nil, fmt.Errorf("create PR for %s: no pull request found", task.Branch)
	}
	return pr, nil
}
