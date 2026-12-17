# sup: Supervisor for herdr Agent Teams

Each repository gets one coordinator agent that talks to you. Actual work goes to worker agents—`coder`, `reviewer`, `writer`, `researcher`, `qa`, `designer`, `ux-audit`, and others—each running in a herdr pane, one tab per role. `sup` sits in the middle: it pulls issues from the tracker, decides how many agents to start based on CPU and memory, watches every agent's state, and routes decisions to the coordinator until every issue and PR is closed.

```
You ⇄ Coordinator (claude, coordinator tab)
          ⇅ sup answer / tell / spawn …     ⇅ [supervisor] message digest
      sup daemon ── herdr socket ── coder tab: dev-1 dev-2 …
          │                         reviewer tab: rev-1 …
          └─ gh / gt / glab / Jira   writer tab, researcher tab …
```

## Installation

```sh
scripts/build.sh                         # builds bin/sup with version YYMMDD.<git revision count>, e.g. 261124.11
ln -sf "$PWD/bin/sup" ~/.local/bin/sup   # workers invoke `sup` directly
```

`scripts/build.sh` stamps the version into the binary (the revision count is `git rev-list --count HEAD`) and swaps it in by writing to a temp file and renaming. A binary built directly with `go build` shows `dev-<content-hash>` instead.

It also builds `bin/sup-linux-amd64` and `bin/sup-linux-arm64` with the same version, for Linux machines and for WSL2 on Windows (there is no native Windows build). Copy the one for the machine there and install it the same way, by writing to a temp file and renaming.

Requires herdr 0.9.5+ and the CLI for your tracker: `gh` for GitHub, `gt` for Gitea, `glab` for GitLab. Jira uses its REST API and requires `JIRA_URL`, `JIRA_EMAIL`, and `JIRA_API_TOKEN`.

## Getting Started

Open a shell pane for the repo inside herdr:

```sh
sup init      # writes .supervisor/config.toml; tracker is detected from git remote
sup doctor    # checks tracker output, herdr, machine capacity, and PATH
sup start     # opens the coordinator tab (claude + role prompt) and supervisor tab (daemon)
```

If you are already chatting with claude in a pane, ask it to run `sup up`. That registers the agent in that pane as the coordinator, starts the daemon, and prints the coordinator guide for it to read. If a daemon is already running, `sup up` switches it to that coordinator and reports success only after confirming the switch. If a coordinator is already running in another pane, `sup up` refuses—stop the existing one or talk to it in its pane.

`sup` figures these out on its own without configuration:

- **Team name** comes from the repo's directory name. If another repo on this machine already uses that name (for example, two directories named `app`), `sup` appends a short hash of the path, such as `app-3fa2`. Name assignments live in `~/.local/state/sup/names/` and are freed when a repo is deleted.
- **Which herdr workspace gets new tabs**: right before spawning an agent, `sup` asks herdr which workspace holds the coordinator; if no coordinator is found, it uses the daemon's workspace; if neither exists, it skips spawning and notifies you to run `sup start`. herdr workspace and pane IDs get reused, so `sup` never persists them.

From there, either talk to the coordinator or open issues directly in your tracker.

### Restarting the Coordinator (e.g. Upgrading a Coding Agent)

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

## How an Issue Runs End-to-End

