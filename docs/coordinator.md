# The Coordinator

## Starting the Coordinator

`sup start` opens a coordinator tab and a daemon tab (see the [README](../README.md#quick-start)). If you are already chatting with claude in a pane, ask it to run `sup up`. That registers the agent in that pane as the coordinator, starts the daemon, and prints the coordinator guide for it to read. If a daemon is already running, `sup up` switches it to that coordinator and reports success only after confirming the switch. If a coordinator is already running in another pane, `sup up` refuses—stop the existing one or talk to it in its pane.

`sup` figures these out on its own without configuration:

- **Team name** comes from the repo's directory name. If another repo on this machine already uses that name (for example, two directories named `app`), `sup` appends a short hash of the path, such as `app-3fa2`. Name assignments live in `~/.local/state/sup/names/` and are freed when a repo is deleted.
- **Which herdr workspace gets new tabs**: right before spawning an agent, `sup` asks herdr which workspace holds the coordinator; if no coordinator is found, it uses the daemon's workspace; if neither exists, it skips spawning and notifies you to run `sup start`. herdr workspace and pane IDs get reused, so `sup` never persists them.

## Restarting the Coordinator (e.g. Upgrading a Coding Agent)

While the coordinator is stopped, workers keep running—opening PRs, reviewing, merging, and cleaning up all continue under the daemon. Decisions that need the coordinator queue up, and `sup` notifies you when messages are waiting.

- **`sup start` is idempotent.** It will not start a second coordinator or a second daemon. One daemon per repo is enforced with a socket and a file lock. Running `sup start` after the coordinator exits reopens it in its original pane and resumes the previous conversation without opening a new tab. For claude it passes `--resume <session>`; if a session has no conversation yet and cannot be resumed, it starts a fresh session and tells you.
- **Manual restart works too.** Exit claude in the coordinator's pane, upgrade it, and run `claude` in the same pane—the daemon recognizes it, restores its name, and resumes delivering messages. `sup` identifies it by both pane ID and herdr terminal ID (because pane IDs are reused) and only reattaches an unnamed agent that is not a worker.
- **`sup coordinator restart [--upgrade]`** delegates the restart to the daemon:
  1. waits until the coordinator is idle and the input line has nothing you are typing;
  2. sends `exit_command` so it exits (`/exit` for claude);
  3. with `--upgrade`, runs the configured `upgrade_cmd` in its pane (`command claude update` by default for claude), leaving the output on screen;
  4. relaunches in the same pane and resumes the conversation.

  During this window:
  - Outgoing coordinator messages pause. If a new `sup` binary is installed meanwhile, auto-upgrade waits until the restart finishes instead of halting dispatch while waiting.
  - If any step fails, `sup` notifies you and states whether the coordinator is currently running.
  - The upgrade command is read only from config, never from the IPC request, and workers cannot invoke this command.

  Only coordinators started by `sup start` can be restarted this way. A coordinator registered via `sup up` was launched by you, so `sup` only reattaches it after you restart it manually. Agents other than claude have no default `exit_command`; configure it under `[agents.<kind>]` if needed (untested).

## When sup Contacts the Coordinator vs. You

`sup` handles routine recovery on its own:

- Dismisses known dialogs (such as claude's folder trust prompt). If the same dialog stays up after two attempts, it stops trying and alerts the coordinator.
- Nudges an agent up to twice if it goes idle without reporting. When a screen is unchanged past `timing.stall` (default 45m), `sup` checks whether cumulative CPU time across the pane's process tree is still rising—active builds or test runs do not trigger stall alerts.
- Respawns workers that exit unexpectedly, reusing their worktree. If a checkout already exists at the agent's path, `sup` only reuses it when git confirms it is on the item's branch; if it is on another branch (or unreadable), `sup` leaves it untouched, fails the spawn, and notifies the coordinator.
- If `sup` does not yet know its code-host login (`whoami` failed) and an issue's `sup/<item>` branch already has an open PR, `sup` neither claims the issue nor spawns a coder (it might be our own PR). It notifies the coordinator and retries `whoami` every minute before claiming or treating the PR as external. If a PR is adopted after a coder already started, `sup` tells the coder to reuse that PR.
- Keeps the local base branch (usually `main`) fast-forwarded to `origin` (see [Syncing the Base Branch](workflow.md#syncing-the-base-branch)).
- Catches PR conflicts against the base branch early (see [Merge Conflicts](review.md#merge-conflicts)).

Events requiring coordinator judgment are batched into a `[supervisor]` message:

- Worker questions via `sup ask`. While a worker's question is open, its PR is not reviewed: `sup` will not spawn a reviewer, and an active reviewer on that PR is released. After `sup answer`, the answer may ask the worker to update the PR, so review waits until the worker pushes and reports `pushed` or finishes its turn with no changes; `sup ack` unblocks review immediately (`sup tell` does not settle the question, nor does `sup unhold` after an escalation; with `auto_review = false`, `sup` asks the coordinator to start review at that point). A reviewer already waiting for fixes stays until a push arrives before the question is answered. Manual `sup spawn reviewer` is also refused, and `sup status`'s `HELD` column names the waiting question. Because `sup` cannot stop a review that merged before a question was asked, workers needing human sign-off before merge run `sup ask` before `sup report pr`.
- Unrecognized dialogs
- Stalled or stuck agents
- Reviews exceeding `max_review_rounds`
- PRs closed without merging
- External PRs not managed by `sup`
- Open issues that nothing will start (see [Every Open Issue Is Accounted For](workflow.md#every-open-issue-is-accounted-for))

The coordinator acts through `sup answer`, `tell`, `keys`, `release`, and `spawn`. `sup` also alerts the coordinator when unfinished work has no running agents (`IDLE`) or an item makes no progress. Like undecided QUESTIONs, `IDLE` is resent only when its reasons change and at least `timing.remind` (default 15m) has elapsed; fluctuating machine capacity does not count as a change when other reasons already exist. Unhandled alerts follow normal reminder rules; once an agent starts or all work finishes, `IDLE` closes automatically.

For ad-hoc `-m` tasks whose worker was released with `sup release`, the task stays held. To end it as-is, the coordinator runs `sup close <task> "reason"`: no new worker is spawned, recorded resources (such as a demo intentionally left running) are not torn down, and `sup` reports what remains. Tasks with a running agent must be released first; issues and PRs do not use `sup close`—close them in the tracker instead.

Routine FYIs (PR opened, merged, review returned N findings) need no coordinator action, so they do not wake it up individually—every wakeup runs the coordinator with its growing conversation history:

- FYIs wait to piggyback on the next decision-needing message, or flush as a batch once the oldest FYI reaches `timing.fyi_batch` (default 30m).
- Actionable FYIs deliver immediately (all work done, coordinator restart, acceptance skipped, two workers colliding on a PR).
- FYI-only batches explicitly note that no reply, `sup ack`, or `sup status` is needed. Pending FYIs are visible in `sup inbox`.
- Setting `fyi_batch = "0"` restores immediate delivery for every FYI.

`sup` notifies **you** directly via herdr toast (re-notifying every 15 minutes until resolved) only for:

- Coordinator escalations (`sup escalate`): credentials, spending money, irreversible production operations, product direction. Escalated items pause while other work continues.
- Lesson proposals awaiting your decision (see [Learning from Past Incidents](roles.md#learning-from-past-incidents))—non-blocking, reminded once daily, and excluded from stalled-decision alerts.
- Decisions unanswered for more than 30 minutes.
- Coordinator stuck at an approval prompt.
- Missing coordinator.

herdr disables notifications by default (`[ui.toast] delivery = "off"`). To enable them, add to `~/.config/herdr/config.toml`:

```toml
[ui.toast]
delivery = "system"   # or "herdr" (in-window toast)
```

If notifications cannot be delivered, `sup status` warns you and `sup escalate` tells the coordinator to ask you directly in chat.

`sup` only delivers messages to the coordinator when it is idle, its screen has been quiet for a few seconds, and its input line is empty so you are not interrupted mid-sentence. Dim placeholder suggestions (ANSI dim) in claude's input box do not count as typing.
