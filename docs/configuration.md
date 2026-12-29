# Configuration

Put only what you change in `.supervisor/config.toml`; `sup init --print-defaults` prints every default. The settings people change most:

```toml
[tracker]
authors = ["your-login"]        # required for public repos: workers run with bypassed permissions
claim_authors = ["teammate"]    # additional accounts whose claim comments are trusted
include_labels = ["agent"]      # dispatch only issues with these labels (others go to the coordinator)
exclude_labels = ["backlog", "sup:skip", "wontfix", "blocked", "question"]  # defaults: not dispatched

[limits]
max_agents = 4
max_mem = 0.85

[roles.default]                 # every agent, coordinator included
agent = "claude"
model = "sonnet"
effort = "high"

[roles.coder]
agent = "codex"
model = "gpt-6.2-sol"

[roles.reviewer]
model = "opus"
effort = "max"
```

Workflow switches under `[policy]`, all on by default:

- `auto_dispatch` dispatches open issues by itself.
- `auto_review` starts a reviewer when a PR opens. With it off, the coordinator decides, with `sup spawn reviewer --pr N`.
- `claims` handles assignments and claim comments.
- `sync_base` keeps the local base branch fast-forwarded.
- `rerere` turns on git rerere.
- `delete_merged_branches` deletes merged `sup/` branches on the remote.

Agents' own sessions for removed worktrees are deleted after 7 days (see [Agent sessions](cleanup.md#agent-sessions)). To keep them for a different number of days:

```toml
[timing]
session_keep_days = 30
```

## Coding agents, models, and thinking levels

