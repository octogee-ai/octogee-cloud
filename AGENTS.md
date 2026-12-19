# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Use Node 24 + `pnpm@12.23.0` workspaces and TypeScript Project References (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`). Never commit `dist/` or `package-lock.json`.
- Root `package.json` owns ESLint (`pnpm run lint`). Sign off commits with `git commit -s`.
- Entrypoints: `platform-api/go/cmd/octogee-api/main.go`, `llm-broker/go/main.go`, `fleet-controller/go/main.go`, `provisioning-service/go/main.go`, `gateway-supervisor/go/main.go`, `gateway-edge/go/cmd/gateway-edge/main.go`.
- Extensions under `gateway/extensions/platform/*` typecheck strictly against `@octogee/openclaw-plugin-types`. Product script extensions load via `OCTOGEE_SCRIPTS_EXTENSION_MODULE` (`scripts/src/main.ts`).
- **Local vs. CI verification:** Before pushing, run only fast, targeted checks for the files/packages you changed (e.g., `gofmt`, `go vet`, targeted `go test ./internal/<pkg>/... -run <Test>`, or `pnpm --filter <pkg> test`). Do **not** run full-repo test suites (`go test ./...`, root `pnpm test`, or broad Postgres integration suites across untouched packages) locally — let parallel GitHub Actions CI run the full suite on the PR.
