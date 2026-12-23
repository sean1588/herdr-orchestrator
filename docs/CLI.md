# CLI reference

Reference moved out of the README; the short version is in [`README.md`](../README.md).

## Install

`/start` does this for you. By hand, download the latest release binary for
macOS or Linux (amd64 or arm64) into a directory on your `PATH`:

```sh
VERSION=$(gh release view -R sean1588/herdr-orchestrator --json tagName --jq .tagName)
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
mkdir -p ~/.local/bin
curl -fsSL "https://github.com/sean1588/herdr-orchestrator/releases/download/${VERSION}/orchestratord_${VERSION}_${OS}_${ARCH}.tar.gz" \
  | tar -xz -C ~/.local/bin orchestratord
orchestratord version
```

The binaries are unsigned; a tarball fetched in a browser needs
`xattr -d com.apple.quarantine ~/.local/bin/orchestratord` on macOS. Each release
carries a `checksums.txt`. Or, with Go 1.26+:
`go install github.com/sean1588/herdr-orchestrator/cmd/orchestratord@latest`
(`orchestratord version` then prints `dev`; only release binaries carry a tag).

## Build, test

Requires Go 1.26+. The binary is pure Go (no cgo) — a single static binary.

```sh
go build ./...     # compile everything
go test ./...      # run the test suite
go vet ./...
gofmt -l .

# build the CLI into a runnable binary
go build -o orchestratord ./cmd/orchestratord
```

The commands below assume `./orchestratord` is on your `PATH`; otherwise run them
through the toolchain, e.g. `go run ./cmd/orchestratord validate <config>`.

Releases are cut by pushing a tag; [`release.yml`](../.github/workflows/release.yml)
builds the four binaries, stamps them with the tag, and publishes the release:

```sh
git tag vX.Y.Z && git push origin vX.Y.Z
```


## Usage

Scaffold a working config for your repo — writes `pipeline.yaml` + `prompts/`
from the shipped default (readable copy in [`examples/`](../examples/)):

```sh
orchestratord init --repo <owner>/<name> [--label agent-ready] [--dir .]
```

Validate a workflow config (JSON Schema + the safety invariants) — no external
dependencies, safe to run anywhere:

```sh
orchestratord validate examples/default-pipeline.yaml
```

Render the resolved state graph and the invariants for a config, without running
anything:

```sh
orchestratord plan examples/default-pipeline.yaml
```

Preflight the whole environment — herdr, the agent CLI, `gh`, the checkout, the
store — and get a fix for anything that is not ready:

```sh
orchestratord doctor --config pipeline.yaml --repo /path/to/checkout
```

`doctor` exits non-zero on any failure, so it composes:
`orchestratord doctor --config c.yaml --repo r && orchestratord daemon ...`.
Its last check launches the agent in a scratch herdr workspace and proves a
kickoff is actually accepted for each distinct `roles.*.launch` line; `--quick`
skips it. That check is the reason the command exists — kickoff delivery has
broken twice from underneath this project, and both times the failure was
discovered by tasks escalating with no work done.
The daemon runs the cheap subset at startup and refuses to start on a failure
(`--skip-preflight` overrides); it never launches an agent to do so.

### Prerequisites for `run` / `recover`

`run` and `recover` drive a real agent and touch GitHub, so they need:

- **herdr running**, and the process able to reach it: `herdr status` succeeds.
  Running from inside a herdr pane is the simplest way; elsewhere, point
  `HERDR_SOCKET_PATH` at the server socket.
- **`gh` authenticated** for the target repo — verify with `gh auth status`.
  (Confirm it from inside a herdr pane too; PR creation fails silently otherwise.)
- A **local checkout** of the repo the agent will work in, passed as `--repo`
  (absolute path). The engine creates per-task worktrees inside it, under
  `.orchestrator/worktrees` (kept out of `git status` via `.git/info/exclude`).
- The agent CLI named in the workflow's `roles.*.launch` on `PATH` (default
  `claude`). Agents run **non-root** with no `--dangerously-skip-permissions`; on
  a first run the agent TUI may prompt to trust the folder — run `claude` once in
  the checkout and accept, and that trust covers every worktree inside it.
- An issue to work — in the repo your config's `sources` block names (set by
  `init --repo`). `run` drives the `--issue` number you pass directly; the
  `daemon` instead polls the source `select:` label (`agent-ready`).

Drive one issue through the pipeline. `stop_after` is how far it goes:
`branch` halts in `approved` before a pull request, `pr` (the shipped default)
halts at `merging` before the merge, and `merge` reaches `merged`. `dry_run`
is the deprecated alias (`true` is `pr`, `false` is `merge`).

```sh
orchestratord run \
  --config pipeline.yaml \
  --repo /abs/path/to/checkout \
  --base main \
  --issue 123 \
  --db ./orchestrator.db          # optional; defaults to ./orchestrator.db
```

`run` takes an issue number, so it drives GitHub-issue tasks only. A
local-backlog task is driven by the `daemon`.

Exit code is `0` when the task reaches `merged` or halts at `merging`
(`stop_after: pr` withheld the merge), non-zero otherwise (e.g. `escalated`,
or the `approved` halt at `stop_after: branch`).
Task state and a per-transition audit log persist in the `--db` SQLite file. Three
more optional flags are accepted: `--worktrees-dir` (parent dir for the per-task
git worktrees; defaults to `<repo>/.orchestrator/worktrees`), `--task-dir` (where task
context files are written; defaults to the system temp dir), and `--command-timeout`
(default `2m`; per-call budget for every `git`/`gh`/`herdr` subprocess; raise it on
a very large repo, `0` disables). `recover`, `daemon`, and `doctor` accept
`--command-timeout` too.

