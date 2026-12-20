---
name: test-audit
description: "Writing, changing, reviewing, or sweeping tests: reject duplicate or implementation-coupled proof and remove test-only production seams."
---

# Test Audit

Review-only tasks report findings without edits. With edit authority, remove low-value tests by owner rather than quota.

## Authoring Gate

- A new function alone needs no new test; name a credible failure existing coverage misses and extend an existing test first.
- Skip runtime assertions that only repeat a type guarantee.
- If a helper test passes with a broken caller, test the caller.
- If a test needs many internal mocks, test at the next public interface or simplify the design.
- Avoid test-only exports, flags, wrappers, and injection hooks (`*ForTest`, `*ForTesting`, `*ForTests`, `*TestOnly`, `__reset*ForTest`).
- Regressions must fail pre-fix for the intended reason and pass after repair; report unavailable baseline proof.
- If a refactor breaks a test, check for a real behavior change first; if the contract still holds, update the test rather than preserving old internals.

## Junk Patterns

Reject assertions that copy the subject, mocks or fixtures that supply the asserted result, implementation coupling, duplicate proof, test-only seams, and test source-scraping outside explicit fixture, golden, or temp paths. Check names and negative controls against the intended behavior.

## Retention Bar

- Keep independent API, SDK, protocol, config, migration, Postgres catalog/RLS, Helm, security, platform, default, package, release, and observable-ordering contracts. Static or slow does not mean disposable.
- Source inspection must survive identifier-only refactors and guard an independent contract.
- Baseline failures may be real bugs to repair, not tests to delete.

## Validation

- Delete obsolete production seams together with their tests.
- Follow [`octogee-testing`](../octogee-testing/SKILL.md) and run `node --test scripts/ci/check-test-hygiene.test.mjs && node scripts/ci/check-test-hygiene.mjs` (never add entries to `scripts/ci/check-test-hygiene-baseline.json` to hide new debt; shrink with `--write-baseline` when removing debt).
- Report causes, retained contracts, proof/cost, and follow-ups.
