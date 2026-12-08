# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Use Node 24; each package installs and tests standalone (`npm ci --prefix <pkg>`).
- Root `package.json` owns ESLint (`npm run lint`). Sign off commits with `git commit -s`.
- Entrypoints: `platform-api/src/app.ts`, `llm-broker/src/app.ts`, `fleet-controller/src/http-server.ts`.