1. **Dispatch.** When a new issue arrives, labels pick the role: `docs`, `writing`, `blog` go to `writer`; `research` to `researcher`; `design`, `design-fix`, `ui`, `ux` to `designer`; `ux-audit` to `ux-audit`; everything else to `coder` (customizable via `[policy.role_by_label]`). A repo's own category labels (like `infra` or `app`) do not pick a role, so coordinators and workers add the role label alongside them when filing non-coder issues—creating the label first if missing, since some trackers silently drop unknown labels. Changing labels while an issue waits for its first worker updates the role; issues explicitly routed with `sup assign` or `sup spawn` ignore labels. Issues marked "blocked by" other issues (Gitea and GitHub dependencies) wait until those blockers close (see [Every Open Issue Is Accounted For](#every-open-issue-is-accounted-for)). `sup` claims the issue first (see [Claims: Solo and Team Workflows](#claims-solo-and-team-workflows)), creates an isolated worktree (`.supervisor/worktrees/<agent>`, branch `sup/issue-N`), splits a pane in the role's tab, starts the agent, and sends the task.
2. **Open PR.** After opening a PR, the worker runs `sup report pr --pr N`. `sup` verifies the PR with the tracker (see [PR Verification](#pr-verification)) and checks for conflicts against the base branch (see [Merge Conflicts](#merge-conflicts)), then spawns a reviewer. The reviewer gets a detached checkout of the PR head, and its task names the exact commit to review.
3. **Review.** The reviewer posts each finding as an inline comment starting with severity `[P0]`–`[P3]`, puts the round tally on the first line of the review summary, and runs `sup report findings` with the same tally and each finding's comment ID. `sup` checks every finding against the tracker (see [Review Report Verification](#review-report-verification)), then forwards the findings to the coder and notifies the coordinator. Scope is set by the issue (see [Review Scope](#review-scope)).
4. **Fix and re-review.** After fixing, the coder replies inline in each finding's thread and runs `sup report pushed`. The same reviewer handles the re-review and inspects only changes since the previous reviewed commit (see [Re-reviews](#re-reviews)).
5. **Merge.** With no findings left, the reviewer merges pinned to the reviewed commit, closes the issue, cleans up its own test resources, and runs `sup report merged`. `sup` verifies the merge with the tracker (see [Merge Verification](#merge-verification)) and tells the coder to clean up.
6. **Cleanup.** The coder tears down dev and test resources and runs `sup report cleaned`. `sup` closes both panes, removes the worktree and local branch according to [Removing Worktrees (attic)](#removing-worktrees-attic), and deletes the merged remote `sup/<item>` branch on `origin`.

When a handoff message (forwarding findings to a coder, notifying a reviewer of a push) cannot be delivered—for example because the agent is stuck at a prompt—`sup` queues it on that agent's pending queue and retries automatically. The report reply notes that handoff was deferred.

The `sup/<item>` branch serves three purposes: coders stay isolated from each other; after a daemon restart, `sup` uses the branch name to reconnect an item to its PR (still verifying same-repo and own-account); and cleanup only ever touches `sup/` branches so your own branches are never deleted.

`coder`, `writer`, and `designer` follow the PR flow and cannot finish an issue with `sup report done`. Only non-PR roles (`researcher`, `ux-audit`) and ad-hoc `-m` tasks that do not change the repo may use `done`. A coder fixing an existing PR always gets that PR's branch containing the PR head commit; if the PR cannot be found or comes from a fork (pushing to a fork branch is not possible here), the item is held and the coordinator is told why.

### Every Open Issue Is Accounted For

Every open issue is worked on, closed, or explicitly set aside. On each sync, `sup` classifies every open issue, and `sup status` lists every unworked issue with its reason:

| Status | Meaning | What `sup` does |
|---|---|---|
| Queued | Waiting for a slot | Dispatches as soon as a slot opens |
| Waiting on deps | Marked "blocked by" still-open issues | Dispatches once all blockers close |
| Parked | Has `backlog`, `wontfix`, or `sup:skip`; or a previously worked issue that is held with no active agent and no PR | Never dispatches or reminds; listed only in the "no work left" notice; prior work stays intact |
| Waiting | Has `blocked` or `question`, or waits on an issue in another repo | Does not dispatch; escalates to coordinator after `timing.wait_label` (default 7d) |
| Not ours | Opened by someone outside `tracker.authors`, assigned to someone else, or claimed by another `sup` | Does not dispatch or remind |
| Undecided | Filtered out by `include_labels`, held past `timing.stale_claim` (default 6h), unreadable dependencies, waiting on an issue nobody will work on, or in a dependency cycle | Sends to the coordinator |

Undecided issues are bundled into one QUESTION for the coordinator, listing each reason and what will unblock it; the message is resent only when the list changes. The coordinator decides each one: unblock it (e.g. add an `include_labels` label), close it with a reason, or label it `backlog` for later. Newly opened issues get a 10-minute grace period so the author has time to add labels. If an issue must wait on another, the coordinator records the dependency (`gt issue edit N --add-blocked-by M`) and unblocks it right away—`sup` holds dispatch until the blockers close, without asking again. Because the coordinator only acts when prompted, answers like "I'll label it once X finishes" never happen; both the QUESTION and the coordinator role instruct it not to answer that way.

Dependencies are read lazily at dispatch time: `sup` reads them in dispatch order and stops once open slots are filled, so calls scale with dispatches rather than total issues. Known blocked issues are re-read only when a blocker disappears from the open list (plus once per hour, or every 15 minutes for cross-repo blockers). An issue whose dependencies fail to read is not dispatched, and goes to the coordinator after 3 consecutive failures. If dependency reads fail repo-wide (old CLI, unsupported server, disabled issue dependencies, insufficient token scope), dispatch does not stop: when one issue fails, `sup` re-reads a previously readable control issue. If the control succeeds, the failure is local to that issue; if the control also fails for over 2 minutes (filtering out brief blips), `sup` treats it as a tracker-wide issue. With no prior readable control, 3 distinct failing issues in a row (or all issues if fewer than 3) trigger the same fallback. Once marked tracker-wide, `sup` dispatches normally for an hour without waiting on unreadable dependencies, notifies the coordinator once with the error, and retries hourly. Previously known waits remain in effect until their blockers leave the open list. If the CLI explicitly reports that the dependency field is unsupported, fallback happens immediately. Issues started manually with `sup spawn <role> --issue N` bypass dependency waits.

Issue-filing agents and the coordinator are instructed to mark dependencies with "blocked by" (`gt issue create --blocked-by N`, `gh issue create --blocked-by N`) rather than withholding labels. GitLab and Jira do not read dependencies yet.

The same applies when a worker discovers mid-task that it must wait for another issue: it marks "blocked by", reports `failed`, and the coordinator releases it with `sup release`. `sup` immediately reads dependencies—if any blocker is open, the issue moves to waiting instead of being held; once blockers close, a new worker resumes from the same branch and is told what the previous worker waited on and to merge the base branch in. Already-held issues and issues started via `sup spawn --issue` stay held on release as before. Before spawning a replacement for a pre-PR worker that exited or was released, `sup` re-reads dependencies in case blockers were added meanwhile.

A worker that reports `failed` waits for instructions until the coordinator runs `sup tell` or `sup release`; running only `sup ack` on the FAILED message prompts a reminder that the worker is still waiting. If an item is held while its worker is waiting like this, `sup` reports STALLED. Holding an item in that state also releases the worker (preserving its worktree for the next one); actively working workers are unaffected by `hold`. Releasing a worker closes any delivered FAILED message from it; undelivered ones stay open so the reason is not lost.

`sup` sends the "no work left" notice (listing remaining open issues) only when every open issue is parked, waiting, or not ours, and no active items or open PRs remain. It says "all issues and PRs are closed" only when zero open issues remain.

Setting `exclude_labels` replaces the default list; include `backlog` there if you want `backlog` to park issues.

## Test Scope and Coverage

- Tests run incrementally by default: new and changed tests, touched packages and their direct dependents, and e2e tests for changed flows. Full test suites can take hours and tie up resources needed by other agents, so workers never choose to run them on their own.
- Full test suites run when wrapping up a phase (e.g. the last issue of a milestone, a release) or when explicitly requested, in two ways:
  - add a label listed in `[policy] full_test_labels` (defaults: `full-test`, `release`, `milestone`);
  - or run `sup tests <item> full "reason"` from the coordinator. `sup tests <item> incremental` forces incremental even if a full-test label is present; `sup tests <item> auto` clears the manual override and follows labels again.
- `sup` writes the test scope into each task. If scope changes mid-task, `sup` immediately notifies the active coder and reviewer (queuing the message if the agent is stuck at a dialog). Label state and manual overrides are stored separately; manual overrides win and label edits never clobber them. Issues beyond the list limit or started via `sup spawn` still have their labels read.
- Coverage: new and changed code must meet `[policy] coverage_target` (default 90%) unit-test line coverage, covering new branches and error paths. Every added or changed user-visible flow requires e2e tests covering the happy path and main failure cases.
- Coders state in the PR body which tests ran and the coverage of changed code. Reviewers measure independently; missing target coverage, untested branches, or missing e2e tests count as findings (`[P2]`, or `[P1]` for risky areas like security, data, billing, or concurrency).

## Concurrency Limits

- `max_agents` is the per-repo cap and applies only to starting new issues. Reviewers and replacement workers are exempt so waiting coders cannot fill every slot and deadlock reviews. When a new PR opens, reviewers are prioritized ahead of new issues to finish in-flight work and free resources.
- Per-role caps are set with `[roles.<role>] max_agents`, e.g. `[roles.reviewer] max_agents = 2`. They cap all concurrent agents of that role, including reviewers and replacements; unset or `0` means unlimited. `[roles.default]` `max_agents` is not inherited by individual roles. `sup status` prints a `roles:` line with active count, cap, and queued count per role (e.g. `coder 2/2 (1 waiting) · writer 1 (no cap)`), including capped roles currently at 0. When a role is full, its items simply wait without consuming other roles' slots or triggering stall alerts. One exception: if an item's coder is gone (pane closed or parked) while its reviewer is waiting for fixes, the replacement coder may exceed the cap to avoid mutual deadlock.
- Machine-wide `max_agents_total` caps agents across all repos (see [Multiple Repos: Machine-Wide Config and sup ls](#multiple-repos-machine-wide-config-and-sup-ls)). When set very low (e.g. `1`), a coder waiting for review would block the reviewer from starting. `sup` breaks the deadlock by parking the idle agent on that item:
  - if a reviewer is blocked by the total cap, `sup` closes the waiting coder first; if a coder returning for fixes is blocked, it closes the waiting reviewer first. The branch worktree stays intact, and a fresh agent picks it up when its turn comes.
  - Cleanup still belongs to a parked coder: once the PR merges (or is merged externally or retired), the item enters cleanup and spawns a coder on the same worktree rather than marking done immediately.
  - If replacement dispatch is delayed by slot limits, the cleanup state persists until the new coder starts. If the PR merges while the coder is starting, its first prompt is cleanup (re-read just before sending); if it merges after the first prompt is sent, `sup` follows up with cleanup instructions.
  - Only `max_agents_total` triggers parking; CPU/memory pressure simply waits.
- Machine resource checks apply to every agent, reviewers included. Before starting an agent, `sup` acquires a machine-wide lock (`~/.local/state/sup/capacity.json`) and re-samples CPU load and memory. Any agent launched by any `sup` on the machine in the last 90 seconds is charged its estimated footprint (`agent_mem_mb` RAM and `0.5` load) because newly started agents have not grown to steady-state usage yet. Exceeding `max_load` or `max_mem` defers the launch to the next cycle without holding the item. If waiting lasts too long, the watchdog alerts the coordinator, and `sup status` shows the blocking reason.

## Acceptance Testing (qa)

The `qa` role runs acceptance checks on the merged codebase rather than a single PR. Working in a detached checkout of `origin/<base>`, it checks every issue's requirements, runs the full unit and e2e test suites, exercises every flow as a user, and checks docs against actual behavior. `qa` never edits code—each problem becomes a new issue titled `QA: ...` for the team to fix normally.

Instead of tackling the whole scope in one pass, `qa` plans first and executes step by step:

1. Lists all issues in scope and groups them by flow into roughly one-hour steps, plus one step for the full test suite. Each step records its issues, verification method, and time limit in `.supervisor/run/<agent>-acceptance-plan.md`.
2. Works one step at a time: reads only that step's issue details, verifies only that group, writes results to the report, and reports `sup report progress` (logged to `daemon.log`). If a `qa` agent exits mid-run, the replacement resumes from the saved plan and report.
3. Stops any step that runs past its time limit, records what was unchecked, and moves on. Unchecked requirements never count as passed; if unchecked items remain after all steps, `qa` asks the coordinator via `sup ask` whether to keep checking or report as-is.
4. Files issues, finishes the report, and reports completion.

Acceptance runs in two modes:

- **Milestone acceptance**: starts automatically when every issue in a milestone finishes, covering all issues in that milestone. Blocking problems are filed into the same milestone, so finishing them triggers another round that first re-checks prior failures and affected flows.
- **Full acceptance**: starts automatically when the repo has zero open issues (including issues outside the team's filters) and zero active items, covering every issue in the repo (including closed ones). Follow-up issues filed by `qa` trigger another round once fixed. When all issues finish, milestone acceptance runs first, then full acceptance; the "all done" notice waits until full acceptance passes.

Manual triggers: `sup spawn qa --milestone <title>` and `sup spawn qa --all` (optionally with `-m "..."` for extra instructions). Configured by `[policy] qa_milestones`, `qa_full` (both on by default), and `qa_max_rounds`. See [Acceptance Rules](#acceptance-rules) for trigger rules, report format, and multi-machine behavior.

## Design and UX Scoring (designer, ux-audit)

Both roles score interfaces against Nielsen's 10 usability heuristics (NN/g) plus accessibility (WCAG 2.2 AA), responsiveness, empty/loading/error states, and visual consistency:

- Every finding cites the violated heuristic and uses Nielsen's severity scale: `0` not a problem, `1` cosmetic, `2` minor, `3` major, `4` catastrophe.
- Every finding includes screenshots as evidence, stored in `.supervisor/run/<agent>-shots/`. Web UIs are captured with a headless browser (the project's Playwright, or `npx playwright` otherwise) at `390`, `768`, and `1440` widths; native/mobile apps use simulators or emulators. Screens that cannot be captured are recorded as "not checked" and never scored from code. Screenshots are embedded as images on filed issues; when an item finishes, `sup` deletes local copies confirmed to exist on the tracker (see resource cleanup below) and keeps the rest. Agents are told never to delete or clear this directory—each new round writes to a new subdirectory (`before/`, `after/`, `round-2/`, etc.) so old links stay valid and agents never stall on `rm` approval prompts.
- A summary table tallies finding counts and maximum severity per heuristic along with the reviewed commit so scores can be compared across runs.

Division of work:

- **designer** designs and implements UI changes via PR and review, just like a coder. It scores before and after, attaching both screenshots and score tables to the PR. It follows the project's design system (`DESIGN.md`, design tokens, component library) and avoids unrequested style changes; if no design system exists yet, it documents the existing one in `DESIGN.md` first. When changes require business logic, API, or data updates, it files issues for a coder instead of editing them itself.
- **Human picks the direction first**: a designer does not build straight to merge on its own judgment:
  1. The first designer captures current screens (`before`), produces 2–3 direction mockups (saved in `.supervisor/run/<agent>-shots/`, which persists past release), posts them as images on the issue, reports `sup report options`, and is released so it holds no slot. Its worktree must stay clean so the implementing designer starts clean.
  2. The item enters `choosing` (`sup status` shows `choosing`). `sup` notifies you and sends the coordinator a `PICK A DESIGN DIRECTION` message. Because this requires a human decision, follow-up reminders go to you rather than pestering the coordinator (unless notifications cannot be delivered, in which case the coordinator reminds you in chat). When notifications work, `sup ls` counts it under human decisions. Claim heartbeats report `choosing` so other machines do not treat it as abandoned.
  3. After reviewing the images on the issue, tell the coordinator your choice, and it runs `sup pick <item> "pick B, make the logo smaller"` to dispatch a new designer on that direction, or `sup pick <item> --again "too busy, make it simpler"` to generate fresh options with your feedback. To keep the current design, close the issue (and any open PR). Coordinator instructions forbid it from picking on your behalf, and `sup answer`, `sup ack`, and `sup unhold` cannot close this message (`sup` cannot tell whether you or the coordinator typed `sup pick`, so that boundary relies on instructions).
  4. The implementing designer inspects the chosen mockup, posts your chosen direction as a comment on the issue for the record, implements it, and opens a PR with before/after images and paths. The reviewer compares the `after` screenshots against your chosen direction and rejects mismatches as `[P1]`. Feedback from `--again` is likewise commented onto the issue or PR by the incoming designer. `sup` itself never posts comments on the tracker.

  No reviewer is spawned before a direction is picked, so unapproved designs cannot merge: if a designer opens a PR without options, or a PR is adopted or predates this feature, `sup` pauses and treats that PR's before/after as the sole option for you to decide (`--again` sends a designer to revise that PR). PRs already in review before this feature shipped are unaffected. An unpicked design PR left open after its item closes is never reviewed as an external PR even when `review_external_prs` is enabled; instead `sup` asks the coordinator to close it. Ad-hoc tasks via `sup spawn designer -m` have no issue for posting options and skip this gate. Reopening a completed issue restarts direction selection. For small fixes that do not need options, add the `design-fix` label (`ux-audit` adds it automatically for severity 1–2 findings) or run `sup pick <item> "implement as described"` before dispatch; the designer implements directly and the reviewer checks against the issue text (not recorded as a human-picked direction). The `design-fix` label only takes effect before initial dispatch—adding it after options start is ignored so an agent cannot bypass selection—and is omitted from the role-label table shown to agents so other agents do not casually apply it. Controlled by `[roles.<role>] pick_direction` (default `true` for `designer`, `false` for other PR roles; can also be enabled on `writer` or `coder`).

  Hosting images on the tracker lets you review from any device: on Gitea, `gt issue attachment upload` uploads attachments that render inline in comments and PR bodies (using Gitea's configured `ROOT_URL`); GitHub's `gh` cannot upload images, so the designer creates a scratch worktree (`$SUP_SCRATCH/shots-wt`), pushes images to a separate branch `sup-shots/<item>`, links to them, and removes that worktree with `git worktree remove` so the next designer can check out the branch (untested; that branch is not auto-deleted). Other trackers have no verified upload path and list local paths only.
- **ux-audit** scores the UI on a detached checkout of the base branch without changing code. Open an issue labelled `ux-audit` naming the screens/flows (or the whole product), or run `sup spawn ux-audit -m "scope"`. Like `qa`, it plans first and executes step by step, writing its report to `.supervisor/run/<agent>-ux-audit.md`. Issue filing rules:
  - severity 2+: one `UX: ` issue per finding;
  - severity 1: grouped into one issue per screen;
  - UI-only fixes go to `designer`: severity 1–2 get `design-fix` (explicit fix, skips options), severity 3–4 get `design` (requires direction selection). Logic/API/data fixes get no role label and go to `coder`.

**Skills**: if the user or project has `ui-ux-pro-max` or `impeccable` installed, both roles use them first, then other design skills; with none installed, they follow the built-in checklist using the same scoring format.

**Image models**: when mockups or assets need an image model and none is configured, the agent finishes everything else first, then uses `sup ask` to ask you via the coordinator. API keys are never written into the repo, PRs, issues, or reports.

**Model defaults**: on claude, `designer` and `ux-audit` default to `opus` instead of `[roles.default]`'s model, inherit `[roles.default]`'s `effort` (or `high` if unset), and strip `--disable-slash-commands` from inherited `[roles.default]` args so they still see installed skills. Explicit `model`, `effort`, or `args` under `[roles.designer]` or `[roles.ux-audit]` override these defaults; none of these defaults apply to non-claude agents.

## Learning from Past Incidents

`sup` records trouble it observes directly and periodically distills lesson proposals; only lessons you approve are given to future agents. No setup is needed.

**What is recorded**: facts observed by `sup`, not agent self-reports. One entry per incident kind per item, incrementing a counter on repeats:

- rejected reports (excluding rejections caused by being offline, pending ownership checks, or temporary inability to read PR state; other tracker-read rejections are currently still recorded for `retro` to judge)
- review findings at `P0` or `P1`
- reviews reaching a third round
- agents exiting unexpectedly or reporting `failed`
- coordinator holds (`sup hold`) or human escalations (`sup escalate`)
- PRs merged with unreviewed commits

Items that finish cleanly record nothing.

**When `retro` runs**: once 3 items have had incidents since the last run, or any incident is at least a week old since the last run (or since the earliest fact on the first run), `sup` spawns a `retro` agent. Runs are spaced at least one day apart, pause while you have unanswered proposals, and respect `auto_dispatch = false` and `sup pause`. `retro` inspects code, issues, and PRs on a detached base checkout without changing anything, and writes proposals. Coordinators cannot spawn or assign `retro` manually. `retro` never blocks anything: if it reports `failed`, is released/held, or dies again after one respawn, the run ends cleanly and its facts stay available for the next run (at least a day later).

**Proposal rules** (checked by `sup`; invalid submissions are sent back to `retro`):

- One concrete, one-line instruction per role, at most 400 characters, naming the command, file, or check that prevents the failure. Vague advice like "be careful" is disallowed (enforced via `retro`'s prompt).
- Every proposal must cite specific items from `sup`'s recorded facts. New lessons require at least 2 distinct items—except severe events like merging unreviewed commits, which may be proposed after 1 occurrence (marked as occurring once).
- At most 8 lessons per role. When a role is full, a new proposal must name which existing lessons it merges or replaces.
- At most 6 proposals per run (zero is valid).
- `retro` reviews existing lessons and proposes rewrites or removals when cited files/commands no longer exist, contradict facts, or failed to stop recurring incidents.
- Problems caused by `sup` itself (its checks, prompts, or timing) are not turned into agent lessons; they are listed separately for the coordinator to relay to you, requiring no answer.

**Your part**: on a `LESSONS TO KEEP?` message, the coordinator presents each proposal and rationale while `sup` notifies you. Reply naturally ("keep 1 and 3", "reword #2 to ...", "drop all") and the coordinator runs `sup lessons keep 1 3`, `sup lessons keep 2 -m "your wording"`, or `sup lessons reject ...`. Coordinator instructions forbid deciding for you, and `sup answer` / `sup ack` cannot close the message (again, `sup` relies on instructions since it cannot tell who ran `sup lessons`). Unanswered proposals wait indefinitely without taking effect or blocking work; `sup` reminds you once a day without nudging the coordinator (falling back to daily coordinator reminders if notifications fail). To view or remove kept lessons, ask the coordinator (`sup lessons`, `sup lessons remove L3`). Removing a lesson also withdraws pending proposals to rewrite or drop it.

**Who receives them**: new agents get their role's kept lessons appended to their task prompt. Running agents are not retroactively updated.

**Storage**: `.supervisor/lessons.json` inside `sup`'s own directory. Project files (`CLAUDE.md`, `AGENTS.md`, etc.) are never modified. Because `.supervisor/` is untracked, each machine learns independently.

## When sup Contacts the Coordinator vs. You

`sup` handles routine recovery on its own:

- Dismisses known dialogs (such as claude's folder trust prompt). If the same dialog stays up after two attempts, it stops trying and alerts the coordinator.
- Nudges an agent up to twice if it goes idle without reporting. When a screen is unchanged past `timing.stall` (default 45m), `sup` checks whether cumulative CPU time across the pane's process tree is still rising—active builds or test runs do not trigger stall alerts.
- Respawns workers that exit unexpectedly, reusing their worktree. If a checkout already exists at the agent's path, `sup` only reuses it when git confirms it is on the item's branch; if it is on another branch (or unreadable), `sup` leaves it untouched, fails the spawn, and notifies the coordinator.
- If `sup` does not yet know its code-host login (`whoami` failed) and an issue's `sup/<item>` branch already has an open PR, `sup` neither claims the issue nor spawns a coder (it might be our own PR). It notifies the coordinator and retries `whoami` every minute before claiming or treating the PR as external. If a PR is adopted after a coder already started, `sup` tells the coder to reuse that PR.
- Keeps the local base branch (usually `main`) fast-forwarded to `origin` (see [Syncing the Base Branch](#syncing-the-base-branch)).
- Catches PR conflicts against the base branch early (see [Merge Conflicts](#merge-conflicts)).

Events requiring coordinator judgment are batched into a `[supervisor]` message:

- Worker questions via `sup ask`. While a worker's question is open, its PR is not reviewed: `sup` will not spawn a reviewer, and an active reviewer on that PR is released. After `sup answer`, the answer may ask the worker to update the PR, so review waits until the worker pushes and reports `pushed` or finishes its turn with no changes; `sup ack` unblocks review immediately (`sup tell` does not settle the question, nor does `sup unhold` after an escalation; with `auto_review = false`, `sup` asks the coordinator to start review at that point). A reviewer already waiting for fixes stays until a push arrives before the question is answered. Manual `sup spawn reviewer` is also refused, and `sup status`'s `HELD` column names the waiting question. Because `sup` cannot stop a review that merged before a question was asked, workers needing human sign-off before merge run `sup ask` before `sup report pr`.
- Unrecognized dialogs
- Stalled or stuck agents
- Reviews exceeding `max_review_rounds`
- PRs closed without merging
- External PRs not managed by `sup`
- Open issues that nothing will start (see [Every Open Issue Is Accounted For](#every-open-issue-is-accounted-for))

The coordinator acts through `sup answer`, `tell`, `keys`, `release`, and `spawn`. `sup` also alerts the coordinator when unfinished work has no running agents (`IDLE`) or an item makes no progress. Like undecided QUESTIONs, `IDLE` is resent only when its reasons change and at least `timing.remind` (default 15m) has elapsed; fluctuating machine capacity does not count as a change when other reasons already exist. Unhandled alerts follow normal reminder rules; once an agent starts or all work finishes, `IDLE` closes automatically.

For ad-hoc `-m` tasks whose worker was released with `sup release`, the task stays held. To end it as-is, the coordinator runs `sup close <task> "reason"`: no new worker is spawned, recorded resources (such as a demo intentionally left running) are not torn down, and `sup` reports what remains. Tasks with a running agent must be released first; issues and PRs do not use `sup close`—close them in the tracker instead.

Routine FYIs (PR opened, merged, review returned N findings) need no coordinator action, so they do not wake it up individually—every wakeup runs the coordinator with its growing conversation history:

- FYIs wait to piggyback on the next decision-needing message, or flush as a batch once the oldest FYI reaches `timing.fyi_batch` (default 30m).
- Actionable FYIs deliver immediately (all work done, coordinator restart, acceptance skipped, two workers colliding on a PR).
- FYI-only batches explicitly note that no reply, `sup ack`, or `sup status` is needed. Pending FYIs are visible in `sup inbox`.
- Setting `fyi_batch = "0"` restores immediate delivery for every FYI.

`sup` notifies **you** directly via herdr toast (re-notifying every 15 minutes until resolved) only for:

- Coordinator escalations (`sup escalate`): credentials, spending money, irreversible production operations, product direction. Escalated items pause while other work continues.
- Lesson proposals awaiting your decision (see [Learning from Past Incidents](#learning-from-past-incidents))—non-blocking, reminded once daily, and excluded from stalled-decision alerts.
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

## Commands

**Setup and management** (run inside the repo):

| Command | Purpose |
|---|---|
| `sup init [--tracker auto\|github\|gitea\|gitlab\|jira\|none]` | Write `.supervisor/config.toml`; `--print-defaults` prints all defaults |
| `sup init --global` | Write machine-wide config `~/.config/sup/config.toml` |
| `sup start` / `sup up` | Open coordinator and daemon / register the agent in the current pane as coordinator |
| `sup coordinator restart [--upgrade]` | See [Restarting the Coordinator](#restarting-the-coordinator-eg-upgrading-a-coding-agent) |
| `sup down` | Stop the daemon while leaving workers running |
| `sup daemon` | Run the daemon in the foreground |
| `sup guide` | Print the coordinator role instructions |
| `sup doctor` | Check tracker CLI output, herdr, capacity, and `PATH` |
| `sup ls [--json]` | List all teams on this machine (works outside any repo) |
| `sup version` / `sup upgrade` / `sup reload` | See [Upgrading sup (Hot Upgrade)](#upgrading-sup-hot-upgrade) |
| `sup roles [export]` | List resolved role configs / copy built-in role files to `.supervisor/roles/` |

**Coordinator**: `sup status [--json]`, `inbox [--json]`, `answer <id> "…"`, `tell <agent> "…"`, `keys <agent> down enter`, `read <agent> [--lines N]`, `spawn <role> --issue N | --pr N | -m "task" [--keep]`, `assign <N> <role>`, `hold <item> ["reason"]`, `unhold <item>`, `pick <item> "human choice" [--again]`, `lessons [keep <n>… [-m "human wording"] | reject <n>… | remove <L-id>…]`, `release <agent>`, `close <task> ["reason"]`, `ack <id>`, `escalate <id|item> "…"`, `pause`/`resume`, `kick`, `takeover <item> "reason"`, `tests <item> full|incremental|auto`. `sup pause` only stops dispatching new items; active work continues.

**Worker**: `sup report pr --pr N [-m "…" | -F file]` (`--pr` is required for `pr`), `sup report <pushed|findings|merged|cleaned|done|options|progress|failed> [--pr N] [-m "…" | -F file]`, `sup ask "…"`. Use `sup ask` when you need a human decision or review (such as a screenshot page) and work waits for the answer; `progress` only writes to `daemon.log` and notifies nobody—except when `sup` is not expecting a report from that worker (e.g. its PR is waiting for review), in which case `progress` is forwarded as a question to the coordinator and the answer is sent back. For multi-line text or text containing backticks, `$`, or quotes, pass `-F file` (`-F -` reads stdin) to avoid shell expansion.

**Offline: `sup offline` / `sup online [--force]`.** Run `sup offline` before taking your laptop off the network (or closing the lid), and `sup online` once connectivity returns. Both apply to all running teams on this machine by default; `--repo DIR` targets a single repo. Network operations pause quietly while offline, and `sup online` re-verifies ownership before resuming agents. See [Going Offline and Back Online](#going-offline-and-back-online).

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

## Upgrading sup (Hot Upgrade)

Rebuilding the binary automatically upgrades all running daemons:

1. Every 2 seconds the daemon checks its own executable.
2. Once the file changes and stays stable for at least 3 seconds, it runs `sup version` to verify the new binary executes and query supported handoff capabilities.
3. If supported, it runs `sup daemon --check` with the new binary, loading the repo's config, role files (including templates), tracker, and state without starting anything. If the check fails, it stays on the old binary and notifies the coordinator.
4. It stops launching new agents, waits for in-flight spawns to finish, and saves state.
5. It replaces itself in place via `exec`, keeping the same PID and herdr pane. When the new binary supports lock handoff, the single-instance file lock passes across `exec` with no gap for a second daemon; downgrading to an older binary falls back to re-acquiring the lock. The new daemon reloads state and continues managing running workers.

Broken binaries are skipped and logged while the old daemon keeps running. Set `auto_upgrade = false` to manage upgrades manually.

**Always deploy by writing to a temp file and renaming**, e.g. `scripts/build.sh` or `cp sup ~/.local/bin/sup.new && mv -f ~/.local/bin/sup.new ~/.local/bin/sup`. On macOS, overwriting a running executable in place with `cp` causes the kernel to kill subsequent execs (`killed`, exit 137), and auto-upgrade fails with `new sup binary rejected: ... signal: killed`. Reinstall with rename and run `sup upgrade` to recover.

- `sup version`: prints the binary version, e.g. `sup 261124.11`.
- `sup upgrade`: triggers upgrades across all running teams, printing lines like `app  261124.10 -> 261124.11`. Identity is determined by binary content hash, not version string.
- `sup reload`: reloads config and role files for the current repo.

Running agents keep the role instructions they started with; new agents receive the updated ones. The coordinator likewise picks up updated instructions on restart.

## Configuration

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

### Coding Agents, Models, and Thinking Levels

`[roles.<role>]` selects the coding agent, model, and thinking level per role. `[roles.default]` applies to all agents including the coordinator; `[roles.coordinator]` and role names (`coder`, `reviewer`, `writer`, `researcher`, `qa`, `designer`, `ux-audit`, `retro`, or custom roles) override it. `designer` and `ux-audit` have their own defaults—see [Design and UX Scoring (designer, ux-audit)](#design-and-ux-scoring-designer-ux-audit).

- `agent`: any agent kind herdr can start, e.g. `claude`, `codex`, `pi`, `agy`, `grok`, `gemini`, `opencode`, `amp`, `copilot` (full list in `herdr agent start --help`).
- `model`: model identifier passed to that CLI. For `pi`, qualify ambiguous names across providers such as `anthropic/claude-haiku-5-5`.
- `effort`: thinking level (`low`, `medium`, `high`, `xhigh`, `max`, depending on CLI).
- `max_agents`: concurrent cap for this role (`0` or unset = unlimited; see [Concurrency Limits](#concurrency-limits)). Not inherited from `[roles.default]`.
- `pick_direction`: require human direction selection before implementation and review (see [Design and UX Scoring (designer, ux-audit)](#design-and-ux-scoring-designer-ux-audit)). Default `true` for `designer`, `false` elsewhere; applies only to PR-flow roles and warns in `sup status` if set on non-PR roles or `[roles.default]`. Not inherited from `[roles.default]`.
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

### Role Files

Built-in role prompts live in `internal/roles/defaults/*.md`. Run `sup roles export` to copy them into `.supervisor/roles/`; files there override the built-ins. Role front matter supports `kind` (falls back to `[roles.*]`), `args`, `tab`, and `worktree`. `worktree` takes four values: `branch` (new branch), `pr` (PR head), `base` (detached checkout of base branch), or `repo` (main checkout directly—not recommended). Default is `base`, giving every agent its own checkout.

## Detailed Rules

This section documents the exact rules behind each step above for reference.

### PR Verification

On `sup report pr`, `sup` confirms with the tracker that the PR exists, is not from a fork, was opened by our own account, has the worker's branch as its head ref, and is not already registered to another item (one PR per issue).

- Reconnecting PRs after a daemon restart enforces the same checks: a `sup/<item>` branch name alone is not enough—the PR must be same-repo and opened by our account, otherwise it is treated as an external PR.
- If a PR appears before its issue and is initially treated as external, once the issue appears and passes the same checks, `sup` reattaches the PR (and its active review) to the issue without spawning a coder.

Reviewer checkout rules:

- `sup` fetches the PR's dedicated ref first (`refs/pull/N/head` on GitHub/Gitea, `refs/merge-requests/N/head` on GitLab, which also works for fork PRs), then falls back to the head branch on `origin`. The checked-out commit must match the head SHA reported by the tracker.
- If the tracker omits the head SHA, only a successful fetch of the PR's dedicated ref is accepted; an `origin` branch with the same name is not enough. If the full head SHA is already present locally, `sup` uses it directly without waiting on fetch.
- If the exact commit cannot be obtained or verified, no reviewer starts and the coordinator is notified; `sup` never falls back to the base branch or another ref.
- Because agent names are unique, any checkout already at the target path is stale: `sup` never reuses it, moving it away via [Removing Worktrees (attic)](#removing-worktrees-attic) before creating a fresh checkout (if git refuses to move it, `sup` aborts and notifies the coordinator). `sup` confirms the PR head commit is obtainable before touching any existing checkout.

### Review Report Verification

Reviewers follow a fixed sequence so every count comes from one list: write the report file first (one numbered line per finding); compute the tally from that file (e.g. `P1x3 P2x2`) and place it on line 1; post the review with one inline comment per finding starting with the matching severity, copying the tally unchanged to line 1 of the review summary (no findings in the summary); finally append each comment ID to its line in the file, e.g. `1. [P1] a.go:3, …, expected fix (comment:9762)`, and run `sup report findings`. When a problem's real location lies outside the diff (missing test, broken caller, conflict), the inline comment anchors on the changed line that caused it and names the real location in its body.

`sup` recounts the report first and rejects reports with unlabelled findings or mismatched tallies. Next it fetches the PR's inline comments from the tracker and rejects the report if:

- a finding omits a comment ID or cites an ID that is not an inline comment on this PR;
- it cites a thread from an earlier round with no reply posted in the current round (unfixed findings on re-review must get an inline reply in the original thread);
- two findings cite the same comment, or on GitHub two findings cite the same thread;
- not enough comments were posted this round—each comment posted this round backs at most one finding, so citing an older comment on the same line cannot double-count;
- the severity mismatches the comment's leading severity tag. `sup` checks the comment backing the finding this round (allowing re-review replies to adjust severity on unfixed findings), then the cited comment, then the thread's root comment. When multiple findings on the same line borrow replies from the current round, each is checked against the specific comment it cites.

Thread grouping: GitHub uses reply links (`in_reply_to_id`), distinguishing separate threads on the same line; Gitea lacks reply links, so comments on the same line share one thread. Inline checks run on GitHub and Gitea; on trackers that cannot list inline comments or when the API errors, `sup` logs and lets the report through.

An `Out of scope:` section lists follow-up issues filed by the reviewer. `sup` verifies each issue exists, is open, and is not the current issue, rejecting otherwise; once accepted, it notifies the coordinator and dispatches the new issues like any other (if `tracker.authors` is set, include your own login).

Once accepted, `sup` forwards the findings and tally to the coder and notifies the coordinator. `sup` does not post a separate tally comment on the PR; the reviewer's summary line is the only one.

### Review Scope

The issue defines scope. A finding must be one of:

- missing or incorrect implementation of an issue requirement;
- a bug, regression, security hole, data loss, or broken build/test introduced by the PR (including in dependent code);
- missing tests for code added or changed by the PR;
- comments added or changed by the PR that code could express instead (restating what the code does, standing in for a rename or extracted function, narrating changes, or commented-out code—rated `[P3]`; "why" comments are allowed).

Each inline comment states which issue requirement it violates or which changed line caused the bug. Unrelated issues (pre-existing bugs in untouched code, unrequested hardening or edge cases not caused by the change, refactors, style) are out of scope and never block merge: the reviewer files a separate follow-up issue for each and lists them under `Out of scope:`. If a coder thinks a finding is out of scope, it replies in that thread with its reasoning for the reviewer to convert into a follow-up issue. Coders likewise file follow-up issues for unrelated problems discovered during implementation instead of expanding the PR.

### Re-reviews

Because the same reviewer already read the whole PR, re-reviews examine only changes since the last reviewed commit (`git diff <prev> <new-head>`), touched code, and the coder's inline replies rather than re-reading from scratch.

- The baseline is always the commit of a round that actually finished (reported `findings`), not merely a commit the reviewer was notified about. If a coder pushes twice while a reviewer is stuck, the second notice still diffs from the last finished round.
- If new commits are pushed while a review round is still in progress, `sup` cannot know what the reviewer saw, so the baseline stays unchanged after that round.
- If the previous commit is missing or history was rewritten (not an ancestor of the new head), `sup` falls back to a full review.
- Incremental baselines apply only to the same reviewer that finished that round, identified by agent name, its session, and herdr's reported CLI session. A replacement reviewer—or a restarted CLI session under the same agent name—runs full reviews until it completes a round itself.
  - Any change in herdr's reported session (including on first observation) counts as a new session.
  - When a coder reports `pushed`, `sup` queries herdr immediately for the reviewer's current session instead of waiting for the next poll. Missing or omitted sessions that were previously reported are treated as changed, falling back to full review.
  - If a queued incremental re-review prompt is later delivered after the reviewer changed, it is rewritten to a full review before sending.
  - herdr does not currently report sessions for claude, so this check applies to CLIs that do.
- `pushed` must target the item's PR and have a head commit different from the last reviewed commit; reporting with no new push is rejected.

Re-reviews do not reopen the review. In code unchanged since the last finished round, only `[P0]` and `[P1]` findings may be opened (and must be fixed in the PR rather than deferred); `[P2]` and `[P3]` observations go to follow-up issues and do not block merge.

- `sup` verifies that every new `[P2]`/`[P3]` inline thread lands on lines changed since the previous reviewed commit (`git diff <prev> <new-head>`). Otherwise it rejects the report and tells the reviewer to file a follow-up issue, reply with the issue number and resolve the thread, update the tally, and re-report.
- Replies in existing threads (still-unfixed findings from earlier rounds) are unrestricted. If a new change breaks untouched code, the finding anchors on the changed line that caused it.
- Lines brought in by merging the base branch are not the PR's changes and cannot receive new `[P2]`/`[P3]` threads either.
- This rule is included in re-review prompts and replacement-reviewer tasks, and enforced only when that instruction was delivered (excluding prompts sent by older versions).
- When `sup` cannot tell—mid-round push, missing commit or rewritten history, comment on a deleted line, or tracker unable to list inline comments—it does not block the report.

### Merge Verification

- The reviewer's merge command pins the reviewed commit (`--match-head-commit` for `gh`/`gt`, `--sha` for `glab`) so commits pushed after review cannot slip in.
- `sup` accepts only the item's registered PR number and verifies with the tracker that it is merged. If the merged head differs from the reviewed commit, `sup` alerts the coordinator to inspect the unreviewed commits.
- External merges outside the workflow follow the same check. If a reviewer is still active when an external merge happens, `sup` waits up to 10 minutes for it to report `merged` only if the merged head matches the reviewed commit; otherwise it does not wait.
- If the linked issue is still open after merge, `sup` closes it and asks the coder to clean up. Failed issue closes are queued for retry so an open issue is never mistaken for a reopened one.
- After merge, `sup` deletes the remote `sup/<item>` branch on `origin` (`delete_merged_branches`, on by default) using `--force-with-lease` so deletion happens only if the branch still points to the merged commit. Fork PRs and non-`sup/` branches are never touched.

### Merge Conflicts

After every merge and every 5 minutes, `sup` fetches `origin/<base>` and runs an in-memory `git merge-tree` for each unmerged PR without touching any checkout.

- A PR waiting for review that no longer merges cleanly is sent back to its coder with the conflicting files before any reviewer starts; replacement coders receive the same list.
- A coder currently fixing findings gets an extra message telling it to merge the base before pushing.
- An active review round is not interrupted; conflicts go back together with that round's findings.
- On `sup report pr` and `sup report pushed`, `sup` checks locally first. Conflicting PRs are registered on `pr` and sent straight back to the coder; conflicting `pushed` reports are rejected outright.
- Each PR head is notified at most once. When the check cannot run (commit not local, git older than 2.38), `sup` logs and does not block.
- Before the first review, a coder may rebase or merge `origin/<base>`. After a round has been reviewed, it must merge—rebasing rewrites commits the reviewer already checked and breaks incremental re-review.
- On daemon startup, if `rerere.enabled` is unset across git config levels, `sup` enables git rerere for the repo so repeated conflicts resolve automatically. Set `rerere = false` or configure `rerere.enabled` explicitly to opt out.

### Closing Panes and Cleanup

- Because herdr reuses pane IDs, `sup` verifies a pane still holds the agent's recorded terminal before closing it; if unconfirmed, it leaves the pane open and notifies once. This applies across daemon restarts, unexpected exits, and releases.
- During pane-close retries, if the pane now belongs to a different terminal, `sup` treats it as closed without touching it. For legacy records without a terminal ID, `sup` closes the pane only if herdr still shows the same agent name there, otherwise asking the coordinator to check.
- If a retry still cannot determine who occupies the pane, the pane stays open and the cleanup record remains for quiet retries on subsequent cycles (notified once). Until resolved, the worktree and scratch directory are kept and the branch will not reuse that checkout (reminded hourly). Once the pane disappears or holds a different terminal, cleanup completes normally. Legacy markers from older versions are recognized the same way.
- Failed pane closes and worktree removals are persisted in state and retried, alerting the coordinator after 3 consecutive failures.
- Worktree removal runs in the background only after the removal record is durably saved to state (skipped if saving fails), and the record is cleared only on success—so a daemon restart mid-removal retries cleanly.
- Worktrees queued for removal, currently being removed, or awaiting retry are never assigned to new agents; dispatch waits until removal finishes. Worktrees in use by another agent are never removed. When a pane cannot be closed, its worktree waits until the pane closes so an active agent is not disrupted.
- Worktree deletion touches only direct children of `.supervisor/worktrees/` recognized by git.
- **Scratch directories**: each agent gets `$SUP_SCRATCH` (`.supervisor/run/scratch/<agent>/`, outside its worktree) for report files, PR/issue bodies, and other temp files instead of `/tmp`. `sup` deletes `$SUP_SCRATCH` on release so agents (such as a reviewer released right after `merged`) do not need to clean it themselves. Agents are told never to delete `$SUP_SCRATCH` or its contents (make a new subdirectory when you need an empty dir)—running `rm -rf $SUP_SCRATCH/*` triggers approval prompts every time. Every `rm`—including inside scripts written by agents—must name full paths directly (never `cd` followed by `rm -rf ./*`, which deletes the worktree if `cd` fails), and variable paths must use `"${DIR:?}"` so an empty variable fails instead of deleting from `/`. When a script's `rm` is blocked for approval, the agent must fix the script before re-running (in place for its own script; in the PR or a follow-up issue for repo scripts). Where the agent picks the path, create a fresh subdirectory or `mktemp -d` under `$SUP_SCRATCH` instead of emptying an old one; only fixed tool paths (build output, `test-results/`) are deleted by full path. Coordinators reject non-compliant `rm` prompts, reject any `rm` that empties a directory for reuse or deletes screenshots, and tell workers to fix their own scripts without filing an issue or asking a human. If a pane cannot be closed, its scratch dir stays until the pane closes. Scratch dirs start empty on launch; leftovers from failed launches or daemon crashes are swept hourly only after all files inside have been untouched for 24 hours (including in-place edits) and no unclosed or unverified pane could still use them.
- **Resource cleanup**: tear down everything created during dev/testing without ever hitting another agent's resources.
  - **Recording**: because multiple agents share one machine, agents include their agent name in containers, compose projects, databases, and test accounts, and immediately log one line per resource in `.supervisor/run/<agent>-resources.md` (what it is and how to remove it—container/project name, path, port only for identification; for processes, the output of `ps -p <pid> -o pid=,lstart=,command=`). Mark lines `[removed]` once gone, or `[left: <reason>]` if they cannot be removed (forwarded to you).
  - **Removal**: stop and remove only recorded PIDs or names—never by pattern or port (`pkill -f node`, `kill $(lsof -ti :3000)`, `docker rm -f $(docker ps -aq)`), which kill other agents' services. Because PIDs are reused, re-run the same `ps` check before killing and verify start time and command match; if not, the process is already gone—mark `[removed]` and stop nothing. Coordinators reject any pattern/port-based stop/delete or shared-cache deletion, requiring script fixes when they come from scripts.
  - **Ports and shared caches**: start services on free ports and record them; if a port is occupied, pick another instead of killing the holder. When a project hardcodes a port (e2e config, compose file), override it for the run via env var or flag without committing; if it cannot be overridden, retry briefly and then `sup ask`. Shared caches and tools (Playwright browsers, npm/pip caches, pulled docker images) are not agent resources—never record or delete them. Files inside `$SUP_SCRATCH` (venvs, logs) do not need recording since `sup` deletes `$SUP_SCRATCH` on release.
  - **Pre-report check**: when an agent reports completion (`cleaned`, `done`, `merged`, `options`), `sup` checks its resource record and the records of any earlier exited agents it succeeded, rejecting the report while any line remains unmarked.
  - **Agents that exit before cleaning up**: items track every agent that worked on them (worker and reviewer separately). Subsequent agents in the same role (implementing designer after options, replacement worker/reviewer) and workers entering cleanup receive the resource record paths of exited predecessors to clean up together. If unmarked lines remain when an item ends (because an agent died), `sup` spawns one cleanup sweep agent on a detached base checkout (without claiming the closed issue) before finishing the item; it tries once and completes the item even if the sweep agent fails. Items that are held, claimed by another `sup`, or awaiting ownership verification skip the sweep and send an FYI instead. Cleanup-phase agents never claim issues. Unrecorded items are not deleted (noted in the report); with no record at all, the agent removes only resources clearly tied to its agent name, branch, or worktree and reports the rest.
  - **Deleted by `sup` itself**: when an item closes, `sup` deletes resource records where every line is `[removed]`; records with unmarked or `[left: …]` lines are kept and sent to the coordinator as an FYI to relay to you. Local screenshots are deleted only when confirmed hosted on the tracker: on item close, `sup` lists attachments on the item's issue, PR, and any issues referenced in the report, deleting local screenshots only when both filename and byte size match (symlinks are never deleted) and pruning now-empty subdirectories. Anything unconfirmed or unreachable stays. Attachment verification currently works on Gitea (`gt issue/pr attachment list`); screenshots on other trackers are kept.
  - **Never deleted by agents**: agents never delete anything under `.supervisor/run/` (scratch, screenshots, reports, resource records)—not even during cleanup; resource records are only annotated. Coordinators reject any `rm` targeting `.supervisor/run/`. Reports (`researcher`, `qa`, `ux-audit`) are permanent deliverables. Designers build option prototypes in new subdirectories under `$SUP_SCRATCH` (deleted by `sup` on release) and stop any servers/browsers they started before reporting `options`, since there is no post-options cleanup phase.
- **Orphan worktrees**: scanned hourly under `.supervisor/worktrees/`. Any worktree unused by any agent or active item is noted; if still unused 24 hours later, it is retired via the attic rules below (catching leftovers from older versions or crashes). Worktrees left in place due to local changes are not touched again and left for you.
- **Parked worktrees**: removed via the attic rules when their item finishes (normal completion, external merge/close, or retirement).

### Removing Worktrees (attic)

Every worktree removal follows this rule set—normal `cleaned`, parked worktrees, orphan worktrees, and stale checkouts at `qa`/`reviewer` paths. These directories are created by `sup`; ignored files (build output, `node_modules`, `target`, caches, `.env`) are rebuildable artifacts generated by agents and tests.

1. **Move first, never delete directly.** `git worktree move` relocates the checkout into `.supervisor/attic/<name>-<timestamp>`. Git continues to track it with its index, in-progress rebase/merge, unreferenced commits, untracked files, and ignored files intact. HEAD is then detached so the branch is freed for incoming agents.
2. **Leave in place if git refuses to move it:** locked worktrees (`git worktree lock`; the lock reason is included in the notice, and it moves once unlocked) and worktrees with initialized submodules (git cannot move them; handle manually).
3. **Evaluate immediately after moving.** If nothing remains beyond ignored files, `sup` deletes it on the spot along with those ignored files using `git worktree remove` (without `--force`, so git double-checks). Any unusual condition keeps the worktree:
   - modified, deleted, or untracked files (checked with explicit flags unaffected by `status.showUntrackedFiles`);
   - index entries marked `assume-unchanged` or `skip-worktree` (regardless of content or mode changes);
   - initialized submodules;
   - in-progress git operations;
   - worktree-local refs;
   - HEAD commit not reachable from any ref (local branches/tags, current `origin` branches, any ref listed on `origin` including PR refs, or the merged PR head recorded when moving to attic).

   If `sup` cannot check (e.g. `origin` unreachable), it keeps the worktree until the next sweep. Kept worktrees trigger a notice to the coordinator naming the attic path and marking it as human-owned: the coordinator relays it and never deletes it or tells a worker to delete it (same for kept branches, in-place worktrees, and unclosed panes).
4. **No retention timer in attic.** Everything left in attic contains real work and stays until you inspect and delete it. Hourly sweeps re-evaluate each attic entry fresh without reusing prior verdicts, deleting only entries that now pass and notifying the coordinator at most once per kept entry.
   - If git cannot list worktrees (daemon shutting down, git timeout), the sweep deletes nothing.
   - Directories with a `.git` entry not listed by git—or listed by git with an unreadable `.git`—are kept with the reason noted.
   - Legacy attic entries from older versions (plain directories with no `.git`, not listed by git, containing only ignored files) are cleaned on the next sweep. In-flight legacy `.supervisor/attic/.removing-*` directories are never swept; the next removal retry moves them back and processes them under these rules.
5. **Local branches** are deleted only when no checkout uses them and their tip commit is preserved elsewhere: equal to (or an ancestor of) the merged PR head, on another local branch or tag, or on a current `origin` branch.
   - Current `origin` branches are tracked via `sup`'s own mirror refs (`refs/sup/origin/*`, refreshed with `fetch --prune` before checking, unaffected by `remote.origin.fetch`) rather than `origin/*` tracking refs, which can go stale under narrow refspecs. Other remotes do not count.
   - Branch deletion confirms the branch still points to the checked commit; if new commits arrived since checking, the branch is kept and the coordinator is notified.
   - If `origin` is unreachable and no local ref preserves the commit, `sup` skips judgment and retries next sweep.

### Issues Targeting Different Branches

Issues can target different branches—for example some on `main` and others on `dev`—via Gitea's issue `ref` field (branch selector on the issue page or `gt issue create --ref dev`). Issues without a `ref` target the default `base_branch`. PR items use the PR's base branch.

- **Work branches from and merges into that branch.** Worktrees branch from `origin/<branch>`, fetching it explicitly even if `remote.origin.fetch` excludes it; if the branch does not exist on `origin`, dispatch stops rather than falling back to `base_branch`. Worker prompts, review diffs/scope, and conflict merges all use that branch. Opening a PR against the wrong base is rejected whenever the issue has a `ref` or `bases` is configured (repos without branch selection stay unchanged since an unset `base_branch` may be inferred).
- **Follow-up issues keep the branch.** Worker prompts include `--ref <branch>` in their issue-creation command and forbid omitting or changing it.
- **Declare multi-branch repos in config:** `[tracker] bases = ["main", "dev"]`. Once set, issues with no `ref`, a tag `ref` (`refs/tags/…`), or a `ref` outside the list are not dispatched and go into the undecided QUESTION so the coordinator can set the branch (`gt issue edit N --ref <branch>`). When unset, ref-less issues default to `base_branch`. Multi-branch mode comes strictly from config rather than inspecting open issues, so closing the last `dev` PR cannot silently turn unlabelled issues into `main` work.
- **Ref changes after work starts go to the coordinator.** While no worker has branched yet, the item follows ref changes; once a branch exists, work already grew from the old base, so `sup` stops dispatching until the coordinator reverts the ref or closes and reopens the issue for the new branch.
- **Acceptance checks the base branch only.** Milestones containing non-base issues do not trigger automatic acceptance (notifying the coordinator; `sup spawn qa --milestone <title>` still works manually). Full acceptance skips non-base issues.
- Non-base branches used by active items are fetched on every base-sync cycle (every 5 minutes and after merges, even with `sync_base = false`), so `--single-branch` clones never see stale `origin/<branch>`. Early conflict checks apply only to PRs targeting the base branch; conflicts on other branches are caught by the tracker at merge time. Only the local base branch is fast-forwarded automatically.
- If an older `gt` does not recognize the issue `ref` field, issues still list as base-branch work; when `bases` is configured, issues pause with a notice to upgrade `gt`.
- GitHub, GitLab, and Jira issues have no `ref` field, always target `base_branch`, and ignore `bases`.

### Syncing the Base Branch

The local base branch (usually `main`) automatically tracks `origin` (`sync_base`, on by default). Worktrees always branch from `origin/<base>`, so a lagging local `main` does not break agents—only your main checkout and commands comparing against local `main` (which is why role prompts always diff against `origin/<base>`).

After every merge and every 5 minutes, `sup` fetches and performs a fast-forward only: `git merge --ff-only` if the main checkout is on `main` and clean, or updating the branch ref directly if `main` is not checked out. `sup` leaves the local branch untouched (logging why) whenever:

- uncommitted changes exist;
- updating would overwrite untracked or ignored files in the main checkout (which git would otherwise clobber);
- `main` is checked out in another worktree;
- unpushed local commits exist;
- the base branch is unknown (neither `base_branch` nor `origin/HEAD` is set), preventing updates to a local dev branch.

If local and `origin` diverge, `sup` notifies the coordinator at most once a day to resolve manually. Set `sync_base = false` to disable.

### Claim Details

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

### Going Offline and Back Online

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

### Acceptance Rules

- **Checkout**: requires a fresh `fetch`; if fetch fails, acceptance defers and retries rather than checking a stale local copy. Base branch comes from `sup`'s mirror refs (`refs/sup/origin/*`, unaffected by `remote.origin.fetch`). Existing checkouts at the target path must be `sup`-registered worktrees (plain directories under the main checkout are untouched) and are moved away via attic rules before recreating. Protected paths (still in use or being cleaned) block before anything is moved. If the branch no longer exists on `origin` (e.g. default branch renamed and `main` deleted), `sup` does not fall back to a local branch of the same name—it halts and asks you to set `base_branch` or run `git remote set-head origin --auto`.
- **Triggers**: milestone acceptance triggers only for milestones `sup` observed with open issues while running; milestones already finished before first startup are not retroactively checked.
- **Completion check**: `sup` queries the tracker directly for open issues in the milestone (query failure means not complete) and waits until every item in that milestone has finished (including post-merge cleanup).
- **Full acceptance covers the whole repo**: open issue counts come from a repo-wide tracker query rather than the dispatch list, which may be filtered (`jira_jql`) or truncated. For Jira, "whole project" uses `tracker.jira_project` explicitly (comma-separated for multiple projects, e.g. `"APP, WEB"`) and is never guessed from `jira_jql` or seen issues; if unset, automatic full acceptance does not start and notifies the coordinator once (manual `sup spawn qa --all` still works). Milestone acceptance on Jira likewise scans the whole project regardless of `jira_jql`.
- **Report format**: `qa` reports via `sup report done` with `Result: PASS` or `Result: FAIL` and filed issues under `Issues:`. `sup` verifies:
  - `FAIL` lists at least one issue;
  - every listed issue exists, is open, and falls within team scope (not filtered out by `authors` or labels);
  - `FAIL` issues for milestone acceptance belong to that milestone.

  `PASS` may list non-blocking follow-up issues filed outside the milestone. Invalid reports are rejected. Verdict, checked commit, and report path go to the coordinator; the full report lives at `.supervisor/run/<agent>-acceptance.md`, screenshots in `.supervisor/run/<agent>-shots/` (one subdirectory per step, never cleared by the agent) and embedded on filed issues (local copies confirmed on the tracker are deleted when acceptance ends).
- **Round limit**: after `qa_max_rounds` consecutive rounds (default 3) that still file issues, the next round pauses for the coordinator (`sup unhold`). Any `PASS` round with zero filed issues resets the counter.
- **Multiple machines**: in `team` mode, or whenever another `sup`'s claim is seen in the repo, automatic acceptance does not start—instead the coordinator is notified to trigger it manually on one machine so multiple machines do not run duplicate QA passes.
- **Paused / offline**: acceptance waits until resumed and online.
- **Tracker mapping**: uses native milestones on GitHub/Gitea/GitLab and the first Fix Version on Jira.

## Known Limitations

- Gitea (`gt`) has been tested end-to-end. GitHub read parsing is verified (`SUP_LIVE_GITHUB=cli/cli go test ./internal/tracker -run Live`), while writes (closing issues, merging) are untested. GitLab and Jira are implemented but untested. Claim trust relies on matching login strings across comment author, `whoami`, and assignee—confirmed on Gitea and GitHub only; Jira issues allow only one assignee, so simultaneous claims by two accounts can leave both thinking they won.
- Empty input-line detection is tuned only for claude's TUI. Other agents rely on screen quiescence.
- Agent status polls `agent.list` every 3 seconds rather than subscribing to events.
- Agents launch one at a time (~5 seconds each).
- The daemon runs inside the supervisor tab's pane; closing that pane stops it with no auto-restart. Run `sup start` or `sup up` to bring it back—state persists in `.supervisor/state.json` and running workers reattach.
- Trackers read at most 500 open issues and 300 open PRs per poll; items beyond those limits appear once earlier ones close.
- Paths tested only with fakes, not live: forwarding unrecognized dialogs, switching to alerts after two failed auto-key attempts, nudging silent agents, respawning dead workers, review round limits, GitLab/Jira comment pagination and fields, Jira/GitLab close-then-comment ordering, Jira code-host login matching, sparing a pane whose ID herdr reassigned to another terminal (live herdr verified only normal pane closure), and backfilling agent terminals from polls after hot upgrade.
- Worktrees containing initialized submodules are not removed automatically: git cannot move them, so they remain in place (notified once) for manual cleanup.
- Jira issue authors and assignees use Jira account IDs, so `tracker.authors` expects account IDs on Jira; PR authors still compare against code-host logins (GitHub, Gitea, GitLab).
- Token check: each worker pane gets a `SUP_TOKEN` verified on `sup report` and `sup ask`, and workers cannot run coordinator commands. This prevents accidental cross-agent interference, not malicious isolation: processes under the same OS user can read `.supervisor/state.json` and edit their own env. Pre-upgrade workers without tokens are still accepted.
- `.supervisor/`, state files, daemon logs, and role files are owner-only (`0700` dirs, `0600` files); older permissions are tightened on daemon startup.
- If saving state fails (disk full, permissions), `sup` alerts the coordinator and you, retries on every subsequent save, and returns an error on state-mutating commands noting "applied in memory, not saved—do not resend".
- Config validation runs at load time: `timing.poll` and `timing.reconcile` must be positive, `input_line` must compile with one capture group, and each `auto_keys` `match` must compile.
- When the coordinator is not in bypass mode, `sup start` adds `sup` and tracker issue/PR commands to claude's `--allowedTools`. Other commands still open approval prompts, and `sup` notifies you if the coordinator stalls on one.

## License

MIT. See [LICENSE](LICENSE).
