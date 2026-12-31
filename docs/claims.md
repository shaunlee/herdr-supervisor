# Claims, multiple machines, and going offline

## Claims: solo and team workflows

sup claims every issue and PR itself, in code, before it starts an agent on it. Nothing depends on an agent remembering to.

- **Issue (coder).** Before starting a coder, sup assigns the issue to the logged-in account (`@me`) and posts a claim comment. If the assignment fails, the coder doesn't start and sup tries again later, in solo mode too. The visible part of the comment shows only the role, the session ID and the model. What other sup instances need to know (host, team, instance) sits in a hidden `<!-- sup-claim {...} -->` marker. The model at first comes from the launch settings (`--model`, `ANTHROPIC_MODEL`, claude's settings, or `default`); once the agent has answered, heartbeats and PR claims switch to the actual model ID from its session transcript.
- **PR (reviewer).** Before starting a reviewer, sup checks that the issue is not claimed by another sup. If the team has the issue on its list and nobody claimed it, sup claims it. Then it assigns the PR to itself and posts a claim comment that names the implementer's session. If any of this fails, the reviewer doesn't start and sup tries again later. A coder's `report pr` doesn't assign the PR; the reviewer claims it.
- **Release.** When an item is done, sup posts a release comment on the issue. Once its reviewer has left a PR, for whatever reason, sup edits the PR claim to `released`; that adds no comment.

For claude, sup passes `--session-id` with an ID it picked beforehand, so the claim comment carries the real session from the start. Other agent kinds use the session herdr reports.

Reviewers always run in a different session from the implementer. The tracker account may be the same, but every agent starts a fresh session, and arguments like `--resume` or `--continue` are rejected. When a reviewer reports `findings` or `merged`, sup checks that its session isn't one of the item's implementer sessions.

If two machines claim the same issue at the same time, the earlier claim wins and the other machine posts a release comment. `[policy] mode` sets how claims are treated:

| Situation | `solo` (default: one person, possibly multiple machines) | `team` (multiple people) |
|---|---|---|
| Issue assigned to someone else | Untouched; notifies coordinator | Untouched; notifies coordinator |
| Issue assigned to self, no sup claim | Dispatched normally | Dispatched normally |
| Claimed by another sup | Untouched | Untouched |

