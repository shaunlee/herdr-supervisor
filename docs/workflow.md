# How work flows

## How an issue runs end-to-end

1. **Dispatch.** When a new issue comes in, its labels pick the role: `docs`, `writing` and `blog` go to `writer`, `research` to `researcher`, `design`, `design-fix`, `ui` and `ux` to `designer`, `ux-audit` to `ux-audit`, and everything else to `coder`. You can change the mapping in `[policy.role_by_label]`.

   A repo's own category labels (like `infra` or `app`) don't pick a role. So when the coordinator or a worker files an issue for a role other than coder, it adds the role label next to those, and creates the label first if the repo doesn't have it, because some trackers silently drop labels they don't know. If the labels change while an issue waits for its first worker, the role changes with them; an issue sent to a role with `sup assign` or `sup spawn` ignores its labels. An issue marked "blocked by" other issues (Gitea and GitHub dependencies) waits until those are closed (see [Every open issue is accounted for](#every-open-issue-is-accounted-for)).

   sup claims the issue first (see [Claims: solo and team workflows](claims.md#claims-solo-and-team-workflows)), creates a worktree of its own for the worker (`.supervisor/worktrees/<agent>`, branch `sup/issue-N`), splits a pane in the role's tab, starts the agent and sends it the task.
2. **Open PR.** After opening a PR, the worker runs `sup report pr --pr N`. sup checks the PR with the tracker (see [PR verification](review.md#pr-verification)) and checks it for conflicts with the base branch (see [Merge conflicts](review.md#merge-conflicts)), then starts a reviewer. The reviewer gets a detached checkout of the PR head, and its task names the exact commit to review.
3. **Review.** The reviewer posts each finding as an inline comment that starts with its severity, `[P0]`–`[P3]`, and puts the round's tally on the first line of the review summary. Then it runs `sup report findings` with the same tally and the comment ID of each finding. sup checks every finding against the tracker (see [Review report verification](review.md#review-report-verification)), forwards the findings to the coder and tells the coordinator. What counts as a finding is set by the issue (see [Review scope](review.md#review-scope)).
4. **Fix and re-review.** After fixing, the coder replies in each finding's thread and runs `sup report pushed`. The same reviewer does the re-review and looks only at what changed since the commit it last reviewed (see [Re-reviews](review.md#re-reviews)).
5. **Merge.** With no findings left, the reviewer merges, pinned to the reviewed commit, closes the issue, removes its own test resources and runs `sup report merged`. sup confirms the merge with the tracker (see [Merge verification](review.md#merge-verification)) and tells the coder to clean up.
6. **Cleanup.** The coder removes its development and test resources and runs `sup report cleaned`. sup closes both panes, removes the worktree and the local branch following [Removing worktrees (attic)](cleanup.md#removing-worktrees-attic), and deletes the merged `sup/<item>` branch on `origin`.

Some handoffs can't be delivered right away, such as findings for a coder or a push notice for a reviewer when the agent is stuck at a prompt. sup puts the message in that agent's pending queue and retries on its own, and the reply to the report says the handoff was put off.

The `sup/<item>` branch has three jobs. Each coder works on its own branch, so coders don't get in each other's way. After a daemon restart, sup uses the branch name to find the item's PR again, still checking that the PR is in the same repo and was opened by its own account. And cleanup only ever touches `sup/` branches, so your own branches are never deleted.

`coder`, `writer` and `designer` go through a PR and can't end an issue with `sup report done`. Only roles that open no PR (`researcher`, `ux-audit`) and ad-hoc `-m` tasks that don't change the repo can use `done`. A coder fixing an existing PR always gets that PR's branch, with the PR's head commit in it. If the PR can't be found, or comes from a fork (sup can't push to a fork's branch from here), the item is held and the coordinator is told why.

## Every open issue is accounted for

Every open issue is being worked on, gets closed, or is set aside on purpose. On every sync, sup sorts each open issue into one of these states, and `sup status` lists the ones nobody is working on, with the reason:

| Status | Meaning | What sup does |
|---|---|---|
| Queued | Waiting for a slot | Dispatches as soon as a slot opens |
| Waiting on deps | Marked "blocked by" still-open issues | Dispatches once all blockers close |
| Parked | Has `backlog`, `wontfix`, or `sup:skip`; or a previously worked issue that is held with no active agent and no PR | Never dispatches or reminds; listed only in the "no work left" notice; prior work stays intact |
| Waiting | Has `blocked` or `question`, or waits on an issue in another repo | Does not dispatch; escalates to coordinator after `timing.wait_label` (default 7d) |
| Not ours | Opened by someone outside `tracker.authors`, assigned to someone else, or claimed by another sup | Does not dispatch or remind |
| Undecided | Filtered out by `include_labels`, held past `timing.stale_claim` (default 6h), unreadable dependencies, waiting on an issue nobody will work on, or in a dependency cycle | Sends to the coordinator |

### Undecided issues

Undecided issues go to the coordinator together, in one QUESTION that gives each one's reason and what would get it moving. The QUESTION is sent again only when the list changes. The coordinator decides each issue: get it started (for example by adding the label `include_labels` asks for), close it with a comment that says why, or label it `backlog` for later. A newly opened issue gets 10 minutes first, so whoever opened it has time to add labels.

If an issue has to wait for another one, the coordinator records the dependency (`gt issue edit N --add-blocked-by M`) and does at once what the QUESTION says to let it start; sup then holds it until the blockers are closed, and doesn't ask again. The coordinator only acts when something prompts it, so an answer like "I'll add the label once X is done" would never be followed up. Both the QUESTION and the coordinator's instructions tell it not to answer that way.

### Reading dependencies

Dependencies are read only when an issue is about to be dispatched. sup reads them in dispatch order and stops once it has enough to fill the free slots, so the number of reads follows the number of dispatches, not the number of issues. An issue already known to wait is read again only when one of its blockers drops off the open list, plus once an hour (every 15 minutes when it waits on another repo). An issue whose dependencies can't be read isn't dispatched, and after 3 failures in a row it goes to the coordinator.

When dependencies can't be read anywhere in the repo (an old CLI, a server without support, issue dependencies turned off in the repo, a token without the scope), dispatch doesn't stop. When one issue fails, sup reads an issue it could read before as a control. If the control works, the problem is that issue's own. If the control fails too, for more than 2 minutes (so a brief blip doesn't count), sup treats it as a problem with the tracker. With no control to try, the test is 3 different issues failing in a row, or all of them if there are fewer than 3. Once it has decided the tracker is at fault, sup dispatches normally for an hour without waiting for dependencies it can't read, tells the coordinator once with the error, and tries again every hour. Issues already known to wait keep waiting until their blockers leave the open list. When the CLI says outright that it doesn't know the dependency field, sup does this at once. An issue started with `sup spawn <role> --issue N` doesn't wait for dependencies.

Agents that file issues, and the coordinator, are told to mark what an issue waits for with "blocked by" (`gt issue create --blocked-by N`, `gh issue create --blocked-by N`) rather than holding it back by leaving a label off. GitLab and Jira dependencies aren't read yet.

### Workers that find they have to wait

It works the same when a worker finds halfway through that its issue has to wait for another one. The worker marks "blocked by" and reports `failed`, and the coordinator releases it with `sup release`. sup reads the dependencies right then. If a blocker is still open, the issue waits for its dependencies instead of being held. Once they are closed, a new worker carries on from the same branch, and is told what the previous one stopped for and that it has to merge the base branch in first. An issue that was already held, or was started with `sup spawn --issue`, stays held after the release. Before sup replaces a worker that left before opening a PR (released or crashed), it reads the dependencies again, in case someone added a blocker in the meantime.

A worker that reports `failed` waits for instructions until the coordinator runs `sup tell` or `sup release`. If the coordinator only runs `sup ack` on the FAILED message, the reply reminds it that the worker is still waiting. If the item is held while its worker waits like this, sup reports STALLED. Holding an item in that state also releases the worker, keeping its worktree for the next one; a worker that is busy is not affected by `hold`. When a worker is released, the FAILED messages it sent that already reached the coordinator are closed. Ones not delivered yet stay open, so the reason isn't lost.

### When there is nothing left to do

sup sends the "no work left" notice, with the issues still open, only when every open issue is parked, waiting or not ours, and there are no active items and no open PRs. It says "all issues and PRs are closed" only when no issue is open at all.

Setting `exclude_labels` replaces the default list, so include `backlog` in it if you want `backlog` to park issues.

## Test scope and coverage

- By default tests run incrementally: new and changed tests, the packages touched and the ones depending on them directly, and the e2e tests of changed flows. A full test suite can take hours and hold resources other agents need, so workers never decide to run one themselves.
- The full suite runs when a phase is wrapped up (the last issue of a milestone, a release, for example) or when someone asks for it, in two ways:
  - add a label listed in `[policy] full_test_labels` (defaults: `full-test`, `release`, `milestone`);
  - or run `sup tests <item> full "reason"` from the coordinator. `sup tests <item> incremental` forces incremental tests even when a full-test label is there; `sup tests <item> auto` drops the manual setting and follows the labels again.
- sup writes the test scope into each task. If the scope changes partway through, sup tells the coder and reviewer on it straight away, and queues the message if the agent is stuck at a dialog. Labels and manual settings are kept apart: the manual setting wins, and adding or removing labels never overwrites it. Labels are read even for issues past the list limit and issues started with `sup spawn`.
- Coverage: new and changed code needs at least `[policy] coverage_target` (default 90%) line coverage from unit tests, new branches and error paths included. Every user-visible flow that is added or changed needs e2e tests for the normal path and the main failure cases.
- Coders say in the PR description which tests they ran and what coverage the changed code has. Reviewers measure it themselves. Coverage under the target, untested branches or a missing e2e test are findings (`[P2]`, or `[P1]` in risky areas such as security, data, billing or concurrency).

## Issues targeting different branches

Issues can belong to different branches, some to `main` and others to `dev`, say. On Gitea the branch is the issue's `ref` (the branch picked on the issue page, or `gt issue create --ref dev`). An issue without a `ref` is work for the default `base_branch`. A PR item goes by the branch the PR merges into.

- Work starts from that branch and merges into it. The worktree is created from `origin/<branch>`, which sup fetches explicitly even if `remote.origin.fetch` doesn't cover it. If `origin` has no such branch, the work doesn't start; sup doesn't fall back to `base_branch`. The worker's instructions, the review's diff and scope, and the branch a replacement merges in all use that branch. When a worker reports a PR that doesn't merge into it, sup refuses to register the PR and asks for its base to be changed. This is checked only when the issue has a `ref` or `bases` is set; repos that never pick branches are left as they were, because without `base_branch` the base branch may only be a guess.
- Follow-up issues stay on the branch. The issue-creation command in each worker's instructions already carries `--ref <branch>`, and the worker is told not to leave it out or change it.
- Declare the branches in the config when you use several: `[tracker] bases = ["main", "dev"]`. Then an issue with no `ref`, a tag as `ref` (`refs/tags/…`), or a `ref` outside the list isn't dispatched. It goes into the undecided QUESTION so the coordinator can set the branch (`gt issue edit N --ref <branch>`). Without `bases`, an issue with no `ref` is work for `base_branch`. Whether several branches are in use comes only from the config, never from looking at the open issues; otherwise, once the last `dev` PR closed, issues without a `ref` would quietly become `main` work.
- A `ref` changed after work started goes to the coordinator. Until a worker has created a branch, the item follows the issue's `ref`. After that, the work has already grown from the old branch, so sup stops sending workers until the coordinator sets the `ref` back, or closes the issue and opens a new one for the other branch.
- Acceptance covers the base branch only. A milestone with issues on another branch doesn't start acceptance by itself; the coordinator is told, and `sup spawn qa --milestone <title>` still works by hand. Full acceptance skips issues on other branches.
- The other branches active items use are fetched from `origin` on every base sync (every 5 minutes and after each merge, even with `sync_base = false`), so a `--single-branch` clone never sees a stale `origin/<branch>`. The early conflict check only covers PRs into the base branch; a conflict in a PR into another branch is stopped by the tracker when it merges. Only the local base branch is fast-forwarded automatically.
- When an older `gt` doesn't know the issue `ref` field, issues are still listed, as base-branch work. With `bases` set, they aren't dispatched, and a notice says to upgrade `gt`.
- GitHub, GitLab and Jira issues have no `ref` field. They are always base-branch work, and `bases` has no effect.

## Syncing the base branch

The local base branch (usually `main`) follows `origin` by itself (`sync_base`, on by default). Worktrees are always created from `origin/<base>`, so a local `main` that lags behind doesn't affect the agents. What it does affect is your main checkout, whose files are old, and commands that compare against the local `main`. That is why the role instructions always diff against `origin/<base>`.

After every merge and every 5 minutes, sup fetches and only ever fast-forwards: `git merge --ff-only` when the main checkout is on `main` and clean, or moving the branch ref directly when `main` isn't checked out. It leaves the local branch alone, and logs why, when:

- there are uncommitted changes;
- the update would write over untracked files in the main checkout, ignored ones included (git normally overwrites ignored files without asking);
- `main` is checked out in another worktree;
- there are local commits not pushed yet;
- the base branch is unknown (neither `base_branch` nor `origin/HEAD` is set); otherwise sup could move a local dev branch as if it were the base.

If the local branch and `origin` have diverged, sup tells the coordinator to sort it out by hand, at most once a day. Set `sync_base = false` to turn syncing off.
