# @octogee/core-testing

Test [Octogee Cloud](https://github.com/octogee-ai/octogee-cloud) integrations
with in-memory stores, simulated gateways and Admin API fixtures. Install this
package as a development dependency. Use matching versions of
[`@octogee/core`](https://www.npmjs.com/package/@octogee/core) and
[`@octogee/shared`](https://www.npmjs.com/package/@octogee/shared).

## Test a scheduled job during a gateway move

Lin's Garden Planner agent has a watering reminder. When the source gateway
holds its jobs and the destination has staged them, neither should run the
reminder. Run this example in an empty directory with Node.js 24 and npm.
It needs no cluster, credentials or test framework.

```bash
npm init -y
npm install --save-dev --save-exact @octogee/core-testing@0.4.3 @octogee/core@0.4.3 @octogee/shared@0.4.3
node --input-type=module <<'JS'
import assert from 'node:assert/strict';
import { projectAgentId } from '@octogee/shared/types/identity';
import { CronCustodyStore } from '@octogee/core-testing/cron-custody';

const source = new CronCustodyStore();
const target = new CronCustodyStore();
const agentId = projectAgentId('lin', 'garden');
const job = source.add({ agentId, name: 'Watering reminder', enabled: true });
const move = { operationId: 'move-1', agentIds: [agentId] };
const runnable = () => [source.runnable(job.id), target.runnable(job.id)];

assert.deepEqual(runnable(), [true, false]);
source.migrate({ ...move, phase: 'hold' });
const { snapshot } = source.migrate({ ...move, phase: 'export' });
target.migrate({ ...move, phase: 'stage', snapshot });
assert.deepEqual(runnable(), [false, false]);

target.migrate({ ...move, phase: 'activate' });
source.migrate({ ...move, phase: 'retire' });
assert.deepEqual(runnable(), [false, true]);
console.log('Only the destination can run the reminder.');
JS
```

The test prints `Only the destination can run the reminder.` The two booleans
report whether the source and destination can run the job, in that order.
This fixture checks eligibility at each step. It does not execute the job
or verify delivery on a live gateway.

## Choose a fixture

| Module | What it gives a spec | Optional peers it needs |
| --- | --- | --- |
| `journal-store` | an in-memory `PlatformStateStore` with journaled rows | none |
| `cron-custody` | gateways that hold and transfer scheduled jobs | none |
| `admin-dry-run-app` | an Admin API app for dry-run requests | `supertest`, `vitest`, `firebase-admin` (types) |
| `admin-fleet-route-app` | an Admin API app over in-memory fleet documents | `vitest`, `firebase-admin` (types) |
| `admin-fleet-releases-app` | an Admin API app for gateway release routes | `vitest`, `firebase-admin` |
| `firestore-user-accounts` | a `UserAccountReader` over a Firestore-shaped client | `firebase-admin` (types) |

## Develop in the Cloud checkout

Workspace packages depend on it via `pnpm` workspaces:

```json
{
  "dependencies": {
    "@octogee/core": "workspace:*",
    "@octogee/shared": "workspace:*"
  },
  "devDependencies": { "@octogee/core-testing": "workspace:*" }
}
```

`@octogee/core` is an optional peer only because core's own specs use
this package. Every other consumer installs `@octogee/core` itself.

Core's specs run against core's source: `core/vitest.config.ts` and
`core/tsconfig.spec.json` resolve `@octogee/core/<module>` inside this
package to `core/src`, so the helpers and the specs share one copy of core.

## Build and test

From the repository root:

```bash
pnpm install --frozen-lockfile
pnpm run build:libs
pnpm --filter @octogee/core-testing run typecheck
pnpm --filter @octogee/core-testing test
```

The modules are in `src/`, one per `exports` entry in `package.json`.

## Changing it

`pnpm run build:libs` builds `@octogee/shared`, `@octogee/core` and
`@octogee/core-testing` in dependency order. Generated `dist/` output is
gitignored and never committed.