The sup that owns a claim edits its comment in place every 10 minutes as a heartbeat. A claim from another machine is never taken over automatically; the coordinator takes it over with `sup takeover <item> "reason"`, which also works for issues assigned to someone else. [Claim details](#claim-details) covers reconciliation, heartbeats, handovers and which claims are trusted.

## Claim details

### Reconciling claims

Every claim comment is checked against the local state when it is written. There are still gaps between writing and the network: the issue closes while the comment is on its way, `released` lands before `active`, the tracker refuses a write for a moment. So before it posts an `active` claim, sup records the issue in its state. On every reconcile while it is online and the tracker can be read, sup looks at each recorded issue it is no longer working on (finished, retired, closed, or now someone else's) and reads its claim comments. If the latest one from this machine still says `active`, sup posts `released`, reads it back on the next pass, and only then drops the issue from the list. Items still being worked on are left to their own heartbeats and completion; nothing is written while offline.

PR claims are settled the same way, by editing the claim comment itself. Only the reviewer's own comment is edited, and text written below the claim is kept. Older versions never released them, so an `active` claim on a PR says nothing about who works on it: only the claim on the issue counts.

### Heartbeats

While it runs, the sup that owns a claim edits its claim comment every 10 minutes (`timing.heartbeat`) with the time and the status: `working`, `held` or `waiting`. Editing creates no new comment and sends no notification. Other machines judge from the heartbeat whether the owner is still alive, so however long a test suite runs, the claim never looks abandoned while the heartbeat goes on.

### Handover

When an issue is claimed but no local agent is working on it, sup goes by the evidence:

- The claim is from this host, its process is gone (it isn't in the team registry), the login is the same, and there is no fresh `working` heartbeat: sup takes over by itself. The new claim records which claim it replaces, and the coordinator is told. If the daemon is still in the registry, even with an old timestamp (stuck on a slow tracker call, say), it is still alive and is judged by its heartbeat instead. sup can't see the registry of another OS user on the same machine, so claims from another login are never taken over by themselves.
- A `working` heartbeat that is still coming: left alone, even through hours of tests.
- A heartbeat that is still coming, but `held` or `waiting` for longer than `timing.stale_claim` (default 6h): goes to the coordinator.
- A heartbeat silent for longer than `timing.heartbeat_timeout` (default 45m): that machine or its daemon has most likely stopped; goes to the coordinator with the evidence. In `team` mode, for a claim by someone else, the coordinator is reminded to check with them first.
- Claims left by older versions, without heartbeats: judged by the claim time and the issue's last update against `stale_claim`.

A sup whose item was taken over with `sup takeover` checks the claims again every `timing.owner_check` (default 5m). Once it finds it has been replaced, it releases its agent and keeps the branch.

### Another sup's PRs and issues

A PR on a branch `sup/issue-N` belongs to the sup that holds the claim on issue N. While that claim is alive, sup neither adopts nor reviews the PR (`review_external_prs` included) and asks nothing about it. An issue of ours that depends on such an issue simply waits. Once the claim is released or its heartbeat stops, the coordinator is asked as usual. A PR on any other branch can't be matched to an issue, so it is always asked about.

Who holds an issue is read again whenever a PR shows up on its branch, every `timing.owner_check`, and right before a reviewer starts. If another sup turns out to hold it, a review that already runs is stopped too. While the claims can't be read, sup waits, and after three failed reads tells the coordinator once. A reviewer started by hand with `sup spawn reviewer --pr N` on a PR that isn't one of the team's own goes ahead regardless.

Turn on `review_external_prs` on one machine only. A PR whose issue nobody claimed, or that names no issue, has no claim to settle who reviews it: two machines with the setting on would both review it.

### Which claims are trusted

Anyone can post a `sup-claim` HTML comment on an issue, so sup trusts claims only from its own logged-in account, the issue's current assignee (being able to assign means having write access), and accounts listed in `[tracker] claim_authors`. Markers from anyone else are ignored, including ones that pretend to come from this instance or another one. When `whoami` fails, sup trusts only `claim_authors`, stops claiming new issues, and doesn't judge other claims until it knows its login. Heartbeat edits keep the reference to the claim they replaced, so a takeover isn't undone by the next heartbeat.

### Checks before dispatch

An issue assigned to someone else after it was queued isn't dispatched automatically (explicit commands like `sup spawn` and `sup takeover` still work). Claim comments are read in full, every page; if they can't all be read, sup makes no decision that round rather than judging from the first pages. After posting a claim, sup reads the comments back to confirm it won and to get the comment ID the heartbeats need, and only then starts the agent. If the read-back fails, dispatch waits, in solo mode too.

## Going offline and back online

### While offline

- Everything that needs the network stops: polling the tracker, claims and heartbeats, base sync, `whoami`, deleting remote branches, and dispatching new work (priority items and replacements included).
- Nobody gets disturbed: no nudges to agents, no stall alerts, no idle reminders, no deliveries to the coordinator, since the agents and the coordinator are offline too. Messages are still recorded and show in `sup inbox`.
- Reports that need the tracker (`pr`, `pushed`, `findings`, `merged`, and a `done` that closes an issue) are rejected, and the agent is told to keep what it wrote and send it again once online. Handoffs between agents wait in the pending queues.
- Local work goes on: polling agent status, dismissing known dialogs, closing panes. Removing worktrees may need `origin`, so it waits until sup is online; so do `cleaned` reports when claims are on, because they release claims on the tracker. Spawns under way are cancelled and dispatched again once online. Running agents aren't interrupted, so local builds and tests carry on.
- The offline state is saved in `state.json` and survives daemon restarts and hot upgrades. `sup status` shows `[OFFLINE since …]` and `sup ls` shows `(offline)`.
- An offline team doesn't hold machine-wide slots for work waiting to start, whatever its priority; agents it already runs still count toward `max_agents_total`.

### Coming back online

`sup online` does this, in order:

1. Checks that the tracker can be reached. If not, it stays offline and says why; `sup online --force` overrides this.
2. Resets the timers that ran while offline, so hours offline don't turn into stall alerts, nudges or notifications to you.
3. Runs `whoami` again and checks the claim on every item. Agents on items another machine took over in the meantime are released.
4. Refreshes the heartbeats. The daemon's routine checks and heartbeats stay paused meanwhile, to keep things in order.
5. From the moment step 2 saves "online", every item that still has agents running and whose ownership isn't confirmed yet is marked `owner check` until it is:
   - If the daemon restarts before the confirmation, the pending messages still wait. If the item's agents change during the check and the result no longer holds, the mark stays until the next routine check.
   - Workers on these items get their `pr`, `pushed`, `findings`, `merged`, `done` and `cleaned` reports rejected ("retry shortly"), so nothing closes an issue or moves an item forward too early.
   - sup holds back in the same way. It doesn't close issues, start cleanup, retire items or retry failed issue closes for them; it doesn't spawn replacement workers or reviewers, attach PRs from the item's branch, renew heartbeats, or send tasks to workers that are starting (the launch is cancelled and dispatched again after the confirmation).
   - Every tracker write checks the mark again right before writing (an assignment, a claim comment, each heartbeat), so an item that enters the check, or closes, halfway through a batch is never written to. A skipped heartbeat doesn't count and is written on the next cycle. A new agent's first task is checked again too, after it is built and before it is sent.
   - Routine checks still run when all agents on an item have left, so the check never gets stuck.
   - Idle agents the outage interrupted, which still owe a report, each get a prompt: the network is back, retry the commands or pushes that failed, and carry on. Agents that are busy, stuck at a dialog or waiting for the coordinator's answer get nothing. Neither do items whose ownership couldn't be checked (claims that can't be read, or `--force` while the tracker is still out of reach); they are left to the routine checks, and the summary says how many were skipped. Until a routine check confirms the ownership, agents on these items get no pending messages and no nudges, even the busy ones. The mark is saved in the state, so it survives a restart, and `sup status` shows it as `owner check`.
6. Resumes dispatch and delivers the messages that piled up for the coordinator.

Running `sup offline` while `sup online` is still waiting for the tracker cancels going online, and the repo stays offline. `sup resume` also brings the repo back online.
