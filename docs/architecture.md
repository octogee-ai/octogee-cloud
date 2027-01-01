# Architecture

> This guide covers the MIT-licensed Enterprise stack with bundled Mattermost
> and Gitea. For Slack or Microsoft Teams with GitHub, use the
> [connector installation](connectors.md) and [feature walkthrough](software-factory.md).

What runs, who talks to whom, where state lives, and how a product builds on
top. [Why octogee-cloud](why-octogee-cloud.md) covers the trust model.

## The picture

```mermaid
flowchart TB
  operator([Operator])
  user([User])
  provider([Model provider])

  subgraph services[Platform services]
    controller[Fleet controller<br/>2-replica Lease HA + Admin API]
    api[Platform API]
    provisioning[Provisioning service<br/>single provisioning owner]
    broker[LLM broker]
  end

  hosts[Mattermost and Gitea]

  subgraph gateways[Gateways]
    shared[Shared gateway<br/>many users, no host code]
    isolated[Isolated gateway<br/>one user, full OpenClaw]
  end

  state[(PostgreSQL cells and<br/>object storage)]

  operator -->|octogee-fleet| controller
  user -->|chat and git| hosts
  controller -->|adds, retires,<br/>moves users| gateways
  hosts <-->|messages| gateways
  gateways -->|mount data and short-lived Git HTTP tokens| api
  controller -->|writes provisioning specs| provisioning
  api -->|reads credentials and mints Git tokens| provisioning
  provisioning -->|reconciles accounts and resources| hosts
  gateways -->|model calls| broker
  broker --> provider
  services --> state
  gateways --> state
```


### Inside a gateway

```mermaid
flowchart TB
  mattermost[Mattermost]
  router[Gateway router]

  subgraph gateway["Gateway (a pod or a VM)"]
    openclaw["OpenClaw gateway<br/>runs the agents"]
    extensions["Platform extensions<br/>access, broker, chat,<br/>web and workspace tools"]
    edge[Edge sidecar]
    provisioner[Provisioner]
    openclaw --- extensions
  end

  broker[LLM broker]
  postgres[("PostgreSQL<br/>one schema per agent")]
  api[Platform API]

  mattermost <-->|"each agent's<br/>bot account"| openclaw
  router -->|workspace files| edge
  openclaw -->|model calls| broker
  openclaw -->|agent state| postgres
  extensions -->|tool calls| api
  provisioner -->|"who is assigned here,<br/>and their set-up"| api
```

The platform authenticates gateway calls and checks which user the gateway
serves before answering. Shared gateways enforce host execution restrictions
so independent users can share an OpenClaw process.

### A message, end to end

```mermaid
sequenceDiagram
  actor User
  participant Mattermost
  participant Gateway as OpenClaw gateway
  participant Broker as LLM broker
  participant Provider as Model provider

  User->>Mattermost: writes to their agent
  Mattermost->>Gateway: to the agent's bot account
  Gateway->>Broker: model call with<br/>the agent's own credential
  Broker->>Broker: checks the credential<br/>and its owner, meters the call
  Broker->>Provider: forwards it with<br/>the provider key
  Provider-->>Broker: completion
  Broker-->>Gateway: completion
  Gateway->>Mattermost: the agent replies
  Mattermost-->>User: reply
```

The provider key never leaves the broker. The gateway holds a credential that
is good for one agent and that the platform can revoke.

### Adding a user

The fleet controller writes the user's desired resources to the provisioning
service when it admits the user (assigning a sticky PostgreSQL agent-store cell
via the least-loaded allocator) and assigns a serving gateway in the same cell.

```mermaid
sequenceDiagram
  actor Operator
  participant Controller as Fleet controller
  participant Service as Provisioning service
  participant Provisioner as Provisioner<br/>in the gateway
  participant API as Platform API
  participant Hosts as Mattermost<br/>and Gitea

  Operator->>Controller: octogee-fleet user add
  Controller->>Controller: records the user and allocates agent-store cell
  Operator->>Controller: octogee-fleet user assign
  Controller->>Controller: records the assignment,<br/>journals it
  Controller->>Service: writes desired chat and Git resources
  Service->>Hosts: reconciles accounts, channels,<br/>agent bot and repositories
  Provisioner->>API: who is assigned<br/>to this gateway?
  API-->>Provisioner: assignments
  Provisioner->>API: get credentials and short-lived Git HTTP token
  API->>Service: reads provisioning results
  Provisioner->>Provisioner: adds the user's agent<br/>to OpenClaw
```

An operator can assign the user manually. A product can drive placement and
migrations through the [Admin API](admin-api-automation.md).

