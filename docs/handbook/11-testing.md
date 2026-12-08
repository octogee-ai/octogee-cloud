# Testing

Use Node 24 and install each package standalone (`npm ci --prefix <pkg>`). Root `package.json` owns ESLint (`npm ci && npm run lint`, `--max-warnings=0`).

## Focused package checks

Run the owning package's `test` and `typecheck` scripts from its `package.json` (for `scripts/`: `cd scripts && npx tsc --noEmit && npm test && npm run gate`). See [`.github/check-packages.json`](../../.github/check-packages.json) for sibling install/build order.

## Key practices

- **Real backends for integration**: Run `node scripts/ci/core-postgres.mjs` (PostgreSQL 16 + pgvector) rather than inline stub databases.
- **Git-shelling tests**: Pass `git init -b main` and set repo-local `user.email`/`user.name` in test fixtures so CI runners without global git config pass (`GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null`).
- **Coverage gaps**: Run `npm run --prefix scripts audit-coverage` (import-graph based) rather than `*.spec.ts` globs.
- **Blast radius**: Throwaway operator scripts in `scripts/ops/` are exempt from test gates; shared runtime modules under `gateway-supervisor/lib/` and `scripts/lib/` require behavioral coverage.
- **Troubleshooting**: In a fresh `git worktree`, `TS2307` in a sibling directory usually means that sibling needs `npm ci`. Never fix a local test failure by adding production credentials or deleting an assertion.
