# The coordinator

## Starting the coordinator

`sup start` opens a coordinator tab and a daemon tab (see the [README](../README.md#quick-start)). If you are already chatting with claude in a pane, ask it to run `sup up` instead. That makes the agent in that pane the coordinator, starts the daemon, and prints the coordinator guide for it to read. If a daemon is already running, `sup up` switches it to the new coordinator, and reports success only once it has confirmed the switch. If a coordinator is already running in another pane, `sup up` refuses; stop that one, or talk to it in its pane.

Two things sup works out without configuration:

- The team name is the repo's directory name. If another repo on this machine already uses the name (two directories called `app`, say), sup appends a short hash of the path, such as `app-3fa2`. The names in use are recorded in `~/.local/state/sup/names/`, and a name is freed when its repo is deleted.
- Which herdr workspace new tabs go to. Right before it spawns an agent, sup asks herdr which workspace the coordinator is in. With no coordinator, it uses the daemon's workspace; with neither, it spawns nothing and tells you to run `sup start`. herdr reuses workspace and pane IDs, so sup never stores them.

## Restarting the coordinator (e.g. upgrading a coding agent)

Workers keep running while the coordinator is stopped. Opening PRs, reviewing, merging and cleaning up all go on under the daemon. Decisions that need the coordinator queue up, and sup tells you that messages are waiting.

`sup start` is idempotent. It never starts a second coordinator or a second daemon; a socket and a file lock make sure each repo has one daemon. After the coordinator exits, `sup start` reopens it in its original pane and resumes the previous conversation, without opening a new tab. For claude it passes `--resume <session>`. If the session has no conversation yet and can't be resumed, it starts a fresh one and tells you.

You can also restart it by hand. Exit claude in the coordinator's pane, upgrade it, and run `claude` in the same pane. The daemon recognizes it, gives it back its name and resumes delivering messages. Because herdr reuses pane IDs, sup identifies the coordinator by both the pane ID and herdr's terminal ID, and it only reattaches an unnamed agent that isn't a worker.

`sup coordinator restart [--upgrade]` leaves the restart to the daemon, which:

1. waits until the coordinator is idle and you have nothing typed in its input line;
2. sends `exit_command` so it exits (`/exit` for claude);
3. with `--upgrade`, runs the configured `upgrade_cmd` in its pane (`command claude update` by default for claude) and leaves the output on screen;
4. starts it again in the same pane and resumes the conversation.

While that runs, messages to the coordinator wait. If a new sup binary is installed in the meantime, the automatic upgrade waits until the restart is over, rather than stopping dispatch while it waits. If any step fails, sup tells you, including whether the coordinator is running at that point. The upgrade command comes only from the config, never from the IPC request, and workers can't run this command.

sup does the same by itself after a reboot or a herdr restart, because herdr brings the coordinator back without its role and permissions. It waits until the coordinator is idle and its input line is empty, then starts it again in the same pane with the same conversation. If you switched it to another conversation meanwhile, it is left alone. If only the pane's shell came back, `sup start` starts the coordinator there with its old conversation. A coordinator you quit yourself stays ended, and `herdr update --handoff` changes nothing.

If sup can't tell whether the coordinator was restarted, or it stays busy, sup leaves it running and tells you to run `sup coordinator restart`. If the coordinator has already exited and can't be started again, sup says so, and `sup start` picks it up in the same pane. `sup start` and a restart by the daemon never run at the same time.

Only coordinators started by `sup start` can be restarted this way. You started a coordinator registered with `sup up` yourself, so sup only reattaches it after you restart it by hand. Agents other than claude have no default `exit_command`; set one under `[agents.<kind>]` if you need it (untested).

## When sup contacts the coordinator vs. you

### What sup handles itself

- It dismisses dialogs it knows, such as claude's folder trust prompt. If the same dialog is still up after two tries, it stops and tells the coordinator.
- It nudges an agent that goes idle without reporting, up to twice. When a screen hasn't changed for `timing.stall` (default 45m), sup checks whether the CPU time used by the pane's process tree is still going up, so a long build or test run doesn't count as a stall.
- It respawns workers that exit unexpectedly, in their old worktree. If a checkout already exists at the agent's path, sup reuses it only when git confirms it is on the item's branch. On another branch, or when git can't read it, sup leaves it alone, fails the spawn and tells the coordinator.
- If sup doesn't know its code-host login yet (`whoami` failed) and an issue's `sup/<item>` branch already has an open PR, it neither claims the issue nor spawns a coder, because the PR might be its own. It tells the coordinator and retries `whoami` every minute before it claims the issue or treats the PR as external. If such a PR is adopted after a coder has started, sup tells the coder to use that PR.
- It keeps the local base branch (usually `main`) fast-forwarded to `origin` (see [Syncing the base branch](workflow.md#syncing-the-base-branch)).
- It notices early when a PR conflicts with the base branch (see [Merge conflicts](review.md#merge-conflicts)).

### What goes to the coordinator

Events that need judgment are collected into a `[supervisor]` message:

- Questions workers ask with `sup ask`.
- Dialogs sup doesn't recognize.
- Agents that stall or get stuck.
- Reviews that go past `max_review_rounds`.
- PRs closed without merging.
- External PRs that sup doesn't manage.
- Open issues that nothing will start (see [Every open issue is accounted for](workflow.md#every-open-issue-is-accounted-for)).

While a worker's question is open, its PR is not reviewed. sup starts no reviewer for it and releases one that is already on it. Once the coordinator runs `sup answer`, the answer may ask the worker to change the PR, so review waits until the worker pushes and reports `pushed`, or ends its turn without changes. `sup ack` lets review go ahead at once. `sup tell` doesn't settle the question, and neither does `sup unhold` after an escalation. With `auto_review = false`, sup asks the coordinator to start the review at that point. A reviewer that has already reported findings and waits for the fixes stays; it is released only if the fixes are pushed before the question is answered. A manual `sup spawn reviewer` is refused too, and the `HELD` column of `sup status` names the question it waits for. sup can't undo a merge that happened before the question was asked, so a worker that needs a human's sign-off before merging runs `sup ask` before `sup report pr`.

The coordinator acts through `sup answer`, `tell`, `keys`, `release` and `spawn`. sup also alerts it when unfinished work has no agent running (`IDLE`) and when an item makes no progress. Like the QUESTION about undecided issues, `IDLE` is sent again only when its reasons change, and no sooner than `timing.remind` (default 15m) after the last one. Machine capacity coming and going doesn't count as a change when there are other reasons. An alert nobody handles is reminded like any other message, and `IDLE` closes by itself once an agent starts or all the work is done.

When the worker of an ad-hoc `-m` task is released with `sup release`, the task stays held. To end it as it is, the coordinator runs `sup close <task> "reason"`. No new worker starts, the resources its worker recorded (a demo left running on purpose, for instance) are left alone, and sup reports what is still there. A task with an agent still running has to be released first. Issues and PRs don't use `sup close`; close them in the tracker.

### FYIs

FYIs such as "PR opened", "merged" or "review returned N findings" need nothing from the coordinator, so they don't wake it one by one. Every wakeup runs the coordinator over its whole conversation, which keeps getting longer.

- FYIs ride along with the next message that needs a decision, or go out as a batch once the oldest one is `timing.fyi_batch` (default 30m) old.
- FYIs that call for action go out at once: all work done, a coordinator restart, acceptance skipped, two workers on the same PR.
- A batch of FYIs alone says that it needs no reply, no `sup ack` and no `sup status`. Waiting FYIs show in `sup inbox`.
- `fyi_batch = "0"` delivers every FYI at once again.

### What comes to you

sup notifies you directly, with a herdr toast repeated every 15 minutes until it is dealt with, only for:

- Escalations from the coordinator (`sup escalate`): credentials, spending money, production operations that can't be undone, product direction. An escalated item pauses; other work goes on.
- Lesson proposals waiting for your decision (see [Learning from past incidents](roles.md#learning-from-past-incidents)). They block nothing, are reminded once a day, and don't count as stalled decisions.
- Decisions left unanswered for more than 30 minutes.
- The coordinator stuck at an approval prompt.
- A missing coordinator.

herdr ships with notifications off (`[ui.toast] delivery = "off"`). To turn them on, add this to `~/.config/herdr/config.toml`:

```toml
[ui.toast]
delivery = "system"   # or "herdr" (in-window toast)
```

If notifications can't be delivered, `sup status` warns you, and `sup escalate` tells the coordinator to ask you in the chat instead.

sup delivers a message to the coordinator only when it is idle, its screen has been quiet for a few seconds and its input line is empty, so it never cuts in while you are typing. The dim placeholder suggestions (ANSI dim) in claude's input box don't count as typing.
