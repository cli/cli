---
name: repo-hillclimb
description: >
  Use when addressing or creating review feedback on agent-generated code or
  process in this repository (on a pull request or directly from a user in a
  session) to identify the highest-impact gap in repository agent instructions
  or documentation and open at most one focused pull request to close it.
---

# Repo Hillclimb

Turn human review feedback on agent work into small, high-confidence
improvements to this repository's agent instructions and documentation.

The North Star is closing real gaps in the repository's instruction set and
knowledge base (`AGENTS.md`, `docs/`, `.github/skills/`, and
`.github/PULL_REQUEST_TEMPLATE.md`) so future agents avoid repeating mistakes
humans already caught.

Start small. Do not try to fix every potential gap you spot. Each run produces
**at most one pull request** targeting the single highest-impact gap you can
fix with high autonomous confidence. Zero pull requests is the right outcome
when nothing clears that bar or every worthwhile gap already has an open
`repo-hillclimb` pull request.

## When to trigger

Trigger this skill only when addressing or creating review feedback on
agent-generated work in this repository:

- Addressing human pull request review comments or requested changes on
  agent-generated code, tests, docs, or PR materials.
- Creating or recording review feedback about agent-generated work in this
  repository.
- Receiving direct user feedback in a session correcting code an agent wrote
  or a process an agent followed in this repository.

Do **not** trigger this skill for routine coding, bug fixing, research, or Q&A
where no human review feedback corrected agent work.

## Guardrails

