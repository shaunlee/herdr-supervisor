# Known limitations and safety notes

## Limitations

- sup is used in practice with Gitea (`gt`), on macOS and Linux. Reading from GitHub is verified (`SUP_LIVE_GITHUB=cli/cli go test ./internal/tracker -run Live`); writing to it (closing issues, merging) has not been used yet. GitLab and Jira are implemented but have not been used.
- Claims are trusted by comparing login strings: the comment's author, `whoami` and the assignee. That this works is confirmed on Gitea and GitHub only. A Jira issue has a single assignee, so when two accounts claim one at the same moment, both may think they won.
- Jira identifies issue authors and assignees by account ID, so on Jira `tracker.authors` takes account IDs. PR authors are still compared against code-host logins (GitHub, Gitea, GitLab).
- Telling whether the input line is empty is tuned for claude's TUI only. For other agents, sup waits for the screen to go quiet instead.
- Agent status comes from polling `agent.list` every 3 seconds, not from subscribing to events.
- Agents launch one at a time, about 5 seconds each.
- The daemon runs in the supervisor tab's pane. Closing that pane stops it, and nothing restarts it. `sup start` or `sup up` brings it back; the state is kept in `.supervisor/state.json` and running workers are picked up again.
- A poll reads at most 500 open issues and 300 open PRs. Anything past those limits shows up once earlier ones close.
- A worktree with initialized submodules is never removed automatically, because git cannot move it. It stays where it is for you to clean up, and you are told once.

## Safety notes

- Each worker pane gets a `SUP_TOKEN`, which is checked on `sup report` and `sup ask`, and workers cannot run coordinator commands. This keeps agents from interfering with each other by accident. It does not isolate them from a malicious one: every process runs as the same OS user, can read `.supervisor/state.json`, and can change its own environment. Workers started before an upgrade, which have no token, are still accepted.
- `.supervisor/`, the state files, the daemon logs and the role files are readable by you only (`0700` dirs, `0600` files). The daemon tightens older permissions when it starts.
- If saving the state fails (a full disk, permissions), sup tells the coordinator and you, and tries again on every later save. Commands that change the state return an error saying the change was applied in memory but not saved, and must not be sent again.
- The config is checked when it is loaded: `timing.poll` and `timing.reconcile` must be positive, `input_line` must compile with one capture group, and each `auto_keys` `match` must compile.
- When the coordinator is not in bypass mode, `sup start` adds `sup` and the tracker's issue and PR commands to claude's `--allowedTools`. Any other command still asks for approval, and sup tells you if the coordinator gets stuck on one.
