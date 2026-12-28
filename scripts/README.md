# scripts

The `@octogee/scripts` package. It is not one component. It holds two kinds
of code that share one `package.json` and one test suite:

- **Operator tools**: the installers and scripts that set up, check, and
  maintain an install.
- **CI**: image build plans, release packaging, the deny-list gate and the
  PostgreSQL integration run for `core`.

Gateway boot steps and the provisioner live in
[`gateway-supervisor/`](../gateway-supervisor/README.md). The agent that
starts containers and manages the home disk on an isolated gateway VM lives
in [`vm-gateway-agent/`](../vm-gateway-agent/).

`__tests__/` holds the specs for both, and for shell scripts and Python
tests elsewhere in the repository, such as `gateway/entrypoint.sh` and the
tests under `desktop/image/`.

## What is here

| Path | Kind | What it holds |
| --- | --- | --- |
| [`distribution/`](distribution/README.md) | Product integration | Supported tools for image metadata, deployment targets and integration tests in a pinned Cloud checkout |
| `lib/` | Operator and CI | The code behind the tools, for example the deployment target loaders and the monitoring rule filters |
| `ops/` | Operator | The installers `kind-install.sh`, `gke-install.sh` and `eks-install.sh` with their values; `with-platform-state.sh` |
| `go/cmd/` | Operator and CI | `audit-coverage` ranks TypeScript modules by recent changes and direct test imports; `check-repository ROOT CHECK...` runs the named `repocheck` rules on any checkout, so a product repository can use them; `deny-list` is the deny-list gate; `qualify-openshell` runs the OpenShell isolation suite; `refresh-model-catalog` updates the model catalogs |
| `go/internal/repocheck/` | CI | Checks of the whole repository: component imports, workspace manifests, Dockerfiles, documents, the dependencies that Dependabot follows and the vulnerability ignore list |
| `go/images/`, `go/release/`, `go/openclaw/`, `go/openshell/`, `go/tools/` | Specs | Go tests that run the CI tools, installers and shell scripts against fake commands |
| `*.sh` at the top level | Operator | Setting up, verifying and tearing down an install's namespace, secrets, Mattermost, Gitea, Cloud SQL and monitoring, and shells into a gateway |
| `ci/` | CI | `cloud-build.mjs` and `image-build.mjs` (what each image builds from), `release-packages.mjs` and `release-charts.mjs`, `core-postgres.mjs` |
| `__tests__/` | Specs | Vitest specs; shell scripts are tested against stubbed commands, see `__tests__/deploy/stub-host.ts` |

## Retiring the legacy Discord placeholder

Set `OCTOGEE_DEPLOYMENT_TARGETS` to the absolute path of the hosted
deployment registry and use the existing active PROD kube context.
Run the read-only check from the repository root.

```bash
go -C core/go run ./cmd/retire-legacy-alertmanager
```

The check requires the original managed Alertmanager selector, recent
`discord.invalid` errors from the Discord receiver, and enabled email,
verified SMS and Pub/Sub channels on all three replacement policies.
It checks configuration only. Confirm delivery through Cloud Monitoring
and confirm the legacy config has no other required routes before applying.

```bash
go -C core/go run ./cmd/retire-legacy-alertmanager --apply
```

This separate, one-time action checks the resource version and selector,
detaches the legacy config, and reads the OperatorConfig back. It leaves
the Secret intact. Re-run the read-only check and verify that fresh
Alertmanager logs have stopped reporting the placeholder. If needed,
restore the previous `managedAlertmanager.configSecret` selector with
name `alertmanager` and key `alertmanager.yaml` after checking for
concurrent edits. Regular monitoring setup does not run this cleanup.

## Build and test

Run these commands from the repository root.

```bash
pnpm install --frozen-lockfile
pnpm run build:libs
pnpm --filter @octogee/scripts run typecheck
pnpm --filter @octogee/scripts test
pnpm --filter @octogee/scripts run gate
```

`pnpm --filter @octogee/scripts test` runs every spec under `__tests__/`. Some specs need `helm`, and the
ones that run Python tests need `python3`. `pnpm --filter @octogee/scripts run gate` is the deny-list
gate: it scans the whole repository and refuses private identifiers and
commercial terms. `pnpm --filter @octogee/scripts run audit-coverage` lists source files no spec reaches,
following the import graph.

Shared code under `lib/` needs behavioral coverage; throwaway operator tools
do not. See [how to run the relevant checks](../CONTRIBUTING.md#run-the-relevant-checks).
