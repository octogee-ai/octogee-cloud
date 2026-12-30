# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Node 26 (`26.15.1`) + `pnpm@12.23.0` (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`). Never commit `dist/` or `package-lock.json`.
- ESLint in root `package.json` (`pnpm run lint`). Sign off (`git commit -s`).
- Entrypoints: `platform-api/go/cmd/octogee-api/main.go`, `llm-broker/go/main.go`, `fleet-controller/go/main.go`, `provisioning-service/go/main.go`, `gateway-supervisor/go/main.go`, `gateway-edge/go/cmd/gateway-edge/main.go`.
- Typecheck `gateway/extensions/platform/*` strictly against `@octogee/openclaw-plugin-types`.
- Run targeted checks locally. CI runs full suites.
- Test-first, behavior-only, realistic scale, zero copy/paste — [CONTRIBUTING.md](CONTRIBUTING.md), [test-audit](.agents/skills/test-audit/SKILL.md).
- Check [CuttleCouncil receipts](docs/reviews.md) on PR HEAD. Never trigger paid `@codex review`.
