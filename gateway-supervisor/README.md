# Gateway supervisor

`gateway-supervisor/` holds everything the gateway image runs besides OpenClaw
itself: the gateway pod's boot steps, the process supervisor and auxiliary
runners, the runner metrics exporter, and the provisioner that mounts and
reconciles each user assigned to the gateway. The gateway image compiles
[`go/`](go/main.go) into a single static Go binary at
`/usr/local/bin/octogee-supervisor` (built with `-tags kind_native_provisioner`
by default, enabling the native Go `provisioner` subcommand).

The VM agent that runs on an isolated gateway's virtual machine is its own Go
package, [`vm-gateway-agent/`](../vm-gateway-agent/). The gateway image
compiles it to `/usr/local/bin/octogee-vm-gateway-agent` and keeps a thin
`/octogee/scripts/entrypoints/vm-gateway-agent.ts` shim for callers that invoke
the legacy path.

The gateway image still installs compatibility scripts and esbuild bundles at
`/octogee/scripts`, its location from before the directory had its own name.
`/octogee/gateway/bundled-entrypoint-runner.sh` and
`/octogee/gateway/shared-auxiliary-runner.sh` check
`/usr/local/bin/octogee-supervisor --supports <subcommand>` and `exec` the Go
binary directly when supported, falling back to Node bundles only for
non-migrated or legacy helpers; `/octogee/scripts/secret-resolver.mjs` is a
wrapper that `exec`s `/usr/local/bin/octogee-supervisor secret-resolver`.
[Legacy names](../docs/legacy-names.md#paths-inside-the-gateway-image) lists
the preserved paths.

## What starts each subcommand

[`gateway/entrypoint.sh`](../gateway/entrypoint.sh) invokes
`bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/gateway-boot.ts`,
which dispatches to `/usr/local/bin/octogee-supervisor gateway-boot`
(`go/internal/gatewayboot/`).

Boot steps that `gateway-boot` runs once, in order, before OpenClaw starts:

| Subcommand | What it does |
| --- | --- |
| `shared-maintenance-startup` | Checks the shared-gateway maintenance gate before boot |
| `user-identity` | Reads which user an isolated gateway's home belongs to |
| `clean-user-project-placeholders` | Removes empty project placeholders left on a retained home |
| `claim-ephemeral-writer` | Claims the ephemeral home writer lease on an isolated gateway |
| `recover-restarted-gateway-container-locks` | Clears locks a killed container left behind |
| `system-config-restore` | Restores each user's durable system configuration |
| `configured-user-bootstrap` | Prepares the user an isolated gateway is configured for |
| `isolated-runtime-state-restore` | Restores an isolated gateway's runtime state |
| `agent-anchor-restore` | Restores agent anchors from their checkpoints |
| `apply-gateway-class-policy` | Re-applies the policy of the gateway's class at boot |
| `pre-boot-config` | Writes `openclaw.json` for the users the gateway serves |
| `quarantine-user-cron-jobs` | Quarantines unsafe persisted user cron jobs on shared gateways |
| `ensure-configured-agent-runtime-dirs` | Creates the configured agents' runtime directories |
| `user-claim` | Records the claim an isolated gateway's home carries |
| `prepare-openclaw-sqlite-journals` | Checks OpenClaw's SQLite journals before it opens them |
| `openclaw-boot-sentinel` | Marks the boot phases OpenClaw passes |

Long-running runners that `gateway-boot`'s in-process Go `ProcessSupervisor`
(`go/internal/supervise/`) supervises, restarting a runner that exits and
recording its heartbeat, while `gateway-boot` serves runner metrics in-process
(`go/internal/exporter/`, default port `9092`):

| Runner label | Subcommand | What wakes it |
| --- | --- | --- |
| `fleet-controller` | `provisioner` | A streamed assignment watch on the platform API's fleet broker, with a repair pass and periodic blob sync (shared and isolated gateways) |
| `system-config-watch` | `system-config-watch` | A file watch on the users' system configuration, with a 30-second poll (isolated) |
| `byosub-syncback` | `byosub-syncback-runner` | A 5-minute timer (`BYOSUB_SYNCBACK_INTERVAL_MS`, isolated) |
| `isolated-toolchain-hydrator` | `isolated-toolchain-hydrator` | Runs until the isolated gateway's toolchain is in place, retrying with backoff (isolated) |
| `github-cli-auth` | `github-cli-auth-hydrate` | A 60-second timer (isolated) |
| `surge-openclaw-supervisor` | `surge-openclaw-supervisor` | Starts and supervises OpenClaw, and takes signed requests from the fleet controller on a local port (isolated; shared gateways run OpenClaw directly under `gateway-boot`) |

Started by something else:

| Subcommand or script | Started by |
| --- | --- |
| `prestop-flush` | The gateway pod's `preStop` hook (via `bundled-entrypoint-runner.sh`), OpenClaw-death exit handling, and the VM runtime bundle |
| `prepare-project-storage` | An init container in `charts/octogee-gateway` (via `bundled-entrypoint-runner.sh`) |
| `source-transfer-stage`, `libexec/source-transfer-launcher.py` | A fleet controller job that moves a user's files between gateways |
| `octo-desk`, `octo-desktop-style`, `octo-project`, `octogee-config` | The `/usr/local/bin/octo-*` and `/usr/local/bin/octogee` commands in the gateway image |
| `isolated-toolchain-command` | The toolchain wrapper (`/usr/local/libexec/octogee-isolated-toolchain`) on an isolated gateway |
| `secret-resolver` | `/octogee/scripts/secret-resolver.mjs` |
| `gitea-broker-probe` | `scripts/lib/ready-assigned-gateway-probe.sh`, through `kubectl exec` |
| `sync-subscription-profiles`, `held-native-offline-maintenance` | Subscription profile sync and offline maintenance flows |
| `ops/migrate-user-stores.ts` | An operator, through `kubectl exec` |

## The provisioner

The provisioner runs in every gateway as the `provisioner` subcommand of
`/usr/local/bin/octogee-supervisor` (`go/internal/provisioner/`), launched by
`gateway-boot` via `shared-auxiliary-runner.sh` (on shared gateways) or
`bundled-entrypoint-runner.sh` (on isolated gateways). It reads which users are
assigned to its gateway, retrieves their provisioning data and short-lived Gitea
HTTP tokens through the platform API's fleet broker, hardens workspace Git
checkouts (`core.symlinks=false`), enforces the 26-tool deny policy on shared
gateways, and mounts each user in OpenClaw. The
[provisioning service](../provisioning-service/README.md) is the single owner
that creates chat and Git resources. When the fleet controller tells the
provisioner a user has left, it removes their local footprint.

It holds no admin credentials and no database login. It calls the fleet
broker at `FLEET_BROKER_URL`, by default the platform API's in-cluster
Service, with the gateway's projected Kubernetes service account token, and
the broker checks which gateway is asking and which users that gateway serves.

It serves the gateway's fleet port, `FLEET_CONTROLLER_PORT` (3003 by default):
health and readiness, the signed report of the users it serves that the fleet
controller polls, and the routes the fleet controller drives a migration
through ([`go/internal/provisioner/http_server.go`](go/internal/provisioner/http_server.go)
and [`go/internal/provisioner/migration_http.go`](go/internal/provisioner/migration_http.go),
authenticated with v1 method/path/timestamp-bound HMAC signatures and
fail-closed device-auth checks).

`gateway-boot` supervises it under the runner name `fleet-controller`,
and some log lines use that name, from before the provisioner and the fleet
controller were separate. Other names that keep an earlier spelling are in
[Legacy names](../docs/legacy-names.md).

## What it talks to

- The platform API's fleet broker for assignments, chat credentials, short-lived
  Gitea HTTP tokens (plus legacy per-pod SSH key drain release when enabled),
  object storage and secrets.
- OpenClaw on the same gateway, over its local RPC port and its files under
  `~/.openclaw`.
- The gateway's home volume: user directories, markers, locks, journals and
  checkpoints.

## Configuration

The gateway chart and the fleet controller's VM runtime bundle set the
environment. The provisioner reads `GATEWAY_ID`, `GATEWAY_CLASS`,
`FLEET_BROKER_URL`, `OCTOGEE_API_URL`, `POD_UID`, `OPENCLAW_GATEWAY_PORT`,
`OPENCLAW_GATEWAY_TOKEN` and `OPENCLAW_STATE_DIR` (see
[`go/internal/provisioner/provisioner.go`](go/internal/provisioner/provisioner.go)).

## Build and test

Build and test the Go binary from the repository root:

```bash
pnpm --filter @octogee/gateway-supervisor run go:check
(cd gateway-supervisor/go && CGO_ENABLED=0 go build -tags kind_native_provisioner -trimpath -o ../dist/octogee-supervisor .)
```

To run the TypeScript checks and test suite for the compatibility scripts and
shared helpers:

```bash
pnpm install --frozen-lockfile
pnpm run build:libs
pnpm --filter @octogee/gateway-supervisor run typecheck
pnpm --filter @octogee/gateway-supervisor test
```
