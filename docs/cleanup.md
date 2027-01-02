# Cleanup: panes, resources, and worktrees

## Closing panes and cleanup

### Closing panes

- herdr gives pane IDs to other terminals once they are free, so before closing a pane sup checks that it still holds the terminal the agent started in. If it can't confirm that, it leaves the pane open and sends a single notice. This holds across daemon restarts, unexpected exits and releases.
- When sup retries closing a pane and the pane now holds a different terminal, it counts the pane as closed and leaves it alone. Old records with no terminal ID are closed only if herdr still shows the same agent name in the pane; otherwise sup asks the coordinator to check.
- If a retry still can't tell who is in the pane, the pane stays open and the cleanup record stays too, to be checked again quietly every cycle, with a single notice. Until then the worktree and the scratch directory are kept, and the branch won't be handed out with that checkout (reminded hourly). Once the pane is gone or holds a different terminal, cleanup goes on as usual. Markers left by older versions are recognized the same way.

### Retries and removing worktrees

- Failed pane closes and worktree removals are saved in the state and retried. The coordinator hears about it after 3 failures in a row.
- A worktree is removed in the background, and only after the removal record is safely saved in the state (if saving fails, the removal waits). The record is cleared only when the removal succeeds, so a daemon that restarts halfway through removes it again.
- A worktree that is queued for removal, being removed or waiting for a retry is never given to a new agent; dispatch waits until the removal is done. A worktree another agent uses is never removed. When a pane can't be closed, its worktree waits until the pane does close, since the agent may still be working in it.
- Removing worktrees only ever touches direct children of `.supervisor/worktrees/` that git knows as worktrees.

### Scratch directories

Each agent gets `$SUP_SCRATCH` (`.supervisor/run/scratch/<agent>/`, outside its worktree) for report files, PR and issue bodies, and other temporary files, instead of `/tmp`. sup deletes `$SUP_SCRATCH` when it releases the agent, so an agent doesn't have to clean it, even one released right after it reports `merged`, like a reviewer.

Agents are told not to delete `$SUP_SCRATCH` or anything in it; when they need an empty directory, they make a new subdirectory. A cleanup command such as `rm -rf $SUP_SCRATCH/*` would stop for approval every single time. Nothing in `$SUP_SCRATCH` is deleted by an agent, and screenshots are kept at cleanup too.

If a pane can't be closed (the agent may still be running), its scratch directory stays until the pane does close. A scratch directory is always empty when its agent starts. Ones left behind by a failed launch or a daemon crash are deleted by an hourly sweep, but only once every file in them has gone 24 hours without a change (editing a file in place counts as a change), and no pane that couldn't be closed or identified might still be using them.

### Deleting files with `rm`

These rules apply to every `rm`, including the ones agents put in scripts (clearing old screenshots before taking new ones, say).

- An `rm` names the path it deletes. `cd` followed by `rm -rf ./*` is not allowed: if the `cd` fails, it deletes the agent's worktree.
- A path that comes from a variable is written `"${DIR:?}"` (`rm -rf "${DIR:?}"`), so an empty variable makes the command fail instead of deleting from `/`.
- When an `rm` in a script stops for approval once, the agent fixes the script before running it again; otherwise it stops on every run. Its own script it fixes in place. A script that belongs to the project it fixes in its PR if that is in scope, or else it files a follow-up issue and runs the corrected line itself meanwhile.
- When the agent chooses the path and needs a clean directory, it makes a new one (a new subdirectory, or `mktemp -d` under `$SUP_SCRATCH`) instead of emptying the old one, which waits until cleanup. Only a path a tool fixes (build output, `test-results/`) is deleted, by its full path.

The coordinator turns down `rm` prompts that break these rules and asks for the command to be rewritten. An `rm` that empties a directory to reuse it, or deletes screenshots, is turned down however it is written, and the worker is told to make a new subdirectory. When the `rm` comes from a script the worker wrote, it is told to fix the script, without filing an issue or asking a human.

