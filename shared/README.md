# @octogee/shared

Use the same names, validators and record types as [Octogee Cloud](https://github.com/octogee-ai/octogee-cloud).
This package runs locally without a database or gateway.

## Find the channel and agent for a project

Lin owns the Garden Planner project. To derive its Mattermost channel name and
OpenClaw agent ID, run this in an empty directory with Node.js 24 and npm.

```bash
npm init -y
npm install --save-exact @octogee/shared@0.4.3
node --input-type=module <<'JS'
import {
  isValidUsername, isValidProjectId, projectGeneralChannelName, projectAgentId
} from '@octogee/shared/types/identity';

const owner = 'lin';
const project = 'garden';
if (!isValidUsername(owner) || !isValidProjectId(project)) {
  throw new Error('Invalid project owner or ID');
}
console.log(projectGeneralChannelName(owner, project));
console.log(projectAgentId(owner, project));
JS
```

The two lines of output are `lin-proj-garden-general` and
`octogee-lin-proj-garden-coach`. Computing a name creates no resources.
Check project membership before showing a user the channel.

## Choose an import

The package includes platform records, API types, the model catalog and
feature flags. For database and host adapters, use
[`@octogee/core`](https://www.npmjs.com/package/@octogee/core) at the same version.

| Directory | What it holds |
| --- | --- |
| `types/` | One module per subject, for example `types/fleet-controller.ts`, `types/gateway-releases.ts`, `types/sizing.ts`, `types/model-catalog.ts` and `types/feature-flags.ts`. `types/index.ts` is the package root. |
| `server/` | Service helpers including `service-logger`, `repeat-squelch`, `user-claim` and the private product API protocol |

The `exports` map in `package.json` lists every public module, imported as
`@octogee/shared/types/<module>` or `@octogee/shared/server/<module>`.

`types/feature-flags.ts` holds the keys an install can list in the chart value
`octogee-api.featureFlags.enabled`. `refresh-model-catalog.mjs` (`pnpm run refresh:models`)
regenerates `types/openrouter-model-catalog.generated.ts` from OpenRouter's public
model list and syncs the Go catalog mirrors (`core/go/modelcatalog/catalog.json`,
`gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go`, and
`llm-broker/go/internal/broker/openrouter_catalog.go`). `gateway/openclaw-tarball/publish.mjs`
runs it automatically during every daily Gateway refresh.

## Develop in the Cloud checkout

```json
{
  "dependencies": { "@octogee/shared": "workspace:*" }
}
```

Workspace consumers link `@octogee/shared` via `pnpm@12.23.0` workspaces and
TypeScript Project References (`pnpm run build:libs` compiles `dist/`). Code
imports it by package name. The `scripts/` and `tests/` packages also map an
`@shared/*` alias to this directory's source in their TypeScript and Vitest
configuration.

### Versioned contracts in the source checkout

The two imports below require a [Cloud checkout](https://github.com/octogee-ai/octogee-cloud/tree/main/shared)
that exports them. Run `pnpm run build:libs` there before importing them.
The published `@octogee/shared@0.4.3` package does not export either path.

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
