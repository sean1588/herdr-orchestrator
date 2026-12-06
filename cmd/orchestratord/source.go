package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/sean1588/herdr-orchestrator/internal/backlog"
	"github.com/sean1588/herdr-orchestrator/internal/config"
	"github.com/sean1588/herdr-orchestrator/internal/github"
	"github.com/sean1588/herdr-orchestrator/internal/source"
)

// sourceKind is one pipeline.yaml source type. The daemon uses the workflow's
// first source. A type the schema does not list never reaches this table.
type sourceKind struct {
	// build binds the source. It does not check that the backing collection exists.
	build func(b sourceBuild) source.Source
	// discoverable is the daemon's startup precheck.
	discoverable func(b sourceBuild) error
	// itemURL is where a task's key links. Empty means the dashboard shows the key as text.
	itemURL func(repo, key string) string
}

// sourceBuild is what a kind needs besides the source entry on the workflow.
type sourceBuild struct {
	wf        *config.Workflow
	configDir string
	repoDir   string
	gh        github.Client
	log       *slog.Logger
}

func (b sourceBuild) first() config.Source {
	return b.wf.Sources[0]
}

// sourceKinds is the only place a source type is constructed, prechecked, or linked.
var sourceKinds = map[string]sourceKind{
	"github_issues": {
		build: func(b sourceBuild) source.Source {
			return github.IssueSource{Client: b.gh, RepoDir: b.repoDir, Log: b.log}
		},
		discoverable: func(b sourceBuild) error {
			_, err := sourceLabel(b.wf)
			return err
		},
		itemURL: func(repo, key string) string {
			return "https://github.com/" + repo + "/issues/" + key
		},
	},
	"local_backlog": {
		build: func(b sourceBuild) source.Source {
			return backlog.New(b.first().ResolvedPath(b.configDir), b.log)
		},
		discoverable: func(b sourceBuild) error {
			dir := b.first().ResolvedPath(b.configDir)
			info, err := os.Stat(dir)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("local backlog directory %s does not exist", dir)
			}
			return nil
		},
		itemURL: func(string, string) string { return "" },
	},
}

// kindOf returns the table entry for the workflow's first source.
func kindOf(wf *config.Workflow) (sourceKind, error) {
	if wf == nil || len(wf.Sources) == 0 {
		return sourceKind{}, fmt.Errorf("workflow has no source")
	}
	kind, ok := sourceKinds[wf.Sources[0].Type]
	if !ok {
		return sourceKind{}, fmt.Errorf("unknown source type %q", wf.Sources[0].Type)
	}
	return kind, nil
}
