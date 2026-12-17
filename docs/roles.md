# Roles: QA, design, and lessons

## Acceptance testing (qa)

The `qa` role checks the merged result rather than a single PR. In a detached checkout of `origin/<base>`, it checks each issue's requirements, runs the full unit and e2e test suites, goes through every flow the way a user would, and checks the docs against what the product actually does. `qa` never fixes anything. Each problem becomes a new issue whose title starts with `QA: `, and the team handles it like any other.

`qa` doesn't try to cover everything in one go. It plans first and then works step by step:

1. It lists the issues in scope and groups them by flow into steps of about an hour each, plus one step for the full test suite. For each step it writes down the issues, how to check them and a time limit, in `.supervisor/run/<agent>-acceptance-plan.md`.
2. It does one step at a time: reads the details of only that step's issues, checks only that group, writes the results into the report, and reports `sup report progress` (which goes to `daemon.log`). If a `qa` agent leaves partway, the next one carries on from the plan and report it left.
3. A step that runs past its time limit stops; `qa` notes what it didn't check and moves on. Requirements that weren't checked never count as passed. If anything is still unchecked after the last step, `qa` asks the coordinator with `sup ask` whether to keep checking or report as it is.
4. It files the issues, finishes the report and reports that it is done.

There are two kinds of acceptance:

