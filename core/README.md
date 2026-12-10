# @octogee/core

```bash
npm install @octogee/core@X.Y.Z @octogee/shared@X.Y.Z
```

Each octogee-cloud release `vX.Y.Z` publishes this package at `X.Y.Z`; install
`@octogee/shared` at the same version. Its test helpers are
published separately as `@octogee/core-testing`.

The runtime library the platform's services share. The fleet controller, the
platform API, the edge, and the gateway's boot steps and provisioner in
`scripts/` import it as `@octogee/core/<module>`, never by relative path. It
runs no process of its own and has no image: it is code that runs inside those
services.

It holds:

| Area | Modules | What it is |
| --- | --- | --- |
| Platform state | `platform-state/`, `platform-state/postgres/` | `PlatformStateStore`: users, gateways, assignments, operations, the operations journal, schedule and VM approval ledgers, platform configuration, and the single `PostgresWatch` `LISTEN/NOTIFY` multiplexer in PostgreSQL (with schema migrations, including sticky `agentStoreShardId` migration 36) |
| Secrets | `secret-store`, `postgres-secret-store`, `secret-manager`, `encryptor`, `cloud-kms-encryptor` | The `SecretStore` the platform writes secrets to: AAD-encrypted rows in PostgreSQL (including encrypted `user_secrets` and Mattermost `personal_token` bound to `${table}:${uid}:${secretId}`) under a root key / Cloud KMS, or Google Secret Manager |
| Chat and git hosts | `channel-host/`, `mattermost/`, `git-host/` | The `ChannelHost` and `GitHost` interfaces, with their Mattermost and Gitea adapters (provisioning itself is owned by `provisioning-service/`) |
| Identity | `identity-provider`, `operator-token`, `user-identity-provider` | Operator sign-in with Google ID tokens or audience-bound (`FLEET_OPERATOR_TOKEN_AUDIENCE`) operator-key tokens, and the interface a product implements for user sign-in |
| Admin API | `admin-fleet-router`, `admin-user-router`, `admin-user-directory-router`, `admin-sizing-profile-router`, `admin-shared-pool-router`, `admin-vm-router`, `admin-logs-router` | The Express routers behind the fleet controller's rate-limited `/api/admin` |
| Agent stores | `agent-store-cells`, `agent-store-credentials`, `agent-store-*`, `agent-postgres` | Horizontal PostgreSQL agent-store cells (`agent_store_01..N`, ~1,750-user least-loaded allocator), per-slot `octogee_shared_<hash>` roles (preserving `legacyPoolRole` only for draining pre-Wave-1 logins), `CONNECTION LIMIT 40`, sharded credential locks, `CREATE ON DATABASE` revocation on retirement/erasure, inventory, recovery and reset |
| Fleet operations | `user-migration-v2`, `fleet-migration*`, `fleet-state`, `fleet-signature`, `gateway-rpc`, `gateway-*`, `scheduler-custody` | Single migration engine (`user-migration-v2`, including `<2s` anchor-only Shared-to-Shared fast quiesce), v1 method/path/timestamp-bound HMAC calls (`signFleetHttpRequest` / `verifyFleetHttpRequest` with controller-side 401 legacy retry), gateway releases and restarts |
| Deployment targets | `deployment-targets.json`, `resolve-deployment-target`, `render-deployment-target-helm-values` | The registry of installs the platform can target, and the Helm values each renders |

It decides nothing about the fleet; it holds the records and the mechanisms
the services act through. Types and constants with no runtime dependencies
belong in `@octogee/shared`.

The `exports` map in `package.json` lists every public module.
`src/<module>.ts` is the source of `@octogee/core/<module>`.

## What it talks to

From inside whichever service calls it, code in core reaches:

- PostgreSQL, with `pg`: platform state, the PostgreSQL secret store and the
  agent stores;
- Google Secret Manager and Cloud KMS, when the secret store or the encryptor
  is configured for them;
- the Mattermost and Gitea APIs, through the host adapters;
- gateways, through the signed RPC helpers.

## Configuration

Core reads its configuration from the calling service's environment.

| Variable | What it is |
| --- | --- |
| `PLATFORM_DB_HOST`, `PLATFORM_DB_PORT`, `PLATFORM_DB_NAME`, `PLATFORM_DB_USER`, `PLATFORM_DB_PASSWORD` | The platform state database |
| `PLATFORM_DB_SSLMODE`, `PLATFORM_DB_CA_CERT`, `PLATFORM_DB_TLS_SERVER_IDENTITY` | TLS to that database |
| `PLATFORM_DB_POOL_MAX` | The connection pool size |
| `SECRET_STORE_BACKEND` | `postgres`, the default, or `secret-manager` |
| `SECRET_STORE_ROOT_KEY`, `SECRET_STORE_PREVIOUS_ROOT_KEY` | The root key the PostgreSQL secret store encrypts under, and the one a rotation moves from |

`src/platform-state/postgres/connection.ts` and `src/secret-store.ts` read
them. The platform chart sets them for each service from the
`platform-state-postgres` Secret and the root key Secret; see
`charts/octogee/charts/glm-controller/templates/_platform-state.tpl`.

## Consumer contract

Inside the `octogee-cloud` `pnpm@12.23.0` workspace, consumers depend on
`@octogee/core` with `"workspace:*"` and reference `../core` through TypeScript
Project References:

```jsonc
// <consumer>/package.json
"dependencies": { "@octogee/core": "workspace:*" }
```

```ts
import { primaryWorkspaceSlug } from "@octogee/core/workspace-slugs";
```

Resolution uses the `exports` map for NodeNext consumers and `typesVersions` for
node10 consumers. `@octogee/shared` is a peer dependency, so each consumer
installs it beside core. Published releases rewrite `workspace:*` to the exact
release version.

## Build and test

From the repository root:

```bash
pnpm install --frozen-lockfile
pnpm run build:libs
pnpm --filter @octogee/core run typecheck
pnpm --filter @octogee/core test
```

`vitest.config.ts` resolves `@octogee/core/<module>` to `src/`, so the helpers
from `@octogee/core-testing` and the specs share one copy of core. Specs named
`*.integration.spec.ts` need PostgreSQL. `node scripts/ci/core-postgres.mjs`
starts a throwaway PostgreSQL 16 server and runs them; it expects PostgreSQL 16
and pgvector under `/usr/lib/postgresql/16`, as on the CI runner.

`qualify-agent-store-routines.mjs` checks the agent store routines against an
OpenClaw checkout and a disposable database.

## Changing core

`dist/` is built locally and in CI via `pnpm run build:libs` (`pnpm --filter @octogee/core build`)
and is never committed to git. Modules with runtime dependencies declare them
in `package.json`, pinned in the root `pnpm-lock.yaml`.

## Layout

- `src/<module>.ts`: one file per public package subpath.
- `src/<module>.spec.ts`: Vitest specs against source.
- `dist/`: generated `.js` and `.d.ts` output (gitignored, built by `pnpm run build:libs`).
