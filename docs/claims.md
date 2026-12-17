# Claims, Multiple Machines, and Going Offline

## Claims: Solo and Team Workflows

Every issue and PR is explicitly claimed in code by `sup` before spawning an agent rather than relying on agents to remember:

- **Issue (coder)**: before starting a coder, `sup` assigns the issue to the logged-in account (`@me`) and posts a claim comment. If assignment fails, the coder does not start and retries later (in solo mode too). The visible text shows only the role, session ID, and model; machine metadata (host, team, instance) sits in a hidden `<!-- sup-claim {...} -->` marker for other `sup` instances. Initial model comes from launch config (`--model`, `ANTHROPIC_MODEL`, claude settings, or `default`); once the agent responds, heartbeats and PR claims update to the actual model ID from its session transcript.
- **PR (reviewer)**: before starting a reviewer, `sup` assigns the PR to itself and posts a claim comment naming the implementer's session. If assignment or commenting fails, the reviewer does not start and retries later. Reporting `report pr` does not assign the PR; the reviewer claims it.
- **Release**: when an item finishes, `sup` posts a release comment.

For claude, `sup` passes `--session-id` with a pre-generated ID so the claim comment carries the real session from the start. Other agent kinds use the session reported by herdr.

**Reviewers always run in a different session**: the tracker account may be the same, but every agent starts a fresh session—arguments like `--resume` or `--continue` are rejected. When a reviewer reports `findings` or `merged`, `sup` verifies its session is not in the item's list of implementer sessions.

If two machines claim the same issue simultaneously, the earliest claim wins and the loser posts a release comment. Controlled by `[policy] mode`:

| Situation | `solo` (default: one person, possibly multiple machines) | `team` (multiple people) |
|---|---|---|
| Issue assigned to someone else | Untouched; notifies coordinator | Untouched; notifies coordinator |
| Issue assigned to self, no `sup` claim | Dispatched normally | Dispatched normally |
| Claimed by another `sup` | Untouched | Untouched |

