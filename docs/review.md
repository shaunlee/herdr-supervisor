# Review and merge rules

## PR verification

On `sup report pr`, sup asks the tracker whether the PR exists, isn't from a fork, was opened by its own account, has the worker's branch as its head, and isn't already registered to another item (one PR per issue).

- Finding PRs again after a daemon restart goes through the same checks. A branch named `sup/<item>` is not enough: only a PR in the same repo, opened by sup's account, is reattached. Anything else is treated as an external PR.
- A PR that shows up before its issue is first treated as external. Once the issue appears and the PR passes the same checks, sup moves the PR, and any review under way, over to the issue, without starting a coder.

How the reviewer's checkout is made:

- sup fetches the PR's own ref first (`refs/pull/N/head` on GitHub and Gitea, `refs/merge-requests/N/head` on GitLab; both work for PRs from forks too), and falls back to the head branch on `origin`. The commit checked out has to match the head SHA the tracker reports.
- If the tracker doesn't report the head SHA, only a successful fetch of the PR's own ref counts; a branch with the same name on `origin` does not. If the full head SHA is already present locally, sup uses it without waiting for a fetch.
- If the exact commit can't be fetched or checked, no reviewer starts, and the coordinator is told. sup never uses the base branch or another ref in its place.
- Agent names are never reused, so a checkout already sitting at the target path is a leftover. sup never reuses it: it moves it away following [Removing worktrees (attic)](cleanup.md#removing-worktrees-attic) and creates a fresh checkout. If git refuses to move it, the reviewer doesn't start and the coordinator is told. sup makes sure it can get the PR's head commit before it touches the existing checkout; if it can't, the old checkout stays.

## Review report verification

Reviewers work in a fixed order, so that every count comes from the same list:

1. Write the report file, one numbered line per finding.
2. Count the tally from that file (for example `P1x3 P2x2`) and put it on line 1.
3. Post the review: one inline comment per finding, starting with the same severity as its line in the file. Line 1 of the review summary is the tally, copied unchanged; the summary lists no findings.
4. Add each comment's ID to the end of its line in the file, for example `1. [P1] a.go:3, …, expected fix (comment:9762)`, and run `sup report findings`.

When the real place of a problem is outside the diff (a missing test, a caller broken by a changed signature, a conflict), the inline comment goes on the changed line that caused it and names the real place in its text.

sup first counts the report itself, and sends it back if a finding has no severity or the tally doesn't add up. Then it lists the PR's inline comments from the tracker and sends the report back if:

- a finding has no comment ID, or cites an ID that isn't an inline comment on this PR;
- it cites a thread from an earlier round without a reply in this round (on re-review, an old finding that is still unfixed gets a reply in its original thread);
- two findings cite the same comment, or, on GitHub, the same thread;
- too few comments were posted this round. Each comment from this round backs at most one finding, so citing an older comment on the same line can't count twice;
- the severity doesn't match the tag the comment starts with. sup goes by the comment that backs the finding in this round (a re-review reply can change the severity of an unfixed finding by starting with the new one); failing that, the comment the finding cites; failing that, the first comment of the thread. When several findings on one line use replies from this round, sup can't tell which reply belongs to which, so it checks each against the comment it cites.

What counts as one thread: GitHub has reply links (`in_reply_to_id`), so two threads on the same line are kept apart. Gitea has none, so all comments on one line are one thread. These checks run on GitHub and Gitea. On trackers that can't list inline comments, or when the API errors, sup logs it and lets the report through.

The report's `Out of scope:` section lists the issues the reviewer filed for problems outside the issue's scope. sup checks that each exists, is open and isn't the current issue, and sends the report back otherwise. Once the report is accepted, sup tells the coordinator, and the new issues are dispatched like any other (if `tracker.authors` is set, it has to include your own login).

Then sup forwards the findings and the tally to the coder and tells the coordinator. It posts no tally of its own on the PR; the line at the top of the reviewer's summary is the only one.

## Review scope

The issue sets the scope. A finding has to be one of:

- an issue requirement missing or implemented wrongly;
- a bug, regression, security hole, data loss, or broken build or test caused by the PR (in code that depends on it, too);
- missing tests for code the PR adds or changes;
- a comment the PR adds or changes that code could say instead: one that repeats what the code does, stands in for a rename or an extracted function, narrates the change, or is commented-out code. These are `[P3]`. Comments that explain why are fine.

Each inline comment says which requirement of the issue it breaks, or which changed line caused the problem. Anything unrelated to the issue is out of scope and never blocks the merge: bugs in code the PR doesn't touch, hardening or edge cases the issue didn't ask for and the change didn't cause, refactoring, style. The reviewer files a separate issue for each and lists them under `Out of scope:`. A coder who thinks a finding is out of scope replies in its thread with the reason, and the reviewer, if it agrees, turns it into a new issue. Coders handle unrelated problems they find while working the same way: a new issue, not a bigger PR.

## Re-reviews

The same reviewer has already read the whole PR, so a re-review looks only at what changed since the last commit it reviewed (`git diff <prev> <new-head>`), the code those changes touch, and the coder's replies in the threads. It doesn't read everything again.

- The starting point is always the commit of a round that really finished (one that reported findings), not a commit the reviewer was only told about. If the coder pushes twice while the reviewer is stuck, the second notice still starts from the last finished round, so nothing in between is skipped.
- If new commits arrive while a round is still going, sup can't know what the reviewer saw, so the starting point stays where it was after that round.
- If the previous commit is missing, or history was rewritten (the previous commit isn't an ancestor of the new head), the re-review covers the whole PR.
- Only the reviewer that finished that round gets the incremental starting point. sup recognizes it by agent name, its session, and the CLI session herdr reports. A new reviewer, or the same one whose CLI restarted in a new session, reviews the whole PR every time until it has finished a round of its own.
  - Any change in the session herdr reports counts as a new session, including one already different the first time sup sees it.
  - When the coder reports `pushed`, sup asks herdr for the reviewer's current session straight away instead of waiting for the next poll. If the session can't be read, or herdr leaves out a session it reported before, sup treats it as changed and asks for a full review.
  - A queued incremental re-review notice that is delivered after the reviewer has changed is turned into a full review before it is sent.
  - herdr doesn't report sessions for claude at the moment, so this only works for CLIs that do report them.
- `pushed` has to name the item's PR, and the PR head has to differ from the last reviewed commit. Reporting with nothing new pushed is rejected.

A re-review doesn't reopen the review. In code nobody changed since the last finished round, the reviewer can only open new `[P0]` and `[P1]` findings, and those have to be fixed in this PR, not moved to follow-up issues. `[P2]` and `[P3]` observations there become follow-up issues and don't block the merge.

- sup checks that every new `[P2]` or `[P3]` thread sits on a line changed since the previous reviewed commit (`git diff <prev> <new-head>`). If not, it sends the report back and tells the reviewer to file a follow-up issue, reply in the thread with the issue number and resolve it, fix the tally, and report again.
- Replies in existing threads (findings from earlier rounds that are still unfixed) have no such limit. When a new change breaks code that wasn't touched, the finding goes on the changed line that caused it.
- Lines that came in by merging the base branch aren't the PR's changes, and new `[P2]`/`[P3]` threads can't go on them either.
- This rule is in the re-review notice and in the task of a replacement reviewer. sup enforces it only on reviewers that were given it (re-reviews sent by older versions don't count).
- Where sup can't tell (a push in the middle of a round, a missing commit or rewritten history, a comment on a deleted line, a tracker that can't list inline comments), it doesn't block the report.

## Merge verification

- The reviewer's merge command is pinned to the reviewed commit (`--match-head-commit` for `gh` and `gt`, `--sha` for `glab`), so commits pushed after the review can't slip in.
- sup accepts `merged` only for the item's own registered PR (`--pr` with any other number is refused), and confirms with the tracker that it is merged. A merge can't be undone, so if the merged head isn't the reviewed commit, sup tells the coordinator to look at the commits nobody reviewed.
- A merge done outside the workflow is checked the same way. If a reviewer is still working when that happens, sup waits up to 10 minutes for it to report `merged`, but only if the merged head is the reviewed commit; otherwise it doesn't wait.
- If the issue is still open after the merge, sup closes it and tells the coder to clean up. A failed close is recorded and retried, so an issue left open is never mistaken for a reopened one.
- After the merge, sup deletes the `sup/<item>` branch on `origin` (`delete_merged_branches`, on by default) with `--force-with-lease`, so the branch is deleted only while it still points at the merged commit; if someone pushed to it after the merge, it stays. PRs from forks and branches outside `sup/` are never touched.

## Merge conflicts

After every merge and every 5 minutes, sup fetches `origin/<base>` and merges each unmerged PR in memory with `git merge-tree`, without touching any checkout.

- A PR waiting for review that no longer merges cleanly goes back to its coder, with the conflicting files, before any reviewer starts. If that coder is gone, its replacement gets the same list.
- A coder in the middle of fixing findings gets one more message: merge the base in before pushing.
- A review round that is under way isn't interrupted. The conflict goes back to the coder together with that round's findings.
- On `sup report pr` and `sup report pushed`, sup checks locally first. A conflicting PR is still registered on `pr` but goes straight back to the coder; a conflicting `pushed` is rejected.
- Each PR head is reported once. When the check can't run (the commit isn't local, git is older than 2.38), sup logs it and doesn't block anything.
- Before the first review, a coder can rebase onto `origin/<base>` or merge it. After a round has been reviewed, it has to merge: rebasing rewrites commits the reviewer has already checked, and the next re-review can no longer look at just the increment.
- When the daemon starts and `rerere.enabled` isn't set at any level of the git config, sup turns git rerere on for the repo, so a conflict resolved once is resolved the same way the next time. To opt out, set `rerere = false` or set `rerere.enabled` yourself.
