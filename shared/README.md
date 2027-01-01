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
feature flags. It runs no database or host adapters.

| Directory | What it holds |
| --- | --- |
| `types/` | One module per subject, for example `types/fleet-controller.ts`, `types/glm.ts`, `types/sizing.ts`, `types/model-catalog.ts` and `types/feature-flags.ts`. `types/index.ts` is the package root. |
| `server/` | Service helpers such as `service-logger` and `user-claim` |

The `exports` map in `package.json` lists every public module, imported as
`@octogee/shared/types/<module>` or `@octogee/shared/server/<module>`.

`types/feature-flags.ts` holds the keys an install can list in the chart value
`octogee-api.featureFlags.enabled`. `pnpm run refresh:models`
(`scripts/ops/refresh-models.sh`) regenerates `types/openrouter-model-catalog.generated.ts`
from OpenRouter's public model list. It also writes `types/model-catalog-direct.ts`,
whose models are listed in `scripts/go/cmd/refresh-model-catalog/direct.go`, and the Go
catalogs (`core/go/modelcatalog/catalog.json`,
`gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go`, and
`llm-broker/go/internal/broker/openrouter_catalog.go`). `gateway/openclaw-tarball/publish.mjs`
runs it automatically during every daily Gateway refresh. After you edit `direct.go`, run
`pnpm run refresh:models --sync-only`.

## Upgrading to 0.7.0

Version 0.7.0 publishes `@octogee/shared` only and removes exports that nothing
in Octogee Cloud or its plugins reads. Search your imports for the paths below.
Stay on 0.6.2 until you have replaced them.

### `@octogee/core` and `@octogee/core-testing`

Both packages end at 0.6.2. The Go services own what they did.

| You used | Use instead |
| --- | --- |
| Gateway allocation, user moves, releases and fleet operations | The [Admin API](https://github.com/octogee-ai/octogee-cloud/blob/main/docs/admin-api-automation.md), with the types in `types/fleet-api-v1` |
| Platform state, secrets, chat and Git hosts, deployment targets | The packages in [`core/go`](https://github.com/octogee-ai/octogee-cloud/blob/main/core/README.md), from a source checkout |
| `resolve-deployment-target`, `render-deployment-target-helm-values` | [`scripts/distribution/deployment-target.sh`](https://github.com/octogee-ai/octogee-cloud/blob/main/scripts/distribution/README.md) |
| `internal-fetch` | `@octogee/shared/server/internal-fetch` |
| Other modules and the test helpers | No replacement. Copy the code you need from 0.6.2 |

### `@octogee/shared`

| Removed path | Use instead |
| --- | --- |
| `types/agent-store-cells`, `types/fleet-broker`, `types/gateway-mutable-config`, `types/gateway-releases`, `types/shared-gateway-pool` | The package root, `@octogee/shared`, for the names it exports |
| `types/builder-identity`, `types/user-identity` | `server/user-claim` to read a gateway's user claim |
| `server/platform-api-v1` | The user API over HTTP. The [project home guide](https://github.com/octogee-ai/octogee-cloud/blob/main/docs/team-project.md#use-the-same-api-from-your-own-client) shows the calls |
| `server/model-catalog-sync` | `pnpm run refresh:models` in a source checkout |
| `types/isolated-gateway-id`, `types/isolated-operation-ids`, `types/orchestrator-placement`, `types/placement-receipts` | The gateway and operation IDs that the Admin API returns |
| `server/agent-control-signatures`, `server/desk-identity`, `server/repeat-squelch`, `server/surge-openclaw-process`, `server/vm-routes` | No replacement. These were internal to the services |
| `types/agent`, `types/channel`, `types/member`, `types/workspace` | No replacement. Declare the fields you read |
| `types/channel-session-models`, `types/dashboard-asset-request`, `types/dev-origins`, `types/free-storage`, `types/gateway-access`, `types/path-validation`, `types/project-retention`, `types/text-validation`, `types/workspace-storage-quota` | No replacement |

The package root no longer exports the names that came from `types/agent`,
`types/channel`, `types/isolated-gateway-id`, `types/member`,
`types/orchestrator-placement`, `types/placement-receipts`,
`types/project-retention` and `types/workspace`.

## Develop in the Cloud checkout

```json
{
  "dependencies": { "@octogee/shared": "workspace:*" }
}
```

Workspace consumers link `@octogee/shared` via `pnpm@12.31.0` workspaces and
TypeScript Project References (`pnpm run build:libs` compiles `dist/`). Code
imports it by package name. The `scripts/` and `tests/` packages also map an
`@shared/*` alias to this directory's source in their TypeScript and Vitest
configuration.

### Versioned contract in the source checkout

Import fleet snapshot types from `@octogee/shared/types/fleet-api-v1`. This
requires a [Cloud checkout](https://github.com/octogee-ai/octogee-cloud/tree/main/shared)
that exports it. Run `pnpm run build:libs` there before importing it.
The published `@octogee/shared@0.4.3` package does not export this path.
The `v1` suffix versions the contract independently of the package release.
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
