---
name: pr-description
description: Write a pull request description that follows the What / Why / How template. Use when opening a pull request in the OpenMeter repository, drafting or re-writing a PR body, or when a PR template validation check reports a missing or empty section.
allowed-tools: Read, Edit, Write, Bash, Grep, Glob, Agent
---

# PR Description

Use this skill to write a pull request description for the OpenMeter repository.

The description follows [.github/PULL_REQUEST_TEMPLATE.md](../../../.github/PULL_REQUEST_TEMPLATE.md): a
`## What`, a `## Why`, a `## How`, and an optional `## Notes for reviewer`. A CI
check validates the three required sections, so a description with a missing or
empty section fails it.

## Workflow

1. Work out what changed before writing anything. Read the branch's commits with
   `git log --format='%s' <base>..HEAD` and the diff with `git diff <base>...HEAD`.
   Never describe the change from memory or from a ticket.
2. Draft each required section from the diff:

   | Section   | Answers                                    | Comes from                     |
   |-----------|--------------------------------------------|--------------------------------|
   | `## What` | What changed, and where                   | The diff                        |
   | `## Why`  | What problem the change solves             | Commits, linked issue, comments |
   | `## How`  | Key decisions and trade-offs, not a list of files | The diff and the discussion   |

3. Add `## Notes for reviewer` only when there is something a reviewer must know
   before reading the diff: a risky area, follow-up work, or a deliberate
   exclusion. Leave the section out otherwise; it is optional.
4. Replace `Fixes #(issue)` with a real issue reference, or delete the line. Do not
   leave the placeholder.
5. Remove the template's HTML comments that you replaced with content. Keep the
   commented-out checklist as it is.
6. Write the body to a file and create the pull request with `--body-file`, so
   the shell does not reinterpret the Markdown:

   ```bash
   gh pr create --base <base> --head <branch> --title "<type>(<scope>): <summary>" --body-file <body-file>
   ```

7. When a description is re-written, update it in place instead of commenting on
   the pull request:

   ```bash
   gh pr edit <number> --body-file <body-file>
   ```

## Writing rules

- Describe the change as it exists in the diff, not as it was planned. A section
  that promises work the pull request does not contain is wrong.
- Keep each section short enough to read on one screen. Link to a design
  document instead of copying it.
- Name files, packages, and configuration keys in backticks, so a reviewer can
   open them.
- In `## How`, explain the decision and its alternative. A list of changed files
  belongs in `## What`.
- Keep the subject lines of the branch's commits and the pull request title in the
  conventional commit format, for example `fix(billing): ...` or `feat(api): ...`.

## When validation fails

Read the failure from the `Validate PR template` check on the pull request:

| Failure                               | Fix                                              |
|---------------------------------------|--------------------------------------------------|
| `Missing required section: <name>`    | Add a `## <name>` heading with content            |
| `Empty required section: <name>`      | Fill the section, or remove a leftover comment    |
| `... only contains the placeholder`   | Write the reason; `Fixes #(issue)` is not enough  |
| `The pull request description is empty` | The body is missing or only contains comments |

The check skips bot-authored pull requests, so the sections are still expected
when an agent prepares a description for a person to submit.

## Example

A short description that passes the check:

```markdown
## What

Record the reconciliation deadline on the subscription sync state.

`openmeter/billing/worker/subscriptionsync` stores the deadline next to the
sync state, and `syncstatev2.go` reads it when the worker picks up a subscription.

## Why

The worker recomputed the next reconciliation time from the anchor on every run,
so a failed run could re-schedule itself before the customer's billing period
actually ended.

## How

The deadline is written in the same transaction as the sync state, so a rolled
back run leaves no deadline behind. Computing it at read time was rejected
because it depends on the phase configuration at the time of the run.

Fixes #1234
```

Reference: `.github/PULL_REQUEST_TEMPLATE.md` is the source of truth for the
section headings and their order.