### Resources agents create

The aim is to remove everything created for development and testing as soon as it is no longer needed, without ever hitting another agent's resources.

#### Recording

Several agents share the machine, so agents put their agent name into the names of containers, compose projects, databases and test accounts, followed by a few random characters, and label containers, networks and volumes `sup.agent=<agent>`. Before they create one, they add a line for it to `.supervisor/run/<agent>-resources.md`: what it is and how to remove it (container or project name, path; the port only to identify it; for a process, the line `ps -p <pid> -o pid=,lstart=,command=` prints, added right after it starts). An agent can be stopped halfway through starting its services, and only what is recorded gets cleaned up. Once it is gone, the line starts with `[removed]`; if it can't be removed, with `[left: <reason>]`, and the reason is passed on to you.

#### Removing

Agents stop and remove only by the PID or name recorded, never by a pattern or a port (`pkill -f node`, `kill $(lsof -ti :3000)`, `docker rm -f $(docker ps -aq)`), since that kills other agents' services. A recorded name alone doesn't prove whose a resource is, since the line is written first: an agent cleaning up after another removes a container, network or volume only if it carries that agent's `sup.agent` label, belongs to a compose project named after that agent, or has the ID recorded for it, and anything else only if its name holds that agent's name. What it can't tell, or a process recorded without its `ps` line, is marked `[left: …]` and passed on to you. PIDs are reused once a process ends, so before stopping one, the agent runs the same `ps` again and compares the start time and command. If they differ, the process is already gone: the line gets `[removed]` and nothing is stopped. The coordinator turns down any stop or delete that finds its target by pattern or port, and any deletion of a shared cache; when such a command comes from a script, the script gets fixed first, as with `rm`.

#### Ports and shared caches

Services start on a free port (let the tool pick one, or check first), and the port is recorded. When a port is taken, the agent picks another rather than stopping whatever holds it. Where the project hardcodes a port (an e2e config, a compose file), the agent overrides it for the run with an environment variable or a flag and doesn't commit that; if it can't be overridden, it waits and tries again, and after a few tries uses `sup ask`. Shared caches and tools aren't the agent's resources, even when it downloaded them: Playwright's browsers, npm and pip caches, docker images it pulled. They are never recorded or deleted. Neither is what sits in `$SUP_SCRATCH` (a venv, logs), since sup deletes `$SUP_SCRATCH` on release.

#### Before reporting

When an agent reports the end of its work (`cleaned`, `done`, `merged`, `options`), sup checks its resource record, and the records of earlier agents it took over from that have exited. The report is rejected while any line is unmarked.

#### Agents that exit before cleaning up

An item keeps track of every agent that worked on it, workers and reviewers separately. The next agent in the same role (the implementing designer after the options, a replacement worker or reviewer), and a worker sent to clean up, get the record paths of the agents before them that have exited, and clean up their unmarked lines too.

If unmarked lines are left when the item ends (because an agent died), sup doesn't end it right away. It starts one agent on a detached checkout of the base branch to sweep them up, without claiming the issue, which is closed by then, and ends the item afterwards. It tries this once: if the sweep agent fails to start or dies, the item ends anyway. If the item itself goes to another sup (its issue is claimed or taken over elsewhere), or is dropped, our agents on it are stopped at once, and the cleanup gets a task of its own: sup remembers the stopped agents across restarts, waits until their panes are gone, and then starts one agent that removes what they recorded on this machine. It leaves the issue, the PR and the branch alone. The same goes for an agent that is stopped while it is still starting. With nothing unmarked, no task is created. A record that can't be read is never deleted or taken for empty: sup keeps trying it and tells the coordinator once; the message closes by itself when the record can be read again. If that agent fails too, you get an FYI that names the records.

