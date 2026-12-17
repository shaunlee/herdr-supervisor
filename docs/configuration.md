# Configuration

Put only overrides in `.supervisor/config.toml`; run `sup init --print-defaults` to see every default. Common settings:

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

Workflow toggles under `[policy]` (all on by default): `auto_dispatch` dispatches open issues automatically, `auto_review` spawns reviewers when PRs open (when off, the coordinator runs `sup spawn reviewer --pr N`), `claims` manages assignments and claim comments, `sync_base` keeps the local base branch fast-forwarded, `rerere` enables git rerere, and `delete_merged_branches` deletes merged remote `sup/` branches.

## Coding Agents, Models, and Thinking Levels

`[roles.<role>]` selects the coding agent, model, and thinking level per role. `[roles.default]` applies to all agents including the coordinator; `[roles.coordinator]` and role names (`coder`, `reviewer`, `writer`, `researcher`, `qa`, `designer`, `ux-audit`, `retro`, or custom roles) override it. `designer` and `ux-audit` have their own defaults—see [Design and UX Scoring (designer, ux-audit)](roles.md#design-and-ux-scoring-designer-ux-audit).

- `agent`: any agent kind herdr can start, e.g. `claude`, `codex`, `pi`, `agy`, `grok`, `gemini`, `opencode`, `amp`, `copilot` (full list in `herdr agent start --help`).
- `model`: model identifier passed to that CLI. For `pi`, qualify ambiguous names across providers such as `anthropic/claude-haiku-5-5`.
- `effort`: thinking level (`low`, `medium`, `high`, `xhigh`, `max`, depending on CLI).
- `max_agents`: concurrent cap for this role (`0` or unset = unlimited; see [Concurrency Limits](#concurrency-limits)). Not inherited from `[roles.default]`.
- `pick_direction`: require human direction selection before implementation and review (see [Design and UX Scoring (designer, ux-audit)](roles.md#design-and-ux-scoring-designer-ux-audit)). Default `true` for `designer`, `false` elsewhere; applies only to PR-flow roles and warns in `sup status` if set on non-PR roles or `[roles.default]`. Not inherited from `[roles.default]`.
- `args`: extra CLI flags appended for workers after agent-kind `args` and role-file `args` (coordinators use `[agents.<kind>] coordinator_args`). Like `model`, inherited from `[roles.default]` only when the role uses the same `agent`; setting `args` on a role replaces the default list (`args = []` clears it). Workers refuse to start if `args` include session-resume flags (`--resume`, `--continue`, etc.).

Inheritance order:

- `agent`: role config → role file front matter `kind` → `[roles.default]` → `claude`.
- `model` and `effort`: role config → flags in role file `args` → `[roles.default]`. Inherited from `[roles.default]` only when `agent` matches, since model names are provider-specific (`codex` does not recognize `sonnet`).
- Machine-wide `~/.config/sup/config.toml` may also define `[roles.*]`; repo configs override field by field (e.g. overriding only `effort` keeps the global `agent` and `model`).

**Saving tokens**: every claude worker starts with your entire skill list in context. If workers do not need skills, add to your machine-wide config:

```toml
[roles.default]
args = ["--disable-slash-commands"]   # workers skip loading skills/commands; coordinator unaffected
```

Measured on the same 3 issues in a test repo (all sonnet, ~50 user skills): initial prompt context dropped from ~40K to ~35K tokens per call, and first-call cache write per worker dropped from ~24K to ~13K tokens. The trade-off is that workers cannot use skills; re-enable per role with its own `args` (e.g. `[roles.coder] args = []`). `designer` and `ux-audit` keep skills by default.

Built-in, tested agent kinds:

| Agent | Skip confirmation | Role prompt | Session ID | Model | Thinking |
|---|---|---|---|---|---|
| `claude` | `--dangerously-skip-permissions` | `--append-system-prompt-file` | `--session-id` | `--model` | `--effort` |
| `codex` | `-c approval_policy=never -c sandbox_mode=danger-full-access` | Sent with first prompt | Reported by herdr | `--model` | `-c model_reasoning_effort=` |
| `pi` | Not needed | `--append-system-prompt` | `--session-id` | `--model` | `--thinking` |
| `agy` | `--dangerously-skip-permissions` | Sent with first prompt | Reported by herdr | `--model` | `--effort` |
| `grok` | `--permission-mode bypassPermissions` | Sent with first prompt | `--session-id` | `--model` | `--reasoning-effort` |

`codex` and `grok` avoid `--dangerously-bypass-approvals-and-sandbox` and `--always-approve` because those CLIs reject duplicate occurrences of the same flag, and many users wrap them in shell functions that add those flags (herdr launches commands in an interactive shell where shell functions apply). `codex` and `agy` prompt for folder trust on first entry; `sup` confirms automatically.

Other agent kinds have no built-in definitions: configure `args` (bypass flags), `model_flag`, and `effort_flag` under `[agents.<kind>]` before use, or workers may stall on confirmation prompts and `sup status` will warn.

Additional notes:

- The coordinator acts only when you message it or a `[supervisor]` message arrives, then ends its turn without polling, waiting, or checking on workers. For a claude coordinator, `sup` disables self-triggering features at startup—background bash (`run_in_background`), scheduling and `/loop`, workflows, subagents, `Monitor`, `ScheduleWakeup`, `RemoteTrigger`, and cross-session messaging—via `--disallowedTools` and `--settings` env (`CLAUDE_CODE_DISABLE_BACKGROUND_TASKS`, `CLAUDE_CODE_DISABLE_CRON`, `CLAUDE_CODE_DISABLE_WORKFLOWS`), verified on claude 2.1.330.
- The coordinator does not receive worker bypass flags because it reads untrusted issue content. A claude coordinator auto-allows only `sup` and tracker commands; other agent kinds prompt for every command unless configured with `[agents.<kind>] coordinator_args`.
- Changes take effect for newly spawned workers after `sup reload`; the coordinator picks up changes on restart (`sup down` then `sup up`). Running agents are not altered.
- `sup status` shows `CLI`, `MODEL`, and `THINKING` columns; `sup roles` prints each role's resolved settings. Misspelled role names, unknown herdr agent kinds, or missing settings show warnings in `sup status`.
- If an agent exits within seconds of launch (bad flags, not logged in, ambiguous model), `sup` fails fast and forwards the screen output to the coordinator instead of waiting out the full startup timeout.
- Claim comments include agent kind, model, and thinking level; claude claims update to the actual model ID once the agent responds.

## Role Files

Built-in role prompts live in `internal/roles/defaults/*.md`. Run `sup roles export` to copy them into `.supervisor/roles/`; files there override the built-ins. Role front matter supports `kind` (falls back to `[roles.*]`), `args`, `tab`, and `worktree`. `worktree` takes four values: `branch` (new branch), `pr` (PR head), `base` (detached checkout of base branch), or `repo` (main checkout directly—not recommended). Default is `base`, giving every agent its own checkout.

## Concurrency Limits

- `max_agents` is the per-repo cap and applies only to starting new issues. Reviewers and replacement workers are exempt so waiting coders cannot fill every slot and deadlock reviews. When a new PR opens, reviewers are prioritized ahead of new issues to finish in-flight work and free resources.
- Per-role caps are set with `[roles.<role>] max_agents`, e.g. `[roles.reviewer] max_agents = 2`. They cap all concurrent agents of that role, including reviewers and replacements; unset or `0` means unlimited. `[roles.default]` `max_agents` is not inherited by individual roles. `sup status` prints a `roles:` line with active count, cap, and queued count per role (e.g. `coder 2/2 (1 waiting) · writer 1 (no cap)`), including capped roles currently at 0. When a role is full, its items simply wait without consuming other roles' slots or triggering stall alerts. One exception: if an item's coder is gone (pane closed or parked) while its reviewer is waiting for fixes, the replacement coder may exceed the cap to avoid mutual deadlock.
- Machine-wide `max_agents_total` caps agents across all repos (see [Multiple Repos: Machine-Wide Config and sup ls](#multiple-repos-machine-wide-config-and-sup-ls)). When set very low (e.g. `1`), a coder waiting for review would block the reviewer from starting. `sup` breaks the deadlock by parking the idle agent on that item:
  - if a reviewer is blocked by the total cap, `sup` closes the waiting coder first; if a coder returning for fixes is blocked, it closes the waiting reviewer first. The branch worktree stays intact, and a fresh agent picks it up when its turn comes.
  - Cleanup still belongs to a parked coder: once the PR merges (or is merged externally or retired), the item enters cleanup and spawns a coder on the same worktree rather than marking done immediately.
  - If replacement dispatch is delayed by slot limits, the cleanup state persists until the new coder starts. If the PR merges while the coder is starting, its first prompt is cleanup (re-read just before sending); if it merges after the first prompt is sent, `sup` follows up with cleanup instructions.
  - Only `max_agents_total` triggers parking; CPU/memory pressure simply waits.
- Machine resource checks apply to every agent, reviewers included. Before starting an agent, `sup` acquires a machine-wide lock (`~/.local/state/sup/capacity.json`) and re-samples CPU load and memory. Any agent launched by any `sup` on the machine in the last 90 seconds is charged its estimated footprint (`agent_mem_mb` RAM and `0.5` load) because newly started agents have not grown to steady-state usage yet. Exceeding `max_load` or `max_mem` defers the launch to the next cycle without holding the item. If waiting lasts too long, the watchdog alerts the coordinator, and `sup status` shows the blocking reason.

## Multiple Repos: Machine-Wide Config and `sup ls`

Each repo runs at most one `sup` daemon: on startup it acquires a repo-specific file lock and exits immediately if held, without touching the running daemon's state or registry entry. Multiple repos on one machine coordinate through two mechanisms:

- **Machine-wide config** `~/.config/sup/config.toml`: created with `sup init --global`. Precedence is built-in defaults → machine-wide config → repo `.supervisor/config.toml`. `[machine]` is honored only in the machine-wide file and ignored in repo configs.

  ```toml
  [machine]
  max_agents_total = 10          # cap across all repos (0 = no total cap)
  [machine.priority]
  "/path/to/app" = 10            # higher priority gets slots first under contention; keyed by absolute repo path
  [limits]
  max_mem = 0.85                 # resource threshold shared across all repos
  ```

- **Team registry** `~/.local/state/sup/teams/`: each daemon writes its live status every few seconds (active agents, waiting agents, open items, pending coordinator/human decisions). Before spawning any agent, the machine-wide check reads this registry: if total agents reach `max_agents_total`, launch waits; if remaining slots cannot cover higher-priority teams that have waiting work, lower-priority teams yield. A daemon removes its file on clean exit; stale files from crashed daemons are pruned by `sup ls`.

`sup ls` lists every team on the machine, followed by total agents, CPU load, memory, and launches in the last 90 seconds:

```
TEAM    PRIO  AGENTS  WAITING  OPEN ITEMS  DECIDE  COORDINATOR  TRACKER  REPO
app     10    3       1        4           1       idle         gitea    /path/to/app
docs    0     1       0        1           0       working      github   /path/to/docs

machine: 4 agent(s) (max_agents_total 10) · load 3.20/12 cpu · mem 78% used, 7100 MB free · 1 launch(es) in the last 90s
```

After editing the machine-wide config, run `sup down` followed by `sup up` or `sup start` in each repo for changes to take effect.
