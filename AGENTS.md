# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Use Node 24 + `pnpm@12.23.0` workspaces (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`).
- Root `package.json` owns ESLint (`pnpm run lint`). Sign off commits with `git commit -s`.
- Entrypoints: `platform-api/src/app.ts`, `llm-broker/src/app.ts`, `fleet-controller/src/http-server.ts`.
