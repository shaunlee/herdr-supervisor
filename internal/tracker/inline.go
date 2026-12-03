package tracker

import "strings"

// InlineHelp explains, per tracker, how to post inline (line-level) review
// comments, list them, and reply in their threads. Rendered into role files.
type InlineHelp struct {
	Post  string // how the reviewer posts findings as inline comments
	List  string // how to list inline comments (with ids)
	Reply string // how to reply in a comment's thread
}

func Inline(trackerName string) InlineHelp {
	switch CodeHost(trackerName) {
	case "gitea":
		return InlineHelp{
			Post: "Write the findings to a JSON file, e.g. `/tmp/<you>-review.json`, as " +
				"`[{\"path\":\"src/x.go\",\"new_position\":42,\"body\":\"…\"}]`. `new_position` is the line number in the new file. " +
				"Use `old_position` for a deleted line. Then run `gt pr review <PR> --comment -b \"<summary>\" --comments-file /tmp/<you>-review.json --yes`. " +
				"Use `--request-changes` instead of `--comment` if Gitea allows it, since it rejects that on your own account's PRs.",
			List:  "`gt pr review comments <PR> --json id,path,line,body,author --limit 200`",
			Reply: "`gt pr review reply <PR> <comment-id> -F <file>` (or `-b \"…\"`). After replying, mark the thread resolved with `gt pr review resolve <PR> <comment-id>`.",
		}
	case "github":
		return InlineHelp{
			Post: "Write a JSON body, e.g. `/tmp/<you>-review.json`: " +
				"`{\"event\":\"COMMENT\",\"body\":\"<summary>\",\"comments\":[{\"path\":\"src/x.go\",\"line\":42,\"side\":\"RIGHT\",\"body\":\"…\"}]}`. " +
				"Then run `gh api repos/{owner}/{repo}/pulls/<PR>/reviews --input /tmp/<you>-review.json`. " +
				"Use `REQUEST_CHANGES` if GitHub allows it, since it rejects that on your own account's PRs.",
			List:  "`gh api repos/{owner}/{repo}/pulls/<PR>/comments --paginate --jq '.[] | {id, path, line, body, in_reply_to_id}'`",
			Reply: "`gh api repos/{owner}/{repo}/pulls/<PR>/comments/<comment-id>/replies -F body=@<file>` (or `-f body='…'`).",
		}
	case "gitlab":
		return InlineHelp{
			Post: "Create one diff discussion per finding with `glab api --method POST projects/:id/merge_requests/<MR>/discussions`, " +
				"passing `body` plus `position[position_type]=text`, `position[new_path]`, `position[new_line]`, and the MR's " +
				"`position[base_sha]`/`position[start_sha]`/`position[head_sha]` from `glab api projects/:id/merge_requests/<MR>/versions`. (untested)",
			List:  "`glab api projects/:id/merge_requests/<MR>/discussions`",
			Reply: "`glab api --method POST projects/:id/merge_requests/<MR>/discussions/<discussion-id>/notes -f body='…'`, then resolve with `--method PUT …/discussions/<id> -f resolved=true`. (untested)",
		}
	}
	return InlineHelp{
		Post:  "Post one inline comment per finding on the PR diff (file + line) using your tracker's CLI or API.",
		List:  "List the PR's inline review comments with your tracker's CLI or API.",
		Reply: "Reply inside each inline comment's thread with your tracker's CLI or API.",
	}
}

// IssueBranches: the tracker records which branch an issue is about (the
// issue's ref), so issues can target different branches.
func IssueBranches(trackerName string) bool { return IssueHost(trackerName) == "gitea" }

// refFlag sets a filed issue's branch, where the tracker keeps one.
func refFlag(trackerName, branch string) string {
	if branch == "" || !IssueBranches(trackerName) {
		return ""
	}
	return " --ref " + branch
}

// NewIssue says how an agent files a new issue on this tracker (out-of-scope
// review findings become follow-up issues), about branch: the one the work
// that found it merges into ("" leaves it to the caller).
func NewIssue(trackerName, branch string) string {
	switch IssueHost(trackerName) {
	case "gitea":
		return "`gt issue create --title \"…\" -F <body-file>" + refFlag(trackerName, branch) + "`"
	case "github":
		return "`gh issue create --title \"…\" --body-file <body-file>`"
	case "gitlab":
		return "`glab issue create --title \"…\" --description \"…\"` (untested)"
	case "jira":
		return "create a Jira issue in the project with the Jira CLI or REST API (untested)"
	case "none":
		return "there is no tracker: list each one under `Out of scope:` as `- <title>: <problem>` without a number"
	}
	return "create an issue with your tracker's CLI or API"
}

