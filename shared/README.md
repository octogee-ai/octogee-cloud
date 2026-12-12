# @octogee/shared

```bash
npm install @octogee/shared@X.Y.Z
```

Each octogee-cloud release `vX.Y.Z` publishes this package at `X.Y.Z`.

The types, constants and small helpers the platform's packages share: the
shapes of platform records (users, gateways, releases, sizing, placement),
the wire shapes between the fleet controller, the gateways and the platform
API, the model catalog, feature flag keys, and validators for them. The fleet
controller, the platform API, the edge and `scripts/` install it, and
`@octogee/core` takes it as a peer.

It runs no process and keeps no state. Code that talks to a database, a host
or a cloud API belongs in `@octogee/core`.

| Directory | What it holds |
| --- | --- |
| `types/` | One module per subject, for example `types/fleet-controller.ts`, `types/gateway-releases.ts`, `types/sizing.ts`, `types/model-catalog.ts` and `types/feature-flags.ts`. `types/index.ts` is the package root. |
| `server/` | Service helpers including `service-logger`, `repeat-squelch`, `user-claim` and the private product API protocol |

The `exports` map in `package.json` lists every public module, imported as
`@octogee/shared/types/<module>` or `@octogee/shared/server/<module>`.

`types/feature-flags.ts` holds the keys an install can list in the chart value
`octogee-api.featureFlags.enabled`. `refresh-model-catalog.mjs` regenerates
`types/openrouter-model-catalog.generated.ts` from OpenRouter's public model
list.

## Consumer contract

```jsonc
// core/package.json
"peerDependencies": { "@octogee/shared": "workspace:*" }

// <consumer>/package.json
"dependencies": { "@octogee/shared": "workspace:*" }
```

Workspace consumers link `@octogee/shared` via `pnpm@12.23.0` workspaces and
TypeScript Project References (`pnpm run build:libs` compiles `dist/`). Code
imports it by package name. The `scripts/` and `tests/` packages also map an
`@shared/*` alias to this directory's source in their TypeScript and Vitest
configuration.

## Versioned wire contracts

Import fleet snapshot types from `@octogee/shared/types/fleet-api-v1`.
For private product service calls, use `platformRequest("getUser", { uid })`
from `@octogee/shared/server/platform-api-v1` to choose the target, method
and encoded path. Send the request with the service’s own credentials and
check successful JSON with `isPlatformResponse("getUser", value)` before
reading it. Access still requires the authorized service identity. The
`v1` suffix versions the contract independently of the package release.
Allow extra response fields within v1. Introduce a new module version for
incompatible changes and keep v1 available during consumer migration.

## Build and test

From the repository root:

```bash
pnpm install --frozen-lockfile
pnpm --filter @octogee/shared build
pnpm --filter @octogee/shared run typecheck
pnpm --filter @octogee/shared test
```

`build` compiles `types/` and `server/` into `dist/`. Specs sit beside their
modules as `*.spec.ts`.

## Changing shared

Run `pnpm run build:libs` after changing exported types or helpers so downstream
TypeScript Project References see the updated declarations. `dist/` is gitignored
and never committed.

## Layout

- `types/<module>.ts`, `server/<module>.ts`: the source of each package subpath.
- `dist/`: generated `.js` and `.d.ts` output (gitignored, built by `pnpm run build:libs`).
- `tsconfig.json`: builds the exported interface.