Reconcile and resume in-flight tasks after a restart (crash recovery) — keys on
the deterministic `agent/issue-<key>` branch and the durable task id, never the
volatile herdr pane id:

```sh
orchestratord recover --config <c> --repo /abs/path/to/checkout
```

`orchestratord version` prints the release tag, or `dev` for a binary built from
source.


## MCP control surface

The `daemon` can expose an optional **MCP server** so an operator or a
supervising agent can observe its tasks and intervene per-task. It is
**off by default**; enable it with `--mcp-listen`:

```sh
orchestratord daemon --config <c> --repo /abs/path/to/checkout \
  --mcp-listen 127.0.0.1:7777
```

The server runs in-process (sharing the daemon's single store handle and its
scheduler), speaks hand-rolled **JSON-RPC 2.0 over HTTP** (the request/response
subset of MCP's Streamable HTTP transport) on a single `/mcp` endpoint, and adds
**zero dependencies**.

**Posture:** bind **loopback only**. There is **no auth** — the bind address is
the trust boundary, so any local process can drive it (including the control
tools). Run it only where you trust every local process; do not bind a
non-loopback address.

**Tools:**

| Tool | Args | Does |
| --- | --- | --- |
| `list_tasks` | — | list every task with its state, branch, PR, retries, and liveness |
| `get_task` | `key` | one task's current view |
| `get_audit` | `key` | a task's state-transition history; decision rows carry the agent's feedback as `note` |
| `cancel_task` | `key` | cancel the running drive; it settles to `cancelled` |
| `enqueue_task` | `key` | (re-)drive a task by its source key: a cancelled or escalated task starts over; idempotent if running; refused if merged or closed |
| `message_task` | `key`, `text` | submit one line at a running agent's idle prompt (verified like the kickoff; never into a dialog) |
| `promote_task` | `key` | push the branch and open the pull request for a task whose `awaiting` is `open_pr`, then run its merge gates and halt before the merge. Refuses a task that is not waiting on that step |

`key` is the opaque source key (`"42"` for GitHub issue 42). The integer argument `issue` is still accepted when `key` is absent, and task views and webhook payloads still emit `issue` for numeric keys. Both are deprecated.

**Liveness.** State says *where* a task is; it cannot say whether it is *moving* —
blocking doesn't change state, so an agent parked on a permission prompt looks
exactly like one working. Task views therefore carry `agent_status`
(`working`/`idle`/`blocked`/`done`), `agent_status_for_seconds`,
`state_for_seconds`, and the `state_timeout` / `blocked_timeout` the task is
racing. Elapsed-vs-bound is the "is anything wedged" question, answerable without
holding the config in your head. Unknown ages are omitted, never reported as `0`.

**Escalations explain themselves.** An escalation delivered via
`--notify-webhook` carries the diagnosis the daemon already had when it
escalated: the `Cause` (`timeout`, `blocked_timeout`, `retry_exhausted`,
`no_progress`, `blocked_on_prompt`, `agent_crashed`, `drive_deadline`, or a
gate/decision result), the last few transitions, the tail of the agent's pane,
and a concrete recommended action.
An escalated task is stopped, not finished, so the recommendation is always "fix
the cause, then re-drive it with `enqueue_task`", never "retry it" unchanged. A
re-drive keeps the workflow snapshot the task started under, so a cause fixed in
the workflow itself (a longer timeout, `stop_after`, the graph) needs a new issue.

**Event log.** `--event-log <path>` appends every event as JSON Lines —
transitions, spawns, gate evaluations, decisions, agent status changes,
escalations — so a supervisor can `tail -f | jq` instead of scraping the daemon's
terminal pane. It appends across restarts.

**Control semantics.** `cancel_task`, `enqueue_task`, and `promote_task` are
**dispatch-acknowledged, not completion-acknowledged**: the tool confirms the
command reached the scheduler and was actionable, then returns. Observe the
result — a `cancelled` state, a new PR — via `get_task` / `get_audit`. A
cancelled task **settles to the reserved `cancelled` terminal** (its worktree is
left in place for inspection, not torn down) and is neither re-driven nor
re-listed by the poller. `cancel_task` on an issue with no active drive is a tool
error. An explicit `enqueue_task` on a **cancelled or escalated** task starts it
over from the entry state (audited as `operator.redrive`): pane, PR number, and
retry counts are cleared and the branch is recreated from base. If the branch
still exists on the remote — an open PR, a closed PR's leftover head, or a push
with no PR — the re-drive is refused and the task is left as it was: the daemon
logs `run task failed` naming the branch (and the PR, if one is open). Close any
PR and delete the remote branch, then enqueue again. The workflow snapshot is
kept, entry state included, so a workflow edit since the task started does not
apply. A merged or
closed task is refused ("already settled; not re-driven").

Smoke-test the endpoint with `curl`:

```sh
curl -s 127.0.0.1:7777/mcp -d \
  '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_tasks","arguments":{}}}'

curl -s 127.0.0.1:7777/mcp -d \
  '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_task","arguments":{"key":"42"}}}'
```

Whenever `--mcp-listen` is set, the same listener serves a read-only task dashboard at `http://<mcp-listen>/ui/`. The page polls `list_tasks` and opens a row into that task's `get_audit` history. It does not cancel, enqueue, message, or promote.
