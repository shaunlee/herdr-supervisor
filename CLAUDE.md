# sup Development Guide

For people and agents working in this repository. For usage, see `README.md`.

## Build and Deploy

- Always build with `scripts/build.sh`: it stamps the version as `YYMMDD.N` (build date plus the git revision count `git rev-list --count HEAD`, e.g. `261124.11`), then swaps the new binary in atomically.
- Never overwrite `bin/sup` directly with `go build -o bin/sup`: on macOS, overwriting a running binary in place causes the kernel to kill subsequent execs, and it omits the version stamp.
- It also builds the Linux binaries `bin/sup-linux-amd64` and `bin/sup-linux-arm64` with the same version, for Linux and WSL2 on Windows (there is no native Windows build). If a Linux build fails, the whole build fails and `bin/sup` is not replaced.
- `~/.local/bin/sup` symlinks to `bin/sup`, so building also deploys. Daemons with `auto_upgrade` enabled hot-upgrade automatically.
- After editing code, run `gofmt -l internal cmd`, `go vet ./...`, and `go test ./...`. For concurrency changes, also run `go test -race ./internal/engine ./internal/gitwt ./internal/tracker ./internal/daemon`.

## Testing

- Unit tests use a fake herdr, fake tracker, and fake worktree manager (`internal/engine/engine_test.go`). `gitwt` tests run real git in temporary directories.
- When fixing a bug, verify the new test catches it: temporarily revert the fix and confirm the test fails; reapply the fix and run it 10 times (`-count=10`) with no failures.
- Do not create findings tracking files (such as `FINDINGS-STATUS.md`); describe what you fixed directly in your reply.

### Live Testing (real herdr, claude, and Gitea)

Run only in the isolated herdr session `suptest`. Never touch the user's default herdr session or modify their herdr config. Steps:

1. Create a temp directory `E=$(mktemp -d /tmp/supasg.XXXX)` and copy `bin/sup` to `$E/bin/sup` (copy then `mv`). To test undeployed changes, build with `go build -o $E/bin/sup.new ./cmd/sup` and `mv` it into place: `scripts/build.sh` would hot-upgrade the user's running daemons.
2. Create a throwaway Gitea repo (`gt repo create sup-asg-e2e`) and clone it to `$E/repo`. Configure a local git identity inside the repo (`git config user.name "sup e2e"`, `git config user.email "sup-e2e@localhost"`) without touching global git config. Add a small project and an issue (currently a small Python calculator adding `sub`).
3. Start the isolated herdr: run `env -u HERDR_SOCKET_PATH -u HERDR_ENV -u HERDR_PANE_ID -u HERDR_TAB_ID -u HERDR_WORKSPACE_ID -u SUP_AGENT -u SUP_TOKEN` with `SUP_STATE_DIR=$E/state SUP_CONFIG_HOME=$E/cfg PATH=$E/bin:$PATH`, then `herdr --session suptest server`. Pane environments come from the herdr server, not your shell; without these variables on the server, daemons and agents spawned in panes fall back to `~/.local/state/sup/`. Because the user's zsh config prepends `~/.local/bin` to `PATH`, `sup` inside panes would otherwise resolve to the installed binary: create `$E/zdot/.zshenv`, `.zprofile`, and `.zshrc` that each source the corresponding file in `$HOME`, append `export PATH=$E/bin:$PATH` at the end of `.zshrc`, and start the server with `ZDOTDIR=$E/zdot`. Run `which sup` in a pane to confirm it resolves to `$E/bin/sup`; the `sup ...` line in `daemon.log` must also point to `$E/bin/sup`. Do not modify the user's shell config.
4. Environment variables: `HERDR_SOCKET_PATH=~/.config/herdr/sessions/suptest/herdr.sock`, `SUP_STATE_DIR=$E/state`, `SUP_CONFIG_HOME=$E/cfg`, with `$E/bin` at the front of `PATH`; unset `HERDR_PANE_ID` and other pane variables as well as `SUP_AGENT` and `SUP_TOKEN`.
5. Write `$E/repo/.supervisor/config.toml` (Gitea tracker, `auto_dispatch`, `auto_review`, and `claims` enabled, `auto_upgrade` disabled; omit workspace since `sup` does not store herdr IDs). Run `herdr workspace create --cwd $E/repo` to get its root pane, then run `herdr pane run <pane> "cd $E/repo && sup daemon"` to start the daemon there: with no coordinator, agents open in the daemon's workspace. The socket path on the first line of `daemon.log` must be under `$E`; if not, stop the daemon immediately and clean up any files created under `~/.local/state/sup/`.
6. Wait until `.supervisor/daemon.log` logs `"All issues and PRs are closed"`, then inspect the results (`sup status`, `git worktree list`, and logs).

