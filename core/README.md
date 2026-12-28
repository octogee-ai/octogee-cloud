# @octogee/core

Use this server-side library to work with [Octogee Cloud](https://github.com/octogee-ai/octogee-cloud)
platform state, chat and Git hosts, or gateway operations. Import the modules
your service needs. Install [`@octogee/shared`](https://www.npmjs.com/package/@octogee/shared)
at the same version.

## Upgrading agent-store operators

This release removes the `@octogee/core/agent-store-credentials` subpath.
That includes its revocation, ownership transfer and custody helpers.
Check downstream imports before upgrading. Gateway login issuance and
retirement run in the Go fleet controller. The remaining TypeScript
credential fixture is for database tests only and is excluded from the build.

## Migrating PostgreSQL key rotation

This is a breaking change for consumers of `createPostgresSecretStore`.
The returned store no longer exposes `rotate()`. Migrate callers before
upgrading to the next major version. The Go operator command owns key
rotation and returns a JSON report with the `rotated` count.

For an approved rotation, use the selected deployment's `PLATFORM_DB_*`
settings and `DEPLOYMENT_TARGET_ID`. Supply the current and previous keys
through `SECRET_STORE_ROOT_KEY` and `SECRET_STORE_PREVIOUS_ROOT_KEY`.
With the PostgreSQL backend selected, run
`npm --prefix scripts run rotate-secret-store-key -- --apply` from the
Cloud repository root. This command writes to the selected database.

## Find a project's Gitea repository

Which repository holds Lin's Garden Planner project if her username differs
from her workspace slug? Run this in an empty directory with Node.js 24 and
npm. It uses a sample user record and makes no Git requests.

```bash
npm init -y
npm install --save-exact @octogee/core@0.4.3 @octogee/shared@0.4.3
node --input-type=module <<'JS'
import { primaryWorkspaceSlug } from '@octogee/core/workspace-slugs';
import { workspaceGiteaOrg, projectRepoName, giteaUsername } from '@octogee/core/gitea-naming';

const user = { username: 'lin-new', provisioning: { openclaw: { slug: 'lin' } } };
const slug = primaryWorkspaceSlug(user);
if (!slug) throw new Error('No workspace slug');
console.log(`${workspaceGiteaOrg(slug)}/${projectRepoName('garden')}`);
console.log(giteaUsername(slug));
JS
```

The repository path is `lin/garden` and the Gitea username is `ws-lin`.
`primaryWorkspaceSlug` prefers the provisioned slug and falls back to the
username when that slug is absent. Use the repository link returned by the
platform API when presenting a project to an authenticated teammate.

## Choose an import

The following table describes the source tree. Check the `exports` map in
your installed package for available imports. For in-memory test fixtures,
see [`@octogee/core-testing`](https://www.npmjs.com/package/@octogee/core-testing).

| Area | Modules | What it is |
| --- | --- | --- |
| Platform state | `platform-state/`, `platform-state/postgres/` | `PlatformStateStore`: users, gateways, assignments, operations, the operations journal, schedule and VM approval ledgers, platform configuration, and the single `PostgresWatch` `LISTEN/NOTIFY` multiplexer in PostgreSQL (with schema migrations, including sticky `agentStoreShardId` migration 36) |
| Secrets | `postgres-secret-store`, `secret-manager`, `encryptor`, `cloud-kms-encryptor` | The `SecretStore` the platform writes secrets to: AAD-encrypted rows in PostgreSQL (including encrypted `user_secrets` and Mattermost `personal_token` bound to `${table}:${uid}:${secretId}`) under a root key / Cloud KMS, or Google Secret Manager |
| Chat and git hosts | `channel-host/`, `mattermost/`, `git-host/` | The `ChannelHost` and `GitHost` interfaces, with their Mattermost and Gitea adapters (provisioning itself is owned by `provisioning-service/`) |
| Identity | `operator-token`, `user-identity-provider` | Signing of audience-bound (`FLEET_OPERATOR_TOKEN_AUDIENCE`) operator-key tokens, and the interface a product implements for user sign-in. The Go fleet controller owns operator sign-in |
| Admin API | `admin-fleet-router`, `admin-user-router`, `admin-user-directory-router`, `admin-sizing-profile-router`, `admin-shared-pool-router`, `admin-vm-router`, `admin-logs-router` | The Express routers behind the fleet controller's rate-limited `/api/admin` |
| Agent stores | `agent-store-cells`, `agent-store-*`, `agent-postgres` | Horizontal PostgreSQL agent-store cells (`agent_store_01..N`, ~1,750-user least-loaded allocator), per-slot `octogee_shared_<hash>` roles (preserving `legacyPoolRole` only for draining pre-Wave-1 logins), Go fleet controller login limits of 80 connections per Shared login and 40 per isolated login, sharded credential locks, `CREATE ON DATABASE` revocation on retirement/erasure, inventory, recovery and reset |
| Fleet operations | `user-migration-v2`, `fleet-migration*`, `fleet-state`, `fleet-signature`, `gateway-rpc`, `gateway-*`, `scheduler-custody` | Single migration engine (`user-migration-v2`, including `<2s` anchor-only Shared-to-Shared fast quiesce), v1 method/path/timestamp-bound HMAC calls (`signFleetHttpRequest` / `verifyFleetHttpRequest` with controller-side 401 legacy retry), gateway releases and restarts |
| Deployment targets | `deployment-targets.json`, `resolve-deployment-target`, `render-deployment-target-helm-values` | The registry of installs the platform can target, and the Helm values each renders |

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

`src/platform-state/postgres/connection.ts` reads the database variables, and
the Go package `core/go/secretstore` reads the secret store variables. The platform chart sets them for each service from the
`platform-state-postgres` Secret and the root key Secret; see
`charts/octogee/charts/glm-controller/templates/_platform-state.tpl`.

## Develop in the Cloud checkout

Inside the `octogee-cloud` `pnpm@12.23.0` workspace, consumers depend on
`@octogee/core` with `"workspace:*"` and reference `../core` through TypeScript
Project References:

```json
{
  "dependencies": {
    "@octogee/core": "workspace:*",
    "@octogee/shared": "workspace:*"
  }
}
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