Items that are held or waiting for an ownership check skip the sweep and get an FYI instead. Agents in the cleanup phase never claim issues. What isn't recorded isn't deleted, and goes in the report. With no record at all, the agent removes only what clearly belongs to this work (named after its agent or branch, or inside its worktree) and reports the rest.

#### What sup deletes itself

When an item ends, sup deletes resource records in which every line is `[removed]`. Records with unmarked or `[left: …]` lines are kept, and an FYI asks the coordinator to pass them on to you. Local screenshots are deleted only when the tracker is confirmed to have the same file. When the item ends, sup lists the attachments on its issue, its PR and any issues the report mentions, and deletes a local screenshot only when both its file name and its size match (symlinks are never deleted), then removes the subdirectories this leaves empty. Anything it can't confirm, or can't reach the tracker for, stays. Only Gitea supports this check at the moment (`gt issue/pr attachment list`); screenshots on other trackers are kept. designer, qa and ux-audit all put their screenshots on issues or PRs as images, so the local copies can usually be deleted.

#### What agents never delete

Agents never delete anything under `.supervisor/run/` (scratch, screenshots, reports, resource records), not even during cleanup; resource records only get marked. The coordinator turns down any `rm` aimed at `.supervisor/run/`. Reports (`researcher`, `qa`, `ux-audit`) are deliverables and are kept for good. A designer builds its option prototypes in new subdirectories under `$SUP_SCRATCH`, which sup deletes on release, and stops the servers and browsers it started before reporting `options`, because there is no cleanup phase after options.

### When herdr restarts

After a reboot or a herdr restart, herdr reopens the panes and resumes each agent's conversation, but without what sup started it with: its identity (so it can't report), its role, its model and its permissions. sup closes such an agent and starts a new one. An agent working on a branch is followed by one in the same worktree, so uncommitted changes are kept; one without a branch, such as a reviewer, gets a fresh checkout, and the old one is removed following the attic rules below. The old conversation isn't carried over. This doesn't count as an agent dying, and an item on hold gets its new agent after `sup unhold`. `herdr update --handoff` keeps the agents running, and sup leaves them alone.

sup closes a pane, sends anything to it or shows it with `sup read` only when it can tell that the pane is still its agent's. If it can't, for example because you resumed the conversation there yourself, the pane stays open, its worktree is neither removed nor given to another agent, and the coordinator gets an FYI asking you to look at the pane. Once you close it, the rest goes on by itself. Agents started by a sup version that didn't record the pane's process yet, and restarted before the update, also get an FYI only: sup can't tell a restart from a handoff for them.

### Orphan and parked worktrees

- `.supervisor/worktrees/` is scanned every hour. A worktree no agent and no active item uses is noted; if it is still unused 24 hours later, it is removed following the attic rules below. This catches leftovers from older versions and crashes. Worktrees left in place because they had local changes are not touched again; they are yours to decide on.
- Worktrees left by parked agents are removed following the attic rules when their item ends, whether it finished normally, was merged or closed outside the workflow, or was retired.

### Agent sessions

Coding agents store their sessions by working directory, so every worktree leaves a directory behind in the agent's own data. sup records the ID of each session it starts in a worktree, and the hourly sweep deletes those sessions `timing.session_keep_days` days (default 7; `0` means at once) after it first finds the worktree gone.

- Covered: `claude` (`projects/` in `~/.claude`), `pi` (`~/.pi/agent/sessions/`) and `grok` (`~/.grok/sessions/`), or wherever `CLAUDE_CONFIG_DIR`, `PI_CODING_AGENT_DIR` and `GROK_HOME` point in the daemon's environment. `codex` doesn't store sessions by directory. The project entries in `~/.claude.json` are not removed, because claude writes that file itself.
- A session a worker or the coordinator is running now, or that the coordinator would resume, stays.
- A worktree in the attic isn't gone: its sessions stay as long as it does.
- Only a session whose ID sup recorded, stored under the worktree it ran in, is deleted. The directory goes too if that leaves it empty; anything else in it (memory notes, a prompt history, sessions sup didn't start, including one opened with `/clear` or `/resume` in an agent's pane) stays, and so does the directory.
- Sessions from before sup kept this record are found through the worker sessions its items still list, and their days count from the first sweep after the upgrade. That search runs once, so a store that is missing at that moment (an unmounted disk) is not searched later. Other old sessions are yours to delete.
- sup remembers which store a session was in. If that store is missing (an unmounted disk, say), it tries again later.
- Each repo's daemon cleans up only its own sessions.

