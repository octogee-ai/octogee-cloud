# Octogee Cloud

[![Checks](https://github.com/octogee-ai/octogee-cloud/actions/workflows/checks.yml/badge.svg?branch=main&event=push)](https://github.com/octogee-ai/octogee-cloud/actions/workflows/checks.yml)
[![Build main](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml/badge.svg?branch=main&event=push)](https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml)
[![MIT license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

**Self-host multiplayer OpenClaw for the product you already ship.** Bring
product, design, engineering and management into one Slack or Microsoft Teams
thread. Work against your existing GitHub repository. Put the rules for
getting a change into production in the repository, where your team can
review and test them.

[Start with Slack or Teams](docs/connectors.md) · [Ship a feature together](docs/software-factory.md) · [Run Enterprise](#self-host-the-enterprise-stack) · [Developer guide](docs/development.md) · [All docs](docs/README.md)

## Ship a change to a legacy application

A customer mistypes a shipping address. Support can fix it today, but only
until the warehouse locks the order. Can you let customers fix it themselves
without sending a package to the wrong address?

In the [software factory walkthrough](docs/software-factory.md), product
defines the cutoff, design handles the case where the order locks while the
customer is typing, and a developer asks the agent to write the regression
test and change the existing checkout code. The engineering manager sets
the conditions for a safe rollout. They work in the same thread.

```mermaid
flowchart LR
  A["Slack or Teams<br/>One feature thread"] --> B["OpenClaw<br/>Edits a working copy"]
  B -->|Operator reviews diff| C["GitHub<br/>Draft PR"]
  C -->|Required checks and reviews| D["Protected main<br/>Build once"]
  D --> E["Staging → canary"]
  E -->|Healthy| F["Production"]
  E -->|Failed checks| G["Roll back"]
```

Octogee supplies the chat configuration, editable checkout and host-side
draft PR tool. Your CI owns review gates, deployment credentials and
automatic promotion. Try the [release policy and rollback tests](docs/examples/software-factory/)
locally, then connect the example to your deployment system.

## Start with GitHub and your chat service

Use a trusted team, one private pilot repository and a Docker host with
Node.js 24 and Git. Get the [host and repository settings](docs/connectors.md)
and configure **one** chat app. The new installer is available from source.

| Chat | What you need | Check your settings |
| --- | --- | --- |
| [Slack](docs/slack.md) | A private channel, [Slack app manifest](deploy/connectors/slack-manifest.json) and Socket Mode. No inbound port. | `./install.sh --target=slack --check-only` |
| [Microsoft Teams](docs/teams.md) | An Azure Bot, a [Teams app](deploy/connectors/teams-manifest.json) and an HTTPS callback | `./install.sh --target=teams --check-only` |

Remove `--check-only` to install. Start a thread with an explicit mention
and ask the agent to locate the address update handler under `repo/`.
Have a second person continue in that thread. [Review and publish the diff](docs/github.md)
from the host. The gateway gets file tools. Its container receives no GitHub
token, Git database or deployment credentials.

**One gateway, one trust boundary.** Different threads share a working
copy. Everyone who can prompt the agent can influence the files, and
everyone who can read the channel can see its replies. Use separate
installations for separate trust domains. This install runs upstream
OpenClaw without Mattermost, Gitea, Kubernetes or the fleet control plane.

## Self-host the Enterprise stack

Choose Enterprise if you want to operate the chat and Git services yourself.
Both installs are [MIT-licensed](LICENSE). The hosted Octogee app is a
separate commercial product with private source.

| Deployment | What you run | Start here |
| --- | --- | --- |
| Enterprise foundation | One gateway with bundled Mattermost and Gitea | [Local](docs/getting-started.md#choose-your-installation) or [GCP and AWS](docs/running-in-the-cloud.md) |
| Enterprise fleet | Accounts, private projects, shared and isolated gateways, model broker and placement controller | [Local kind cluster](docs/kind.md) or [GKE and EKS](docs/getting-started.md#run-a-medium-gateway-on-gke-or-eks) |
| Integration development | Selected packages, APIs or Helm charts | [Product integrations](docs/product-integrations.md) |

In the full fleet, a team can [review a project together](docs/team-project.md)
while an operator [moves the owner](docs/architecture.md#moving-a-user-between-gateways)
to a dedicated gateway for shell access. The controller coordinates ownership
of the user’s agents and scheduled jobs. Recovery depends on the selected
storage mode and the last durable checkpoint. [See what survives pod removal](docs/architecture.md#what-survives-pod-removal).

Review the [trust boundaries](docs/why-octogee-cloud.md#how-the-trust-boundaries-work)
and [production guide](docs/production.md) before onboarding users. For the
released fleet, pair [Cloud v0.4.3](https://github.com/octogee-ai/octogee-cloud/releases/tag/v0.4.3)
with [Fleet v0.6.0](https://github.com/octogee-ai/octogee-fleet/releases/tag/v0.6.0).
On `main`, use the [tested images](docs/kind.md#use-published-images) and
[matching CLI](docs/kind.md#operate-the-fleet).

## Build on the platform

Upstream [OpenClaw multiplayer](https://github.com/openclaw/openclaw/blob/main/docs/start/multiplayer.md)
lets trusted teammates steer a session together. The Enterprise fleet adds account
provisioning, project membership and fleet operations. The full fleet uses a
pinned OpenClaw build. We document [each patch family and when we can remove it](docs/openclaw-compatibility.md).

[Trace a request and run a focused test](docs/development.md) ·
[Choose an integration interface](docs/product-integrations.md) ·
[Release and upgrade policy](docs/releasing.md#versions)

## Contribute

Documentation improvements, bug reports, and code changes are welcome. You can
run package tests with Node.js 24 and `pnpm`, without a cloud account or model key.
[Contributing](CONTRIBUTING.md) walks through setup, checks, and commit sign-off.
Ask questions in [Discussions](https://github.com/octogee-ai/octogee-cloud/discussions) or [report a bug](https://github.com/octogee-ai/octogee-cloud/issues).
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

Built in public by [@ceckert](https://x.com/ceckert) · Follow the build on [X](https://x.com/ceckert) or [LinkedIn](https://www.linkedin.com/in/christophereckert).
