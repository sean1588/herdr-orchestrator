# Operator Runbook

You are operating **Herdr Orchestrator**: a daemon that turns labeled GitHub
issues into merged pull requests, unattended. This runbook is your end-to-end
map — bring the system up from cold, keep it flowing, recover it, and tear it
down. It is written for an autonomous agent operator, but reads fine for a human.
Starting from nothing but a fresh clone and a target repo? §3.0 is your path.

Your moment-to-moment job — what to check each pass and how to react — lives in
the **`operate-orchestrator` skill** (`.claude/skills/operate-orchestrator/SKILL.md`).
This runbook is the whole lifecycle *around* that loop; the skill is the loop.
Deeper design is in [docs/DESIGN.md](docs/DESIGN.md) and the full config contract in [docs/WORKFLOW.md](docs/WORKFLOW.md); a
human-paced walkthrough is in [TUTORIAL.md](TUTORIAL.md).

---

## 1. What the orchestrator is

A fixed **state-graph engine** (the mechanism) interprets a declarative YAML
**workflow** (the policy). A *task* is one GitHub issue moving as a token through
a directed graph of states; the **engine — never a model — owns every
transition**. Judgment enters only at constrained `decision` points (an LLM
returns one of a closed set of verdicts), and irreversible side effects (the
merge) are reachable only through `gate` evaluations over **authoritative**
sources. **GitHub is the source of truth for artifacts** — an agent reporting
"done" is only a trigger to go *check* GitHub for the real PR/CI/review state.
The engine is the **single writer** of durable task state (SQLite), so
concurrent drives never race.

The pieces you operate:

- **The daemon** (`orchestratord daemon`) — polls a label, and drives up to
  `max_concurrent_tasks` issues concurrently (one poller, N workers, one store).
- **herdr** — the execution substrate. The daemon shells out to it to create an
  isolated git worktree + pane per task and launch the coding agent there.
- **The MCP control surface** — an optional loopback server the daemon exposes so
  you can observe and steer tasks without killing the daemon.
- **The `operate-orchestrator` skill** — you, on a `/loop`, supervising all of
  the above.

### The pipeline at a glance

The shipped `default-pipeline.yaml` drives this graph (states are config, not
code — read the actual config for the workflow you run):

| State | What it means | Leaves via |
| --- | --- | --- |
| `intake` | triager agent triages the issue | `triage` decision → `queued` / `closed` / `escalated`; 15m timeout |
| `queued` | accepted, awaiting a worker | auto `scheduled` → `implementing` |
| `implementing` | implementer agent writing code in a worktree | `agent.done` + `pr_exists` gate → `pr_open` / `escalated`; 45m timeout; `blocked_timeout` / `no_progress` → `escalated` |
| `pr_open` | reviewer agent reviewing the PR | `review` decision → `approved` / `changes_requested` / `escalated` |
| `changes_requested` | implementer resumes with review feedback | `agent.done` + `pr_exists` **and** `head_moved` gates → `pr_open` / `escalated`; `retry_exhausted` → `escalated` |
| `approved` | merge gate being evaluated. At `stop_after: branch` the drive halts here after the review approves (trigger `stop_after`, result `would_open_pr`): the worktree is removed and the branch stays in the checkout | gate pass → `merging`, fail → `blocked_on_gate`; at `branch`, halt in place |
| `blocked_on_gate` | merge gate not green; **suspended**, re-checked each poll | gate pass → `merging`; 30m timeout → `escalated` |
| `merging` | runs the `merge_pr` action. At `stop_after: pr` the merge is withheld and the task halts here; at `stop_after: merge` it merges, then closes the issue and deletes the remote branch | halt stays in `merging`; a real merge fires `pr.merged` → `merged` |
| `merged` | ✅ terminal (success) | — |
| `closed` | terminal (triage rejected) | — |
| `escalated` | 🚨 terminal — **needs a human** | — |
| `cancelled` | terminal — an operator cancelled the drive | — |

