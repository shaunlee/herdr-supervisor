# Commands

`sup help` prints a shorter version of these lists.

## Setup and management

Run these inside the repository.

| Command | Purpose |
|---|---|
| `sup init [--tracker auto\|github\|gitea\|gitlab\|jira\|none]` | Write `.supervisor/config.toml`; `--print-defaults` prints all defaults |
| `sup init --global` | Write the machine-wide config, `~/.config/sup/config.toml` |
| `sup start` / `sup up` | Open the coordinator and the daemon / make the agent in the current pane the coordinator |
| `sup coordinator restart [--upgrade]` | See [Restarting the coordinator](coordinator.md#restarting-the-coordinator-eg-upgrading-a-coding-agent) |
| `sup down` | Stop the daemon; workers keep running |
| `sup daemon` | Run the daemon in the foreground |
| `sup guide` | Print the coordinator's role instructions |
| `sup doctor` | Check the tracker CLI's output, herdr, capacity and `PATH` |
| `sup ls [--json]` | List every team on this machine (works outside a repo too) |
| `sup version` / `sup upgrade` / `sup reload` | See [Upgrading sup](upgrading.md#upgrading-sup-hot-upgrade) |
| `sup roles [export]` | List the resolved role settings / copy the built-in role files to `.supervisor/roles/` |

## Coordinator

| Command | Purpose |
|---|---|
| `sup status [--json]` | Items, agents, and what each waiting item waits for |
| `sup inbox [--json]` | Messages from sup and the workers |
| `sup answer <id> "…"` | Answer a message; the answer to a worker's question goes back to that worker |
| `sup tell <agent> "…"` | Give a worker an extra instruction |
| `sup keys <agent> down enter` | Press keys in a dialog a worker is stuck on |
| `sup read <agent> [--lines N]` | Read a worker's screen |
| `sup spawn <role> --issue N \| --pr N \| -m "task" [--keep]` | Start a worker on an issue, a PR or an ad-hoc task |
| `sup spawn qa --milestone <title> \| --all` | Start acceptance of a milestone, or of every issue |
| `sup assign <N> <role>` | Choose the role for a queued issue |
| `sup hold <item> ["reason"]` / `sup unhold <item>` | Stop dispatching an item / let it go on |
| `sup pick <item> "human choice" [--again]` | Pass on the design direction a human picked |
| `sup lessons [keep <n>… [-m "human wording"] \| reject <n>… \| remove <L-id>…]` | Show lessons, or pass on the human's answer about them |
| `sup release <agent>` | Close a worker |
| `sup close <task> ["reason"]` | End an ad-hoc task as it is, once no agent works on it |
| `sup ack <id>` | Close a message that needs no action |
| `sup escalate <id\|item> "…"` | Hand a decision to the human |
| `sup pause` / `sup resume` | Stop / restart dispatching new items; work under way goes on |
| `sup kick` | Sync with the tracker now instead of waiting for the next cycle |
| `sup takeover <item> "reason"` | Take over an item claimed by another sup or person |
| `sup tests <item> full\|incremental\|auto` | Set the test scope of an item |

## Workers

| Command | Purpose |
|---|---|
| `sup report pr --pr N [-m "…" \| -F file]` | Report a PR; `--pr` is required |
| `sup report <pushed\|findings\|merged\|cleaned\|done\|options\|progress\|failed> [--pr N] [-m "…" \| -F file]` | Report a step |
| `sup ask "…"` | Ask for a decision |

A worker uses `sup ask` when it needs a human to decide or to look at something (a page of screenshots, say) and its work waits for the answer. `progress` is only written to `daemon.log` and tells nobody. The exception is a worker sup isn't expecting a report from, such as one whose PR waits for review: its `progress` goes to the coordinator as a question, and the answer comes back to it.

Text with several lines, backticks, `$` or quotes goes in a file passed with `-F file` (`-F -` reads stdin), so the shell doesn't expand it.

## Going offline: `sup offline` / `sup online [--force]`

Run `sup offline` before you take the laptop off the network or close the lid, and `sup online` when the connection is back. Both act on every running team on this machine unless you name one with `--repo DIR`. While offline, sup stops all network work without complaining about it, and `sup online` checks who owns each item before agents carry on. See [Going offline and back online](claims.md#going-offline-and-back-online).