**Clean up immediately after testing** and verify each item is gone:

- Run `sup down` to stop the daemon process;
- Run `herdr session stop suptest` and `herdr session delete suptest`;
- Run `gt repo delete <owner>/sup-asg-e2e --yes`;
- Remove `$E`;
- Remove the test path's project entry from `~/.claude.json` and the matching directory under `~/.claude/projects/`;
- Diff `/tmp` before and after the run so no agent temp files remain.

Do not touch anything not created by this test (other processes or other files).

## Design Principles Not to Regress

These came out of multiple review rounds hitting new edge cases in the same areas, followed by redesigns. When changing this code, keep these principles intact instead of slipping back to ad-hoc checks.

- **Move, do not delete, when retiring worktrees** (`internal/gitwt`): `RemoveSafely` moves the checkout into `.supervisor/attic/` with `git worktree move`, then detaches HEAD to free the branch.
  - Only two places actually delete a checkout: immediately after moving if it passes `purgeGate` (ignored files are rebuildable build output and go with it), and during periodic `PurgeAttic` re-checks if it passes. There is no waiting period in days: anything left in the attic holds real work and stays until a human removes it.
  - Both paths run `purgeGate` fresh at deletion time; neither reuses an earlier verdict.
  - `purgeGate` refuses to delete on any unusual state rather than judging whether that state is safe: modifications, untracked files, index `assume-unchanged` / `skip-worktree` flags, submodules, in-progress git operations, worktree-local refs, or commits not kept alive by another ref.
  - Do not rely on `git worktree remove`'s own checks; they are affected by `status.showUntrackedFiles`.
  - `Detached` and `PRHead` never reuse an existing checkout at the target path: the old one is moved away by the same rules and rebuilt fresh.
- **Settle claims through periodic reconciliation** (`internal/engine/claim.go`):
  - Before posting an active claim, record the issue in `St.ClaimSettle` and save state.
  - On each reconcile, `settleClaims` reads back claims for issues we are no longer working on; if our latest claim is still active, it posts `released`, then removes the entry only after reading back confirmation.
  - Checks at write time are only the first line of defense; do not try to plug every race window at write time.
- **Always close panes through `closePane`** (`internal/engine/panes.go`): herdr reuses pane IDs for new terminals, and gives every pane a new terminal when it restarts or hands over to a new server.
  - `identify` is the only judge of whose pane it is, for closing, polling and typing alike: the terminal recorded at spawn, else the shell process (PID and start; a handoff keeps it), else the agent's name with its session, else, with no agent in the pane, the label. Partial evidence is "unsure", never "not ours". The same terminal or shell is not enough while somebody else's agent is in it: a human may have resumed the conversation there. Do not add a second check elsewhere.
  - If it cannot tell, leave the pane open. A released agent's pane goes to `retryLeftovers`; an agent still on the roster stays there, and the next poll looks again. Until the pane is gone its worktree (`Leftover.Holds`) is neither removed nor given to another agent.
  - Until an agent is proven ours, learn nothing from it (its recorded terminal and session are the evidence), type nothing into it and do not show its screen: outside `Poll`, go through `reach` or `readPane`, and while starting an agent through `startingPane` and `reachIn`, again on every retry. A missing terminal or session proves nothing.
  - Never call `Herdr.PaneClose` anywhere outside `closeIfOurs`.
- **Replace an agent that herdr restarted, never adopt it**: herdr resumes it without our environment, role, model and permissions. Close its pane first and only then forget it, so two agents never share a worktree. The same shell process means a handoff: keep the agent.
  - The coordinator is the exception: its conversation is the human's, so it is restarted with that conversation (`internal/engine/coordback.go`), only when idle, and only if `sup start` launched it. Its record stays untouched until it is known whether herdr restarted it.
- **When reviews keep turning up new edge cases in the same area, or a fix introduces regressions, propose a redesign instead of patching one more case.**