`merged` / `closed` / `escalated` / `cancelled` are **settled**: the daemon stops
re-driving them and removes the source label. A halt is settled too, and it is a
*success*, not a failure. At `stop_after: branch` the halt is the one in
`approved` above: after the review approves, trigger `stop_after`, result
`would_open_pr`, the worktree is removed, and the branch stays in the checkout.
At `stop_after: pr` (the shipped default) the real merge is withheld and the
task halts at `merging`. `dry_run` is the deprecated alias of `stop_after`
(`true` is `pr`, `false` is `merge`); setting both is an error.
`stop_after: merge` performs the merge.

**A confirmed merge also settles the issue.** The engine closes the source issue
and deletes the remote branch itself, because the default kickoff opens the PR
with `gh pr create --fill` — which writes no `Closes #N` trailer, so GitHub would
close nothing and every merged issue would need closing by hand. Both steps are
**best-effort**: the merge is irreversible by then, so a bookkeeping failure is a
log line (`close issue after merge failed` / `delete remote branch after merge
failed`), never something that re-drives `merging`. A halt before the merge does neither.

> **Team repos — add the `approvals` gate back.** The shipped default merge gate
> is `[ci_green, no_conflicts]`; the `approvals` gate (`min_approved: 1`) is
> defined in the config but referenced by no state, because GitHub forbids
> approving your own PR — on a single-account repo it could *never* clear, and
> every task would stall at `blocked_on_gate` and time out to `escalated`. On a
> repo with multiple accounts, add `approvals` to the `approved` /
> `blocked_on_gate` gate lists to require a human review before merge; solo, the
> reviewer `decision` already *is* the review. (The daemon scrubs
> `GITHUB_TOKEN` / `GH_TOKEN` before calling `gh`, so a PAT in the environment no
> longer 403s the `ci_green` checks read — you don't need to unset it at launch.)

---

## 2. How work flows in

Labeled GitHub issues are one way in. A directory of task files is the other:
[Local backlog](#local-backlog).

The daemon does not invent work — it **polls a labeled source**. Every poll it
lists the repo's open issues carrying the source label; each labeled issue with
no open blockers becomes a task and is driven from the workflow's `entry_state`
(triage first).

Both the repo and the label live in the config's **`sources`** block:

```yaml
sources:
  - id: gh_issues
    type: github_issues
    repo: your-github-user/your-repo # which repo's issues to poll
    select:
      label: agent-ready         # only issues with THIS label are picked up
    emits_to: intake
```

So, to know what a running daemon watches: **read its `--config`'s `sources`
block** (or ask the daemon — it logs `label=…` at startup). The daemon resolves
the label via the first `github_issues` source's `select.label`.

Operating implications:

- **To feed work:** apply the source label (`agent-ready`) to an issue in that
  repo. The next poll picks it up and runs it through triage → implement →
  review → merge-gate.
- **The label is auto-removed on settle**, and on a confirmed merge the issue is
  **closed** and its remote branch deleted (see §1). When a task reaches a settled
  state the daemon drains the label so the poller stops re-listing it. A settled
  issue is done from the daemon's point of view.
- **Blocked issues wait.** Only the *frontier* of the labeled set is picked up:
  a labeled issue whose GitHub "Blocked by" list (`gh issue edit N
  --add-blocked-by M`) still has an open issue is skipped until every blocker is
  closed. So you can label a whole dependency graph at once; the daemon starts
  each issue only once the issues it depends on are closed (a confirmed merge
  closes them). While an issue is held, every poll logs one line for it:
  `level=INFO msg="issue waiting on open blockers" issue=72 blockers=[71]`.
  No line means nothing is being held. Needs a `gh` that knows the `blockedBy`
  field; an older one fails the poll with gh's own "Unknown JSON field" error.
- **To hold work back:** don't apply the label, or mark it blocked by an open
  issue (or let triage `reject` / `needs_human` it). Removing the label from an
  *in-flight* issue does **not** stop the drive — use `cancel_task` for that (§5).
- Triage is the front door: a labeled issue still has to pass the `triage`
  decision (`accept` / `reject` / `needs_human`) before it reaches `implementing`.

### Local backlog

A `local_backlog` source reads `<run-dir>/backlog/`, one Markdown file per
task, instead of listing labeled issues. `path: backlog` is relative to the
workflow file. The key is the file name without `.md`: a short lowercase
hyphenated slug matching `^[a-z0-9][a-z0-9-]*$`.

```yaml
sources:
  - id: backlog
    type: local_backlog
    path: backlog
    repo: your-github-user/your-repo
    emits_to: intake
```

```markdown
---
title: Ship the login form
status: draft
depends_on: [user-model]
---
```

You write three fields: `title`, `status`, and `depends_on`. The daemon adds a
fourth, `result`, when a merge completes the task: one line naming the pull
request that merged it. The body is every byte after the closing `---`. A task
with nothing ahead of it has `depends_on: []`.

- `draft` — not queued. The poll skips it.
- `ready` — queued. Picked up when every `depends_on` entry is `done`.
- `held` — stopped without being completed.
- `done` — completed.

The daemon writes `held` when a task stops without completing and `done` when
a merge completes it. `depends_on` is a list of keys. A `ready` file whose
dependency is not `done` waits; the daemon log names what it is waiting on. A
file that does not parse is skipped; the log warns with the reason.

At `stop_after: branch` and `stop_after: pr` a finished task's file stays
`held`. A task that depends on it starts only once that file is `done`, which
you set after merging the work into the base branch, because every task's
worktree is created from the base branch.

Only intake is local. At `stop_after: pr` and `stop_after: merge`, PRs, CI,
and the merge gate remain on GitHub, against the `repo` on the source entry.
At `stop_after: branch` nothing is pushed and the review reads the local
branch.

Changing a `held` file to `ready` does not re-run the task. The daemon's own
record still has it settled, so the next poll acknowledges it again and the
file returns to `held`. `enqueue_task` is what re-runs it, after a human
fixes the cause.

---

## 3. Bring-up (cold start)

### 3.0 From a fresh clone (first-time setup)

If all you were given is this file and a target repo — "operate the
orchestrator for `<owner>/<name>`" — this is your path. Everything here is
runnable by an agent; no human hands required.

1. **Build the binary** (pure Go, no cgo — needs only a Go toolchain):

   ```bash
   go build -o orchestratord ./cmd/orchestratord   # from this repo's root
   ```

   Put it on `PATH` or call it by path; the rest of this runbook writes
   `orchestratord`.

2. **Scaffold your config** for the target repo:

   ```bash
   orchestratord init --repo <owner>/<name> --dir <workdir>
   ```

   That writes `<workdir>/pipeline.yaml` + `<workdir>/prompts/` — the shipped
   default pipeline (readable copy in [`examples/`](examples/)) wired to your
   repo. Pass `--label <name>` to poll a different label than `agent-ready`.
   Edit nothing else to start; the defaults are chosen to work first-try
   (`stop_after: pr`, merge gate without `approvals` — see §1).

3. **Create the source label** in the target repo (init is filesystem-only):

   ```bash
   gh label create agent-ready --repo <owner>/<name>
   ```

4. **Clone the target repo locally** if you don't have a checkout — the daemon
   needs one (`--repo`, absolute path) and creates per-task worktrees inside it
   (`<repo>/.orchestrator/worktrees`).

5. **Validate**, then continue with §3.1 (prerequisites) and §3.2 (start the
   daemon):

   ```bash
   orchestratord validate <workdir>/pipeline.yaml
   ```

Remember the shipped default is `stop_after: pr`: the first run opens a PR,
reviews it, waits for the merge gates, and halts each task at `merging` as a
*success*, before the merge. Supervise one pass end-to-end. To have the
orchestrator merge, set `stop_after: merge` and restart the daemon. To stop at
a reviewed local branch, set `stop_after: branch`.

**A config edit does not reach work already in flight.** Each task records the
config it started under and is driven against that snapshot for its whole life,
policies included. So changing `stop_after` and restarting affects tasks
started *after* the restart; a task already in flight still honors the level it
started under. This is deliberate — a flag whose job is to
withhold a side effect would be worthless if editing a file silently retracted
it mid-drive. To move an in-flight task onto new rules, let it settle, or cancel
it and open a fresh issue — `enqueue_task` on a cancelled or escalated task
restarts it under the same snapshot, not the edited config. A snapshot that no
longer parses fails closed: the daemon refuses to drive that task and says so,
rather than quietly falling back to the current config.

> **Non-Claude agents (Codex, etc.):** nothing here depends on Claude Code.
> The per-tick supervision procedure in
> `.claude/skills/operate-orchestrator/SKILL.md` is plain markdown — read it
> directly and run its observe → classify → act → escalate → log loop yourself
> on a cadence. The MCP surface is plain JSON-RPC over HTTP (§6 shows the
> `curl` form) if your harness has no MCP client.

### 3.1 Prerequisites — verify all before starting

**Check them all at once:**

```sh
orchestratord doctor --config <config> --repo <repo-dir> \
  --db <db> --worktrees-dir <wt-dir>
```

One line per check, a fix under anything not passing, exit non-zero on failure.
It covers every row of the table below plus the store, the source label, whether
the base branch is behind origin, and — the check the command exists for — an
end-to-end kickoff-delivery smoke test that launches the real agent in a scratch
workspace inside the worktrees dir (where real spawns run, so a first-launch
dialog such as a folder-trust prompt shows up there if and only if it would for
a task). Run it until green, then start the daemon. `--quick` skips the agent
launch. The daemon runs the cheap subset itself at startup and refuses to start
on a failure; `--skip-preflight` overrides that.

**The herdr version** is judged against the range this build was tested with,
`HerdrTestedMin`–`HerdrTestedMax` in `internal/exec/herdr.go` (today 0.8.2–0.9.3).
Older fails (`herdr update`); newer only warns, because the full `doctor` — the
kickoff smoke test — is the real test of a new herdr. To bump the range after a
herdr release: run the full `doctor` (without `--quick`) on the new herdr, drive
one issue to `merged` on it, then raise `HerdrTestedMax` and the range named in
`README.md`'s prerequisites. The constants are the only code a bump touches.

The table remains as the explanation of *why* each requirement matters, and for
diagnosing by hand when `doctor` is not available:

| Requirement | Check | Why |
| --- | --- | --- |
| A **herdr server** reachable from this session | `herdr status` | the backend shells out to `herdr`; without a running server it can't reach the session |
| **`gh` authenticated** for the target repo, token scopes include `repo` and `workflow`, and **git pushes with gh's credential** | `gh auth status` → `Token scopes:` line; `git config --get-urlmatch credential.helper https://github.com/` names `gh auth git-credential` | issue reads, PR detection, reviews, merge; without `workflow` an issue that touches `.github/workflows/` stalls at push (fix: `gh auth refresh -h github.com -s workflow`); git sends its own credential helper's token, not gh's, so a scope added with `gh auth refresh` reaches `git push` only after `gh auth setup-git` |
| A **local checkout** of the target repo | `ls <repo-dir>` | the engine makes per-task worktrees inside it, under `.orchestrator/worktrees` (`--repo`, absolute path) |
| The **agent CLI** on `PATH` | `which claude` (or whatever `roles.*.launch` names; see "Agents other than Claude Code" below) | the daemon launches it per task |
| A **valid config** + its `prompts/` rubrics | `orchestratord validate <config>` → exit 0 | run/daemon refuse to start on any error; rubric paths resolve beside the config |
| **Unattended permissions armed** (for hands-off runs) | see below | a coding agent otherwise stalls on per-command permission prompts |

**Arming unattended permissions:** agents run **non-root, without**
`--dangerously-skip-permissions`, so for hands-off operation pre-authorize them:
a `permissions.allow` list in `~/.claude/settings.json`, plus a pre-accepted trust
entry for the worktree path. Make the list wide enough that no agent stalls on a
prompt — at minimum `Bash`, `Edit`, `Write`, `Read`, `Glob`, `Grep`, `TodoWrite`,
plus `BashOutput` and `KillShell` (implementers start background dev servers) and
`Task`, **and any MCP server the agents use**, named `mcp__<server>` (e.g. a
browser MCP for UI checks, or the orchestrator's own control tools under the name
you registered them — `mcp__orchestrator` if agents ever call `get_task`).

> **The narrow-list hazard (a silent wedge).** A tool *not* on the allow-list
> triggers an interactive permission prompt the agent can't answer — and the
> daemon still reads the pane as **"working"**, so the task makes no progress until
> its state timeout fires and escalates it. It looks identical to a slow agent. If
> a task sits with no audit movement, read its pane read-only (`herdr pane read
> <pane>`); a prompt means a missing allow-list entry — add it, then let the task
> re-drive. **Never send keystrokes into an agent pane** to answer the prompt: the
> daemon can misread the keypress as `agent.done` and tear the task down. That
> includes `message_task`, which is for an idle prompt only (§5).

Treat this as temporary global state and **revert it after the run**. Full recipe
in [TUTORIAL.md](TUTORIAL.md) §11.

#### Agents other than Claude Code

`roles.*.launch` runs verbatim, so any agent herdr detects can fill a role. The
verified lines for unattended runs (Claude Code and Grok CLI have each run
tasks end to end, issue to merged PR, as implementer and as reviewer; Codex
CLI was verified on herdr 0.9.3 through launch, detection, and prompt
acceptance):

| Agent | `launch` | Trusts the repo via |
|---|---|---|
| Claude Code | `["claude"]` (permissions come from the allow-list above in `~/.claude/settings.json`) | its folder-trust prompt, once per repo; `~/.claude.json` |
| Codex CLI | `["codex", "-a", "never", "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.network_access=true"]` (network on so `git push` and `gh` work inside the sandbox) | its folder-trust prompt, once per repo; `[projects."<repo>"] trust_level = "trusted"` in `~/.codex/config.toml` |
| Grok CLI | `["grok", "--always-approve"]` | `~/.grok/trusted_folders.toml`; no prompt was observed |

Trust granted to the checkout covers the worktrees under
`<repo>/.orchestrator/worktrees/`, so one answer per repo is enough. A spawn
failure that names a herdr detection rule (for example `trust_directory`) means
the agent opened a dialog the pipeline cannot answer, and the task escalates.
Fix it with the trust step: open the agent once in the checkout, accept its
trust prompt, exit (or write the trust file from the table); then handle the
escalation as in §6.

`herdr integration install <kind>` is optional. It lets herdr resume the agent's
session after a herdr restart; herdr detects the agent's state without it.

### 3.2 Start the daemon (in its own pane, with the MCP surface on)

Run the daemon in a **dedicated herdr pane** you can see and restart:

```bash
orchestratord daemon \
  --config   <config.yaml> \
  --repo     <abs/path/to/checkout> \
  --db       <path/to/orchestrator.db> \
  --task-dir <path/to/task-files> \
  --worktrees-dir <parent/for/worktrees> \
  --poll-interval 30s \
  --mcp-listen 127.0.0.1:7777
```

Only `--config` and `--repo` are required; `--base` defaults to `main`, `--db` to
`./orchestrator.db`, `--poll-interval` to `30s`, and `--mcp-listen` is **off**
unless set. Add `--event-log <path>` to append every event (transitions, spawns,
gate evaluations, decisions, agent status changes, escalations) as JSON Lines to
a file — the same narrative the pane shows, in a form you can `tail -f | jq`
without scraping a TUI. It appends across restarts, so a restart to apply a
config change does not erase the run's history.

Add `--notify-webhook <url>` to POST escalations/alerts out-of-band
(the always-on channel for when no one is watching the loop).

The dashboard is at `http://<mcp-listen>/ui/` whenever `--mcp-listen` is set.

**Verify it came up:** the daemon logs `daemon starting label=<…> workers=<N>`
and `mcp control server listening addr=127.0.0.1:7777`. If the address is
already in use or the config is invalid, it exits at startup rather than running
half-configured.

---

## 4. Attach the supervisor and run the loop

Register the daemon's MCP endpoint **once** so its tools are native to your
session, then start the supervision loop:

```bash
claude mcp add --transport http orchestrator http://127.0.0.1:7777/mcp
claude mcp list   # confirm: "orchestrator: … ✔ Connected"
```

```
/loop 5m operate the orchestrator
```

That `/loop` runs the `operate-orchestrator` skill each tick — its per-tick
procedure (observe → classify → act → escalate → log) is the authority on what to
do each pass; this runbook does not repeat it. Omit the interval to self-pace.

> If the MCP tools aren't available in a session where the daemon was registered
> *after* the session started, fall back to `curl` against `/mcp` — see §6.

---

## 5. Steady-state management

Most passes do nothing but observe — a quiet pipeline is a healthy one. The MCP
tools are your surface:

| Tool | Args | Use |
| --- | --- | --- |
| `list_tasks` | — | primary observe: every task + state, branch, PR, retries, **and liveness** (see below). |
| `get_task` | `key` | one task's current view |
| `get_audit` | `key` | primary diagnosis: a task's full transition history |
| `enqueue_task` | `key` | nudge an idle issue, or start a **cancelled or escalated** one over (refused if merged or closed) |
| `cancel_task` | `key` | stop an actively-running drive; settles it to `cancelled` |
| `message_task` | `key`, `text` | tell a parked agent something, one line (see below) |
| `promote_task` | `key` | push the branch and open the PR for a task whose `awaiting` is `open_pr`; it then runs the merge gates and halts before the merge |

`key` is the task's source key: the issue number as a string (`"42"`) for a GitHub issue, the file name without `.md` for a local-backlog task.

**Two semantics that bound what you can do autonomously:**

- Control tools are **dispatch-acknowledged, not completion-acknowledged** — a
  success means the command reached the scheduler, not that the drive finished.
  Confirm the effect with a follow-up `get_task` / `get_audit`.
- `cancel_task` stops a task for good as far as the poller is concerned: a
  cancelled task is settled and is never re-driven on its own. It only acts on an
  *actively-running* drive (a suspended `blocked_on_gate` task returns "not
  currently running"). So a runaway is **stop-and-escalate**, not
  stop-and-restart. Restarting cancelled or escalated work is a human decision:
  once the cause is fixed, `enqueue_task` starts it over from the entry state.
  It **refuses a merged or closed task**, and leaves a stopped task alone while
  its branch still exists on the remote (close any open PR and delete the
  branch first; the orchestrator never deletes it for you).

**Cardinal rule: don't fight the daemon.** It already times work out to
`escalated`, re-drives every non-settled task each poll, runs the retry cap,
removes the label on settle, and **re-seeds all in-flight work on restart**. Only
do the meta-layer it structurally cannot: restart the dead process, diagnose and
explain escalations, and judge pathological patterns.

### Reading liveness

State tells you *where* a task is, not whether it is *moving* — blocking does not
change state, so a task parked on an unanswerable permission prompt is
byte-identical over the wire to one making progress. Real runs have lost 45+
minutes to exactly that. Each task view therefore also carries:

| Field | Meaning |
|---|---|
| `agent_status` | what the agent was last observed doing: `working`, `idle`, `blocked`, `done`. Absent until a pane event is seen. |
| `agent_status_for_seconds` | how long it has held that status — the number that turns "blocked" into "blocked for 40 minutes". |
| `state_for_seconds` | how long it has been in the current state. |
| `state_timeout` / `blocked_timeout` | the bounds it is racing, as configured. |

Comparing the elapsed values against the bounds *is* the "is anything wedged"
question, and you no longer need the config in your head to ask it. An unknown
age is **omitted** rather than reported as `0` — absent means "not observed",
never "just now".

A task showing `agent_status: blocked` with `agent_status_for_seconds`
approaching `blocked_timeout` is about to escalate. Read its pane read-only
(`herdr pane read <pane>`) to see which prompt; never type into it.

### Telling a parked agent something: `message_task`

An agent that has done what it can and is waiting on you ("run `gh auth refresh
-s workflow`, then I'll push") sits idle at its prompt. Once you have done the
thing, `message_task {key, text}` tells it so. This is the only sanctioned way
to talk to a running agent; it replaces typing into its pane by hand.

- **Only when the pane shows an idle prompt, never a dialog.** Read the pane
  first (`herdr pane read <pane>`). A permission or question dialog would take
  the text as its answer; those are fixed in the allow-list (§3.1), not answered.
- `text` is **one line**. Put multi-line content in a file and reference its
  path, the same rule the kickoff follows.
- Delivery is the kickoff's verified path (send-text + Enter, `pane run` as the
  fallback), so a success means the agent's status moved: it took the message.
- Refused with a tool error for an unknown issue, a settled task, or a task with
  no pane. The audit gets a `message_task` row carrying the text's length, not
  the text.
- Nothing else to trigger: the agent goes `working`, then `idle`/`done`, and the
  drive decides from the artifact (the PR, CI) as it does for any agent activity.

---

## 6. Handling escalations & a dead daemon

**An escalation** (`escalated`, or a `needs_human` triage verdict) is the
pipeline asking for a human. `get_audit {key}` and read the last transition —
the trigger tells you why:

- `implementing → escalated` on `agent.done` (`fail`) → the agent finished but
  opened **no PR**. If its pane shows a push that failed with *"no upstream
  branch"*, that is working as intended: task branches are created `--no-track`
  so a bare `git push` can never retarget the base branch (an agent once landed a
  commit straight on `main` that way). The agent should push with
  `git push -u origin <branch>`, which both kickoffs now spell out.
- `implementing → escalated` on `timeout` → the agent ran past its deadline.
- *any state* `→ escalated` on `no_progress` → the task produced no observable
  signal for a whole `policies.no_progress_timeout` window, confirmed against the
  pane's own bytes. Distinct from `timeout`: nothing happened at all, rather than
  the state simply taking too long. Read the pane read-only to see where it died.
- *any state* `→ escalated` on `blocked_on_prompt` → with `--pane-classifier`, the
  static pane was classified as a permission or question prompt. Read the pane
  read-only to see which one, add the tool to `permissions.allow`, then re-drive
  it with `enqueue_task` — never send keystrokes into the pane.
- *any state* `→ escalated` on `agent_crashed` → with a Jev `--pane-classifier`, the
  static pane shows an error or a bare shell with no agent running. Read the pane
  for the error and check herdr.
- *any state* `→ escalated` on `drive_deadline` → the scheduler's reaper stopped
  a drive that outlived `policies.drive_deadline`. This is the backstop for a
  drive wedged where the engine has no timer armed (a spawn, a gate read, a
  decision, a merge) — usually a hung `git`/`gh`/`herdr`. The audit `result`
  names how the escalation target was chosen.
- `implementing → escalated` on `blocked_timeout` → the agent sat *continuously*
  blocked on an interactive prompt past `policies.blocked_timeout`. Distinct from
  `timeout` on purpose: parked, not slow. Read the pane read-only to see which
  prompt, fix the environment that caused it, then re-drive it with `enqueue_task`.
- `pr_open → escalated` → the reviewer returned `escalate`.
- `changes_requested → escalated` on `retry_exhausted` → the change cap was hit.
- `changes_requested → escalated` on `agent.done` (`fail`) → the resumed
  implementer reported done without moving the PR head (`head_moved` gate). It
  neither changed the code nor recorded a decline, so it was stopped rather
  than sent back to the reviewer with unchanged code. Read the pane read-only
  and the feedback file to see why.
- `blocked_on_gate → escalated` on `timeout` → the merge gate never cleared
  (CI red, missing approval, or conflicts).

Surface a clearly-marked block (issue #, state, one-line cause, last transitions,
recommended human action) and stop touching that item — see the skill's
escalation format.

**A dead daemon** is the one recovery lever the daemon can't pull for itself.
If `list_tasks` errors or its pane shows the process exited, **restart it in its
pane** with the same `daemon …` command. **Stop it by SIGINT-ing its pane, not
with `pkill -f "orchestratord daemon"`** — that pattern also matches your own
shell and any monitor script containing the string, so it kills them too. On startup it re-seeds and resumes every
non-settled task on its own — do **not** also run `orchestratord recover` against
a live daemon (two engines on one DB/repo). `recover` is only the one-shot for
when no daemon is running:

```bash
orchestratord recover --config <config.yaml> --repo <abs/path/to/checkout> --db <db>
```

**`curl` fallback** if MCP tools aren't loaded in your session:

```bash
curl -s 127.0.0.1:7777/mcp -d \
  '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_tasks","arguments":{}}}'
```

---

## 7. Teardown

When you're done operating:

1. **Stop the loop** — end the `/loop`.
2. **Stop the daemon** — SIGINT its pane (Ctrl-C). Task state is durable in the
   `--db`, so nothing is lost; a later daemon start resumes in-flight work.
3. **Deregister the MCP server** — `claude mcp remove orchestrator`.
4. **Clean up herdr** — close the workspaces/panes the daemon opened, and prune
   per-task worktrees (`git worktree prune`) if you want the checkout tidy.
   The engine removes a task's worktree and herdr workspace itself when the
   task reaches `merged` or `closed`, and when a `stop_after: branch` task
   halts after its review (the branch stays in the checkout). It keeps them
   for `escalated` and `cancelled` tasks, which can hold uncommitted work a
   human wants, and for a task halted before the merge at `stop_after: pr`.
   Remove a kept one by hand once you have looked at it:
   `git worktree remove --force <path>`, then `git worktree prune`.
5. **Revert temporary global settings** — undo the `~/.claude/settings.json`
   permission/trust entries you armed in §3.1.

---

## 8. Quick reference

**Scaffold:** `orchestratord init --repo <owner>/<name> [--label agent-ready]
[--dir .]` → `pipeline.yaml` + `prompts/` (see §3.0).

**Daemon flags:** `--config` · `--repo` · `--base` (main) · `--db`
(orchestrator.db) · `--task-dir` · `--worktrees-dir` · `--poll-interval` (30s) ·
`--notify-webhook` · `--pane-classifier` (off; `heuristic`, or a Jev URL that
needs `OPENROUTER_API_KEY`) ·
`--event-log` (off) · `--mcp-listen` (off) · `--skip-preflight` (start even if
the startup preflight fails) · `--command-timeout` (per-call budget for every
`git`/`gh`/`herdr` subprocess; `0` disables).

**Preflight:** `orchestratord doctor --config <c> --repo <dir> [--quick]` —
exit 0 means the environment is ready; every failure names its fix.

**Key policies:** `stop_after` (`branch` stops before a PR, `pr` stops before the merge, `merge` merges; shipped default `pr`) ·
`retry_caps.<state>` · `no_progress_timeout` (global liveness bound; absent ⇒
30m, `0s` disables) · `blocked_timeout` (caps *continuous* agent blocking) ·
`drive_deadline` (hard per-drive ceiling, reaped from outside the drive; absent ⇒
2× the longest state timeout, floored at 1h) · `max_concurrent_tasks`.

**MCP posture:** loopback only, **no auth** — the bind address is the trust
boundary. Never bind a non-loopback address.

**Where to look:**

- **What to do each tick** → `.claude/skills/operate-orchestrator/SKILL.md`
- **Design** → [docs/DESIGN.md](docs/DESIGN.md); **the config contract, the 7 safety invariants** → [docs/WORKFLOW.md](docs/WORKFLOW.md)
- **Human getting-started walkthrough** → [TUTORIAL.md](TUTORIAL.md)
- **What's built vs deferred, tracked debt** → [ROADMAP.md](ROADMAP.md)
- **The workflow you're running** → its `--config` YAML (states, timeouts,
  `sources` label, `stop_after`)

---

## Moving a run to `~/.herdr-orchestrator`

Optional. A run left in `~/orchestrator-runs` keeps working. New runs are
created under `~/.herdr-orchestrator/runs`. To relocate one you already have:

1. Stop the daemon with Ctrl-C in its pane.
2. Move the directory:

   ```bash
   mkdir -p ~/.herdr-orchestrator/runs && mv ~/orchestrator-runs/<name> ~/.herdr-orchestrator/runs/<name>
   ```

3. Start the daemon again with the same flags pointed at the new directory.
4. Update `PANE` in `run.env` if the pane changed.

