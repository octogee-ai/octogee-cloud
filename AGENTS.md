# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Use Node 24 + `pnpm@12.23.0` workspaces and TypeScript Project References (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`). Never commit `dist/` or `package-lock.json`.
- Root `package.json` owns ESLint (`pnpm run lint`). Sign off commits with `git commit -s`.
- Entrypoints: `platform-api/src/app.ts`, `llm-broker/src/app.ts`, `fleet-controller/src/http-server.ts`, `provisioning-service/src/main.ts`.
- Extensions under `gateway/extensions/platform/*` typecheck strictly against `@octogee/openclaw-plugin-types`. Product script extensions load via `OCTOGEE_SCRIPTS_EXTENSION_MODULE` (`scripts/src/main.ts`).
