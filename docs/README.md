# Octogee Cloud documentation

## Start with your team’s tools

Run one OpenClaw gateway in Docker. Invite the agent to a channel, ask it
to edit a GitHub project and review the changes before you publish them.

| I want to… | Start here |
| --- | --- |
| Choose a chat service and start the gateway | [Connector setup](connectors.md) |
| Invite the agent to a private Slack channel | [Slack](slack.md) · `./install.sh --target=slack` |
| Connect a Microsoft Teams channel | [Teams](teams.md) · `./install.sh --target=teams` |
| Connect a repository and publish a draft pull request | [GitHub](github.md) |
| Fence test execution with NVIDIA OpenShell | [OpenShell sandbox](openshell.md) |
| Try a change with a teammate | [Software factory exercise](software-factory.md) |

## Develop and integrate

- [Developer guide](development.md) — run local tests and trace a request through the code.
- [Build a product on Cloud](product-integrations.md) — choose a library, API or service to extend.
- [Contributing](../CONTRIBUTING.md) — report a bug, run the checks and sign off a change.
- [Weekly image refresh](weekly-image-refresh.md) — move the image pins that Dependabot does not own.
- [Security policy](../SECURITY.md) — report a vulnerability privately.

## Enterprise deployments

Choose Enterprise to run Mattermost and Gitea yourself. Both deployment
options ship under the [MIT license](../LICENSE) in this repository.
The hosted Octogee app is a separate commercial product.

| Goal | Guide |
| --- | --- |
| Explore one gateway with bundled chat and Git | [Local foundation](getting-started.md#choose-your-installation) (`--target=enterprise-local`) or [cloud foundation](running-in-the-cloud.md) (`--target=enterprise-gcp` or `--target=enterprise-aws`) |
| Run the full platform with user accounts and fleet management | [Local kind cluster](kind.md) · [GKE](gke.md) · [EKS](eks.md) |
| Try a private project with two accounts | [Invite a teammate and review a commit](team-project.md) |
| Move a user onto a dedicated gateway | [Medium gateway walkthrough](getting-started.md#run-a-medium-gateway-on-gke-or-eks) |
| Plan a deployment | [Requirements](requirements.md) · [Trust boundaries](why-octogee-cloud.md) · [Production operations](production.md) |
| Understand the fleet | [Architecture](architecture.md) · [State after pod removal](architecture.md#what-survives-pod-removal) · [OpenClaw compatibility](openclaw-compatibility.md) |
| Automate operations | [Fleet CLI](https://github.com/octogee-ai/octogee-fleet) · [Admin API](admin-api-automation.md) · [Administrator identity](admin-identity.md) |
| Upgrade an installation | [Versions and release process](releasing.md) · [Legacy names](legacy-names.md) |
