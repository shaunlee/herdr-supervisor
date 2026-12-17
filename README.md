# herdr-supervisor

[Website](https://shaunlee.github.io/herdr-supervisor/) · [Docs](docs/)

`sup` runs a team of coding agents against your issue tracker. You open issues. sup starts an agent for each one in a [herdr](https://github.com/herdrdev/herdr) pane, has a second agent review the pull request, lets the reviewer merge it once nothing is left to fix, and cleans up afterwards. One more agent, the coordinator, sits between you and the team: it answers the workers' questions and comes to you only for what it can't decide.

```
You ⇄ Coordinator (claude, coordinator tab)
          ⇅ sup answer / tell / spawn …     ⇅ [supervisor] message digest
      sup daemon ── herdr socket ── coder tab: dev-1 dev-2 …
          │                         reviewer tab: rev-1 …
          └─ gh / gt / glab / Jira   writer tab, researcher tab …
```

The daemon does the bookkeeping in code rather than trusting agents to remember it. It claims issues before anyone starts on them, gives every agent its own git worktree, checks each report against the tracker (a PR that isn't there, review findings with no matching comment, a merge of a commit nobody reviewed), and starts only as many agents as the machine's CPU and memory allow.

## Status

sup is in use on real projects, on macOS and Linux, with Gitea as the tracker. Outside that:

- On GitHub, reading issues and pull requests is verified against a live repository, but closing issues and merging have not been used yet. GitLab and Jira are implemented and have not been used.
- There is no Windows build. The Linux binary under WSL2 may work, but nobody has tried it.
- The coordinator is tuned for Claude Code. Workers can be any agent herdr can start, but only `claude`, `codex`, `pi`, `agy` and `grok` come with built-in settings.

## Before you point it at a public repository

Workers run with permission prompts off (`--dangerously-skip-permissions` for claude), because nobody is watching their panes to approve anything. Whoever can open an issue can therefore get commands run on your machine. On a repository where other people can open issues, list the accounts whose issues sup may work on:

```toml
[tracker]
authors = ["your-login"]
```

`authors` filters who opened an issue, not who comments on it. Workers read the whole thread, so a stranger's comment on an issue they work on reaches them too; if anyone can comment, that is still a way in.

Each worker gets a token for its reports and can't run coordinator commands. That keeps agents from stepping on each other by mistake; it is not a sandbox, since everything runs as your OS user. See [Known limitations and safety notes](docs/limitations.md).

## Requirements

- herdr 0.9.5 or later
- Go 1.27.4 or later, to build
- The CLI for your tracker: [`gh`](https://cli.github.com) for GitHub, [`gt`](https://gitea.com/gitea/cli) for Gitea, [`glab`](https://gitlab.com/gitlab-org/cli) for GitLab. Jira goes through its REST API and needs `JIRA_URL`, `JIRA_EMAIL` and `JIRA_API_TOKEN`.
- A coding agent CLI. Claude Code is the default for every role.

## Install

```sh
git clone https://github.com/shaunlee/herdr-supervisor.git
cd herdr-supervisor
scripts/build.sh
ln -sf "$PWD/bin/sup" ~/.local/bin/sup
```

`scripts/build.sh` writes `bin/sup`, stamped with a version such as `261217.44` (the build date and the commit count), plus `bin/sup-linux-amd64` and `bin/sup-linux-arm64`. Agents call `sup` themselves, so it has to be on the `PATH` that herdr's panes see. A plain `go build ./cmd/sup` works too, but that binary reports its version as `dev-<content hash>`.

To install a new build, rename it into place rather than copying over the old file; `build.sh` already does. On macOS, overwriting a running binary gets the next process started from it killed. Running daemons notice the new binary and restart on it without stopping the agents ([Upgrading sup](docs/upgrading.md)).

## Quick start

Open a shell pane in your repository inside herdr:

```sh
sup init      # writes .supervisor/config.toml and detects the tracker from the git remote
sup doctor    # checks the tracker CLI, herdr, machine capacity and PATH
sup start     # opens a coordinator tab and a tab running the daemon
```

sup keeps its config, state, logs and the agents' worktrees in `.supervisor/`. Add that directory to `.gitignore`.

From here, talk to the coordinator or open issues in the tracker. Open issues get picked up on their own. If claude is already running in a pane, you can ask it to run `sup up` instead of `sup start`; that pane becomes the coordinator.

## How an issue gets done

1. sup assigns the issue to your account, posts a claim comment, creates a worktree on the branch `sup/issue-N`, and starts a worker. The issue's label picks the role, for example `docs` for the writer, `research` for the researcher and `design` for the designer; an issue with no role label goes to a coder.
2. The worker opens a pull request and runs `sup report pr`. sup checks the PR on the tracker and starts a reviewer in a fresh session, on the exact head commit.
3. The reviewer leaves each finding as an inline comment tagged `[P0]` to `[P3]`. sup checks every finding in the report against the comments on the PR before handing them to the coder.
4. The coder fixes them, replies in each thread and pushes. The same reviewer looks only at what changed since its last round.
5. When nothing is left, the reviewer merges, pinned to the commit it reviewed, and closes the issue.
6. The coder removes what it started for testing (containers, servers, databases). sup closes both panes and removes the worktree; anything that would lose work is moved aside to `.supervisor/attic/` and kept for you instead.

Questions a worker can't settle go to the coordinator through `sup ask`. What only you can decide (credentials, spending money, production changes, product direction) the coordinator escalates to you, and sup sends you a herdr notification. herdr ships with notifications off; [turn them on](docs/coordinator.md#when-sup-contacts-the-coordinator-vs-you) or you will only see these in the coordinator's chat.

The details, including what happens to issues that nothing would ever start, are in [How work flows](docs/workflow.md) and [Review and merge rules](docs/review.md).

## Roles

| Role | Does | Ships via |
|---|---|---|
| coordinator | Talks to you and directs the team. Never does the work itself. | |
| coder | Implements an issue, fixes review findings, cleans up after merge. | PR |
| reviewer | Reviews one PR. Merges it and closes the issue when it is clean. | |
| writer | Docs and other prose. | PR |
| designer | UI and UX changes, scored before and after against Nielsen's heuristics. You pick a direction from mockups before it builds anything. | PR |
| researcher | Answers a question with a written report. Changes no code. | report |
| qa | Acceptance of a finished milestone, or of everything. Files each problem as a new issue. | issues |
| ux-audit | Scores the UI with screenshots and files issues. Changes no code. | issues |
| retro | Reads what went wrong and proposes lessons for the other agents. Nothing is used until you approve it. | proposals |

The prompts live in `internal/roles/defaults/`. `sup roles export` copies them into `.supervisor/roles/`, where your edits override them. See [Roles: QA, design, and lessons](docs/roles.md).

## Configuration

Put only what you change in `.supervisor/config.toml`; `sup init --print-defaults` prints the rest. For example, to give the reviewer a stronger model and the coder a different agent:

```toml
[limits]
max_agents = 4          # agents working on new issues at once in this repo

[roles.default]         # every agent, the coordinator included
agent = "claude"
model = "sonnet"

[roles.coder]
agent = "codex"

[roles.reviewer]
model = "opus"
effort = "max"
```

Settings shared by every repository on the machine, such as a cap on agents across all of them, go in `~/.config/sup/config.toml` (`sup init --global`). See [Configuration](docs/configuration.md).

## Commands

| Command | |
|---|---|
| `sup start` / `sup up` | Start the coordinator and daemon / make the agent in this pane the coordinator |
| `sup status` | Items, agents and why anything is waiting |
| `sup inbox` | Messages for the coordinator |
| `sup down` | Stop the daemon. Running agents keep going. |
| `sup ls` | Every team on this machine |
| `sup doctor` | Check the setup |
| `sup offline` / `sup online` | Pause network work before you disconnect, and resume it |
| `sup upgrade` | Move running daemons to a new binary now |

The coordinator and the workers have their own commands, listed in [Commands](docs/commands.md).

## Documentation

- [The coordinator](docs/coordinator.md): starting and restarting it, and when sup contacts it or you
- [How work flows](docs/workflow.md): an issue from start to finish, open issues nobody works on, test scope, issues on other branches
- [Review and merge rules](docs/review.md): what sup checks in PRs, review reports and merges
- [Roles: QA, design, and lessons](docs/roles.md)
- [Configuration](docs/configuration.md): agents and models, role files, concurrency limits, several repositories on one machine
- [Claims, multiple machines, and going offline](docs/claims.md)
- [Cleanup](docs/cleanup.md): panes, agents' resources, and how worktrees are removed
- [Upgrading sup](docs/upgrading.md)
- [Commands](docs/commands.md)
- [Known limitations and safety notes](docs/limitations.md)

## Development

```sh
gofmt -l internal cmd
go vet ./...
go test ./...
```

Unit tests run against a fake herdr, tracker and worktree manager. [CLAUDE.md](CLAUDE.md) has the rest of the development notes, including how to run a live test in an isolated herdr session.

## License

MIT. See [LICENSE](LICENSE).
