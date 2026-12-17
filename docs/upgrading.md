# Upgrading sup (Hot Upgrade)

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
