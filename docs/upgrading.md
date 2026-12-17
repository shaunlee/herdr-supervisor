# Upgrading sup (hot upgrade)

When you rebuild the binary, every running daemon moves to it on its own:

1. Every 2 seconds the daemon looks at its own executable.
2. Once the file has changed and then stayed the same for at least 3 seconds, the daemon runs `sup version` on it. That shows the new binary starts at all, and tells the daemon which handoff features it supports.
3. If it supports the check, the daemon runs `sup daemon --check` with the new binary. This loads the repo's config, the role files (templates included), the tracker and the state, and starts nothing. If the check fails, the daemon stays on the old binary and tells the coordinator.
4. The daemon stops launching agents, waits for the spawns already under way, and saves its state.
5. It replaces itself with `exec`, so the PID and the herdr pane stay the same. If the new binary supports lock handoff, the single-instance file lock carries across the `exec` and a second daemon never gets a gap to start in. When you downgrade to a binary without that support, the new process takes the lock again instead. Either way it reloads the state and goes on managing the running workers.

A new binary that won't run is skipped and logged, and the old daemon keeps running. Set `auto_upgrade = false` if you would rather upgrade by hand.

Install a new binary by writing it to a temporary file and renaming it, as `scripts/build.sh` does, or with `cp sup ~/.local/bin/sup.new && mv -f ~/.local/bin/sup.new ~/.local/bin/sup`. On macOS, copying over a running executable with `cp` makes the kernel kill whatever starts from it next (`killed`, exit 137), and the upgrade fails with `new sup binary rejected: ... signal: killed`. To recover, install the binary again by renaming and run `sup upgrade`.

- `sup version` prints the version, for example `sup 261124.11`.
- `sup upgrade` upgrades every running team now and prints a line per team, such as `app  261124.10 -> 261124.11`. A daemon decides whether a binary is new by its content hash, not by the version string.
- `sup reload` reloads the config and role files of the current repo.

Agents that are already running keep the role instructions they started with; agents started afterwards get the new ones. The coordinator gets them when it restarts.
