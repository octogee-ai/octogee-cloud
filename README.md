# Octogee Cloud

[![Checks](https://github.com/octogee-ai/octogee-cloud/actions/workflows/checks.yml/badge.svg?branch=main&event=push)](https://github.com/octogee-ai/octogee-cloud/actions/workflows/checks.yml)
[![Build main](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml/badge.svg?branch=main&event=push)](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml)
[![MIT license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Run AI agents for multiple users, with chat, Git repositories, and access to
AI models. Octogee Cloud combines OpenClaw, Mattermost, and Gitea into a
platform you can host and manage.

**[Try the npm package without a cluster](docs/product-integrations.md#use-a-library-from-a-clean-directory) ·
[Run a Medium gateway on GKE or EKS](docs/getting-started.md#run-a-medium-gateway-on-gke-or-eks) ·
[Build with a teammate locally](docs/team-project.md) ·
[Try one agent](docs/getting-started.md#choose-your-installation) ·
[Contribute](CONTRIBUTING.md)**

Lin and Ada are building Garden Planner. Lin asks the agent in the **OpenClaw
Control UI** to write a planting calendar, run the tests and commit its work.
Ada opens that exact commit in Gitea, runs the tests herself, and posts her
review in the project’s Mattermost channel. They share a project and its
history while each keeps their own account.

[![Lin asks her isolated Medium agent for a change in the OpenClaw Control UI. Ada reviews the Gitea commit and shares her test result in Mattermost.](docs/images/medium-gateway-journey.svg)](docs/images/medium-gateway-journey.svg)

## Start a standard, on-demand Medium gateway

Use the full platform installer for your cloud. Each gateway worker hosts one
gateway. Use **GKE `e2-standard-4`** or **EKS `m6i.xlarge`** to leave room
for a **2 vCPU / 8 GiB** Medium gateway container, the edge sidecar, and
Kubernetes. The example starts Lin and Ada on a shared gateway and moves Lin
to an isolated Medium pod with a **50 GiB persistent home**.

First [select a build that contains the walkthrough](docs/getting-started.md#run-a-medium-gateway-on-gke-or-eks),
sign into your cloud CLI, and export your provider key. Run one installer from
the matching checkout. For GKE, set `GCP_PROJECT` to your billing-enabled
project. For EKS, set `AWS_REGION` to a region with at least 16 on-demand
vCPUs available for this configuration.

**GKE**

```bash
MACHINE_TYPE=e2-standard-4 GATEWAY_MACHINE_TYPE=e2-standard-4 scripts/ops/gke-install.sh up
```

**EKS**

```bash
INSTANCE_TYPE=m6i.xlarge GATEWAY_INSTANCE_TYPE=m6i.xlarge SYSTEM_NODES=2 GATEWAY_NODES=2 scripts/ops/eks-install.sh up
```

The installer sets up PostgreSQL, object storage, Mattermost, Gitea and the
Octogee services. Follow the [account and Project home steps](docs/getting-started.md#run-a-medium-gateway-on-gke-or-eks)
to place Lin and Ada on `shared-a`. After Lin creates the private project, move
her to Medium using the Fleet environment you installed, `gke` or `eks`.

```bash
octogee-fleet --env="$FLEET_ENV" sizing set pod-m --file=docs/examples/pod-m.json --apply
octogee-fleet --env="$FLEET_ENV" user migrate lin --to-isolated=pod-m --apply
```

After the move succeeds, Lin sends `/ui` in Mattermost, selects **Open your
Control UI**, and chooses the Garden Planner project agent. [Open the dashboard
and run the first task](docs/getting-started.md#open-garden-planner-in-the-openclaw-control-ui).

## How it works

- **OpenClaw runs the agents.** An agent combines an AI model with tools to
  carry out tasks. A gateway is the service that runs agents and connects them
  to chat and tools.
- **Mattermost provides chat.** Users send messages, receive replies, and
  collaborate in channels.
- **Gitea stores work.** Each user gets an organization with a workspace
  repository for files and version history.
- **Octogee Cloud manages the fleet.** A two-replica Lease-elected fleet
  controller assigns users to gateways, moves them between shared and isolated
  gateways, and coordinates updates across horizontal PostgreSQL agent-store
  cells. The provisioning service reconciles chat and Git accounts, and a model
  broker connects agents to AI providers and records usage.

Shared gateways serve multiple users through platform-controlled tools.
Isolated gateways give one user shell tools and the OpenClaw Control UI in a
dedicated environment. Operators manage both with the
[`octogee-fleet`](https://github.com/octogee-ai/octogee-fleet) command line.
Read the [architecture guide](docs/architecture.md),
[trust boundaries](docs/why-octogee-cloud.md), and
[Admin API automation guide](docs/admin-api-automation.md).

## Team access

On a shared gateway, teammates use their own accounts in Mattermost and Gitea.
An operator can move the project owner to an isolated gateway for shell tools
and access to the OpenClaw Control UI when enabled. The project’s chat and Git
links stay the same. Upstream [OpenClaw multiplayer](https://github.com/openclaw/openclaw/blob/main/docs/start/multiplayer.md)
also supports a trusted team steering one Gateway session together. The local
foundation uses a stock OpenClaw image. The full fleet uses a
[pinned upstream snapshot and public overlay](docs/openclaw-compatibility.md).

## Choose a starting point

| What you want to do | Start here | What you get |
| --- | --- | --- |
| Talk to an agent on your machine | [Local foundation](docs/getting-started.md) | One OpenClaw gateway, Mattermost, and Gitea in Docker |
| Create a private project with a teammate on your machine | [Full platform on kind](docs/kind.md) | Project home, shared gateways, and separate chat and Git accounts on local Kubernetes |
| Install the foundation on Google Cloud or AWS | [Cloud installation](docs/running-in-the-cloud.md) | One gateway, chat, and Git on GKE or EKS with managed storage |
| Run the full platform in a cloud account | [GKE](docs/gke.md) or [EKS](docs/eks.md) | Fleet management, user accounts, model access, chat, and Git with managed storage |
| Deploy and operate the full platform in production | [Production deployment](docs/production.md) | Ingress, regional capacity, upgrades, and recovery |
| Build an application on Cloud | [Product integrations](docs/product-integrations.md) | Run a library example, render an OIDC configuration and choose an extension interface |
| Improve the code or documentation | [Contributing](CONTRIBUTING.md) | Local package checks and a guide to your first pull request |

For the local team walkthrough, budget at least 8 CPUs and 12 GB of Docker
memory and have a model provider API key ready. The
[kind prerequisites](docs/kind.md#what-you-need) list the tools to install.

Project home is in this checkout’s platform API image. Cloud v0.3.0, tested
with Fleet v0.2.0, predates it. [Pull a smoke-tested build with Project
home](docs/kind.md#use-published-images) or
[build the images from this checkout](docs/kind.md#build-from-this-checkout).
For a [published release](https://github.com/octogee-ai/octogee-cloud/releases/latest),
use the guide and Fleet version in that release’s checkout.
[Releasing](docs/releasing.md) explains image, chart, and package versions.

## Find your way around

| Location | Purpose |
| --- | --- |
| [`core/`](core/), [`core-testing/`](core-testing/), [`shared/`](shared/) | Shared runtime, platform state, and types |
| [`fleet-controller/`](fleet-controller/) | Fleet controller and administration API |
| [`platform-api/`](platform-api/), [`llm-broker/`](llm-broker/), [`npm-cache-proxy/`](npm-cache-proxy/), [`gateway-edge/`](gateway-edge/), [`gateway-router/`](gateway-router/), [`mattermost-callback-router/`](mattermost-callback-router/) | Platform API, model access, package installs, gateway routing, and Mattermost callbacks |
| [`deploy/`](deploy/), [`gateway/`](gateway/), [`desktop/`](desktop/), [`charts/`](charts/), [`terraform/`](terraform/) | Installers, images, and infrastructure |
| [`gateway-supervisor/`](gateway-supervisor/), [`vm-gateway-agent/`](vm-gateway-agent/), [`provisioning-service/`](provisioning-service/) | Gateway lifecycle, the VM agent, and account provisioning |
| [`scripts/`](scripts/), [`tests/`](tests/) | Operations, build tooling, and cross-package tests |
| [`templates/`](templates/) | Starter files for agents and workspaces |
| [`docs/`](docs/), [`AGENTS.md`](AGENTS.md) | Guides, engineering conventions, and agent instructions |

## Contribute

Documentation improvements, bug reports, and code changes are welcome. You can
run package tests with Node.js 24 and `pnpm`, without a cloud account or model key.
[Contributing](CONTRIBUTING.md) walks through setup, checks, and commit sign-off.
Our [code of conduct](CODE_OF_CONDUCT.md) applies in project spaces.

## Security and published images

Use the [security policy](SECURITY.md) to report vulnerabilities privately.
The [OpenClaw compatibility guide](docs/openclaw-compatibility.md) records the
build and patches used by the fleet image.

[Build main](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml)
publishes image manifests, vulnerability reports, and software bills of
materials. [Verify published images](docs/kind.md#verify-published-images)
explains how to check their provenance. The
[source](https://github.com/octogee-ai/octogee-cloud/actions/workflows/source-security.yml)
and [image](https://github.com/octogee-ai/octogee-cloud/actions/workflows/image-security.yml)
security workflows run recurring scans.

## License

[MIT](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES.md) for adapted and bundled work.
