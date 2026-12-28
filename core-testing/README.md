# @octogee/core-testing

Test [Octogee Cloud](https://github.com/octogee-ai/octogee-cloud) integrations
with an in-memory platform state store. Install this package as a development dependency. Use matching versions of
[`@octogee/core`](https://www.npmjs.com/package/@octogee/core) and
[`@octogee/shared`](https://www.npmjs.com/package/@octogee/shared).

## Choose a fixture

| Module | What it gives a spec |
| --- | --- |
| `journal-store` | an in-memory `PlatformStateStore` with journaled rows |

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
