---
name: setup-orchestrator
description: >-
  Install and configure herdr-orchestrator for a target GitHub repo and start
  its daemon: prerequisites (herdr, gh, the agent CLI), the orchestratord
  binary, the run directory, which agents do the work, where tasks come from,
  and how far each task goes,
  doctor until green, daemon in its own herdr pane, MCP registered. Idempotent —
  checks before it changes anything. Use when asked to set up, install, or
  configure the orchestrator, and as step 1 of /start.
---

# Set up the orchestrator

**Outcome:** an `orchestratord` daemon running against `<owner>/<name>` in its
own herdr pane, `orchestratord doctor` fully green, the control surface
registered, and a short summary of where everything lives.

## Rules

- **Check, then act.** Every step starts with a check; if it passes, say so in
  one line and move on. Running this twice must change nothing the second time.
- **Ask nothing you can find out.** Versions, paths, whether a repo exists,
  whether a label exists: look.
- **Interactive logins are the user's.** `gh auth login` and `gh auth refresh`
  open a browser. Tell the user the exact command and that they can run it in
  this session as `! <command>`; wait; re-check.
- **Say what you install before you install it**, in one line, then do it.
  Nothing here needs `sudo`; everything goes under `~/.local/bin` or the Go
  bin dir.
- **The questions with a real trade-off are which agents do the work** (step 3),
  **where tasks come from** (step 6), **and how far each task goes** (step 7).
  Ask each in outcomes, never in key names.

Paths used below. `<clone>` is this repo's checkout (you are in it).
`<name>` is the target repo's name. `<run-dir>` is the run directory: if
`~/orchestrator-runs/<name>/pipeline.yaml` exists (a run created before this
change), `<run-dir>` is `~/orchestrator-runs/<name>`, used in place and never
moved; otherwise it is `~/.herdr-orchestrator/runs/<name>`.

## 1. herdr

herdr is the execution substrate: it owns the panes the agents run in.

```bash
herdr status          # server: status: running  → done
```

- `herdr` not found → install it: `curl -fsSL https://herdr.dev/install.sh | sh`,
  then re-check.
- Installed but no server running → the user has to open herdr themselves and
  start Claude from a pane inside it, because the panes the daemon creates live
  in that server. Tell them: "Start `herdr` in a terminal, open a pane, run
  `claude` there, and run `/start` again." Stop here; there is no way around it.

## 2. gh

```bash
gh auth status        # need: logged in, and Token scopes including 'repo' and 'workflow'
```

- Not installed → install from https://cli.github.com (macOS with Homebrew:
  `brew install gh`; otherwise the release tarball into `~/.local/bin`).
- Not logged in → user runs `! gh auth login -h github.com -s repo,workflow`.
- Logged in without `workflow` → user runs
  `! gh auth refresh -h github.com -s workflow`. Without it, any issue that
  touches `.github/workflows/` stalls at push.

Once the scopes are confirmed, always run:

```bash
gh auth setup-git     # idempotent
```

It makes git push with gh's token; otherwise git keeps whatever token its own
credential helper (e.g. the macOS keychain) cached, and a scope added above
never reaches `git push`.

## 3. The agents

Only the three below are verified. Their base launch lines are the table in
`<clone>/RUNBOOK.md` under "Agents other than Claude Code":

| Agent | `<bin>` | `launch` |
|---|---|---|
| Claude Code | `claude` | `["claude"]` |
| Codex CLI | `codex` | `["codex", "-a", "never", "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.network_access=true"]` |
| Grok CLI | `grok` | `["grok", "--always-approve"]` |

When the user already named agents in the `/start` arguments or the
conversation, use that and do not ask. When `<run-dir>/pipeline.yaml` already
exists, do not ask: its launch lines are the choice, and they are what steps 5
and 6 use. Otherwise ask once, in these words:

> Which coding agent should **write the code**, and which should **review it**? The default is Claude Code for both. You can pick a different one for either job (Claude Code, Codex CLI, or Grok CLI), and name a model and effort for each.

Map the answer onto roles: the writing agent is `roles.implementer`; the
reviewing agent is `roles.reviewer` and `roles.triager`. The triager always
gets the reviewing agent's plain line from the table, with no model or effort
flags: triage is a short decision on the task text.

When the user names a model or an effort, append the agent's flag to that
role's launch line. Flags seen in `--help` on claude 2.1.337, grok 1.0.104,
and codex-cli 0.162.1:

| Agent | Model | Effort |
|---|---|---|
| Claude Code | `--model <model>` | `--effort <low\|medium\|high\|xhigh\|max>` |
| Grok CLI | `--model <id>` | `--reasoning-effort <effort>` |
| Codex CLI | `--model <model>` | none offered |

