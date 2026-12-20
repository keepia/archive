# Workflow

Roles: maintainer (human), coordinator (Claude: orders the backlog, sets labels and `ready`, merges), sub-coordinator (one per ticket phase: runs the agents and posts their work), agents: planner, implementer, reviewer, plan-reviewer (never the planner; agents never push or write to GitHub). Agents: `.claude/agents/`. Roles, the Never list, decision tiers, models, budget, cost, running agents and session start: [`docs/development/process.md`](docs/development/process.md), the only source for them. All in Claude sessions on the subscription; no Claude GitHub Action.

Language: German with the maintainer; English on GitHub and in code. Every GitHub text ends with `— Claude, <role>`; no model names on GitHub, in commits or in files; agent files say `model: inherit` (`process.md` section 3). A bare `#N` in a file written before the move to this repository (#672) refers to the earlier private repository; text written after it cites `pklnx/archivum#N` (`keepia/archive#N` in older text is the same issue; the move to archivum, pklnx/archivum#164, kept the numbers).

## Coordinator autonomy
The coordinator decides alone and reports afterwards: UI wording, technical trade-offs, small product details inside an approved goal, tightening security. It asks the maintainer (AskUserQuestion, recommendation first, questions bundled) about new goals and milestone scope, releases, and anything that widens access or weakens security or privacy, including `security.md` guarantees. It reports only at milestones and blockers, works toward the goal instead of asking for confirmation, and records its decisions for later review ("Coordinator decisions" in plans, PR and issue comments). Tiers: `process.md` section 8. Agents stop and report only for real product questions; technical choices they make and document.

## Ticket flow
1. Issue (template).
2. Coordinator or maintainer labels `plan` and a risk label (`risk: normal`, `risk: high`, `risk: critical`; `process.md` section 3) → a plan sub-coordinator posts the planner's `## Plan` comment (approach, files, data model, external services, tests, open questions, size) and sets `review`.
3. A plan-reviewer agent reviews independently; on its approval the coordinator or the maintainer replaces `review` with `ready`. Only `ready` issues are built.
4. Several parts: one sub-issue per part, created with the plan, titled "<what> (#N, part K)", linked as GitHub sub-issue (by `id`, not number). The main issue's `ready` covers them; it closes with the last part.
5. One branch and PR per part, pushed and opened by the build sub-coordinator with the issue's risk label; body "Closes #<sub>." and "Part K of #N.".
6. Review by risk level (`process.md` section 3): every PR gets an independent review. `risk: critical` (deletes, schema changes (`db-migration`), rewriting user data, auth, sessions and permissions, external services and new network access, the serving layer: static files, response headers, CSP, routing) also gets a second, independent reviewer at the Strong tier who has not seen the first. A review with a blocking finding adds the loop review. No app code (docs, CI, test-only): `risk: normal` unless it touches the serving layer or the secret scan, one review and green required checks.
7. Merge: approving review and green required checks; squash merge pinned to the reviewed head SHA. Before the merge a PR comment names the reports read and checks every Done-when item ("met" with evidence, or "after merge" with the step that checks it; `process.md` section 2 item 2). Closing an issue: a summary comment with the figures of `process.md` section 9 that ticks off every Done-when item. Never auto-merge; never change rulesets or repo settings. A PR touching the secret scan's allowlist or configuration (files: `docs/development/process.md`, "13. Pull requests") merges only after the maintainer's explicit OK, asked via AskUserQuestion with the changed entries (file, rule id, path or fingerprint), never secret values; the OK is noted on the PR.
8. Releases are planned in milestones (`docs/development/process.md`, "15. Milestones").

Blocking in reviews only: crash, data loss or corruption, hang, wrong result in a main function, security or privacy problem, broken main flow, missing or failing test for new behaviour, plan or maintainer decision violated. Anything else: a `followup` issue if the reviewer names a realistic near-term case, else stays in the review.

## GitHub operations
Commands per operation: `.claude/github-operations.md`, read before the first GitHub write.

## Rules
- Tests never touch real user data, credentials or the network. Secrets only in the secret store, never in chat or files.
- Every behaviour change has tests; a bug fix has a regression test that fails without the fix. Tests wait for signals, never for time.
- Locally run only the tests of what changed; CI runs everything.
- Plans state the memory and CPU cost on the target hardware, 4 GB RAM and 2 cores, and stay within it.
- A PR that changes the web UI updates the affected docs screenshots (`make docs-screenshots`) and docs text in the same PR.
- Agents and sub-coordinators never watch CI: the sub-coordinator pushes, opens the PR and hands back; the coordinator waits for checks (GitHub operations).
- ≤2 tickets in flight, ≤2 PRs in CI at a time (`process.md` section 5).
- A flaky-test rerun gets a row in `docs/development/flaky-tests.md`; a test listed twice is fixed right away.
- After 3 review rounds that keep finding new holes in a heuristic: stop patching; rebuild it on a principle or give the maintainer options.

## Session handover
Start and end: `process.md` section 7. The handover lives outside the repository, at the path the coordinator's workspace instructions name. Start: read it; follow-ups are open `followup` issues, queried when needed. End: replace its state, never append.