## Removing worktrees (attic)

Every worktree removal follows these rules: a normal `cleaned`, worktrees of parked agents, orphan worktrees, and stale checkouts at `qa`/`reviewer` paths. sup creates these directories for its agents. Ignored files in them (build output, `node_modules`, `target`, caches, `.env`) are produced by agents and tests and can be rebuilt.

1. **Move first, never delete directly.** `git worktree move` moves the checkout into `.supervisor/attic/<name>-<timestamp>`. Git still knows it, and its index, a rebase or merge in progress, commits that exist only there, and untracked and ignored files all stay as they were. Then HEAD is detached, which frees the branch for the agent that takes over.
2. **Leave in place what git refuses to move:** locked worktrees (`git worktree lock`; the notice includes the reason for the lock, and the worktree moves once it is unlocked) and worktrees with initialized submodules (git can't move them; handle these yourself).
3. **Check right after moving.** If nothing is left but ignored files, sup deletes the worktree there and then, ignored files included, with `git worktree remove` (without `--force`, so git checks too). Anything unusual keeps it:
   - modified, deleted or untracked files (checked with explicit flags, so `status.showUntrackedFiles` has no effect);
   - index entries marked `assume-unchanged` or `skip-worktree` (whether or not their content or mode changed);
   - initialized submodules;
   - a git operation in progress;
   - refs of the worktree's own;
   - a HEAD commit no ref reaches: local branches and tags, branches currently on `origin`, any ref `origin` lists (PR refs included), or the merged PR head recorded when the worktree was moved to the attic.

   If sup can't check (`origin` unreachable, for example), it keeps the worktree until the next sweep. For a kept worktree the coordinator gets a notice with its attic path, saying it is for a human to deal with. The coordinator passes it on and never deletes it or tells a worker to. The same goes for kept branches, worktrees left in place, and panes that couldn't be closed.
4. **No waiting period in the attic.** Everything left there holds real work and stays until you look at it and delete it. The hourly sweep checks each attic entry again from scratch, without reusing earlier verdicts, deletes only those that now pass, and tells the coordinator at most once about each one it keeps.
   - If git can't list the worktrees (the daemon is shutting down, git timed out), the sweep deletes nothing.
   - Directories with a `.git` entry that git doesn't list, or that git lists but whose `.git` can't be read, are kept, with the reason noted.
   - Attic entries left by older versions (plain directories with no `.git`, not listed by git, holding only ignored files) are removed on the next sweep. Half-finished `.supervisor/attic/.removing-*` directories from older versions are never swept; the next retry of that removal moves them back and handles them under these rules.
5. **Local branches** are deleted only when no checkout uses them and their tip commit is kept somewhere else: it is (or comes before) the merged PR head, or it is on another local branch or tag, or on a branch currently on `origin`.
   - Which branches `origin` has right now comes from sup's own mirror refs (`refs/sup/origin/*`, refreshed with `fetch --prune` before each check, and unaffected by `remote.origin.fetch`), not from the `origin/*` tracking refs, which can go stale and stay around when the refspec covers only some branches. Other remotes don't count.
   - When deleting a branch, sup checks that it still points at the commit it just checked. If new commits arrived since, the branch is kept and the coordinator is told.
   - If `origin` can't be reached and no local ref keeps the commit, sup doesn't decide and tries again on the next sweep.