Before writing a flag into the config, confirm it appears in `<bin> --help`.
If it does not, say so and leave it out; never guess a flag.

Check every distinct agent chosen (`which <bin> && <bin> --version`), not one:

```bash
which <bin> && <bin> --version
```

If one is missing, tell the user and point them at the agent's install page;
re-check once they have it. Carry each distinct `<bin>` and the three launch
lines into steps 5 and 6.

## 4. orchestratord

```bash
orchestratord version   # any output → installed; skip to 5
```

Prefer a release binary; build only when there is none.

```bash
gh release view -R sean1588/herdr-orchestrator --json tagName --jq .tagName
```

- **A release exists**: download the asset for this platform (`uname -s`,
  `uname -m` → `orchestratord_<tag>_darwin_arm64.tar.gz` etc.) into
  `~/.local/bin/`, `chmod +x`, and make sure `~/.local/bin` is on `PATH`.
- **No release**: needs Go 1.26+ (`go version`). If Go is missing, say so and
  install the official tarball from https://go.dev/dl into `~/.local/go`
  (add `~/.local/go/bin` to `PATH`). Then, from `<clone>`:

  ```bash
  go install ./cmd/orchestratord
  ```

  That lands in `$(go env GOPATH)/bin`. If that dir is not on `PATH`, copy the
  binary to `~/.local/bin/` as a **fresh file** (`rm -f` any old one first) and,
  on macOS, re-sign it: `codesign --force -s - ~/.local/bin/orchestratord`.
  Overwriting a signed binary in place gets it killed on launch.

Re-check `orchestratord version`.

## 5. The target repo

Resolve what the user gave (an `owner/name`, a URL, or nothing) to `<owner>/<name>`.

```bash
gh repo view <owner>/<name> --json name,defaultBranchRef --jq '.defaultBranchRef.name'
```

- **Exists** → note the default branch (`<base>`).
- **Does not exist** or the user has none → ask two things: the name, and
  public or private. Then `gh repo create <owner>/<name> --<visibility>
  --clone --add-readme` from the directory that should contain the checkout.
- **Local checkout**: ask where it is if you cannot find it (look for a sibling
  of `<clone>` named `<name>` first). If none, `gh repo clone <owner>/<name>
  <clone-parent>/<name>`. Call it `<repo-dir>`, absolute.

Trust: the agents run inside `<repo-dir>/.orchestrator/worktrees`, so whatever
trust the user granted the checkout covers them, one answer per repo. **If you
cloned or created `<repo-dir>` in this step, the user has never opened the
agents there, and every spawn would hit its folder-trust prompt.** Handle it
now, not when `doctor` fails on it. The instruction applies to every distinct
agent chosen in step 3: the user opens each once in `<repo-dir>`. For each
one, tell the user "Open `<bin>` once in `<repo-dir>`, accept its trust prompt
if it shows one, then exit, and tell me when that is done." Wait for them,
then continue.

Where each agent records the answer, if the user would rather edit the file
than open the agent:

- Claude Code: `~/.claude.json`. Nothing can accept Claude Code's prompt for
  the user; it is the one dialog it reserves for the human.
- Codex CLI: `[projects."<repo-dir>"]` with `trust_level = "trusted"` in
  `~/.codex/config.toml`.
- Grok CLI: `~/.grok/trusted_folders.toml`. Grok showed no trust prompt.

## 6. The run directory

```bash
ls <run-dir>/pipeline.yaml   # exists → skip init
orchestratord init --repo <owner>/<name> --dir <run-dir>
```

When `pipeline.yaml` already existed, do not ask: its `sources` type is the
choice. Follow that path below. Leave an existing GitHub-issues run on
`github_issues`.

After `init`, ask once, in outcomes, in these words:

> Should tasks come from **GitHub issues** on the repo, or from **files in the run directory** that you and I write together?

**GitHub issues.** Today's step, unchanged:

```bash
gh label list -R <owner>/<name> --json name --jq '.[].name' | grep -qx agent-ready \
  || gh label create agent-ready -R <owner>/<name> --description "Queued for the orchestrator"
orchestratord validate <run-dir>/pipeline.yaml
```

`init` writes `pipeline.yaml` and `prompts/`. Set `roles.implementer.launch`,
`roles.reviewer.launch`, and `roles.triager.launch` from step 3. Above each
line that differs from what `init` wrote, add a one-line comment with the date
and the user's answer, the same convention step 7 uses for `stop_after`.
Re-run `validate`. Edit nothing else yet.

**Files in the run directory.** Replace the scaffolded `sources:` entry with
a `local_backlog` entry. When the entry is already `local_backlog`, leave it.

```yaml
sources:
  - id: backlog
    type: local_backlog
    path: backlog
    repo: <owner>/<name>
    emits_to: intake
```

```bash
mkdir -p <run-dir>/backlog
```