`[roles.<role>]` sets the coding agent, the model and the thinking level for each role. `[roles.default]` applies to every agent, the coordinator included; `[roles.coordinator]` and the role names (`coder`, `reviewer`, `writer`, `researcher`, `qa`, `designer`, `ux-audit`, `retro`, or roles you add) override it. `designer` and `ux-audit` have defaults of their own; see [Design and UX scoring](roles.md#design-and-ux-scoring-designer-ux-audit).

- `agent`: any agent kind herdr can start, such as `claude`, `codex`, `pi`, `agy`, `grok`, `gemini`, `opencode`, `amp` or `copilot` (`herdr agent start --help` has the full list).
- `model`: the model name passed to that CLI, in whatever form the CLI expects. For `pi`, a name that several providers share needs the provider, as in `anthropic/claude-haiku-5-5`.
- `effort`: the thinking level, such as `low`, `medium`, `high`, `xhigh` or `max`; which values work depends on the CLI.
- `max_agents`: how many agents of this role may run at once (`0` or unset means no limit; see [Concurrency limits](#concurrency-limits)). Not inherited from `[roles.default]`.
- `pick_direction`: a human picks a direction before the work is implemented and reviewed (see [Design and UX scoring](roles.md#design-and-ux-scoring-designer-ux-audit)). `true` by default for `designer`, `false` for the rest. It only applies to roles that ship through a PR; set on another role or on `[roles.default]`, it shows a warning in `sup status`. Not inherited from `[roles.default]`.
- `args`: extra CLI flags for workers, added after the agent kind's `args` and the role file's `args`. They are for workers only; the coordinator uses `[agents.<kind>] coordinator_args`. Like `model`, `args` is inherited from `[roles.default]` only when the role uses the same `agent`. Setting `args` on a role replaces the default list (`args = []` clears it). A worker whose `args` include a flag that resumes a session (`--resume`, `--continue` and so on) refuses to start.

Where each value comes from, in order:

- `agent`: the role's config, then `kind` in the role file's front matter, then `[roles.default]`, then `claude`.
- `model` and `effort`: the role's config, then the flags in the role file's `args`, then `[roles.default]`. They come from `[roles.default]` only when the `agent` is the same, because model names belong to one provider (`codex` doesn't know `sonnet`).
- The machine-wide `~/.config/sup/config.toml` can have `[roles.*]` too, and a repo's config overrides it field by field. If the repo sets only `effort`, the machine-wide `agent` and `model` still apply.

### Saving tokens

Every claude worker starts with your whole list of skills in its context. If workers don't need skills, add this to your machine-wide config:

```toml
[roles.default]
args = ["--disable-slash-commands"]   # workers skip loading skills/commands; coordinator unaffected
```

On the same 3 issues in a test repo (all sonnet, about 50 user skills), the context at the start of each call went from about 40K to about 35K tokens, and what each worker writes to the cache on its first call went from about 24K to about 13K tokens. The cost is that workers can't use skills. To give a role its skills back, give it its own `args` (for example `[roles.coder] args = []`). `designer` and `ux-audit` keep their skills by default.

### Built-in agent kinds

These agent kinds are built in and tested:

| Agent | Skip confirmation | Role prompt | Session ID | Model | Thinking |
|---|---|---|---|---|---|
| `claude` | `--dangerously-skip-permissions` | `--append-system-prompt-file` | `--session-id` | `--model` | `--effort` |
| `codex` | `-c approval_policy=never -c sandbox_mode=danger-full-access` | Sent with first prompt | Reported by herdr | `--model` | `-c model_reasoning_effort=` |
| `pi` | Not needed | `--append-system-prompt` | `--session-id` | `--model` | `--thinking` |
| `agy` | `--dangerously-skip-permissions` | Sent with first prompt | Reported by herdr | `--model` | `--effort` |
| `grok` | `--permission-mode bypassPermissions` | Sent with first prompt | `--session-id` | `--model` | `--reasoning-effort` |

`codex` and `grok` don't use `--dangerously-bypass-approvals-and-sandbox` or `--always-approve`. Those CLIs reject a flag given twice, and many people wrap them in shell functions that add exactly those flags; herdr types commands into an interactive shell, where such functions apply. `codex` and `agy` ask whether to trust a folder the first time they enter it, and sup answers yes.

Other agent kinds have nothing built in. Before using one, set `args` (the flags that skip confirmations), `model_flag` and `effort_flag` under `[agents.<kind>]`. Without them, workers may sit at a confirmation prompt, and `sup status` warns you.

### The coordinator's agent

The coordinator acts only when you write to it or a `[supervisor]` message arrives, and then ends its turn. It never polls, waits, or checks on workers by itself. For a claude coordinator, sup switches off at startup everything that would let it start a turn on its own: background bash (`run_in_background`), scheduling and `/loop`, workflows, subagents, `Monitor`, `ScheduleWakeup`, `RemoteTrigger`, and messages to other sessions. It does this with `--disallowedTools` and env settings passed through `--settings` (`CLAUDE_CODE_DISABLE_BACKGROUND_TASKS`, `CLAUDE_CODE_DISABLE_CRON`, `CLAUDE_CODE_DISABLE_WORKFLOWS`), verified on claude 2.1.330.

The coordinator doesn't get the workers' flags that skip confirmations, because it reads issue content nobody vetted. A claude coordinator is allowed `sup` and the tracker's commands without asking. Any other agent kind as coordinator asks about every command, unless you configure `[agents.<kind>] coordinator_args`.

### When changes apply and how to check them

- New settings apply to workers started afterwards; run `sup reload` to make the daemon read them. The coordinator picks them up when it restarts (`sup down`, then `sup up`). Agents that are running don't change.
- `sup status` has `CLI`, `MODEL` and `THINKING` columns, and `sup roles` prints each role's resolved settings. A misspelled role name, an agent kind herdr doesn't know, or missing settings show up as warnings in `sup status`.
- If an agent exits within seconds of starting (bad flags, not logged in, an ambiguous model name), sup gives up quickly and sends the screen to the coordinator instead of waiting out the whole startup timeout.
- Claim comments show the agent kind, model and thinking level. For claude, the model switches to the actual model ID once the agent has answered.

## Role files

The built-in role prompts are in `internal/roles/defaults/*.md`. `sup roles export` copies them to `.supervisor/roles/`, and the files there override the built-in ones. A role file's front matter can set `kind` (otherwise `[roles.*]` decides), `args`, `tab` and `worktree`. `worktree` takes one of four values: `branch` (a new branch), `pr` (the PR head), `base` (a detached checkout of the base branch) or `repo` (the main checkout itself, not recommended). The default is `base`, so every agent has a checkout of its own.

## Concurrency limits

- `max_agents` is the cap per repo, and it only limits starting new issues. Reviewers and replacement workers don't count against it; otherwise workers waiting for review could take every slot, no reviewer could start, and the whole team would be stuck. When a new PR opens, its reviewer goes ahead of new issues, so work already under way finishes and frees resources first.
- `[roles.<role>] max_agents` caps one role, for example `[roles.reviewer] max_agents = 2`. It limits how many agents of that role run at once, reviewers and replacements included; unset or `0` means no limit. Each role uses only its own setting: `max_agents` under `[roles.default]` doesn't carry over to other roles. `sup status` prints a `roles:` line with each role's running agents, cap and queued items (for example `coder 2/2 (1 waiting) · writer 1 (no cap)`), and lists capped roles even when none of their agents is running. When a role is full, its work simply queues; it takes no other role's slots and sets off no stall alerts. One exception: if an item's coder is gone (its pane closed, or it was parked) while its reviewer waits for fixes, the replacement coder may go over the cap. Otherwise the reviewer would wait for the coder and the coder for a slot, and neither would move.
- The machine-wide `max_agents_total` caps agents across all repos (see [Multiple repos](#multiple-repos-machine-wide-config-and-sup-ls)). Set very low (`1`, say), a coder waiting for review would hold the only slot and the reviewer could never start. sup gets out of this by parking whichever agent on the item is idle:
  - If a reviewer is held back by the total cap, sup closes the coder waiting for review first. If a coder coming back for fixes is held back, it closes the reviewer waiting for those fixes first. The branch's worktree stays, and a fresh agent takes over when its turn comes.
  - The rest of a parked coder's work is still its own. Once the PR is merged (in the workflow or outside it) or the item is retired, the item goes into cleanup and sup starts a coder in the same worktree to clean up, instead of marking the item done.
  - If the replacement has to wait for a slot, the item stays in cleanup until the new coder starts. If the PR merges while that coder is starting, its first task is the cleanup (the item's phase is read again just before sending). If it merges after the first task went out, sup follows up with cleanup instructions.
  - Only `max_agents_total` causes parking. When CPU or memory is short, agents just wait.
- The machine's resources limit every agent, reviewers included. Before starting an agent, sup takes a lock shared by every sup on the machine (`~/.local/state/sup/capacity.json`) and samples CPU load and memory again. Each agent any sup launched in the last 90 seconds is charged at its estimated size (`agent_mem_mb` of RAM and `0.5` of load), since a new agent hasn't grown to its real usage yet. Going over `max_load` or `max_mem` puts the launch off to the next cycle; the item isn't held. If the wait gets long, the watchdog alerts the coordinator, and `sup status` shows what is holding it up.

## Multiple repos: machine-wide config and `sup ls`

Each repo runs at most one sup daemon. On startup the daemon takes a lock for its repo, and if another daemon holds it, it exits at once without touching that daemon's state or registry entry. Daemons of different repos on one machine coordinate through two things:

- **Machine-wide config** `~/.config/sup/config.toml`, written by `sup init --global`. Settings load as built-in defaults, then the machine-wide config, then the repo's `.supervisor/config.toml`. `[machine]` only counts in the machine-wide file; in a repo's config it is ignored.

  ```toml
  [machine]
  max_agents_total = 10          # cap across all repos (0 = no total cap)
  [machine.priority]
  "/path/to/app" = 10            # higher priority gets slots first under contention; keyed by absolute repo path
  [limits]
  max_mem = 0.85                 # resource threshold shared across all repos
  ```

- **Team registry** `~/.local/state/sup/teams/`. Every few seconds each daemon writes its status there: agents running, agents waiting, open items, and decisions waiting for the coordinator or a human. Before any agent starts, the machine-wide check reads the registry. Once the agents add up to `max_agents_total`, launches wait. When the slots left can't cover higher-priority teams that have work waiting, lower-priority teams give way. A daemon removes its file when it exits cleanly; `sup ls` clears out the files of daemons that crashed.

`sup ls` lists every team on the machine, then the machine's totals: agents, CPU load, memory, and launches in the last 90 seconds:

```
TEAM    PRIO  AGENTS  WAITING  OPEN ITEMS  DECIDE  COORDINATOR  TRACKER  REPO
app     10    3       1        4           1       idle         gitea    /path/to/app
docs    0     1       0        1           0       working      github   /path/to/docs

machine: 4 agent(s) (max_agents_total 10) · load 3.20/12 cpu · mem 78% used, 7100 MB free · 1 launch(es) in the last 90s
```

After editing the machine-wide config, run `sup down` and then `sup up` or `sup start` in each repo for the changes to take effect.
