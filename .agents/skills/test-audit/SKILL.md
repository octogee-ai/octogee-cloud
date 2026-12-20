---
name: test-audit
description: "Writing/changing/reviewing/sweeping tests: enforce test-first behavioral proof, production-scale cardinality, zero copy/paste, and remove duplicate or implementation-coupled proof and test-only seams."
---

# Test Audit

- Review-only: report findings. With edit authority, remove low-value tests by owner, not by quota.
- Whole-subsystem campaign: read [CAMPAIGN.md](CAMPAIGN.md) first.

## Authoring gate

Write failing behavioral tests **first** before implementing a fix or feature. A new function alone needs no new test: name a credible failure existing coverage misses, and extend an existing test first. Skip runtime assertions that only repeat a type guarantee.

- **Externally observable behavior only:** Assert behavior and invariants through the real public boundary. If a helper passes with a broken caller, test the caller. If a test needs many internal mocks, try the next public interface or reconsider the design before adding scaffolding. Avoid test-only exports, flags, wrappers, and injection hooks.
- **Production-scale cardinality:** Any query or loop over Postgres system catalogs (`pg_roles`, `pg_class`, `pg_namespace`, `pg_auth_members`, `information_schema`), roles, schemas, tenants, or fleet records must be checked for production cardinality (hundreds/thousands of historical roles, schemas, or records) — never trust 2–3 fixture rows alone to prove query plans or latency.
- **Zero copy/paste in any direction:** Never copy/paste production code into tests, test code into production code, or queries/logic verbatim across languages or modules (e.g., TS → Go) without independent query-plan/complexity review and fresh failing behavioral tests written first.
- **Fail-before-fix proof:** Regressions must fail pre-fix for the intended reason and pass after repair; report unavailable baseline proof explicitly.
- **Refactors:** If a refactor breaks a test, check for a real behavior change first. If the contract still holds, fix the test rather than preserving the old implementation.
- Follow [AGENTS.md](../../../AGENTS.md) and [CONTRIBUTING.md](../../../CONTRIBUTING.md).

## Junk patterns

Reject assertions that copy the subject, mocks or fixtures that supply the result, implementation coupling, duplicate proof, test-only seams, toy-cardinality catalog/multi-tenant checks, and verbatim copy/paste across code, tests, or languages. Check names and negative controls against the intended behavior. For audits use the [full checklist](references/audit.md#junk-patterns).

## Retention bar

- Keep independent API, protocol, config, migration, Postgres/storage, security, platform, default, generated-contract, package, release, architecture, and observable-ordering contracts. Static/slow ≠ disposable.
- Source inspection must survive identifier-only refactors and guard an independent user-facing or operational contract.
- Baseline failures may be bugs to repair, not tests to delete.

## Audit and validation

- Before any audit edit: read [candidate evidence and workflow](references/audit.md#candidate-evidence); inspect full owners, callers, and history; record remaining proof before deletion.
- Delete obsolete production seams with their tests.
- Run fast targeted checks locally (`gofmt`, `go vet`, `go test ./internal/<pkg> -run <Test>`, `pnpm --filter <pkg> test`, `pnpm run lint` for touched paths); leave full-repo suites to parallel CI via [`.github/workflows/checks.yml`](../../../.github/workflows/checks.yml) and [`.github/check-packages.json`](../../../.github/check-packages.json).
- Sign off every commit with `git commit -s` (DCO). Never commit `dist/` or `package-lock.json`.
- Report causes, retained contracts, proof/cost, production versus test LOC, and follow-ups. Commit/push/land only with task authority.
