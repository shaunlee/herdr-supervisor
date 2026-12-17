# Known Limitations and Safety Notes

- sup is used in practice with Gitea (`gt`), on macOS and Linux. GitHub read parsing is verified (`SUP_LIVE_GITHUB=cli/cli go test ./internal/tracker -run Live`), while writes (closing issues, merging) are untested. GitLab and Jira are implemented but untested. Claim trust relies on matching login strings across comment author, `whoami`, and assignee—confirmed on Gitea and GitHub only; Jira issues allow only one assignee, so simultaneous claims by two accounts can leave both thinking they won.
- Empty input-line detection is tuned only for claude's TUI. Other agents rely on screen quiescence.
- Agent status polls `agent.list` every 3 seconds rather than subscribing to events.
- Agents launch one at a time (~5 seconds each).
- The daemon runs inside the supervisor tab's pane; closing that pane stops it with no auto-restart. Run `sup start` or `sup up` to bring it back—state persists in `.supervisor/state.json` and running workers reattach.
- Trackers read at most 500 open issues and 300 open PRs per poll; items beyond those limits appear once earlier ones close.
- Worktrees containing initialized submodules are not removed automatically: git cannot move them, so they remain in place (notified once) for manual cleanup.
- Jira issue authors and assignees use Jira account IDs, so `tracker.authors` expects account IDs on Jira; PR authors still compare against code-host logins (GitHub, Gitea, GitLab).
- Token check: each worker pane gets a `SUP_TOKEN` verified on `sup report` and `sup ask`, and workers cannot run coordinator commands. This prevents accidental cross-agent interference, not malicious isolation: processes under the same OS user can read `.supervisor/state.json` and edit their own env. Pre-upgrade workers without tokens are still accepted.
- `.supervisor/`, state files, daemon logs, and role files are owner-only (`0700` dirs, `0600` files); older permissions are tightened on daemon startup.
- If saving state fails (disk full, permissions), `sup` alerts the coordinator and you, retries on every subsequent save, and returns an error on state-mutating commands noting "applied in memory, not saved—do not resend".
- Config validation runs at load time: `timing.poll` and `timing.reconcile` must be positive, `input_line` must compile with one capture group, and each `auto_keys` `match` must compile.
- When the coordinator is not in bypass mode, `sup start` adds `sup` and tracker issue/PR commands to claude's `--allowedTools`. Other commands still open approval prompts, and `sup` notifies you if the coordinator stalls on one.
