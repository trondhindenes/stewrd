## Agent skills

### Issue tracker

Issues live in Linear: team `TH`, every project and issue labelled `stewrd`, projects in the `stewrd` initiative, through the `linear-trondhindenes` MCP server. See `docs/agents/issue-tracker.md`.

### Triage labels

Default vocabulary: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

## Keep `docs/` current

`docs/` describes how the code behaves, so a change to the code updates the
docs it touches in the same PR, not later. Check at least:

- `docs/configuration.md`: every setting (env vars and flags), ports, metrics and log fields
  (a test fails when the code reads an env var it doesn't list).
- `README.md`: the web console
  section, "How it works" (including behaviour found while testing against the
  CLI), and "Not implemented".
- `docs/local-testing.md` and the `examples/*` walkthroughs, when setup steps,
  commands or console behaviour change. Re-run a walkthrough's commands if you
  change what they depend on.
- `scripts/e2e.sh` when you add or change behaviour the pulumi CLI exercises.
  It is the compatibility test against the real CLI. Keep it green, and treat
  any "unhandled route" it lists as a gap.

`docs/findings.md` is the original research snapshot. Don't rewrite it to match
the code; record corrections in the README instead.

Domain terms and decisions stay in `GLOSSARY.md` and `docs/adr/`, as above.

## Issue lifecycle

Every change tied to a Linear issue moves it through: **In Progress** as your
first write, before any code → **Review** right after `gh pr create`, with the
PR linked → **Done** once the PR is merged. This holds for subagents too; put
these steps in their prompts.

The issue's project follows its issues: **In Progress** as soon as one of its
issues is In Progress, **Completed** once its last issue is Done (or Canceled).

**Reconcile** at the start of every session and whenever the user says a PR
was merged: list the `stewrd` issues in Review, check each linked PR with
`gh pr view <n> --json state`, and set every merged one to Done, including
issues a merged PR delivered on another issue's behalf ("Resolves TH-125").
Then bring each touched project's status in line. Report what you moved.