- **Authorization gate:** Apply the
  [root contribution gate](../../../AGENTS.md#before-preparing-an-external-contribution)
  before proposing an upstream pull request. Autonomous PRs require trusted
  maintainer authorization (`write` permission on `cli/cli`). Stop unchanged if
  authorization is absent or uncertain.
- **Public-safe and diegetic:** Never include private conversations, internal
  links, Slack threads, internal codenames, session IDs, or security
  vulnerability details in commits, docs, or pull requests. Follow
  [SECURITY](../../SECURITY.md) for any security-sensitive finding. Keep PR
  prose self-contained and reviewer-facing per the
  [PR template](../../PULL_REQUEST_TEMPLATE.md).
- **Guidance files only:** Edit repository guidance and documentation only
  (`AGENTS.md`, `docs/**`, `.github/skills/**`, `.github/PULL_REQUEST_TEMPLATE.md`).
  Never edit Go source files, tests, workflows, or generated files in a
  hillclimb PR.
- **No disturbance to active work:** The triggering session is often in the
  middle of a feature branch or dirty working tree. Stage 4 must make its edits
  in a temporary `git worktree` branched off `origin/trunk`, then clean up that
  worktree when done.
- **Dry-run mode:** If the caller asks to preview or test the skill without
  opening a pull request, run all four stages honestly, build the candidate diff
  and filled-out PR template in the temporary worktree, capture the full
  preview, clean up the temporary worktree and branch, and do not push or run
  `gh pr create`.

## Four-stage sub-session pipeline

Run four sequential stages, each in a **fresh, isolated sub-session** (using the
runtime's subagent tool, such as `task`, so each stage has a clean context
window).

Isolation is mandatory: pass **only** the defined output of Stage N as the input
to Stage N+1. Do not forward raw conversation history or earlier-stage drafts
past the boundary where they belong. If a stage's output is long, save each
stage's output to its own scratch file outside the repository and give Stage
N+1 the path to Stage N's file only.

```text
Triggering session context
  -> [Sub-session 1: Pain-point extractor]   (situational: problem, context, fix)
  -> [Sub-session 2: Generalizer]            (context-free learnings with Do's/Don'ts)
  -> [Sub-session 3: Gap analyzer]           (missing or missed repo guidance)
  -> [Sub-session 4: Impact selector & PR]   (dedupe, pick 1 fix, open <= 1 PR)
```

If any stage produces an empty list (or no item clears the confidence bar),
stop immediately and report that no pull request was opened.

### Stage 1: Identify situational pain points

Launch a fresh sub-session whose sole purpose is to extract human-originated
pain points from the session.

**Input to pass:** The concrete review evidence from the triggering session:
human PR review threads/comments and the commits or diffs addressing them,
and/or user feedback messages correcting agent code or process and the
resulting changes. When testing against an explicit alternate data source
(such as another session's notes or review history), pass that source instead.

**Instructions for Sub-session 1:**

1. Identify every change (or requested change) that originates from a **human
   review** or direct **human feedback** toward **agent-generated work** (code,
   tests, docs, or process). Each such change is a pain point addressable by
   this skill.
2. Exclude pure feature-scope additions that do not correct an agent mistake,
   and exclude unendorsed bot nits unless a human agreed with them.
3. Keep findings specific and situational at this stage. Do not generalize yet.
4. Strip any private or secret material (tokens, internal-only URLs, private
   chat references) from the output. Record a `Public PR` URL only when the
   pull request lives in a verified public repository; otherwise record `none`.

**Required output format:**

```markdown
1. **PP-1** (`code` | `process`)
   - **Public PR:** `<public PR URL>` | `none`
   - **Problem:** What the human reviewer or user flagged.
   - **Context:** Concrete situational context (what the agent did, where it happened, what led to it).
   - **Fix:** The specific code or process change made or requested to resolve it.
```

### Stage 2: Generalize into objective learnings

Launch a fresh sub-session whose sole purpose is to generalize Stage 1's pain
points into standalone, objective instructions.

**Input to pass:** **Only** Stage 1's pain-point list.

**Instructions for Sub-session 2:**

1. Convert each pain point into an objective instruction that is completely
   understandable without the original PR, session, issue, or task context.
2. Remove all situational details: PR or issue numbers, branch names, user
   handles, symbol names tied to one unmerged feature, and anecdotes.
3. Merge pain points that represent the same underlying lesson. Drop one-off
   situational items that do not generalize into a reusable repository rule.
4. Write a **Do's** section and a **Don'ts** section for every learning.
5. **Mandatory code examples:** If a learning is about code or tests
   (`Kind: code`), both **Do's** and **Don'ts** must include concise,
   self-contained code examples illustrating the right and wrong patterns.

**Required output format:**

```markdown
1. **L-1: <Objective rule title>** (`code` | `process`)
   - **Rule:** Clear, standalone principle and why it matters.
   - **Do's:**
     - Concrete positive guidance.
     ```go
     // Required for code learnings: concise good example
     ```
   - **Don'ts:**
     - Concrete anti-pattern to avoid.
     ```go
     // Required for code learnings: concise bad example
     ```
   - **Sources:** `PP-...`
```

### Stage 3: Identify gaps in repository materials

Launch a fresh sub-session whose sole purpose is to compare Stage 2's
generalized learnings against the repository's current guidance materials and
identify concrete gaps.

**Input to pass:** **Only** Stage 2's generalized learnings (never Stage 1's
situational list), plus read-only access to the repository checkout (inspect
`origin/trunk` content if the current working tree has local edits to docs).

**Instructions for Sub-session 3:**

1. Read [AGENTS.md](../../../AGENTS.md) and follow its task table into relevant
   guides in [docs/README.md](../../../docs/README.md) and relevant skills in
   `.github/skills/` (especially [code-review](../code-review/SKILL.md)).
2. For each learning, determine whether it is:
   - **`missing`**: Not covered in repository guidance. Identify the single best
     existing file and section (or minimal pair of files, such as a task guide
     plus a one-line check in `code-review/SKILL.md`) where it belongs.
   - **`present-but-missed`**: Already documented somewhere in the repository.
     Make an educated, evidence-backed assessment of **why an agent still
     missed it**, such as:
     - Discoverability gap (lives in a guide not linked from `AGENTS.md`'s task
       table or `code-review/SKILL.md`).
     - Clarity or specificity gap (stated too abstractly, missing concrete
       Do/Don't criteria or an example).
     - Placement gap (buried in an unrelated section or split awkwardly).
     - Missing enforcement (documented for authors, omitted from
       `code-review/SKILL.md`).
     - Contradiction or staleness across two files.
   - **`no-actionable-gap`**: Already clearly, prominently, and specifically
     documented in the right place, or too niche to justify adding guidance
     bloat. Drop these items from the output list.
3. Respect the repository's progressive-disclosure layout: keep `AGENTS.md`
   short and high-signal, placing detailed checklists and examples in the
   appropriate `docs/*.md` guide or skill file.

**Required output format:**

```markdown
1. **G-1: <Short gap title>**
   - **Learning:** `L-...` summary (key rule and Do's/Don'ts).
   - **Status:** `missing` | `present-but-missed`
   - **Current coverage and missed-reason assessment:** Files/sections checked; if present, why an agent likely missed it.
   - **Target files and sections:** Exact repo paths and sections to edit.
   - **Proposed guidance change:** Concise description of the edit (including whether a compact code example belongs in a task guide).
   - **Reach:** Broad codebase or specific critical subsystem, and why.
   - **Confidence:** `high` | `medium` | `low` (with brief justification).
```

### Stage 4: Select the highest-impact gap and open at most one PR

Launch a fresh sub-session whose sole purpose is to deduplicate against
existing `repo-hillclimb` pull requests, pick at most one highest-impact gap,
implement the change cleanly, and open at most one pull request.

**Input to pass:** **Only** Stage 3's identified gaps, whether this run is
a dry run, and a minimal `Public PR provenance` map built by the orchestrator
from the `PP -> L -> G` IDs (mapping each `G-...` ID to its verified public PR
URL(s), or `none` if it did not come from a public PR). Do not pass Stage 1 or
Stage 2 prose.

**Instructions for Sub-session 4:**

#### 1. Check existing `repo-hillclimb` pull requests first

Before ranking impact and before opening any pull request, inspect existing PRs
with the `repo-hillclimb` label on `cli/cli`:

```bash
gh pr list --repo cli/cli --state open --label repo-hillclimb --limit 100 \
  --json number,title,body,headRefName,files
gh pr list --repo cli/cli --state closed --label repo-hillclimb --limit 50 \
  --json number,title,state,closedAt,mergedAt,files
```

- Exclude any gap already addressed by an open `repo-hillclimb` PR.
- Also exclude any gap already landed in a recently merged `repo-hillclimb` PR
  or explicitly rejected in a closed `repo-hillclimb` PR.
- If the highest-impact gap is already covered by an existing `repo-hillclimb`
  PR, skip it and evaluate the next highest-impact uncovered gap instead.

#### 2. Assess contextual impact and pick at most one fix

Evaluate each remaining uncovered gap contextually. "Impactful" depends on the
context:

- **Broad leverage:** Affects how agents work across most of the codebase (for
  example, Go error handling, test design, helper reuse, cross-platform hygiene,
  or command wiring).
- **Critical depth:** Protects an especially important or risk-prone area of
  the codebase (for example, auth/host routing, credential precedence, or
  non-TTY script contracts).
- **Preventive clarity:** A small, concrete addition will reliably prevent
  repeated human review findings without bloating `AGENTS.md`.
- **Autonomous confidence:** The fix is clearly aligned with `cli/cli`
  conventions and produces a small diff a maintainer can review quickly.

Select **at most one** gap to fix. Only pick a gap with **high** autonomous
confidence. If no uncovered gap meets the bar, stop and report why without
creating a branch or PR.

#### 3. Implement in an isolated worktree off `origin/trunk`

Do not modify the caller's active branch or working tree. Create a temporary
worktree from `origin/trunk` in a fresh temporary directory outside the
repository checkout:

```bash
git fetch origin trunk
WORKTREE_DIR="$(mktemp -d)"
git worktree add -b hillclimb/<short-slug> "$WORKTREE_DIR/repo" origin/trunk
```

Make the smallest, clearest edit inside `"$WORKTREE_DIR/repo"` to close the
chosen gap:

- Edit only repository guidance/documentation files (`AGENTS.md`, `docs/**`,
  `.github/skills/**`, `.github/PULL_REQUEST_TEMPLATE.md`).
- Match the target file's tone, headings, and formatting.
- Put `gh` in backticks in prose.
- Use ordinary hyphens, not em dashes.
- Keep the edited documentation concise, general, and diegetic (no session
  references, no private details, no PR-specific anecdotes).

Validate the prose-only change in the worktree (per `AGENTS.md`, do not build
or run Go tests for prose-only changes):

- Inspect `git diff` completely to confirm the change is surgical and accurate.
- Verify every relative Markdown link added or touched resolves to an existing
  file and heading.
- Confirm no em dashes and no non-documentation files appear in the diff.

Commit inside the temporary worktree using a short, imperative, sentence-case
commit message with no conventional-commit prefix (for example,
`Document single-layer host fallback rules in API guide`).

#### 4. Open at most one pull request (or emit dry-run preview)

Read [PULL_REQUEST_TEMPLATE.md](../../PULL_REQUEST_TEMPLATE.md) fresh and
preserve all of its headings and HTML comments. Fill in every section concisely
using plain, diegetic, reviewer-facing language:

- **Description:** The guidance gap and how this change addresses it.
- **How did you test this change?:** Always write `N/A`.
- **Key points:** Why this single gap was prioritized and any placement or
  scope tradeoffs (for example, keeping detailed rules in a task guide rather
  than expanding `AGENTS.md`).
- **Notes for reviewers:** If this hillclimb originated from a public pull
  request, state that and link to the originating public PR(s) from the
  `Public PR provenance` map (never link or mention private repos or private
  conversations). Otherwise, write `N/A`.
- **Authorship and follow-up:** Check these exact boxes:

```markdown
Who wrote this:

- [ ] A human wrote it.
- [ ] An agent wrote it under close human direction.
- [x] An agent wrote it independently, and no human has guided the implementation beyond the initial prompt.

Who answers review comments:

- [ ] @username will read and reply directly. Name the account.
- [ ] An agent will draft replies and @username will read them before they are posted.
- [x] Nobody has explicitly committed to replying.
```

**If running normally (not dry-run):**

1. Push the branch from the temporary worktree:
   ```bash
   git -C "$WORKTREE_DIR/repo" push -u origin hillclimb/<short-slug>
   ```
2. Open the pull request with `gh pr create` and apply the `repo-hillclimb`
   label:
   ```bash
   gh pr create --repo cli/cli \
     --base trunk \
     --head hillclimb/<short-slug> \
     --label repo-hillclimb \
     --title "<short descriptive title>" \
     --body-file "$WORKTREE_DIR/pr-body.md"
   ```
3. Clean up the temporary worktree and temporary directory:
   ```bash
   git worktree remove "$WORKTREE_DIR/repo"
   rm -rf "$WORKTREE_DIR"
   ```
4. Stop. Never open more than one PR per run.

**If running in dry-run mode:**

1. Do **not** push the branch and do **not** run `gh pr create`.
2. Capture the committed patch (`git -C "$WORKTREE_DIR/repo" diff origin/trunk..HEAD`),
   branch name, commit message, PR title, label (`repo-hillclimb`), and
   complete rendered PR body before cleanup deletes the branch.
3. Clean up the temporary worktree, temporary directory, and temporary local
   branch:
   ```bash
   git worktree remove --force "$WORKTREE_DIR/repo"
   git branch -D hillclimb/<short-slug>
   rm -rf "$WORKTREE_DIR"
   ```
4. Return the complete PR preview along with the impact ranking and
   `repo-hillclimb` PR deduplication summary.
