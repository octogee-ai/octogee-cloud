# Audit workflow

- Use after [authoring gate](../SKILL.md#authoring-gate).
- Whole-subsystem campaigns: also require [CAMPAIGN.md](../CAMPAIGN.md).

## Junk patterns

Reject new matches unless [retention bar](#retention-bar) identifies an independent contract. Audit existing matches:

- Assertion-free probes, self-comparisons, identity copiers, and subject-generated expected values.
- Copied inventories/manifests/export lists; exact source/import/string/SQL greps instead of behavioral execution.
- Private predicate/call-shape tests duplicating boundary proof; repeated invocations or local replays of shared helpers.
- Test-only exports/globals/wrappers/injection hooks; production paths called only by tests.
- Mocks implementing the asserted behavior or pretending distinct APIs match.
- Fixtures supplying receipts, admission, or callback ordering the owner should produce; persistence asserted against a store path production never writes.
- Capability flags asserted instead of promised delivery/acknowledgement.
- Negative controls passing on an unrelated guard or unreachable rejection.
- Names promising behavior that inputs or assertions never exercise.
- **Toy-cardinality false confidence:** Queries or loops over Postgres system catalogs, roles, schemas, tenants, or fleet records tested only with 2–3 fixture rows, hiding O(R×T×C), N+1, or unbounded-scan blowups at hundreds/thousands of rows.
- **Copy/paste in any direction:** Production code copied into tests, test code copied into production, or queries/logic copied verbatim across languages or modules (e.g., TS → Go) without independent query-plan/complexity review and fresh behavioral tests written first.

## Retention bar

Apply the [retention bar](../SKILL.md#retention-bar). Keep source checks only as the cheapest independent guard of user-facing keys, bytes, or paths. Reproduce baseline failures and repair the owner rather than deleting the test.

## Candidate evidence

- Before editing: read full test, production owner, entry point, callers, callees, siblings, overlapping proof, CI routing ([`.github/check-packages.json`](../../../../.github/check-packages.json)), and history. Dependency-backed claims: inspect dependency source/types. Read root and scoped `AGENTS.md` files.
- Record each candidate's:
  - Exact name/location + detectable failure.
  - Non-test callers of covered production/support seam.
  - Stronger remaining owner proof, or why none is needed.
  - History/reason it exists + deletion it unlocks.
  - Risk + focused validation command.
- Missing evidence: no deletion. Discovery is read-only; report before edits. Prefer few high-confidence candidates. Parallel discovery may split independent owners.
- Delete obsolete seams/dead paths; move retained regressions to the owner; consolidate generic package/dependency contracts.
- Never add replacement implementation tests or turn uncertainty into cleanup.

## Validation and handoff

- Run fast targeted owner and sibling checks locally:
  - Go: `gofmt -l <paths>`, `go vet ./internal/<pkg>`, `go test -race ./internal/<pkg> -run <Test>`.
  - TS: `pnpm --filter <pkg> test`, `pnpm --filter <pkg> run typecheck`, `pnpm run lint` on touched files.
  - Postgres: use `node scripts/ci/core-postgres.mjs --only=ts|go-other|go-fleet` only when scoped to the changed owner, or let CI run it.
- Removed source greps/plan assertions: exercise the owning executable or dry-run.
- Check `git diff --check` and inspect `git diff --numstat`.
- Verify removed tests did not silently leave orphaned helpers, test-only exports, or unused dependencies before landing.
- Report causes, removed categories/seams, retained false positives, proof/cost, production versus test/support LOC, PR state, and follow-ups.
- Commit with `git commit -s` (DCO). Refresh from `origin/main` and rediscover before another audit batch.
