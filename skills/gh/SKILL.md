---
name: gh
description: Use for any GitHub task with `gh`, including issues, PRs, JSON output, pagination, search, `gh api`, attaching images or videos (`--attach`), discussions (`gh discussion`), issue artifacts (`gh issue artifact`), reading remote repo files (`gh repo read-file`/`read-dir`), issue types, sub-issues and blocked-by links, PR event streaming (`gh event`), auth status, and git worktrees.
---

# Using `gh`

## Core rules

- **Non-TTY**: `gh` skips pagers, strips color, and fails fast without prompting. Never pass `--no-pager` or set `GH_PAGER`; pass required flags (`--title`, `--body`, etc.) up front.
- **Result caps**: `gh issue list`, `gh pr list`, and `gh search` default to 30 results. Pass `-L N` (`--limit N`) when more may exist.
- **Repo**: Inferred from CWD's git remotes; pass `-R OWNER/REPO` to target another repo.
- **JSON**: Use `--json field1,field2` (empty `--json` lists fields) plus `--jq` or `--template`. On `issue/pr view`, put `comments` inside `--json` instead of passing `--comments`.
- **Search**: On `gh search`, pass each qualifier as a bare token, never one quoted string; quote only multi-word free text. Use `--app <slug>` or `--author "<slug>[bot]"` for bots.
- **PR reads**: Use `gh pr diff` or `gh pr view` for read-only inspection; `gh pr checkout` switches branches.
- **Timeouts**: Never kill `gh` after a short timeout. It may be refreshing an expiring token, and interrupting it can lose the user's credential. If you can't wait, stop waiting but let `gh` finish.

## References (load on demand)

Read only the matching file under `references/` in this skill's directory before using that feature. Do not read unrelated files.

| Area | File |
| --- | --- |
| `--json`/`--jq`/`--template`/`-T`, `totalCount`, `gh api --paginate --slurp`, PR review comments, GraphQL | [references/output-and-api.md](references/output-and-api.md) |
| `gh search` vs `list --search`, bots (`--app`), `--search-type semantic\|hybrid` | [references/search.md](references/search.md) |
| Issue types (`--type`), `--parent`, `--add-sub-issue`, `--blocked-by`/`--blocking`, truncation | [references/issue-relationships.md](references/issue-relationships.md) |
| `--attach` images/videos on issues, PRs, comments, PR reviews, artifacts; `#alt`, partial failures | [references/attachments.md](references/attachments.md) |
| `gh discussion` (`list`, `view`, comment replies without `--replies`, `create`, `edit`, `comment`) | [references/discussions.md](references/discussions.md) |
| `gh issue artifact` (`list`, `view`, `--version`, `create`, `edit`, `--restore-version`, `delete`, `download`) | [references/issue-artifacts.md](references/issue-artifacts.md) |
| `gh repo read-file` and `read-dir` (`--ref`, `--output`, `--allow-escape-sequences`) | [references/reading-files.md](references/reading-files.md) |
| `gh event listen` and `gh event subscription` (waiting for PR reviews, CI, merge, close) | [references/events.md](references/events.md) |
| `gh auth status --json hosts`, refreshable tokens, `refresh_expired`, `GH_TOKEN`/`GITHUB_TOKEN`, timeouts while refreshing | [references/auth.md](references/auth.md) |
| `gh pr checkout --worktree`, `gh issue develop --checkout --worktree`, `GH_FORCE_TTY`, `NO_COLOR` | [references/other-notes.md](references/other-notes.md) |