### Moving a user between gateways

```mermaid
sequenceDiagram
  actor Operator
  participant Controller as Fleet controller
  participant Source as Source gateway
  participant Target as Target gateway

  Operator->>Controller: octogee-fleet user migrate
  Controller->>Target: creates or claims warm standby VM,<br/>if moving to an isolated gateway
  Source->>Target: keys, then a pre-sync copy<br/>when non-PostgreSQL files move
  Controller->>Source: quiesce: stop serving<br/>this user
  Controller->>Source: flush and hand off<br/>durable anchors/stores
  Source->>Target: final delta copy (skipped on<br/>anchor-only Shared-to-Shared fast path)
  Controller->>Target: verify the user's<br/>state arrived
  Controller->>Controller: cut over: the assignment<br/>now names the target
  Target->>Target: serves the user
  Controller->>Source: unmount the user
```

A single migration engine (`fleet-controller/go/internal/migration/`) drives all moves:
Shared-to-Shared moves use an anchor-only fast quiesce path (`<2s` pause) within
the user's assigned PostgreSQL agent-store cell, and Shared-to-Isolated VM moves
can claim pre-booted warm standby Compute Engine VMs via atomic
`instances.setMetadata` fingerprint compare-and-swap. A user's agents, channels,
repositories, agent stores and schedules are records the fleet controller owns,
which is what makes the move possible. The source stops before the final handoff,
so one gateway serves the user at a time. Each phase is recorded, so an
interrupted move continues from where it stopped.

From the start of a move until it ends or rolls back, the user's projects and
agents must not change. The platform API refuses to create, delete, archive or
restore a project, or to set up an agent, with HTTP 409, the code `owner_moving`
and a `Retry-After` header. The refusal does not expire. The
`FleetOperationStalled` alert reports a move that stopped making progress, and an
operator settles it.

An account that is suspended, being deleted or gone gets no new project, agent
or agent token. Those requests answer HTTP 403 with the code `account_inactive`
and no `Retry-After`, because repeating them cannot succeed.

## Services

