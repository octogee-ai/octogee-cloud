# core

The Go services of [Octogee Cloud](https://github.com/octogee-ai/octogee-cloud)
share the packages in [`core/go`](go): platform state, secrets, chat and Git
hosts, deployment targets and the operator commands. Services use the module
through a `replace` line in their `go.mod`, so build them from one checkout.

The npm packages `@octogee/core` and `@octogee/core-testing` end at version
0.6.2. See [upgrading to 0.7.0](../shared/README.md#upgrading-to-070) for what
replaces them.

## Packages

| Area | Packages in `core/go` |
| --- | --- |
| Platform state | `platformstate`: users, gateways, assignments, the operations journal, configuration, and the schema migrations |
| Secrets | `secretstore`: encryption under a root key or Cloud KMS, in PostgreSQL or Google Secret Manager |
| Chat and Git hosts | `hosts` |
| Deployment targets | `deploymenttarget`: the installs the platform can target and the Helm values each one renders |
| Models and usage | `modelcatalog`, `usageledger`, `turncap` |
| OpenShell | `openshell*` |
| Operator commands | `cmd/` |

## Configuration

The packages read their configuration from the calling service's environment.

| Variable | What it is |
| --- | --- |
| `PLATFORM_DB_HOST`, `PLATFORM_DB_PORT`, `PLATFORM_DB_NAME`, `PLATFORM_DB_USER`, `PLATFORM_DB_PASSWORD` | The platform state database |
| `PLATFORM_DB_SSLMODE`, `PLATFORM_DB_CA_CERT`, `PLATFORM_DB_TLS_SERVER_IDENTITY` | TLS to that database |
| `PLATFORM_DB_POOL_MAX` | The connection pool size |
| `SECRET_STORE_BACKEND` | `postgres`, the default, or `secret-manager` |
| `SECRET_STORE_ROOT_KEY`, `SECRET_STORE_PREVIOUS_ROOT_KEY` | The root key the PostgreSQL secret store encrypts under, and the one a rotation moves from |

The platform chart sets them for each service from the
`platform-state-postgres` Secret and the root key Secret; see
`charts/octogee/charts/glm-controller/templates/_platform-state.tpl`.

## Rotate the secret store key

For an approved rotation, use the selected deployment's `PLATFORM_DB_*`
settings and `DEPLOYMENT_TARGET_ID`. Supply the current and previous keys
through `SECRET_STORE_ROOT_KEY` and `SECRET_STORE_PREVIOUS_ROOT_KEY`.
With the PostgreSQL backend selected, run
`npm --prefix scripts run rotate-secret-store-key -- --apply` from the
repository root. This command writes to the selected database and prints a
JSON report with the `rotated` count.

## Build and test

```bash
cd core/go
go vet ./...
go test -race ./...
```

Tests named `TestPostgres*` skip without `OCTOGEE_TEST_POSTGRES_DSN`.
`node scripts/ci/core-postgres.mjs --only=go-other` starts a throwaway server
and runs them. It expects PostgreSQL 16 and pgvector under
`/usr/lib/postgresql/16`, as on the CI runner.