// Images says how an agent shows screenshots in an issue or PR comment, so
// a human sees them on any device (ref names the item, e.g. issue-12).
func Images(trackerName, ref string) string {
	if IssueHost(trackerName) != CodeHost(trackerName) {
		return "this tracker has no tested way to upload images: list each image's absolute path instead"
	}
	switch trackerName {
	case "gitea":
		return "upload each image with `gt issue attachment upload <N> <file> --json url` (N: the issue's or the PR's number), " +
			"then show it with `![<caption>](<url>)`, the URL it prints"
	case "github":
		return "`gh` cannot upload images: commit them to the branch `sup-shots/" + ref + "` (not your work branch) in a second worktree in your scratch " +
			"(`git worktree add \"$SUP_SCRATCH/shots-wt\" sup-shots/" + ref + "`, with `-b` when the branch is new; if git says the branch is checked out " +
			"in a worktree that is missing, run `git worktree prune` first), push it, then `git worktree remove \"$SUP_SCRATCH/shots-wt\"` so the next " +
			"designer can check the branch out (that is not deleting your scratch files). Show each image with " +
			"`![<caption>](https://github.com/<owner>/<repo>/blob/sup-shots/" + ref + "/<file>?raw=true)` (untested)"
	}
	return "this tracker has no tested way to upload images: list each image's absolute path instead"
}

// Labels says how an agent puts a label on an issue it files (or on an
// existing one), and how it creates a label the repository does not have yet
// ("" where labels need no setup).
func Labels(trackerName string) (add, create string) {
	switch IssueHost(trackerName) {
	case "gitea":
		return "`--label <name>` on `gt issue create`, or `gt issue edit <N> --add-label <name>`", "`gt label create <name>`"
	case "github":
		return "`--label <name>` on `gh issue create`, or `gh issue edit <N> --add-label <name>`", "`gh label create <name>`"
	case "gitlab":
		return "`--label <name>` on `glab issue create`, or `glab issue update <N> --label <name>` (untested)", "`glab label create --name <name>` (untested)"
	case "jira":
		return "set the label on the issue with the Jira CLI or REST API (untested)", ""
	case "none":
		return "", ""
	}
	return "set the label with your tracker's CLI or API", "create the label with your tracker's CLI or API"
}

// CodeHost is the tracker that hosts PRs: "github" for "jira+github".
func CodeHost(name string) string {
	if i := strings.LastIndex(name, "+"); i >= 0 {
		return name[i+1:]
	}
	return name
}

// IssueHost is the tracker that holds issues: "jira" for "jira+github".
func IssueHost(name string) string {
	if i := strings.Index(name, "+"); i >= 0 {
		return name[:i]
	}
	return name
}

// MergeCmd says how a reviewer merges exactly the reviewed commit, so a push
// after the review cannot be merged unseen.
func MergeCmd(trackerName string) string {
	switch CodeHost(trackerName) {
	case "gitea":
		return "`gt pr merge <PR> --match-head-commit <reviewed-sha> --method squash --delete-branch --yes` (drop `--method squash` if the repo does not allow it)"
	case "github":
		return "`gh pr merge <PR> --match-head-commit <reviewed-sha> --squash --delete-branch` (use `--merge` or `--rebase` if the repo does not allow squash)"
	case "gitlab":
		return "`glab mr merge <PR> --sha <reviewed-sha> --squash --remove-source-branch --yes` (untested)"
	}
	return "merge with your tracker's CLI, making it refuse the merge unless the PR head is still the reviewed commit"
}

// IssueRef is how a report names an issue on this tracker: "#<number>", or
// a Jira key.
func IssueRef(trackerName string) string {
	if IssueHost(trackerName) == "jira" {
		return "PROJ-123"
	}
	return "#<number>"
}

// QACommands says how a qa agent lists every issue (any state), lists a
// milestone's issues, and files an issue into a milestone ("<title>" is the
// placeholder for the milestone), about branch (see NewIssue).
func QACommands(trackerName, branch string) (listAll, listMilestone, newIssue string) {
	switch IssueHost(trackerName) {
	case "gitea":
		return "`gt issue list --state all --kind issues --limit 1000 --json number,title,state,milestone,ref`",
			"`gt issue list --state all --kind issues --milestone \"<title>\" --limit 500 --json number,title,state,ref`",
			"`gt issue create --title \"QA: …\" -F <body-file> --milestone \"<title>\"" + refFlag(trackerName, branch) + "`"
	case "github":
		return "`gh issue list --state all --limit 1000 --json number,title,state,milestone`",
			"`gh issue list --state all --milestone \"<title>\" --limit 500 --json number,title,state`",
			"`gh issue create --title \"QA: …\" --body-file <body-file> --milestone \"<title>\"`"
	case "gitlab":
		return "`glab issue list --all --per-page 100 --output json` (untested; page through all)",
			"`glab issue list --all --milestone \"<title>\" --per-page 100 --output json` (untested)",
			"`glab issue create --title \"QA: …\" --description \"…\" --milestone \"<title>\"` (untested)"
	case "jira":
		return "search the project's issues in every status with the Jira CLI or REST API (untested)",
			"search with JQL `fixVersion = \"<title>\"` in every status (untested)",
			"create a Jira issue with fix version \"<title>\" (untested)"
	case "none":
		return "there is no tracker: work from the repository's docs", "there is no tracker", "there is no tracker: describe each problem in the report"
	}
	return "list all issues with your tracker's CLI or API", "list the milestone's issues with your tracker's CLI or API",
		"create an issue in the milestone with your tracker's CLI or API"
}