Skip the label creation. Set `roles.implementer.launch`,
`roles.reviewer.launch`, and `roles.triager.launch` from step 3. Above each
line that differs from what `init` wrote, add a one-line comment with the date
and the user's answer, the same convention step 7 uses for `stop_after`. Run
`orchestratord validate <run-dir>/pipeline.yaml`.

Carry the choice to step 9 as `SOURCE=github_issues` or
`SOURCE=local_backlog`.

## 7. How far each task goes

Ask, in these words:

> How far should the orchestrator go on its own with each task? **Stop at a reviewed local branch** (nothing is pushed, no PR), **open a PR and stop before merging**, or **merge it itself**?
>
> Whichever you pick, a task that stops short is finished as far as the orchestrator is concerned. From a local branch you can ask for the PR later; a PR that stopped before the merge you merge by hand.

Map the answer onto `stop_after` in `<run-dir>/pipeline.yaml`:

- Stop at a reviewed local branch → `stop_after: branch`
- Open a PR and stop before merging → `stop_after: pr`
- Merge it itself → `stop_after: merge`

If the file has a `dry_run` line (an older run directory), replace that line.
Never leave both: setting both is an error. Write a one-line comment above the
setting with the date and the user's answer, so the next reader knows it was
chosen, not defaulted. Re-run `validate`.

At `branch` the trust step (5) and the unattended-permissions step (8) are
unchanged. A role with its own `kickoff:` must not tell the agent to push:
that string replaces the default kickoff, which already says not to push.

## 8. doctor, until green

```bash
orchestratord doctor --config <run-dir>/pipeline.yaml \
  --repo <repo-dir> --db <run-dir>/orchestrator.db \
  --task-dir <run-dir>/tasks
```

Every failing line comes with its fix. Apply fixes you can (create a dir, a
label, re-sign a binary); hand the user the ones you cannot (a login, a
folder-trust dialog: the trust step in 5). Re-run until it reports `0 failed`. The last check launches each distinct agent line
once to prove kickoff delivery; that is the point, let it.

**Unattended permissions (Claude Code).** This applies when any role runs
Claude Code. Codex and Grok take theirs from the flags in their launch line.
Spawned Claude agents run without `--dangerously-skip-permissions`. If `~/.claude/settings.json` has no
`permissions.allow` list covering `Bash, Edit, Write, Read, Glob, Grep,
TodoWrite, BashOutput, KillShell, Task`, tell the user that without it agents
stall on the first permission prompt, that it is global to every Claude
session on this machine, and ask before adding it. Record that it was added in
the run directory's summary so it can be reverted.

## 9. Start the daemon

Pick a free loopback port (start at 7777; `lsof -nP -iTCP:<port> -sTCP:LISTEN`).
Start the daemon in its **own** herdr pane, not this one:

```bash
WS=$(herdr workspace create --cwd <run-dir> --label orchestratord-<name> --no-focus)
PANE=$(printf '%s' "$WS" | python3 -c 'import sys,json;print(json.load(sys.stdin)["result"]["root_pane"]["pane_id"])')
herdr pane run "$PANE" "orchestratord daemon --config <run-dir>/pipeline.yaml \
  --repo <repo-dir> --db <run-dir>/orchestrator.db \
  --task-dir <run-dir>/tasks --mcp-listen 127.0.0.1:<port> \
  --event-log <run-dir>/events.jsonl 2>&1 | tee -a <run-dir>/daemon.log"
```

Verify: `daemon starting` in the log, the port listening, and

```bash
curl -s 127.0.0.1:<port>/mcp -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_tasks","arguments":{}}}'
```

returns a result. Then register the control surface once:

```bash
claude mcp add --transport http orchestrator http://127.0.0.1:<port>/mcp
```

(Its tools appear in the next Claude session; this one uses the `curl` form.)

Write `<run-dir>/run.env` with `REPO=<owner>/<name>`,
`REPO_DIR=<repo-dir>`, `BASE=<base>`, `PORT=<port>`, `PANE=$PANE`,
`STOP_AFTER=<branch|pr|merge>`, `SOURCE=github_issues|local_backlog`, and
`PERMISSIONS_ADDED=<yes|no>`, so the other skills
and a later session can find the run without asking. When the run already
existed, set `SOURCE` from the source `type` in `pipeline.yaml`. A `run.env`
with only `DRY_RUN` is an older run: `true` is `pr` and `false` is `merge`.
Write `STOP_AFTER` in its place.

## 10. Hand back

Report, in under ten lines: repo, `<run-dir>`, daemon pane and port, which
agent writes and which reviews, which of the three was chosen (a reviewed
local branch, a PR that stops before the merge, or the merge itself), and
anything the user must undo later (the permissions list). Then return to
`/start` step 2.
