# Review and Merge Rules

## PR Verification

On `sup report pr`, `sup` confirms with the tracker that the PR exists, is not from a fork, was opened by our own account, has the worker's branch as its head ref, and is not already registered to another item (one PR per issue).

- Reconnecting PRs after a daemon restart enforces the same checks: a `sup/<item>` branch name alone is not enough—the PR must be same-repo and opened by our account, otherwise it is treated as an external PR.
- If a PR appears before its issue and is initially treated as external, once the issue appears and passes the same checks, `sup` reattaches the PR (and its active review) to the issue without spawning a coder.

Reviewer checkout rules:

- `sup` fetches the PR's dedicated ref first (`refs/pull/N/head` on GitHub/Gitea, `refs/merge-requests/N/head` on GitLab, which also works for fork PRs), then falls back to the head branch on `origin`. The checked-out commit must match the head SHA reported by the tracker.
- If the tracker omits the head SHA, only a successful fetch of the PR's dedicated ref is accepted; an `origin` branch with the same name is not enough. If the full head SHA is already present locally, `sup` uses it directly without waiting on fetch.
- If the exact commit cannot be obtained or verified, no reviewer starts and the coordinator is notified; `sup` never falls back to the base branch or another ref.
- Because agent names are unique, any checkout already at the target path is stale: `sup` never reuses it, moving it away via [Removing Worktrees (attic)](cleanup.md#removing-worktrees-attic) before creating a fresh checkout (if git refuses to move it, `sup` aborts and notifies the coordinator). `sup` confirms the PR head commit is obtainable before touching any existing checkout.

## Review Report Verification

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

## Review Scope

The issue defines scope. A finding must be one of:

- missing or incorrect implementation of an issue requirement;
- a bug, regression, security hole, data loss, or broken build/test introduced by the PR (including in dependent code);
- missing tests for code added or changed by the PR;
- comments added or changed by the PR that code could express instead (restating what the code does, standing in for a rename or extracted function, narrating changes, or commented-out code—rated `[P3]`; "why" comments are allowed).

Each inline comment states which issue requirement it violates or which changed line caused the bug. Unrelated issues (pre-existing bugs in untouched code, unrequested hardening or edge cases not caused by the change, refactors, style) are out of scope and never block merge: the reviewer files a separate follow-up issue for each and lists them under `Out of scope:`. If a coder thinks a finding is out of scope, it replies in that thread with its reasoning for the reviewer to convert into a follow-up issue. Coders likewise file follow-up issues for unrelated problems discovered during implementation instead of expanding the PR.

## Re-reviews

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

## Merge Verification

- The reviewer's merge command pins the reviewed commit (`--match-head-commit` for `gh`/`gt`, `--sha` for `glab`) so commits pushed after review cannot slip in.
- `sup` accepts only the item's registered PR number and verifies with the tracker that it is merged. If the merged head differs from the reviewed commit, `sup` alerts the coordinator to inspect the unreviewed commits.
- External merges outside the workflow follow the same check. If a reviewer is still active when an external merge happens, `sup` waits up to 10 minutes for it to report `merged` only if the merged head matches the reviewed commit; otherwise it does not wait.
- If the linked issue is still open after merge, `sup` closes it and asks the coder to clean up. Failed issue closes are queued for retry so an open issue is never mistaken for a reopened one.
- After merge, `sup` deletes the remote `sup/<item>` branch on `origin` (`delete_merged_branches`, on by default) using `--force-with-lease` so deletion happens only if the branch still points to the merged commit. Fork PRs and non-`sup/` branches are never touched.

## Merge Conflicts

After every merge and every 5 minutes, `sup` fetches `origin/<base>` and runs an in-memory `git merge-tree` for each unmerged PR without touching any checkout.

- A PR waiting for review that no longer merges cleanly is sent back to its coder with the conflicting files before any reviewer starts; replacement coders receive the same list.
- A coder currently fixing findings gets an extra message telling it to merge the base before pushing.
- An active review round is not interrupted; conflicts go back together with that round's findings.
- On `sup report pr` and `sup report pushed`, `sup` checks locally first. Conflicting PRs are registered on `pr` and sent straight back to the coder; conflicting `pushed` reports are rejected outright.
- Each PR head is notified at most once. When the check cannot run (commit not local, git older than 2.38), `sup` logs and does not block.
- Before the first review, a coder may rebase or merge `origin/<base>`. After a round has been reviewed, it must merge—rebasing rewrites commits the reviewer already checked and breaks incremental re-review.
- On daemon startup, if `rerere.enabled` is unset across git config levels, `sup` enables git rerere for the repo so repeated conflicts resolve automatically. Set `rerere = false` or configure `rerere.enabled` explicitly to opt out.
