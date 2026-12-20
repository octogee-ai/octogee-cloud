# Copilot Instructions (`octogee-cloud`)

Follow [`.github/clawsweeper-rubric.md`](clawsweeper-rubric.md) and [`CONTRIBUTING.md`](../CONTRIBUTING.md) when writing or reviewing changes.

- **Test-first, behavioral proof:** write failing tests first against externally observable behavior and invariants — never internal mocks or implementation details. Follow [`.agents/skills/test-audit/SKILL.md`](../.agents/skills/test-audit/SKILL.md).
- **Realistic production scale:** test Postgres catalog, RLS, and multi-tenant queries at production cardinality (hundreds/thousands of historical roles, schemas, or tables), not tiny fixtures.
- **Zero copy/paste:** never copy production code into tests or test code into production, and never copy queries or logic verbatim across languages/modules (e.g., TS → Go) without independently verifying query plans and behavioral tests.
- **Hygiene ratchet:** never introduce `*ForTest`/`*ForTesting`/`*ForTests`/`*TestOnly`/`__reset*ForTest` production exports or test source-scraping reads outside fixture/golden/temp paths. Run `node --test scripts/ci/check-test-hygiene.test.mjs && node scripts/ci/check-test-hygiene.mjs` (never grow `scripts/ci/check-test-hygiene-baseline.json`).
- **Skills:** [`.agents/skills/octogee-testing/SKILL.md`](../.agents/skills/octogee-testing/SKILL.md), [`.agents/skills/octogee-performance/SKILL.md`](../.agents/skills/octogee-performance/SKILL.md), [`.agents/skills/octogee-debugging/SKILL.md`](../.agents/skills/octogee-debugging/SKILL.md), [`.agents/skills/octogee-writing/SKILL.md`](../.agents/skills/octogee-writing/SKILL.md).
- **Commits:** sign off every commit with `git commit -s` (`dco` check). Run targeted checks locally; CI owns full suites.
