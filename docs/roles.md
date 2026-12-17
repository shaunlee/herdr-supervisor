# Roles: QA, Design, and Lessons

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

## Acceptance Rules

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
