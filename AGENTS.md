# octogee-cloud

Multi-tenant OpenClaw gateway platform: shared gateways (host code denied) and isolated per-user gateways (pod or VM), each with Mattermost chat and Gitea git.

## Domain boundaries

- **Libraries vs services**: `@octogee/core`, `@octogee/core-testing`, and `@octogee/shared` commit `dist/`. When you change source in those libraries, run `npm run build --prefix <lib>` and keep `dist/` updated; other packages consume them as `file:` dependencies via their `exports` maps. `gateway-edge` and `llm-broker` do not commit `dist/`.
- **Product boundary**: Keep product-specific identifiers, pricing, and Firebase out of this repository (`npm run gate` and `scripts/__tests__/firebase-reach.spec.ts` enforce it).
- **LLM broker catalog**: `GET /v1/catalog` (and sibling catalog endpoints) describe available routes/models only — never expose billing, balances, or quota state.
- **OpenClaw refresh**: Any refresh of `gateway/openclaw-tarball/current.json` must retain every active patch in [gateway/openclaw-tarball/README.md](gateway/openclaw-tarball/README.md) unless removal is proven.
- **Legacy stored names**: Do not rename durable stored/runtime identifiers (`octogee-{slug}-coach`, `glm-controller`, `octogee-api`, `/octogee/scripts`, `customers/{slug}`); see [docs/legacy-names.md](docs/legacy-names.md).

## Engineering judgment

- **Test changed behavior, not files**: Start red for bugs, branches, auth boundaries, and handlers. Assert behavior, not dependency version strings. Put specs in the owning package (`__tests__/` or beside the module).
- **No silent failures**: Every error path logs, returns a status/code, or throws. Validate trust boundaries; fix malformed state at its source instead of adding fallbacks.
- **Greenfield**: Breaking changes are fine — update callers directly instead of adding compat shims. Preserve user data.
- **No narrative comments**: Express intent through names and tests; strip dev comments before PR.
- **Small PRs**: One purpose, narrowest relevant tests + typecheck + root `npm run lint`, signed off with `git commit -s` (`dco`). Write a spec only for material cross-subsystem choices and delete it when the work lands.

## Entrypoints

- Use Node 24; each package installs and tests standalone (`npm ci --prefix <pkg>`).
- Anchors: `platform-api/src/app.ts`, `gateway-edge/src/index.ts`, `fleet-controller/src/http-server.ts`, `llm-broker/src/app.ts`, `gateway-supervisor/entrypoints/provisioner.ts`.
