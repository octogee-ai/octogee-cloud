# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Use Node 24 + `pnpm@12.23.0` workspaces and TypeScript Project References (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`). Never commit `dist/` or `package-lock.json`.
- Root `package.json` owns ESLint (`pnpm run lint`). Sign off commits with `git commit -s`.
- Entrypoints: `platform-api/go/cmd/octogee-api/main.go`, `llm-broker/go/main.go`, `fleet-controller/go/main.go`, `provisioning-service/go/main.go`, `gateway-supervisor/go/main.go`, `gateway-edge/go/cmd/gateway-edge/main.go`.
- Extensions under `gateway/extensions/platform/*` typecheck strictly against `@octogee/openclaw-plugin-types`. Product script extensions load via `OCTOGEE_SCRIPTS_EXTENSION_MODULE` (`scripts/src/main.ts`).
- Local vs. CI checks: run fast targeted checks locally (`gofmt`, `go vet`, `go test ./internal/<pkg> -run <Test>`, `pnpm --filter <pkg> test`); leave full-repo suites to parallel CI.
- **Test-first, behavior-only, zero copy/paste:**
  - Always write failing tests *first* before implementing a fix or feature.
  - Tests must cover externally observable behavior, invariants, and realistic production scale (e.g., high cardinality for Postgres system-catalog or multi-tenant queries such as hundreds/thousands of historical roles, schemas, or tables) — never internal implementation details.
  - Never copy/paste production code into tests or test code into production code, and never copy/paste queries or logic verbatim across languages or modules (e.g., TS → Go) without independently verifying query plans, complexity at production scale, and behavioral tests first.
