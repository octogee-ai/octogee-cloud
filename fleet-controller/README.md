# Fleet controller

The fleet controller owns the fleet: which gateways exist, which user is
assigned to which gateway, and every change between those states. It serves the
Admin API that [`octogee-fleet`](https://github.com/octogee-ai/octogee-fleet)
and other operator programs call, installs and upgrades each gateway as a Helm
release, creates the virtual machine when an isolated gateway runs on one, and
moves users between gateways. Every change it makes writes an
operations-journal entry.

It acts only on what an operator or a product asks for. It adds no gateway,
places no user and moves no user by itself. It does keep each gateway at its
desired state, for example by recreating a virtual machine after a
preemption.

It is not responsible for:

- creating a user's resources in Mattermost and Gitea. The controller writes
  the user's desired spec to the [provisioning service](../provisioning-service/README.md),
  which is the single owner of chat and Git account/repository convergence;
- deciding when to add, drain or retire a shared gateway; a product or an
  Admin API client decides, see [Admin API routes for automation](../docs/admin-api-automation.md);
- serving users, agents or model calls.

[Architecture](../docs/architecture.md) shows where it sits.

## Git key cleanup

The leader checks the provisioning registry against live gateway pods and VM
instance IDs every minute. Missing or incomplete observations stop cleanup.
A holder must be absent on two complete checks at least ten minutes apart.
The provisioning service retains any registrations newer than its snapshot.

The Gitea pass checks managed gateway keys on workspace accounts. It protects
keys still assigned to a holder, aliases of live keys and keys younger than
ten minutes. The existing `GITEA_GATEWAY_KEY_GC_MODE` setting applies to both
passes. In `dry-run` mode the controller reports eligible counts only.
In TEST, compare those counts with gateway replacements before promotion.

## How it runs

| What | Where |
| --- | --- |
| Image | `ghcr.io/octogee-ai/octogee-cloud/glm-controller`, built from [`Dockerfile`](Dockerfile) (`golang:1.27.5-alpine` builder onto `gcr.io/distroless/static-debian12:nonroot`) with the repository root as the build context |
| Workload | Deployment `glm-controller`, two replicas (`RollingUpdate`, `maxUnavailable: 0`, `maxSurge: 1`) coordinated via Kubernetes `Lease` leader election (`glm-controller-leader`), service account `glm-controller`, Service `glm-controller` on port 8080 |
| Chart | the `glm-controller` subchart of the platform chart, [`charts/octogee/charts/glm-controller/`](../charts/octogee/charts/glm-controller/) |
| Entrypoint | `/usr/local/bin/octogee-fleet-controller` (built from [`go/main.go`](go/main.go)) |

The deployed names are from before the directory was renamed;
[Legacy names](../docs/legacy-names.md) lists them.

[`go/main.go`](go/main.go) is the binary entrypoint. By default (or with the
`controller` subcommand) it calls `controller.Start` in
[`go/internal/controller/controller.go`](go/internal/controller/controller.go).
See [How a product builds on top](../docs/architecture.md#how-a-product-builds-on-top).

Both replicas serve read/write HTTP traffic and watch PostgreSQL changes over a
single connection-scoped `LISTEN/NOTIFY` multiplexer (`core/go/platformstate`),
while the replica holding the `glm-controller-leader` Kubernetes `Lease` (15s
duration, 10s renew deadline, 2s retry, [`go/internal/leader/leader.go`](go/internal/leader/leader.go))
drives the active background loops: the reconciler that renders gateway
manifests with `helm` and converges cluster state through an in-process Go
Kubernetes REST/Watch/Server-Side Apply client (`go/internal/kube/`) (or claims
warm standby / creates Compute Engine VMs via `instances.setMetadata` CAS), the
operation worker running the migration engine (`go/internal/migration/`,
including `<2s` anchor-only Shared-to-Shared fast quiesce and same-`openclawSourceSha`
verified container-digest durable rebuilds), a bounded-concurrency (32) poller
(`go/internal/heartbeat/poller.go`) that reads each gateway's signed fleet
report, the reaper for stuck operations, and the sweep that removes stale Gitea
SSH keys of retired gateways.

The same image runs two more workloads from the subchart:

- a Helm `pre-install` and `pre-upgrade` hook Job that runs
  `/usr/local/bin/octogee-fleet-controller migrate-platform-state` and brings
  the platform state schema up to date;
- a CronJob every ten minutes that runs
  `/usr/local/bin/octogee-fleet-controller sweep-expired` to delete expired
  platform state rows.

The image carries pinned `helm` and `kubectl` binaries, and bakes the
`charts/octogee` and `charts/octogee-gateway` charts in at `/charts`, so a
controller always renders gateways from the chart of its own build.

## Live move transitions

A live move starts with the source serving the user at assignment epoch *e*.
[Cutover](go/internal/migration/cutover.go) changes ownership at most once.
It records the destination assignment at *e + 1* and the commit timestamp in
one transaction. A return trip needs a new operation.

For one user and gateway pair, the following table projects the journal onto
assignment, migration fence and schedule transfer. It includes both pending
shapes. Retries that leave these facts unchanged stay in the same row.

| State | Serving rights | Migration fence | Schedules | Next active states |
| --- | --- | --- | --- | --- |
| Pending | Source | None | No transfer | Preparing |
| Released retry | Source | Preparing | No transfer | Preparing |
| Preparing | Source | Preparing | No transfer | Quiescing |
| Quiescing | Source paused | Moving | No transfer | Preparing if busy, otherwise captured |
| Captured | Source paused | Moving | Snapshot or native export | Committed or source restored |
| Source restored | Source | Preparing | Restored to source | Await rollback cleanup |
| Committed | Target | None | Captured | Target restored |
| Target restored | Target | None | Restored to target | Await completion |

Contract the busy loop between preparing and quiescing to obtain an acyclic
graph. A [sleeping destination](go/internal/migration/sleep_recovery.go)
can require the source to resume before the worker finishes target cleanup.
The restored source still owns its original epoch.

Before commit, cancellation or rollback can end with the source retained.
A replaced source may still need its schedules restored. After commit, the
worker must finish forward. A [proven diskless writer exclusion](go/internal/controller/diskless_exclusion.go)
can fail the operation while the target remains assigned. Check the commit
receipt before interpreting a failed journal entry.

[The move graph](go/internal/migration/move_path.go) binds each allowed
checkpoint to its action and successor. The [worker](go/internal/migration/move.go)
runs that edge directly. Cutover changes ownership at the same checkpoint.
Diskless returns verify **before** commit and diskless activations verify
**after** commit. VM returns export schedules in place of the pre-copy.
Only the VM cleanup policy allows a forced stop. Current receipts and the
exact journal revision still gate each effect. [Durable rebuild and recovery](go/internal/controller/worker.go)
use separate flows.

### Ownership contract

[One placement read](go/internal/migration/move_state.go) serves execution,
recovery, store transfer and cutover. A live move needs exactly one assignment
for the UID. The source owns it through quiescence. Rollback reverses store
grants and leaves the epoch unchanged. Commit moves the assignment, selected
gateway, store bindings and journal receipt together. Workers recheck the
claim, revision and ordered store roster before acting on an earlier read.

An allocation identifies the owner of reserved capacity. The selected
assignment identifies the current placement. An owner can use Shared while an
isolated gateway is parked or retired. Gateway-local stores stay behind
during a move.
Transferable agents on Shared use the assignment epoch. Isolated agents use
the allocation generation. A returning archive can reference the previous
Shared epoch when the returning lease records that source.

Apply [migrations 45 and 46](../core/go/platformstate/migrations.go) in order
before starting this controller. Migration 45 requires completed gateway
transfers to have released their leases. A failed transfer must retain its
error. An allocated gateway's claimant must equal its nonempty
owner and its lease ID must be nonempty. A user's selected gateway must
reference an assignment for that UID at commit. A durable rebuild can stage
a second assignment, so the controller counts every assignment before
matching the gateway and slug. Conflicting historical rows block the upgrade.
Resolve them from the original operation records before retrying.

## What it serves

All routes are served by [`go/internal/adminapi/server.go`](go/internal/adminapi/server.go).

| Route | What it is |
| --- | --- |
| `GET /healthz` | Liveness and leader-election status |
| `GET /metrics` | Prometheus metrics: reconciler ticks and failures, leader state, gateway health, VM disk use |
| `/api/admin/*` | The Admin API, protected by pre-auth and actor rate limits (`DefaultAdminRateLimitMax = 600` req/min in `go/internal/adminapi/auth.go`). Every request needs an operator identity. |

The Admin API handlers live in `go/internal/adminapi/` (gateways, users,
placement, migrations, operations journal, releases, user directory, sizing
profiles and logs).
`GET /api/admin/fleet-events` is a server-sent event stream that says when
fleet records change. The
[`octogee-fleet` Admin API contract](https://github.com/octogee-ai/octogee-fleet/blob/main/docs/admin-api.md)
covers identity, errors, idempotency and dry runs.

An operator identity is one of:

- a Google ID token whose verified email is in `fleetIdentity.operatorEmails`;
- a short-lived token signed with the operator key, whose public half is in
  the Secret named by `fleetIdentity.operatorKeySecretName`;
- whatever identity a product adds.

## What it talks to

| Peer | Over | For |
| --- | --- | --- |
| PostgreSQL | `core/go/platformstate` | Users, gateways, assignments, operations, the journal and `LISTEN/NOTIFY` watches. Horizontal agent-store cells (`agent_store_01..N`), through `OPENCLAW_AGENT_STORE_ADMIN_DSN` / `AGENT_STORE_ADMIN_CELL_DSNS`. |
| Kubernetes API | Go REST/Watch/Server-Side Apply (`go/internal/kube/`) and `helm` chart rendering under its service account | Leader election `Lease` (`glm-controller-leader`), gateway deployments, informers, Secrets, Services, NetworkPolicies and Ingress paths in its namespace ([`role.yaml`](../charts/octogee/charts/glm-controller/templates/role.yaml)) |
| Each gateway | HTTP to the gateway pod's fleet port (3003 by default), signed with v1 method/path/timestamp-bound `fleet-signature` HMACs (retrying once with the legacy signature on `401` during rolling upgrades) | The gateway's report of the users it serves (bounded concurrency 32), unmounting a user who left, and the steps of a user move (`go/internal/migration/`) |
| Google Compute Engine | REST (`go/internal/compute/`) | Virtual machines (including warm standby pool claiming via `instances.setMetadata` CAS) and home disks of isolated gateways that run on a VM |
| Platform API | HTTP to `/internal/model-keys/issue` and `/internal/model-keys/revoke` | A model credential for each gateway |
| Provisioning service | HTTP with a projected Kubernetes service account token (`core/go/provisioningsync`) | Writes user specs, reads results and retires Git key holders |
| Mattermost and Gitea | Their admin APIs (`core/go/hosts`) | Cleanup when a user is erased, and the Gitea SSH key sweep |
| Secret Manager or the PostgreSQL secret store | `core/go/secretstore` | Secrets the controller creates for gateways |
| Cloud KMS | `core/go/secretstore`, when `OCTOGEE_KMS_KEY_NAME` is set | Decrypting stored connector secrets |
| Object storage | S3 / GCS API | Deleting a user's files when the user is erased |

## Configuration

The subchart's [`values.yaml`](../charts/octogee/charts/glm-controller/values.yaml)
documents each value, and [`deployment.yaml`](../charts/octogee/charts/glm-controller/templates/deployment.yaml)
maps them to environment variables. The ones an install sets:

| Value | Environment variable | What it is |
| --- | --- | --- |
| `image.repository`, `image.tag`, `image.digest` | | The controller image; all three are required |
| `platformRelease.*` | `PLATFORM_GATEWAY_*`, `BUILD_SHA` | The gateway and edge images every shared gateway converges to. `sourceSha` must be a full commit SHA. |
| `fleetIdentity.googleClientId`, `fleetIdentity.operatorEmails` | `FLEET_GOOGLE_CLIENT_ID`, `FLEET_OPERATOR_EMAILS` | Google sign-in for operators |
| `fleetIdentity.operatorKeySecretName`, `fleetIdentity.operatorTokenAudience` | `FLEET_OPERATOR_PUBLIC_KEY`, `FLEET_OPERATOR_TOKEN_AUDIENCE` | The operator key's public half and expected JWT `aud` claim (defaults to `global.deploymentTargetId`) |
| `deploymentTargets`, `gatewayValues` | `OCTOGEE_DEPLOYMENT_TARGETS`, `GATEWAY_VALUES_FILE` | The deployment target registry and the values every gateway release gets; empty uses the ones baked into the image |
| `modelKeyIssuer.*` | `GATEWAY_MODEL_KEY_ISSUER_*` | Where the platform API issues and revokes gateway model credentials |
| `env.gitApiUrl`, `env.mmUrl` | `GIT_API_URL`, `MM_URL` | Gitea and Mattermost; empty uses the in-cluster Services |
| `giteaGatewayKeyGc.mode` | `GITEA_GATEWAY_KEY_GC_MODE` | `enforce` deletes stale gateway SSH keys, `dry-run` only logs them |
| `ingress.*` | `GATEWAY_EDGE_INGRESS_*`, `PREVIEW_INGRESS_HOST` | The Ingress objects whose per-gateway paths the controller writes |
| `global.computer.*` (platform chart) | `GATEWAY_VM_*`, `GATEWAY_COMPUTE_PROJECT_ID` | Isolated gateways on Google Cloud virtual machines; off unless `global.computer.enabled` is set |

Platform state connects with the `PLATFORM_DB_*` variables from the
`platform-state-postgres` Secret, and the secret store with
`SECRET_STORE_BACKEND` and its root key; both are described in
[`core/README.md`](../core/README.md).

## Build and test

Build and test the Go binary directly from `fleet-controller/go/` or via the workspace scripts:

```bash
cd fleet-controller/go
go vet ./...
go test -race -count=1 -timeout 120s ./...
CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o ../dist/octogee-fleet-controller .
```

Or from the repository root:

```bash
pnpm --filter @octogee/fleet-controller run typecheck
pnpm --filter @octogee/fleet-controller test
pnpm --filter @octogee/fleet-controller build
```

To build the container image from the repository root:

```bash
docker build -f fleet-controller/Dockerfile .
```

Go tests sit beside their packages under `go/internal/`. The chart is tested by
`scripts/go/charts/`.

## Where to start reading

| File | What it holds |
| --- | --- |
| `go/main.go` | Binary entrypoint and subcommand dispatch (`controller`, `migrate-platform-state`, `sweep-expired`, `edge-default-backend`, `verify-gitea`) |
| `go/internal/controller/controller.go` | `Start`, runtime wiring, reconciliation, operation worker and background loops |
| `go/internal/leader/leader.go`, `go/internal/kube/` | Kubernetes `Lease` leader election (`glm-controller-leader`) and in-process Go REST/Watch/SSA client |
| `go/internal/adminapi/server.go`, `go/internal/adminapi/auth.go` | HTTP server (`/healthz`, `/metrics`, `/api/admin/*`), operator authentication (`FLEET_OPERATOR_TOKEN_AUDIENCE`) and rate limits |
| `go/internal/migration/` | Shared, isolated and VM user migration engine |
| `go/internal/convergence/`, `go/internal/helm/` | Rendering a gateway's chart and converging its Kubernetes resources via Server-Side Apply |
| `go/internal/controller/rebuild.go` | Planned Shared and isolated durable rebuilds (including same-`openclawSourceSha` verified container-digest changes) |
| `go/internal/compute/`, `go/internal/vmhealth/` | Isolated gateways on Google Cloud virtual machines and warm standby VM claiming |
| `go/internal/heartbeat/poller.go` | Bounded-concurrency (32) polling of each gateway's signed fleet report |
