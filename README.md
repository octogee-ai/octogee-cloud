# Octogee Cloud

[![Checks](https://github.com/octogee-ai/octogee-cloud/actions/workflows/checks.yml/badge.svg?branch=main&event=push)](https://github.com/octogee-ai/octogee-cloud/actions/workflows/checks.yml)
[![Build main](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml/badge.svg?branch=main&event=push)](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml)
[![MIT license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Run AI agents for multiple users, with chat, Git repositories, and access to
AI models. Octogee Cloud combines OpenClaw, Mattermost, and Gitea into a
platform you can host and manage.

Each user gets a chat account and a place to keep their agent's work. Users
message their agents in Mattermost and work with files in Gitea. Operators
assign users to shared infrastructure or a dedicated gateway and move
them between the two as their needs change.

**[Build with a teammate](docs/team-project.md) ·
[Install the full platform locally](docs/kind.md) ·
[Try one agent](docs/getting-started.md) ·
[Contribute](CONTRIBUTING.md)**

[![Project home showing Lin’s ready Garden Planner project after adding Ada](docs/images/project-home-owner.png)](docs/images/project-home-owner.png)

The operator provisions accounts with `octogee-fleet`. Lin and Ada then sign in
with their own Mattermost accounts. In Project home, Lin creates a private
project and adds Ada by workspace slug. Ada opens the shared chat and reads the
Git repository with her own account. [Follow their first project](docs/team-project.md).

## How it works

- **OpenClaw runs the agents.** An agent combines an AI model with tools to
  carry out tasks. A gateway is the service that runs agents and connects them
  to chat and tools.
- **Mattermost provides chat.** Users send messages, receive replies, and
  collaborate in channels.
- **Gitea stores work.** Each user gets an organization with a workspace
  repository for files and version history.
- **Octogee Cloud manages the fleet.** The fleet controller assigns users to
  gateways, moves them between gateways, and coordinates updates. A model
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
| [`platform-api/`](platform-api/), [`llm-broker/`](llm-broker/), [`gateway-edge/`](gateway-edge/) | Platform API, model access, and gateway routing |
| [`deploy/`](deploy/), [`gateway/`](gateway/), [`desktop/`](desktop/), [`charts/`](charts/), [`terraform/`](terraform/) | Installers, images, and infrastructure |
| [`gateway-supervisor/`](gateway-supervisor/), [`provisioning-service/`](provisioning-service/) | Gateway lifecycle and account provisioning |
| [`scripts/`](scripts/), [`tests/`](tests/) | Operations, build tooling, and cross-package tests |
| [`templates/`](templates/) | Starter files for agents and workspaces |
| [`docs/`](docs/), [`AGENTS.md`](AGENTS.md) | Guides, engineering conventions, and agent instructions |

## Contribute

Documentation improvements, bug reports, and code changes are welcome. You can
run package tests with Node.js 24 and npm, without a cloud account or model key.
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

[MIT](LICENSE).
