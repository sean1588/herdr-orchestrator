package engine

import (
	"context"
	"fmt"

	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

// delivery is how work is handed from the implementer to the rest of the
// pipeline. It is chosen once, where an engine binds its workflow, from
// policies.stop_after. Call sites do not branch on the policy.
type delivery interface {
	// kickoff is the default implementer line. A role's own kickoff wins over it.
	kickoff(taskFile, branch, base string) string
	// delivered is what a github_pr gate asks. Passing records nothing on its
	// own except what today's PR lookup records (the PR number).
	delivered(ctx context.Context, task *store.Task) (bool, error)
}

// bindDelivery selects the handover for e.wf. New and cloneWithWorkflow are
// the only callers.
func (e *Engine) bindDelivery() {
	if e.wf != nil && e.wf.Policies.WithholdsPR() {
		e.delivery = branchDelivery{e}
		return
	}
	e.delivery = prDelivery{e}
}

// prDelivery is today's handover: push, open a pull request, and let the
// github_pr gate find it.
type prDelivery struct{ e *Engine }

func (d prDelivery) kickoff(taskFile, branch, base string) string {
	return fmt.Sprintf(
		"Read the task in %s and implement it on this branch (%s). Then commit, run 'git push -u origin %s', and open a PR with 'gh pr create --fill --base %s'. Stop when the PR is open.",
		taskFile, branch, branch, base)
}

func (d prDelivery) delivered(ctx context.Context, task *store.Task) (bool, error) {
	pr, err := d.e.gh.FindPR(ctx, d.e.repoDir, task.Branch)
	if err != nil {
		return false, err
	}
	if pr == nil {
		return false, nil
	}
	n := pr.Number
	task.PRNumber = &n
	d.e.log.Info("gate pass: PR detected", "task", task.ID, "pr", n)
	return true, nil
}

// branchDelivery hands over the local branch. stop_after: branch withholds
// the pull request, so a commit on the branch is the artifact.
type branchDelivery struct{ e *Engine }

func (d branchDelivery) kickoff(taskFile, branch, _ string) string {
	return fmt.Sprintf(
		"Read the task in %s and implement it on this branch (%s). Commit your work to this branch. Do not push it and do not open a pull request. Stop when everything is committed.",
		taskFile, branch)
}

func (d branchDelivery) delivered(ctx context.Context, task *store.Task) (bool, error) {
	if d.e.git == nil {
		return false, fmt.Errorf("local git is not configured")
	}
	n, err := d.e.git.CommitsAhead(ctx, d.e.repoDir, d.e.base, task.Branch)
	if err != nil {
		return false, err
	}
	if n < 1 {
		return false, nil
	}
	d.e.log.Info("gate answered from the branch because stop_after: branch withholds the PR",
		"task", task.ID, "branch", task.Branch, "ahead", n)
	return true, nil
}

// artifact is what was handed over for one task: a pull request when one is
// recorded, otherwise the local branch. artifactOf is the only place that asks.
type artifact interface {
	// head is the commit gates compare. status is the PR snapshot already read
	// for this evaluation, or nil when the caller has not read one.
	head(ctx context.Context, status *github.PRStatus) (string, error)
	reviewPointer() string
	reviewKickoff(path string, verdicts []string, verdictFile string) string
	reworkBody(feedback string) string
	reworkKickoff(path string) string
}

func (e *Engine) artifactOf(task *store.Task) artifact {
	if task.PRNumber != nil {
		return prArtifact{e: e, task: task}
	}
	return branchArtifact{e: e, task: task}
}

func verdictInstruction(verdicts []string, verdictFile string) string {
	return fmt.Sprintf(
		"When done, write your verdict as JSON {\"verdict\": one of %v, \"feedback\": \"...\"} to %s. Stop when the verdict file is written.",
		verdicts, verdictFile)
}

type prArtifact struct {
	e    *Engine
	task *store.Task
}

func (a prArtifact) head(ctx context.Context, status *github.PRStatus) (string, error) {
	if status == nil {
		s, err := a.e.gh.PRStatus(ctx, a.e.repoDir, *a.task.PRNumber)
		if err != nil {
			return "", err
		}
		status = s
	}
	return status.HeadSHA, nil
}

func (a prArtifact) reviewPointer() string {
	n := prNum(a.task)
	return fmt.Sprintf("## PR under review\n\nPR #%d on branch %s. Read the changes with `gh pr diff %d`.",
		n, a.task.Branch, n)
}

func (a prArtifact) reviewKickoff(path string, verdicts []string, verdictFile string) string {
	return fmt.Sprintf("Review PR #%d (branch %s) following the rubric in %s. %s",
		prNum(a.task), a.task.Branch, path, verdictInstruction(verdicts, verdictFile))
}

func (a prArtifact) reworkBody(feedback string) string {
	return fmt.Sprintf("# Address review feedback\n\nThe reviewer requested changes on PR #%d (branch %s):\n\n%s\n",
		prNum(a.task), a.task.Branch, feedback)
}

func (a prArtifact) reworkKickoff(path string) string {
	return fmt.Sprintf(
		"Address the review feedback in %s on branch %s, then commit and run 'git push -u origin %s' so PR #%d updates. Stop when pushed.",
		path, a.task.Branch, a.task.Branch, prNum(a.task))
}

type branchArtifact struct {
	e    *Engine
	task *store.Task
}

func (a branchArtifact) head(ctx context.Context, _ *github.PRStatus) (string, error) {
	if a.e.git == nil {
		return "", fmt.Errorf("local git is not configured")
	}
	return a.e.git.BranchHead(ctx, a.e.repoDir, a.task.Branch)
}

func (a branchArtifact) reviewPointer() string {
	base := a.e.base
	return fmt.Sprintf("## Change under review\n\nThere is no pull request. The work is the commits on %s that are not on origin/%s. Read it with `git diff origin/%s...HEAD` and `git log origin/%s..HEAD`. Use those wherever the rubric says `gh pr view`, `gh pr diff` or `gh pr checks`. There are no CI results, so build and run the tests yourself.",
		a.task.Branch, base, base, base)
}

func (a branchArtifact) reviewKickoff(path string, verdicts []string, verdictFile string) string {
	return fmt.Sprintf("Review the work on branch %s following the rubric in %s. %s",
		a.task.Branch, path, verdictInstruction(verdicts, verdictFile))
}

func (a branchArtifact) reworkBody(feedback string) string {
	return fmt.Sprintf("# Address review feedback\n\nThe reviewer requested changes on branch %s:\n\n%s\n",
		a.task.Branch, feedback)
}

func (a branchArtifact) reworkKickoff(path string) string {
	return fmt.Sprintf(
		"Address the review feedback in %s on branch %s, then commit. Do not push and do not open a pull request. Stop when everything is committed.",
		path, a.task.Branch)
}