| Service | Directory | Runs as | What it does |
| --- | --- | --- | --- |
| Fleet controller | [`fleet-controller/`](../fleet-controller/README.md) | Deployment `glm-controller` (2 replicas, Lease `glm-controller-leader`, Go binary `/usr/local/bin/octogee-fleet-controller`) | Owns the fleet: which gateways exist, which user is on which, and every move between them. Serves the rate-limited Admin API that [`octogee-fleet`](https://github.com/octogee-ai/octogee-fleet) calls. Renders gateway charts with `helm` and applies resources through an in-process Go Kubernetes REST/Watch/Server-Side Apply client, claims or creates virtual machines, polls gateway heartbeats with bounded concurrency (32), multiplexes PostgreSQL `LISTEN/NOTIFY` notifications over a single connection per channel, and writes an operations-journal entry for every change. |
| Platform API | `platform-api/` | Deployment `octogee-api` (Go binary `/usr/local/bin/octogee-api`, with Node adapters for connectors and Obsidian Headless) | Serves user and internal HTTP routes behind fail-closed tenant enforcement (`platform-api/go/internal/middleware`), brokers chat credentials and short-lived Gitea HTTP tokens (plus the `/internal/gitea/*` legacy SSH key drain bridge `GITEA_LEGACY_SSH_KEY_COMPAT`), and maintains the platform schedule and single-use VM approval ledgers. |
| Provisioning service | [`provisioning-service/`](../provisioning-service/README.md) | Deployment `provisioning-service` (Go binary `/provisioning-service`) | Single owner that reconciles chat and Git resources from specs written by the fleet controller. Adopts an existing bot by its recorded ID, configures Mattermost `team_user` memberships, and issues encrypted chat credentials. |
| LLM broker | [`llm-broker/`](../llm-broker/README.md) | Deployment `llm-broker` (Go binary `/llm-broker`) | Holds the model provider keys, verifies live gateway assignment and cached owner grants (30s LRU), reserves per-owner in-flight capacity, and meters every call on completion or disconnect (aborting upstream streams on client disconnect). |
| npm cache proxy | `npm-cache-proxy/` | Deployment `octogee-npm-cache-proxy` (Go binary `/npm-cache-proxy`) | An npm registry proxy with a cache. It serves a gateway only with a capability the platform API issued. |
| Edge | `gateway-edge/` | Container `gateway-edge` in each gateway pod (Go binary `/usr/local/bin/octogee-gateway-edge`) | Serves the user's workspace files and proxies allowlisted Mattermost `/api/v4/*` routes and WebSockets. |
| Gateway router | `gateway-router/` | Deployment `gateway-router` (Go binary `/gateway-router`) | Sends public `/g/<gatewayId>/*` traffic to that gateway's edge sidecar, or to its VM's edge for a gateway on a virtual machine. |
| Mattermost callback router | `mattermost-callback-router/` | Deployment `mattermost-callback-router` (Go binary `/mattermost-callback-router`) | Receives Mattermost's interaction callbacks and slash commands, signs each with the agent control router key, and forwards it to that gateway's edge, its VM's edge, or the platform API. |
| Gateway image | [`gateway/`](../gateway/README.md) | Container `gateway` in each gateway pod, one release of `charts/octogee-gateway` per gateway | OpenClaw, the gateway supervisor (`/usr/local/bin/octogee-supervisor`), and the platform OpenClaw extensions under `gateway/extensions/platform/` (strictly typed against `@octogee/openclaw-plugin-types`). [OpenClaw compatibility](openclaw-compatibility.md) lists the patches the OpenClaw build carries. |
| Gateway supervisor | [`gateway-supervisor/`](../gateway-supervisor/README.md) | Unified Go binary `/usr/local/bin/octogee-supervisor` in the `gateway` container (dispatched by `/octogee/gateway/bundled-entrypoint-runner.sh` and `/octogee/gateway/shared-auxiliary-runner.sh`, preserving legacy `/octogee/scripts` paths) | Runs the pod's boot steps, supervises OpenClaw and auxiliary runners, exports runner metrics, and reconciles assigned users. Its README lists each subcommand and what starts it. |
| Provisioner | [`gateway-supervisor/go/internal/provisioner/`](../gateway-supervisor/README.md#the-provisioner) | The `provisioner` subcommand of `/usr/local/bin/octogee-supervisor` in the `gateway` container | Mounts assigned users, configures OpenClaw (enforcing the 26-tool deny policy and `core.symlinks=false` on shared gateways, alongside `commands.restart: false` from boot class policy), and obtains short-lived Gitea HTTP tokens through the platform API. |
| VM agent | [`vm-gateway-agent/`](../vm-gateway-agent/main.go) | A container on an isolated gateway's virtual machine, run from the gateway image, which installs the binary at `/usr/local/bin/octogee-vm-gateway-agent` | Mounts the VM's home disk, writes mode `0o600` host tokens, starts the gateway container and reports to the platform API. |
| Isolated gateway VM image | [`desktop/`](../desktop/README.md) | A Google Cloud virtual machine | The virtual machine image for an isolated gateway that runs on a VM, which adds a desktop with `octo-desktop-control` bound to `127.0.0.1:7777`. Google Cloud only today. |
| VM bridge | [`vm-bridge/`](../vm-bridge/README.md) | Deployment `octogee-vm-bridge` | A TCP proxy through which a gateway on a virtual machine reaches the platform API, the LLM broker, the npm cache proxy, Mattermost and Gitea, paired with the narrow `octogee-computer-tokenreviewer-<namespace>` `ClusterRole`. Installed only when `global.computer.enabled` is set. |

The VM agent uses the tenant identity and a second Google instance identity
with audience `octogee-api-vm-home` in `x-octogee-vm-home-token` for home
download, checkpoint upload, commit and pruning. Both must identify the same
VM. The API still checks the owner and checkpoint state. Deploy the API before
the updated VM agent. An older agent uses the sidecar audience and cannot
restore or checkpoint when `OCTOGEE_REJECT_GCE_SIDECAR_BROKER` is enabled.

For user verification the VM edge presents its tenant identity and a second
instance identity with audience `octogee-api-vm-user-identity` to
`POST /internal/user-identity/verify`. Only the VM edge mounts this projection.
The API checks both identities against the same instance and gateway, then
verifies the user. Native administrative scopes still determine computer
access. Kubernetes edges keep using their projected sidecar token. Deploy
the API before updating the VM bundle and edge together.

The names under "Runs as" are what `kubectl` shows. Two of them,
`glm-controller` and `octogee-api`, are from before the directories were
renamed, and the images, service accounts and chart values keys of those two
services use them too. [Legacy names](legacy-names.md) lists every name that
keeps an earlier spelling, and the directory names a v0.1.0 checkout has.

Each linked directory has a README that says what the component is
responsible for, how it runs, what it talks to, how it is configured and how
to build and test it on its own.

[`core/`](../core/README.md) (Go) and [`shared/`](../shared/README.md) are
libraries the services share: platform state, the secret store, chat and git
host adapters, and types. [`scripts/`](../scripts/README.md) holds operator
tools and CI.
`charts/` holds the Helm charts: `octogee` for the platform,
`octogee-gateway` for one gateway, and `monitoring`. `terraform/` holds the
Google Cloud modules, and `install.sh` with `deploy/` is the foundation
installer.

## Two kinds of gateway

A **shared gateway** is a Kubernetes pod from the `charts/octogee-gateway` chart,
under gVisor on a cloud cluster. Many users share its one OpenClaw process, so
their agents cannot run host code, and model provider keys stay in the broker. Its
users work through Mattermost and Gitea.

An **isolated gateway** serves one user and runs full OpenClaw, host tools and
the Control UI included. A sizing profile chooses a Kubernetes pod with its
own service account or a Google Cloud virtual machine with a desktop.

### What survives pod removal?

The [gateway chart](../charts/octogee-gateway/templates/deployment.yaml)
chooses the pod's `data` volume according to its role.

| Gateway | Pod storage | What happens when the pod goes away |
| --- | --- | --- |
| Shared | `emptyDir` | Local files disappear. Keep work in the [durable stores](#where-state-lives). |
| Ordinary isolated pod | Persistent volume claim by default | Parking can leave the claim bound for the next pod. Retirement can delete it. |
| Isolated pod with `ephemeralHomeGiB` | Size-limited `emptyDir` | Save work elsewhere before removing the pod. |
| Checkpoint slot or VM gateway pod | 4 GiB `emptyDir` | Pod files disappear. The VM's home disk has its own lifecycle. |

An [`emptyDir`](https://kubernetes.io/docs/reference/storage/volume-types/#emptydir)
survives a container restart within the same pod. Deleting the pod and
starting a replacement creates a new volume. For an ordinary isolated pod
with gVisor and the gateway edge enabled, the chart accepts an ephemeral
home of 1–6 GiB. It reserves another 2 GiB for cache and 1 GiB for temporary
files within the gateway container's 9 GiB budget.

### What survives a VM return?

A virtual machine keeps its boot and home disks while its user is back on the
shared gateway. A VM sizing profile with `"idleStorage": "snapshot"` trades that
for cost: once the return has settled, the controller snapshots the home,
verifies the snapshot, and only then deletes the machine and both disks. The
next activation creates a machine from the current image on a home restored
from the snapshot. Files in the home survive; packages, settings and services
installed outside it do not. If the return, the parked machine or the snapshot
cannot be verified, the disks stay and the controller logs why.

A user's agents, channels, repositories, agent stores and schedules are records
the fleet controller owns, so it can move a user from one gateway to another.
Fences ensure one gateway serves the user at a time.

Operators and product automation can use the controller's Admin API to
allocate gateways and move users. The controller reconciles each gateway to
its desired state, including recreating a preempted virtual machine.

## Where state lives

| State | Where |
| --- | --- |
| Users, gateways, assignments, operations journal, schedule and VM approval ledgers, platform configuration | PostgreSQL, through `core/go/platformstate/` |
| Secrets the platform creates | AAD-encrypted rows in PostgreSQL (including encrypted `user_secrets` and Mattermost `personal_token` bound to `${table}:${uid}:${secretId}`) under the root key / Cloud KMS, or Google Secret Manager |
| Provisioning specs, work, encrypted chat credentials and legacy Git key holders | The provisioning service's PostgreSQL schema |
| Each agent's store | Horizontal PostgreSQL agent-store cells (`agentStoreShardId` `agent_store_01..N`, ~1,750 users per cell via a least-loaded sticky allocator, with same-cell Shared placement). Each Shared gateway slot uses its own `octogee_shared_<hash>` owner role (preserving the legacy pool role only for draining pre-Wave-1 logins), gateway logins default to 80 connections for Shared and 40 for isolated, and `CREATE ON DATABASE` is revoked on retirement and erasure. |
| Users' files and home checkpoints | S3-compatible object storage |
| Chat history | Mattermost's own database (stock Mattermost Team Edition, under 250 human users) |
| Repositories | Gitea |

During a rolling replacement both Shared pods connect as the same PostgreSQL login. The 80-connection limit covers two 40-connection pod budgets and stays in effect after cutover. It reserves no server slots. Size the cell for concurrent replacements and other database clients.

Credential refresh and assigned Shared replacement upgrade the old managed limits of 16 and 40. The controller checks the slot owner and adjusts the limit before handoff even when the gateway reuses its existing Secret. A zero-connection hold or a custom limit below 40 blocks handoff before the controller pauses builders. Other tighter custom limits stay in place and can still constrain busy replacements.

The platform needs no Firebase project. The repository check in
`scripts/go/internal/repocheck` fails if a platform source file loads the
Firebase SDK.

## Who authenticates how

- **Operators** reach the Admin API with a Google sign-in or a short-lived JWT
  signed with the operator key and bound to `FLEET_OPERATOR_TOKEN_AUDIENCE`.
- **Users** are known to the platform API by their Mattermost session or
  personal access token.
- **Services** authenticate to each other with Kubernetes service account
  tokens bound to the calling gateway (`TokenReview`), pod-UID-matched
  capability tokens, fail-closed tenant enforcement on `/internal/*`
  (`platform-api/go/internal/middleware`), and v1 method/path/timestamp-bound
  HMAC signatures (with a controller-side single legacy-signature retry on
  `401` during rolling upgrades). Public `octogee-edge-ingress` routes
  unmatched paths to a dedicated zero-privilege 404 default backend. A broker
  releases a credential only after checking which gateway is asking and which
  user that gateway currently serves.

### User authentication without Firebase

The API identifies each caller with a [`TokenVerifier`](../platform-api/go/internal/middleware/auth_user.go).
By default the API verifies the user's session or personal access
token with Mattermost and maps the immutable Mattermost account ID to the
provisioned platform UID. PostgreSQL holds the account and project membership.
Gitea uses its own sign-in. Project home uses the Mattermost session and the
same user-facing API as any other client.

For an external OIDC issuer, set `octogee-api.oidc.issuer`, `.audience`, and
`.jwksUri` in the Helm values. The [OIDC verifier](../platform-api/go/internal/middleware/user_oidc.go)
checks signed ID tokens and uses the subject (`sub`) as the platform UID, so
provision the account under that UID. With an issuer configured the API accepts
only its ID tokens and refuses Mattermost sessions and personal access tokens.
An application using OIDC supplies its own browser sign-in flow. Operator sign-in for Fleet uses a [separate identity interface](../fleet-controller/go/internal/adminapi/auth.go).

## Replaceable parts

[Requirements](requirements.md#plug-in-points) lists the parts an install can
replace. In code they are these interfaces:

| Part | Interface |
| --- | --- |
| Git host | `GitHost` in `provisioning-service/go/internal/hosts/hosts.go` |
| Chat host | `ChatHost` in `provisioning-service/go/internal/hosts/hosts.go` |
| Operator identity | `IdentityProvider` in `fleet-controller/go/internal/adminapi/auth.go` |
| User identity | `TokenVerifier` in `platform-api/go/internal/middleware/auth_user.go` |
| Secret store | `SecretStore` in `core/go/secretstore/postgres_store.go` |
| Encryption | `Encryptor` in `core/go/secretstore/encryptor.go` |

## How a product builds on top

Start with [product integrations](product-integrations.md) to use released packages,
the Admin API and configurable images. The service entry points below are for
teams building their own images from a checkout. Cloud does not distribute
these service constructors as npm packages.

Each platform service compiles to a Go binary from its `go/` module:

| Service | Entrypoint | How a product extends or configures it |
| --- | --- | --- |
| Fleet controller | `fleet-controller/go/main.go` (`controller.Start` in `fleet-controller/go/internal/controller/controller.go`) | Calls the Admin API for placement and lifecycle automation, and supplies product policy URLs via environment/chart values |
| Platform API | `platform-api/go/cmd/octogee-api/main.go` | Environment and chart configuration (`INTERNAL_UPSTREAM_ROUTES`, `PRODUCT_MODEL_ACCESS_*`, `PRODUCT_SIZING_KEYS_URL`, `PRODUCT_EVENTS_*`, OIDC settings) |
| LLM broker | `buildAppDeps` in `llm-broker/go/main.go` | A rail registry (`ModelBrokerRail` in `llm-broker/go/internal/broker/rails.go`): how each call is gated, metered and charged |
| Edge | `gateway-edge/go/cmd/gateway-edge/main.go` (`server.New` in `gateway-edge/go/internal/server/`) | Nothing; the edge serves only its own gateway's routes |

Most service images build static Go binaries onto
`gcr.io/distroless/static-debian12:nonroot` (`gateway-edge` uses
`debian:bookworm-slim`); `platform-api` uses
[`docker/octogee-node-base/Dockerfile`](../docker/octogee-node-base/Dockerfile)
in its build stages for the Node connector registry and Obsidian Headless
runtime adapters.
Releases publish versioned libraries, images and charts. See
[Releasing](releasing.md) for the published package list.

Placement automation runs in a separate process and calls the controller's
[Admin API](admin-api-automation.md); the controller makes no placement
decision of its own.