- **Milestone acceptance** starts by itself once every issue in a milestone is done, and covers all the issues in that milestone. `qa` files the problems that block acceptance into the same milestone, so when they are fixed and the milestone is done again, another round starts. That round first checks again what failed last time and the flows it affects.
- **Full acceptance** starts by itself when the repo has no open issues at all (including issues outside the team's filters) and no active items, and covers every issue in the repo, closed ones included. Here too, another round runs once the issues `qa` filed are fixed. When all issues are done, milestone acceptance runs first and full acceptance after it; the "all done" notice waits until full acceptance passes.

To start one by hand, use `sup spawn qa --milestone <title>` or `sup spawn qa --all`, optionally with `-m "..."` for extra instructions. The settings are `[policy] qa_milestones`, `qa_full` (both on by default) and `qa_max_rounds`. [Acceptance rules](#acceptance-rules) covers what triggers acceptance, the report format, and what happens with several machines.

## Acceptance rules

- **Checkout.** A fresh `fetch` has to succeed first. If it fails, acceptance waits and tries again rather than checking a local copy that may be stale. The base branch comes from sup's mirror refs (`refs/sup/origin/*`, unaffected by `remote.origin.fetch`). A checkout already at the target path has to be a worktree sup registered (plain directories under the main checkout are never touched), and it isn't reused: it is moved away under the attic rules and created again. Protected paths (still in use, or being cleaned up) are refused before anything is moved. If the branch no longer exists on `origin` (the default branch was renamed and `main` deleted, say), sup doesn't fall back to a local branch with the same name. It doesn't start, says why, and asks you to set `base_branch` or run `git remote set-head origin --auto`.
- **What triggers it.** Milestone acceptance starts only for milestones sup has seen with open issues while it was running. Milestones already finished before its first start are not checked after the fact.
- **When a milestone counts as done.** sup asks the tracker directly whether the milestone has open issues (if that query fails, it isn't done), and also waits until every item in the milestone has ended, cleanup after the merge included.
- **Full acceptance covers the whole repo.** The count of open issues comes from a separate query to the tracker for the whole repo, not from the list used for dispatch, which may be filtered (`jira_jql`) or cut off at its limit. On Jira, "the whole project" is only ever `tracker.jira_project` (several projects separated by commas, for example `"APP, WEB"`); sup never guesses it from `jira_jql` or from the issues it has seen. Without it, full acceptance doesn't start by itself, and the coordinator is told once (`sup spawn qa --all` still works by hand). Milestone acceptance on Jira also covers the whole project, whatever `jira_jql` says.
- **Report format.** `qa` reports with `sup report done`, with `Result: PASS` or `Result: FAIL`, and lists the issues it filed under `Issues:`. sup checks that:
  - a `FAIL` lists at least one issue;
  - every listed issue exists, is open, and is within the team's scope (not filtered out by `authors` or labels);
  - for milestone acceptance, the issues behind a `FAIL` are in that milestone.

  A `PASS` may list follow-up issues that don't block, filed outside the milestone. Reports that break these rules are sent back. The verdict, the commit that was checked and the report's path go to the coordinator. The full report is in `.supervisor/run/<agent>-acceptance.md`. Screenshots are in `.supervisor/run/<agent>-shots/`, one subdirectory per step, never cleared by the agent, and are also embedded in the issues filed; local copies confirmed on the tracker are deleted when acceptance ends.
- **Round limit.** After `qa_max_rounds` rounds in a row (default 3) that still file issues, the next round waits for the coordinator (`sup unhold`). A `PASS` round that files no issues resets the count.
- **Several machines.** In `team` mode, or whenever sup sees another sup's claim in the repo, acceptance doesn't start by itself. The coordinator is asked to start it by hand on one machine; otherwise each machine would run its own `qa` and file the same issues.
- **Paused or offline.** Acceptance waits until the team is resumed and online.
- **Trackers.** Milestones are the tracker's own milestones on GitHub, Gitea and GitLab, and the first Fix Version on Jira.

## Design and UX scoring (designer, ux-audit)

### How the UI is scored

Both roles score against Nielsen's 10 usability heuristics (NN/g), plus accessibility (WCAG 2.2 AA), responsiveness, empty, loading and error states, and visual consistency.

- Each finding names the heuristic it breaks and uses Nielsen's severity scale: `0` not a problem, `1` cosmetic, `2` minor, `3` major, `4` catastrophe.
- Each finding comes with screenshots as evidence, stored in `.supervisor/run/<agent>-shots/`. Web UIs are captured with a headless browser (the project's Playwright, or `npx playwright` if it has none) at widths `390`, `768` and `1440`; native and mobile apps use simulators or emulators. A screen that can't be captured is recorded as "not checked" and is never scored from the code. Screenshots are embedded as images in the issues filed. When the item ends, sup deletes the local copies it can confirm are on the tracker (see [Resources agents create](cleanup.md#resources-agents-create)) and keeps the rest. Agents are told never to delete or empty this directory. Each new round goes into a new subdirectory (`before/`, `after/`, `round-2/` and so on), so old links keep working and nobody stalls on an `rm` approval prompt.
- A summary table gives the number of findings and the highest severity for each heuristic, with the commit that was checked, so scores can be compared between runs.

### designer

The designer designs and implements UI changes through a PR, reviewed like a coder's. It scores before and after, and attaches both sets of screenshots and score tables to the PR. It follows the project's design system (`DESIGN.md`, design tokens, the component library) and makes no style changes the issue didn't ask for. If the project has no design system yet, it first writes down the existing one in `DESIGN.md`. When a change needs business logic, API or data changes, it files issues for a coder instead of making them itself.

### A human picks the direction first

A designer doesn't build its own idea all the way to a merge. It goes like this:

1. The first designer captures the current screens (`before`), makes 2–3 mockups of possible directions (saved in `.supervisor/run/<agent>-shots/`, which outlives the agent's release), posts them as images on the issue and reports `sup report options`. Then it is released, so it holds no slot. Its worktree has to stay clean, so that the designer who implements starts from a clean state.
2. The item goes into `choosing` (`sup status` shows `choosing`). sup notifies you, and the coordinator gets a `PICK A DESIGN DIRECTION` message. This is a decision for you, so the reminders go to you rather than nagging the coordinator. If notifications can't be delivered, the coordinator tells you in the chat instead, and keeps being reminded. When notifications work, `sup ls` counts it among decisions waiting for a human. The claim heartbeat reports `choosing`, so other machines don't take the work for abandoned.
3. Once you have looked at the images on the issue, tell the coordinator what you want, and it passes it on. `sup pick <item> "pick B, make the logo smaller"` sends a new designer to build that direction. `sup pick <item> --again "too busy, make it simpler"` asks for new options with your feedback. To keep the current design, close the issue, and its PR if there is one. The coordinator's instructions forbid it to pick for you, and `sup answer`, `sup ack` and `sup unhold` can't close this message. sup can't tell whether you or the coordinator typed `sup pick`, though, so that part rests on the instructions.
4. The designer who implements looks at the chosen mockup, comments your chosen direction on the issue for the record, builds it, and opens a PR with the before and after images and paths. The reviewer compares the `after` screenshots with your chosen direction and sends back anything that doesn't match as `[P1]`. Feedback given with `--again` is likewise commented on the issue or PR by the designer who takes over. sup itself never comments on the tracker.

Until a direction is picked, sup starts no reviewer, so nothing unapproved can merge. If a designer opens a PR without options, or a PR was adopted or predates this feature, sup stops and treats that PR's before and after as the only option for you to decide on. `--again` then sends a designer to revise that PR, and you get to look at it again afterwards. PRs already in review before this feature shipped are not affected. A design PR nobody picked that is still open after its item ended is never reviewed as an external PR, even with `review_external_prs` on; sup asks the coordinator to close it instead. Ad-hoc tasks started with `sup spawn designer -m` have no issue to post options on and skip this step. An issue that is reopened after it was done goes through picking a direction again.

Small fixes don't need options. Add the `design-fix` label (`ux-audit` adds it itself to severity 1–2 findings), or run `sup pick <item> "implement as described"` before dispatch, and the designer implements straight from the issue, with the reviewer checking against the issue text; this isn't recorded as a direction a human picked. The `design-fix` label only counts before the issue is first dispatched. Added after the options have started, it is ignored, so an agent can't skip the choice by adding a label; use `sup pick` at that point. The label is also left out of the role-label table agents see, so other agents don't add it in passing when they file design issues.

`[roles.<role>] pick_direction` controls this step. It is `true` by default for `designer` and `false` for other PR roles; set it to `false` to turn it off for the designer, or turn it on for `writer` or `coder`.

Images on the tracker let you review from any device. On Gitea, `gt issue attachment upload` uploads attachments that show inline in comments and PR bodies (the links use Gitea's configured `ROOT_URL`, like its other pages). GitHub's `gh` can't upload images, so the designer creates a scratch worktree (`$SUP_SCRATCH/shots-wt`), pushes the images to a separate branch `sup-shots/<item>`, links to them, and removes that worktree with `git worktree remove` so the next designer can check the branch out (untested; the branch isn't deleted automatically). Other trackers have no upload path that has been checked, and the designer only lists local paths.

### ux-audit

ux-audit scores the UI on a detached checkout of the base branch and changes no code. Open an issue labelled `ux-audit` that names the screens or flows (or the whole product), or run `sup spawn ux-audit -m "scope"`. Like `qa`, it plans first and works step by step, and writes its report to `.supervisor/run/<agent>-ux-audit.md`. It files issues like this:

- severity 2 and up: one `UX: ` issue per finding;
- severity 1: one issue per screen;
- fixes that only touch the UI go to `designer`. Severity 1–2 get `design-fix` (the fix is spelled out, so no options), severity 3–4 get `design` (a redesign, so you pick a direction first). Fixes to logic, APIs or data get no role label and go to `coder`.

### Skills, image models and model defaults

If `ui-ux-pro-max` or `impeccable` is installed for the user or the project, both roles use those first, then other design skills. With none installed, they follow the checklist built into their role file and score in the same format.

When mockups or assets need an image model and none is set up, the agent finishes everything else first, then asks you through the coordinator with `sup ask`. API keys are never written into the repo, PRs, issues or reports.

On claude, `designer` and `ux-audit` use `opus` by default instead of `[roles.default]`'s model. They take `[roles.default]`'s `effort` (or `high` if it is unset), and drop `--disable-slash-commands` from the `args` they inherit from `[roles.default]`, so they still see installed skills. `model`, `effort` or `args` set under `[roles.designer]` or `[roles.ux-audit]` override these defaults. None of them apply when the role runs another agent kind.

## Learning from past incidents

sup records the trouble it sees for itself and from time to time turns it into proposed lessons. Only lessons you approve are given to later agents. There is nothing to set up.

### What is recorded

Facts sup observed itself, not what agents say about themselves. One entry per kind of incident per item, with a counter that goes up when it happens again:

- reports that were rejected (except rejections because sup was offline, was still checking who owns the item, or couldn't read the PR's state for a moment; rejections caused by other failures to read the tracker are still recorded for now, and `retro` judges them)
- review findings at `P0` or `P1`
- reviews that reach a third round
- agents that exit unexpectedly or report `failed`
- items the coordinator holds (`sup hold`) or escalates to you (`sup escalate`)
- PRs merged with commits nobody reviewed

An item that finishes without trouble records nothing.

### When retro runs

sup starts a `retro` agent once 3 items have had incidents since the last run, or once there has been any incident and a week has passed since the last run (on the first run, since the earliest fact). Runs are at least a day apart, wait while you have proposals you haven't answered, and respect `auto_dispatch = false` and `sup pause`. `retro` reads code, issues and PRs on a detached checkout of the base branch, changes nothing, and writes proposals. The coordinator can't start or assign `retro`. `retro` never holds anything up. If it reports `failed`, is released or held, or dies again after one respawn, the run simply ends, and what it read stays for the next run, at least a day later.

### Proposal rules

sup checks these and sends proposals that break them back to `retro`:

- A lesson is one concrete line for one role, at most 400 characters, naming the command, file or check that would have prevented the incident. Vague advice like "be careful" is ruled out (this one rests on `retro`'s instructions).
- Every proposal cites the items it comes from, and they have to be items sup recorded. A new lesson needs at least 2 different items. The exception is a serious event such as merging commits nobody reviewed, which can be proposed after one item; the proposal says it happened once.
- At most 8 lessons per role. When a role is full, a new proposal has to say which existing lessons it merges or replaces.
- At most 6 proposals per run; zero is fine.
- `retro` also checks the lessons already kept, and proposes rewriting or removing one when the files or commands it names are gone, it contradicts the facts, or the incident it was meant to stop happened again.
- Problems caused by sup itself (its checks, its instructions, its timing) don't become lessons for agents. They are listed separately for the coordinator to pass on to you, and need no answer.

### Deciding on proposals

When a `LESSONS TO KEEP?` message arrives, the coordinator shows you each proposal and its reasoning, and sup notifies you. Answer in plain words ("keep 1 and 3", "reword #2 to ...", "drop them all"), and the coordinator runs `sup lessons keep 1 3`, `sup lessons keep 2 -m "your wording"` or `sup lessons reject ...`. The coordinator's instructions forbid it to decide for you, and `sup answer` and `sup ack` can't close the message. Again, sup can't tell who ran `sup lessons`, so that part rests on the instructions.

Proposals you haven't answered wait for as long as it takes. They don't take effect and don't hold up any work. sup reminds you once a day without nudging the coordinator; if notifications fail, it hands the message to the coordinator once a day instead, to tell you in the chat. To see the lessons kept so far or remove one, ask the coordinator (`sup lessons`, `sup lessons remove L3`). Removing a lesson also withdraws pending proposals to rewrite or drop it.

### Who gets lessons, and where they are kept

Each new agent gets its role's kept lessons appended to its task. Agents already running don't get them.

Lessons are stored in `.supervisor/lessons.json`, in sup's own directory. Project files (`CLAUDE.md`, `AGENTS.md` and the like) are never changed. `.supervisor/` isn't tracked by git, so each machine learns on its own.
