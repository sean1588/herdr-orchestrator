# Herdr Orchestrator

[![CI](https://github.com/sean1588/herdr-orchestrator/actions/workflows/ci.yml/badge.svg)](https://github.com/sean1588/herdr-orchestrator/actions/workflows/ci.yml)

Turns tasks into reviewed code, unattended. You choose where it stops: a
reviewed branch, an open PR, or a merged one.

Queue a task (from a GitHub issue or a local backlog), and a daemon spawns a
coding agent in its own git worktree, then a second agent to review the work
against a rubric, and sends it back with the findings until it passes. By
default it stops at an open pull request. If you opt in, it squash-merges once
CI is green and the branch is mergeable. Every state, gate, and timeout is in one
YAML file. Every merge is decided by GitHub's own signals, never by an agent's
say-so.

Agents run in [herdr](https://herdr.dev) panes, so you can watch any of them
work, and the daemon exposes a small control surface you can drive from Claude
Code or `curl`.

<a href="docs/architecture-light.svg?raw=true">
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/architecture-dark.svg">
  <img alt="Architecture: tasks from GitHub issues or a local backlog reach the orchestratord daemon (scheduler, engine, task store, MCP control server). The engine spawns agents in herdr panes, which push a branch and open a pull request on GitHub. The engine reads PR status and CI back, and merges only when you opt in and the gate passes. A supervising agent watches and steers tasks through the MCP control server." src="docs/architecture-light.svg">
</picture>
</a>

## Get started

You need:

- [herdr](https://herdr.dev), tested on 0.8.2–0.9.3:
  `curl -fsSL https://herdr.dev/install.sh | sh`
- the [GitHub CLI](https://cli.github.com), logged in
- [Claude Code](https://claude.com/claude-code), which runs `/start`

Open herdr, and from a pane inside it:

```sh
git clone https://github.com/sean1588/herdr-orchestrator
cd herdr-orchestrator
claude
```

Then:

```
/start owner/repo
```

`/start` installs the daemon, points it at your repo, and asks three questions:

1. **Which agent writes the code, and which reviews it?** Claude Code, Codex
   CLI, or Grok CLI, with a model and effort for each.
2. **Where do tasks come from?** GitHub issues, or files in a
   [local backlog](RUNBOOK.md#local-backlog).
3. **Where does each task stop?** A reviewed branch, an open PR, or a merge.

It checks the environment, starts the daemon, and asks what to work on: plan
something new with you, or run tasks you already have. Then it supervises until
the queue is empty and speaks up only when something needs you.

To do each step by hand, follow [TUTORIAL.md](TUTORIAL.md). To install only the
binary, see [docs/CLI.md](docs/CLI.md#install).

## What happens to a task

```
intake ──triage──▶ queued ──▶ implementing ──PR opened──▶ pr_open ──review──▶ approved
                                    ▲                                    │
                                    └──── changes_requested ◀── request_changes
approved ──CI green + mergeable──▶ merging ──▶ merged
anything that stalls, exhausts its retries, or needs a human ──▶ escalated
```

Triage and review are agent decisions against rubrics you can edit. The step
into `merging` is a gate on GitHub's checks and mergeability, and the config
validator refuses any workflow where a merge could be reached another way.
Where a task stops is `stop_after` in the config: `branch`, `pr` (the default),
or `merge`.

## Documentation

| | |
|---|---|
| [TUTORIAL.md](TUTORIAL.md) | Human-paced walkthrough: build, validate, drive one issue, go live |
| [RUNBOOK.md](RUNBOOK.md) | The agent's operating reference: bring-up, the launch line for each agent, supervision, escalations, teardown. Written for the agent, readable by a human |
| [docs/WORKFLOW.md](docs/WORKFLOW.md) | The YAML config: states, gates, decisions, `stop_after`, liveness bounds, the seven safety invariants |
| [docs/CLI.md](docs/CLI.md) | Installing the binary, every `orchestratord` command, and the MCP control surface |
| [docs/DESIGN.md](docs/DESIGN.md) | Architecture and the review → merge loop in detail |
| [ROADMAP.md](ROADMAP.md) | What is deferred and why |
| [`.claude/`](.claude/) | The `/start` command and the three skills it runs: `setup-orchestrator`, `plan-issues`, `operate-orchestrator` |

## Contributing

```sh
go build ./... && go test ./... && go vet ./... && gofmt -l .
```

Pure Go, no cgo, three dependencies. [CLAUDE.md](CLAUDE.md) has the
conventions. This repo runs its own issues through the orchestrator; most
recent PRs were written, reviewed, and merged by it.

## License

[Apache 2.0](LICENSE).
