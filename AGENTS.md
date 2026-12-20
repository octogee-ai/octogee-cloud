# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Node 24 + `pnpm@12.23.0` (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`). Never commit `dist/` or `package-lock.json`.
- Root `package.json` owns ESLint (`pnpm run lint`). Sign off commits (`git commit -s`).
- Entrypoints: `platform-api/go/cmd/octogee-api/main.go`, `llm-broker/go/main.go`, `fleet-controller/go/main.go`, `provisioning-service/go/main.go`, `gateway-supervisor/go/main.go`, `gateway-edge/go/cmd/gateway-edge/main.go`.
- Extensions under `gateway/extensions/platform/*` typecheck strictly against `@octogee/openclaw-plugin-types`. Product script extensions load via `OCTOGEE_SCRIPTS_EXTENSION_MODULE` (`scripts/src/main.ts`).
- Run targeted checks locally; CI runs full suites.
- Test-first, behavior-only, realistic scale, zero copy/paste — [CONTRIBUTING.md](CONTRIBUTING.md), [test-audit](.agents/skills/test-audit/SKILL.md).
