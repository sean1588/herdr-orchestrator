# Herdr Orchestrator

[![CI](https://github.com/sean1588/herdr-orchestrator/actions/workflows/ci.yml/badge.svg)](https://github.com/sean1588/herdr-orchestrator/actions/workflows/ci.yml)

Turns tasks into reviewed code, unattended. You choose where it stops: a
reviewed branch, an open PR, or a merged one.

Queue a task, either a GitHub issue or a file in a local backlog. A daemon
spawns a coding agent in its own git worktree, then a second agent to review the
work against a rubric, and sends it back with the findings until it passes. By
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

You need three things installed: [herdr](https://herdr.dev)
(`curl -fsSL https://herdr.dev/install.sh | sh`; herdr 0.8.2–0.9.3 tested, and
`doctor` warns on a newer one), the [GitHub CLI](https://cli.github.com)
logged in, and a coding agent CLI herdr can drive: Claude Code, Codex CLI, or
Grok CLI ([Which agent](#which-agent)). Everything else is set up for you.
`/start` itself runs in [Claude Code](https://claude.com/claude-code).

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

`/start` installs the daemon, points it at your repo (creating the repo if you
don't have one), and asks which agent writes the code and which reviews it,
where tasks come from, and how far it should go on its own — a reviewed local
branch, a PR that stops before the merge, or the merge itself. It checks the
whole environment with `orchestratord doctor`, and starts. It then asks what to
work on. That question covers tasks in files as well as issues: **plan
something new**, and it works them out with you, records which depend on which,
and feeds them in; or **run work you already have**, and it queues the ones
you name. After that it supervises until the queue drains and only speaks up
when something needs you.

Prefer to drive it yourself? Every step is plain
markdown and plain commands: [TUTORIAL.md](TUTORIAL.md) walks through it by
hand, and [RUNBOOK.md](RUNBOOK.md) is the reference the agent operates from
(written for it, readable by you).

### Which agent

Each role runs its `roles.*.launch` argv verbatim. For unattended runs:

| Agent | `launch` | Trusts the repo via |
|---|---|---|
| Claude Code | `["claude"]` (permissions come from the allow-list the setup skill writes to `~/.claude/settings.json`) | its folder-trust prompt, once per repo; `~/.claude.json` |
| Codex CLI | `["codex", "-a", "never", "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.network_access=true"]` (network on so `git push` and `gh` work inside the sandbox) | its folder-trust prompt, once per repo; `[projects."<repo>"] trust_level = "trusted"` in `~/.codex/config.toml` |
| Grok CLI | `["grok", "--always-approve"]` | `~/.grok/trusted_folders.toml`; no prompt was observed |

End-to-end runs, issue to merged PR, have been dogfooded with Claude Code only.
Codex and Grok were verified on herdr 0.9.3 through launch, detection, and
prompt acceptance. Claude Code is the default for every role; setup asks which
agent writes the code and which reviews it, so the two can differ, and takes a
model and effort for each.

## Install

`/start` does this for you. By hand: download a prebuilt binary for macOS or
Linux (amd64 / arm64) from the
[releases page](https://github.com/sean1588/herdr-orchestrator/releases) into
any directory on your `PATH`, for example:

```sh
VERSION=v0.3.0   # pick the latest from the releases page
mkdir -p ~/.local/bin
curl -fsSL "https://github.com/sean1588/herdr-orchestrator/releases/download/${VERSION}/orchestratord_${VERSION}_darwin_arm64.tar.gz" \
  | tar -xz -C ~/.local/bin orchestratord
orchestratord version
```

The binaries are unsigned; a tarball fetched in a browser needs
`xattr -d com.apple.quarantine ~/.local/bin/orchestratord` on macOS. Each release
carries a `checksums.txt`. Or, with Go 1.26+:
`go install github.com/sean1588/herdr-orchestrator/cmd/orchestratord@latest`
(`orchestratord version` then prints `dev`; only release binaries carry a tag).

## What it does with an issue

```
intake ──triage──▶ queued ──▶ implementing ──PR opened──▶ pr_open ──review──▶ approved
                                    ▲                                    │
                                    └──── changes_requested ◀── request_changes
approved ──CI green + mergeable──▶ merging ──▶ merged
anything that stalls, exhausts its retries, or needs a human ──▶ escalated
```

Triage and review are agent decisions against rubrics you can edit. The step
into `merging` is a gate on GitHub's checks and mergeability, and the config
validator refuses any workflow where a merge could be reached another way. By
default the pipeline opens a PR and stops before the merge (`stop_after: pr`).
`stop_after: branch` stops at a reviewed local branch, with nothing pushed and
no PR opened; `stop_after: merge` merges. `dry_run` is the deprecated alias of
`stop_after`.

Tasks can also come from files in the run directory (`local_backlog`). See
[Local backlog](RUNBOOK.md#local-backlog).

## Documentation

| | |
|---|---|
| [TUTORIAL.md](TUTORIAL.md) | Human-paced walkthrough: build, validate, drive one issue, go live |
| [RUNBOOK.md](RUNBOOK.md) | The agent's operating reference: bring-up, supervision, escalations, teardown. Written for the agent, readable by a human |
| [docs/WORKFLOW.md](docs/WORKFLOW.md) | The YAML config: states, gates, decisions, liveness bounds, the seven safety invariants |
| [docs/CLI.md](docs/CLI.md) | Every `orchestratord` command and the MCP control surface |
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
