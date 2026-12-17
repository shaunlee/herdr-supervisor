# How Work Flows

## How an Issue Runs End-to-End

1. **Dispatch.** When a new issue arrives, labels pick the role: `docs`, `writing`, `blog` go to `writer`; `research` to `researcher`; `design`, `design-fix`, `ui`, `ux` to `designer`; `ux-audit` to `ux-audit`; everything else to `coder` (customizable via `[policy.role_by_label]`). A repo's own category labels (like `infra` or `app`) do not pick a role, so coordinators and workers add the role label alongside them when filing non-coder issues—creating the label first if missing, since some trackers silently drop unknown labels. Changing labels while an issue waits for its first worker updates the role; issues explicitly routed with `sup assign` or `sup spawn` ignore labels. Issues marked "blocked by" other issues (Gitea and GitHub dependencies) wait until those blockers close (see [Every Open Issue Is Accounted For](#every-open-issue-is-accounted-for)). `sup` claims the issue first (see [Claims: Solo and Team Workflows](claims.md#claims-solo-and-team-workflows)), creates an isolated worktree (`.supervisor/worktrees/<agent>`, branch `sup/issue-N`), splits a pane in the role's tab, starts the agent, and sends the task.
2. **Open PR.** After opening a PR, the worker runs `sup report pr --pr N`. `sup` verifies the PR with the tracker (see [PR Verification](review.md#pr-verification)) and checks for conflicts against the base branch (see [Merge Conflicts](review.md#merge-conflicts)), then spawns a reviewer. The reviewer gets a detached checkout of the PR head, and its task names the exact commit to review.
3. **Review.** The reviewer posts each finding as an inline comment starting with severity `[P0]`–`[P3]`, puts the round tally on the first line of the review summary, and runs `sup report findings` with the same tally and each finding's comment ID. `sup` checks every finding against the tracker (see [Review Report Verification](review.md#review-report-verification)), then forwards the findings to the coder and notifies the coordinator. Scope is set by the issue (see [Review Scope](review.md#review-scope)).
4. **Fix and re-review.** After fixing, the coder replies inline in each finding's thread and runs `sup report pushed`. The same reviewer handles the re-review and inspects only changes since the previous reviewed commit (see [Re-reviews](review.md#re-reviews)).
5. **Merge.** With no findings left, the reviewer merges pinned to the reviewed commit, closes the issue, cleans up its own test resources, and runs `sup report merged`. `sup` verifies the merge with the tracker (see [Merge Verification](review.md#merge-verification)) and tells the coder to clean up.
6. **Cleanup.** The coder tears down dev and test resources and runs `sup report cleaned`. `sup` closes both panes, removes the worktree and local branch according to [Removing Worktrees (attic)](cleanup.md#removing-worktrees-attic), and deletes the merged remote `sup/<item>` branch on `origin`.

When a handoff message (forwarding findings to a coder, notifying a reviewer of a push) cannot be delivered—for example because the agent is stuck at a prompt—`sup` queues it on that agent's pending queue and retries automatically. The report reply notes that handoff was deferred.

The `sup/<item>` branch serves three purposes: coders stay isolated from each other; after a daemon restart, `sup` uses the branch name to reconnect an item to its PR (still verifying same-repo and own-account); and cleanup only ever touches `sup/` branches so your own branches are never deleted.

`coder`, `writer`, and `designer` follow the PR flow and cannot finish an issue with `sup report done`. Only non-PR roles (`researcher`, `ux-audit`) and ad-hoc `-m` tasks that do not change the repo may use `done`. A coder fixing an existing PR always gets that PR's branch containing the PR head commit; if the PR cannot be found or comes from a fork (pushing to a fork branch is not possible here), the item is held and the coordinator is told why.

## Every Open Issue Is Accounted For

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

## Issues Targeting Different Branches

Issues can target different branches—for example some on `main` and others on `dev`—via Gitea's issue `ref` field (branch selector on the issue page or `gt issue create --ref dev`). Issues without a `ref` target the default `base_branch`. PR items use the PR's base branch.

- **Work branches from and merges into that branch.** Worktrees branch from `origin/<branch>`, fetching it explicitly even if `remote.origin.fetch` excludes it; if the branch does not exist on `origin`, dispatch stops rather than falling back to `base_branch`. Worker prompts, review diffs/scope, and conflict merges all use that branch. Opening a PR against the wrong base is rejected whenever the issue has a `ref` or `bases` is configured (repos without branch selection stay unchanged since an unset `base_branch` may be inferred).
- **Follow-up issues keep the branch.** Worker prompts include `--ref <branch>` in their issue-creation command and forbid omitting or changing it.
- **Declare multi-branch repos in config:** `[tracker] bases = ["main", "dev"]`. Once set, issues with no `ref`, a tag `ref` (`refs/tags/…`), or a `ref` outside the list are not dispatched and go into the undecided QUESTION so the coordinator can set the branch (`gt issue edit N --ref <branch>`). When unset, ref-less issues default to `base_branch`. Multi-branch mode comes strictly from config rather than inspecting open issues, so closing the last `dev` PR cannot silently turn unlabelled issues into `main` work.
- **Ref changes after work starts go to the coordinator.** While no worker has branched yet, the item follows ref changes; once a branch exists, work already grew from the old base, so `sup` stops dispatching until the coordinator reverts the ref or closes and reopens the issue for the new branch.
- **Acceptance checks the base branch only.** Milestones containing non-base issues do not trigger automatic acceptance (notifying the coordinator; `sup spawn qa --milestone <title>` still works manually). Full acceptance skips non-base issues.
- Non-base branches used by active items are fetched on every base-sync cycle (every 5 minutes and after merges, even with `sync_base = false`), so `--single-branch` clones never see stale `origin/<branch>`. Early conflict checks apply only to PRs targeting the base branch; conflicts on other branches are caught by the tracker at merge time. Only the local base branch is fast-forwarded automatically.
- If an older `gt` does not recognize the issue `ref` field, issues still list as base-branch work; when `bases` is configured, issues pause with a notice to upgrade `gt`.
- GitHub, GitLab, and Jira issues have no `ref` field, always target `base_branch`, and ignore `bases`.

## Syncing the Base Branch

The local base branch (usually `main`) automatically tracks `origin` (`sync_base`, on by default). Worktrees always branch from `origin/<base>`, so a lagging local `main` does not break agents—only your main checkout and commands comparing against local `main` (which is why role prompts always diff against `origin/<base>`).

After every merge and every 5 minutes, `sup` fetches and performs a fast-forward only: `git merge --ff-only` if the main checkout is on `main` and clean, or updating the branch ref directly if `main` is not checked out. `sup` leaves the local branch untouched (logging why) whenever:

- uncommitted changes exist;
- updating would overwrite untracked or ignored files in the main checkout (which git would otherwise clobber);
- `main` is checked out in another worktree;
- unpushed local commits exist;
- the base branch is unknown (neither `base_branch` nor `origin/HEAD` is set), preventing updates to a local dev branch.

If local and `origin` diverge, `sup` notifies the coordinator at most once a day to resolve manually. Set `sync_base = false` to disable.
