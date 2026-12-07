// Package git reads branch state from a local checkout. The engine uses it
// when policies.stop_after is branch, so the task branch is the artifact
// instead of a GitHub pull request.
package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/sean1588/herdr-orchestrator/internal/proc"
)

// Local reads branch state from the repo checkout and publishes a branch when
// an operator promotes a halted task. Implementations must honor ctx cancellation.
type Local interface {
	// BranchHead returns the commit refs/heads/<branch> points at, or "" when
	// that branch does not exist.
	BranchHead(ctx context.Context, repoDir, branch string) (string, error)
	// CommitsAhead returns how many commits on branch are not in origin/<base>.
	// It is 0 when the branch does not exist.
	CommitsAhead(ctx context.Context, repoDir, base, branch string) (int, error)
	// Push runs `git push -u origin <branch>` in repoDir.
	Push(ctx context.Context, repoDir, branch string) error
}

// New returns a Local that shells out to git through r.
func New(r proc.Runner) Local { return localGit{run: r} }

type localGit struct{ run proc.Runner }

func (g localGit) BranchHead(ctx context.Context, repoDir, branch string) (string, error) {
	ref := "refs/heads/" + branch
	out, err := g.run.Run(ctx, repoDir, "git", "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		if missingRevision(err) {
			return "", nil
		}
		return "", fmt.Errorf("rev-parse %s: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (g localGit) CommitsAhead(ctx context.Context, repoDir, base, branch string) (int, error) {
	head, err := g.BranchHead(ctx, repoDir, branch)
	if err != nil {
		return 0, err
	}
	if head == "" {
		return 0, nil
	}
	rev := "origin/" + base + "..refs/heads/" + branch
	out, err := g.run.Run(ctx, repoDir, "git", "rev-list", "--count", rev)
	if err != nil {
		return 0, fmt.Errorf("rev-list %s: %w", rev, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("rev-list %s: %w", rev, err)
	}
	return n, nil
}

func (g localGit) Push(ctx context.Context, repoDir, branch string) error {
	if _, err := g.run.Run(ctx, repoDir, "git", "push", "-u", "origin", branch); err != nil {
		return fmt.Errorf("git push -u origin %s: %w", branch, err)
	}
	return nil
}

// missingRevision reports whether git rejected the ref because it does not
// exist. rev-parse --verify --quiet exits 1 for that and 128 for a real
// failure (not a repository, unreadable git dir).
func missingRevision(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}