The owning `sup` edits its claim comment in place every 10 minutes as a heartbeat. Claims from another machine are never taken over automatically; the coordinator takes over via `sup takeover <item> "reason"` (which also works for issues assigned to someone else). See [Claim Details](#claim-details) for reconciliation, heartbeats, handovers, and trust rules.

## Claim Details

**Claim reconciliation**: every claim write checks local state first, but network races still exist (an issue closes mid-comment, `released` lands before `active`, transient tracker write errors). Before posting an active claim, `sup` records the issue in state. On every online reconcile where the tracker is readable, for any recorded issue we are no longer working on (finished, retired, closed, or owned elsewhere), `sup` reads back its claim comments: if our latest comment is still `active`, it posts `released`, then verifies on the next pass before removing the entry. Active items are managed by their own heartbeat and completion flow; nothing is written while offline.

**Heartbeats**: while running, the owning `sup` edits its claim comment in place every 10 minutes (`timing.heartbeat`) with the timestamp and status (`working`, `held`, or `waiting`). Editing creates no new comment and sends no notifications. Other machines rely on heartbeats to judge liveness, so long test suites never look abandoned while heartbeats continue.

**Handover**: when an issue is claimed with no local agent working on it, `sup` acts on evidence:

- Claim owned by this host, its process is gone (absent from the team registry), same login, and no fresh `working` heartbeat: automatic takeover. The new claim records which claim it supersedes and notifies the coordinator. If the daemon still appears in the registry—even with an old timestamp (e.g. blocked on a slow tracker call)—it is still alive and judged by heartbeat instead. Another OS user's registry is invisible, so claims from other logins are never auto-taken over.
- Active `working` heartbeat: untouched, even during multi-hour test runs.
- Alive `held` or `waiting` heartbeat older than `timing.stale_claim` (default 6h): sent to the coordinator.
- Heartbeat silent past `timing.heartbeat_timeout` (default 45m): that machine or daemon has likely stopped; sent to the coordinator with evidence. In `team` mode, claims by other people include a reminder to check with them first.
- Legacy claims without heartbeats: judged by claim time and issue update time against `stale_claim`.

A `sup` whose item was taken over via `sup takeover` re-checks claims every `timing.owner_check` (default 5m) and releases its local agent while keeping the branch once superseded.

**Trusted claims**: anyone can post a `sup-claim` HTML comment on an issue, so `sup` trusts claims only from our own logged-in account, the issue's current assignee (assignment implies write access), or accounts listed in `[tracker] claim_authors`. Markers from anyone else—even spoofing local or remote instance IDs—are ignored. When `whoami` fails, `sup` trusts only `claim_authors`, pauses claiming new issues, and defers judging foreign claims until login is known. Heartbeat edits preserve the superseded-claim reference so a takeover is not undone on the next heartbeat.

**Pre-dispatch re-check**: issues assigned to someone else after entering the queue are not auto-dispatched (explicit commands like `sup spawn` and `sup takeover` still apply). Claim comments are paginated completely; if comments cannot be read in full, `sup` defers judgment for that round rather than deciding from partial pages. After posting a claim, `sup` reads back comments to confirm it won and obtain the comment ID needed for heartbeats before starting the agent; read-back failure defers dispatch in solo mode as well.

## Going Offline and Back Online

While offline:

- All network operations stop: tracker polling, claims and heartbeats, base sync, `whoami`, remote branch deletion, and dispatching new work (including priority items and replacements).
- Zero noise: no agent nudges, no stall alerts, no idle reminders, and no coordinator deliveries (agents and coordinator are offline too). Messages are still recorded and visible in `sup inbox`.
- Tracker-dependent reports (`pr`, `pushed`, `findings`, `merged`, and issue-closing `done`) are rejected with instructions to keep the content and resend once online. Inter-agent handoffs wait in pending queues.
- Local work continues: agent state polling, auto-dismissing known dialogs, closing panes. Worktree removals (which may check `origin`) and `cleaned` reports when claims are enabled (which release tracker claims) wait until online. In-flight spawns cancel and re-dispatch once online. Running agents are not interrupted, so local builds and tests continue.
- Offline state persists in `state.json` across daemon restarts and hot upgrades. `sup status` shows `[OFFLINE since …]` and `sup ls` shows `(offline)`.
- Offline teams reserve no machine-wide slots for waiting work regardless of priority; their running agents still count toward `max_agents_total`.

`sup online` runs in order:

1. Verifies tracker reachability. If unreachable, stays offline and reports why; pass `sup online --force` to override.
2. Resets timers accumulated while offline so hours offline do not trigger stall alerts, nudges, or human notifications.
3. Re-runs `whoami` and verifies claims on every item. Items taken over by another machine while offline have their local agents released.
4. Refreshes heartbeats while routine daemon checks and heartbeats stay paused to keep ordering clean.
5. From the moment step 2 persists "online", every active item with unverified ownership is marked `owner check` until confirmed:
   - Daemon restarts before confirmation still hold pending messages. If an item's agents change during verification and invalidate the result, the mark stays for the next routine check.
   - Workers on unverified items have `pr`, `pushed`, `findings`, `merged`, `done`, and `cleaned` reports rejected ("retry shortly") so nothing closes issues or advances items prematurely.
   - `sup` itself likewise refrains from closing issues, entering cleanup, retiring items, retrying failed issue closes, spawning replacements or reviewers, adopting branch PRs, renewing heartbeats, or sending tasks to starting workers (cancelling launch and re-dispatching after confirmation).
   - Every tracker write re-checks this flag right before writing (assign, claim comment, each heartbeat) so items that enter verification or close mid-batch are never written; skipped heartbeats do not count and run on the next cycle. Newly built task prompts re-check right before delivery.
   - Routine checks still run when all agents on an item have exited so verification never deadlocks.
   - Idle agents interrupted by the outage (still owing a report) each get a prompt: network is back, retry failed commands/pushes and continue. Busy agents, dialog-blocked agents, and agents awaiting coordinator answers are skipped. Items whose ownership could not be verified (unreadable claims, or `--force` while still offline) are also skipped and reported in the summary; they keep `owner check` across restarts (`sup status` displays `owner check`), holding pending deliveries and nudges until routine checks confirm ownership.
6. Resumes dispatch and flushes queued coordinator messages.

Running `sup offline` while `sup online` is still waiting on the tracker cancels coming online and stays offline. `sup resume` also brings the repo back online.
