# Commands

**Setup and management** (run inside the repo):

| Command | Purpose |
|---|---|
| `sup init [--tracker auto\|github\|gitea\|gitlab\|jira\|none]` | Write `.supervisor/config.toml`; `--print-defaults` prints all defaults |
| `sup init --global` | Write machine-wide config `~/.config/sup/config.toml` |
| `sup start` / `sup up` | Open coordinator and daemon / register the agent in the current pane as coordinator |
| `sup coordinator restart [--upgrade]` | See [Restarting the Coordinator](coordinator.md#restarting-the-coordinator-eg-upgrading-a-coding-agent) |
| `sup down` | Stop the daemon while leaving workers running |
| `sup daemon` | Run the daemon in the foreground |
| `sup guide` | Print the coordinator role instructions |
| `sup doctor` | Check tracker CLI output, herdr, capacity, and `PATH` |
| `sup ls [--json]` | List all teams on this machine (works outside any repo) |
| `sup version` / `sup upgrade` / `sup reload` | See [Upgrading sup (Hot Upgrade)](upgrading.md#upgrading-sup-hot-upgrade) |
| `sup roles [export]` | List resolved role configs / copy built-in role files to `.supervisor/roles/` |

**Coordinator**: `sup status [--json]`, `inbox [--json]`, `answer <id> "…"`, `tell <agent> "…"`, `keys <agent> down enter`, `read <agent> [--lines N]`, `spawn <role> --issue N | --pr N | -m "task" [--keep]`, `assign <N> <role>`, `hold <item> ["reason"]`, `unhold <item>`, `pick <item> "human choice" [--again]`, `lessons [keep <n>… [-m "human wording"] | reject <n>… | remove <L-id>…]`, `release <agent>`, `close <task> ["reason"]`, `ack <id>`, `escalate <id|item> "…"`, `pause`/`resume`, `kick`, `takeover <item> "reason"`, `tests <item> full|incremental|auto`. `sup pause` only stops dispatching new items; active work continues.

**Worker**: `sup report pr --pr N [-m "…" | -F file]` (`--pr` is required for `pr`), `sup report <pushed|findings|merged|cleaned|done|options|progress|failed> [--pr N] [-m "…" | -F file]`, `sup ask "…"`. Use `sup ask` when you need a human decision or review (such as a screenshot page) and work waits for the answer; `progress` only writes to `daemon.log` and notifies nobody—except when `sup` is not expecting a report from that worker (e.g. its PR is waiting for review), in which case `progress` is forwarded as a question to the coordinator and the answer is sent back. For multi-line text or text containing backticks, `$`, or quotes, pass `-F file` (`-F -` reads stdin) to avoid shell expansion.

**Offline: `sup offline` / `sup online [--force]`.** Run `sup offline` before taking your laptop off the network (or closing the lid), and `sup online` once connectivity returns. Both apply to all running teams on this machine by default; `--repo DIR` targets a single repo. Network operations pause quietly while offline, and `sup online` re-verifies ownership before resuming agents. See [Going Offline and Back Online](claims.md#going-offline-and-back-online).
