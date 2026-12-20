---
name: octogee-testing
description: "Choose proportional octogee-cloud tests and checks, write test-first behavioral coverage, avoid test-only seams and source-scraping, manage the hygiene baseline ratchet, and diagnose CI failures."
---

# Octogee Cloud Testing

## Proof Policy

- **Test-first, behavior-only:** write a failing test *first* that fails on the original defect or missing behavior, then implement the fix and confirm it passes.
- **Fast targeted checks locally; parallel CI owns broad suites:**
  - Go: `gofmt -l <files>`, `go vet ./internal/<pkg>`, `go test ./internal/<pkg> -run <TestName>`
  - TS: `pnpm --filter <pkg> test`, targeted `pnpm run lint` / typecheck on touched files
  - CI scripts: `node --test scripts/ci/check-test-hygiene.test.mjs && node scripts/ci/check-test-hygiene.mjs`
  - Leave full-repo suites (`pnpm test`, `go test ./...`, Postgres/Kind matrices) to `.github/workflows/checks.yml`.
- **Realistic scale:** for Postgres system-catalog, RLS, or multi-tenant queries, test at production cardinality (hundreds/thousands of historical roles, schemas, or tables) — not just a 2-row smoke fixture.
- **Zero copy/paste:** never copy production code into tests or test helpers into production code. When porting logic across languages (e.g., TS → Go), write independent behavioral tests and verify query plans/complexity for the target runtime.
- **Test-hygiene ratchet:** `scripts/ci/check-test-hygiene.mjs` enforces two shrink-only rules against `scripts/ci/check-test-hygiene-baseline.json`:
  - **Rule A:** no new test-only production exports (`*ForTest`, `*ForTesting`, `*ForTests`, `*TestOnly`, `__reset*ForTest`).
  - **Rule B:** no new test source-scraping (`readFileSync` / `os.ReadFile` reading production `.ts`/`.tsx`/`.js`/`.go`/etc. files outside explicit fixture/golden/temp paths).
  - Never add entries to the baseline to hide new debt. When removing existing debt, run `node scripts/ci/check-test-hygiene.mjs --write-baseline` in the same PR to shrink the baseline.

## Authoring Gate

- Test externally observable behavior through the owning public interface (HTTP handler, CLI, DB query, exported contract). If a helper test passes with a broken caller, test the caller.
- Skip assertions that repeat TypeScript types or copy the implementation line-for-line.
- Avoid excessive internal mocking; if a test needs many internal mocks, test at the next public boundary or simplify the design.
- Keep contract tests that guard independent wire formats, Postgres migrations, Helm outputs, security invariants, or release gates.
- Never mask a failure with retries, looser assertions, broader mocks, or baseline edits.

## Selecting Checks

- **Runtime defect:** reproduce at the real entry point; add the cheapest regression test that fails pre-fix and passes post-fix.
- **Shared library or extension contract:** run `pnpm run build:libs` and test representative consumers.
- **CI script / workflow:** run `node --test scripts/ci/*.test.mjs`, verify `git diff --check`, and inspect `scripts/ci/check-packages.mjs` routing if paths changed.
- **Docs only:** `git diff --check` and confirm every referenced path/command exists; no runtime tests needed.

## CI Failures

- Inspect the exact SHA and failed job logs (`gh run view <run-id> --log-failed`) before changing code or rerunning.
- Never rerun jobs just to chase green. Classify each failure as product defect, harness/fixture bug, infra flake, credential issue, or superseded run.
- Fix flakes by waiting on the real completion condition rather than adding arbitrary sleeps or inflating timeouts.
- For baseline hygiene failures, fix the new test-only export or source-scraping read — or shrink the baseline if debt was removed.
