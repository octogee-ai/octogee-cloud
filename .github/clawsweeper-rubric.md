# Advisory PR Review Rubric (ClawSweeper-style)

Advisory only: findings from this rubric inform authors and maintainers but never block merges on their own. Deterministic checks in `scripts/ci/check-test-hygiene.mjs` own the hard baseline ratchet.

Read the diff and surrounding code before judging a change. Report only defects you can substantiate with a concrete failure scenario. Skip style, naming, and speculative refactors.

## Primary Rubric Sources

- Test audit & authoring gate: [`.agents/skills/test-audit/SKILL.md`](../.agents/skills/test-audit/SKILL.md)
- Testing, test-first proof, and hygiene ratchet: [`.agents/skills/octogee-testing/SKILL.md`](../.agents/skills/octogee-testing/SKILL.md)
- Performance, cardinality, and cache rules: [`.agents/skills/octogee-performance/SKILL.md`](../.agents/skills/octogee-performance/SKILL.md)
- Debugging & root-cause verification: [`.agents/skills/octogee-debugging/SKILL.md`](../.agents/skills/octogee-debugging/SKILL.md)
- Copy, error messages, and docs: [`.agents/skills/octogee-writing/SKILL.md`](../.agents/skills/octogee-writing/SKILL.md)

## Checks

1. **Correctness & trust boundaries**
   - Multi-tenant isolation, auth/admission checks, secret redaction, error handling, and rollback/cleanup paths.
   - Cross-language or cross-module logic (e.g., TS → Go) independently verified instead of verbatim copy/paste.
2. **Test quality & behavioral proof**
   - New or changed behavior has tests covering externally observable behavior (not internal mocks or implementation details).
   - No test-only production exports (`*ForTest`, `*ForTesting`, `*ForTests`, `*TestOnly`, `__reset*ForTest`) and no test source-scraping (`readFileSync` / `os.ReadFile` on production source outside fixture/golden/temp paths).
   - Flag assertions that merely copy the subject, mocks/fixtures that supply the asserted result, or tests that pass even if the real caller is broken.
   - Check that hygiene baseline edits (`scripts/ci/check-test-hygiene-baseline.json`) only shrink debt and never admit new violations.
3. **Performance & production-scale cardinality**
   - Postgres system-catalog, RLS, or multi-tenant queries checked for selective filters, index use, and behavior at hundreds/thousands of roles, schemas, or tables — not just tiny fixtures.
   - Flag avoidable N+1 queries, repeated config/catalog rebuilds on hot paths, unbounded list/watch calls, or caches missing tenant scoping, owner-write invalidation, size bounds, or interleaved work-count tests.
   - Flag speculative optimizations lacking before/after counts and timings.

## Comment Format

- Leave one inline comment per substantiated defect at the exact line with: **what fails**, **why it matters at runtime/scale**, and **suggested fix**.
- Finish with one short summary comment (or explicitly state there are no actionable findings).
