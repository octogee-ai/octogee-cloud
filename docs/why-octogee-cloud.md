# Why Octogee Cloud

> This guide covers the MIT-licensed Enterprise stack with bundled Mattermost
> and Gitea. For Slack or Microsoft Teams with GitHub, use the
> [connector installation](connectors.md) and [feature walkthrough](software-factory.md).

Octogee Cloud brings user accounts, chat, Git repositories, model access, and
agent hosting into one platform. It gives operators two ways to run OpenClaw
agents: shared gateways for platform-controlled tools, and isolated gateways
for users who need their own execution environment.

A **gateway** is the service that runs OpenClaw agents. A **fleet** is the set
of gateways an operator manages. A **broker** is a platform service that checks
access before making a request on an agent's behalf.

## From a message to an agent's work

1. An operator creates a user and assigns them to a gateway with `octogee-fleet`.
2. The platform provisions their Mattermost account and team, agent bot, and
   Gitea organization with a workspace repository.
3. The user messages the agent in Mattermost. The gateway runs the agent,
   using the model broker for AI model calls and platform tools for work.
4. When the user needs a different environment, the operator moves them to
   another gateway. The fleet controller coordinates the move and records it
   in the operations journal.

## Two gateway types

| | Shared gateway | Isolated gateway |
| --- | --- | --- |
| Serves | Multiple independent users | One owner. Inviting a project member does not grant shell access. |
| Runs on | A Kubernetes pod | A Kubernetes pod with a persistent or ephemeral home, or a Google Cloud virtual machine |
| User interface | Mattermost and Gitea | Mattermost, Gitea, and the OpenClaw Control UI |
| Tools | Platform-controlled tools, with host code execution denied | Host tools, including shell access |
| Resource model | Users share gateway resources | Resources are dedicated to one user |

Shared gateways let operators serve several users on the same infrastructure.
Isolated gateways provide the execution environment needed for shell tools and
coding command lines. An isolated user can type `/ui` in Mattermost to receive
a private, single-use Control UI link that expires after two minutes.

## How the trust boundaries work

Users on a shared gateway have separate accounts and permissions. The platform
must check those permissions independently of anything an agent says. A user
ID supplied by a model or a gateway token alone does not establish authority.

| Boundary | Enforcement |
| --- | --- |
| Host execution | Shared agents cannot run host code. A 26-tool deny policy blocks process, terminal, sub-agent, `gateway`, `plugins`, `secrets`, `apply_patch`, and `sessions_*` tools alongside user-defined plugins, hooks, MCP servers, and model providers; `commands.restart` is `false`; Git checkouts set `core.symlinks=false`; and context-file convergence uses `O_NOFOLLOW` atomic writes. |
| Credentials | Model keys, connector tokens, and Git admin credentials stay behind brokers (`tenantEnforcementMiddleware` fails closed on `/internal/*`). Gateways obtain short-lived Gitea HTTP tokens per request, stored `user_secrets` (including Mattermost `personal_token`) are encrypted with row-bound AAD, and the LLM broker checks live gateway assignment on shared tokens. |
| Tool access | The platform checks ownership and membership records for the gateway, agent, account, provider, requester, and conversation. Non-owner isolated VM control (`computer`, `browser`, `nodes`) requires a single-use platform approval ledger grant bound to `paramsHash`, `requesterSenderId`, and VM instance identity; scheduled work is backed by the platform schedule ledger. |
| Agent state | Users are assigned to sticky horizontal PostgreSQL agent-store cells (`agent_store_01..N`, ~1,750 users per cell) and placed on Shared gateways in the same cell. Each Shared gateway slot uses a dedicated `octogee_shared_<hash>` owner role (not a fleet-wide shared role), gateway logins default to 80 connections for Shared and 40 for isolated, and `CREATE ON DATABASE` is revoked on retirement and erasure. |
| Host isolation | Cloud shared gateway pods use gVisor on nodes without platform credentials. Isolated GCE VMs write host tokens mode `0o400`, bind `octo-desktop-control` to `127.0.0.1:7777`, and use a narrow `octogee-computer-tokenreviewer-<namespace>` `ClusterRole` for `TokenReview` only. |

A shared gateway depends on these controls working together; its directories
and schemas are not independent process boundaries. An isolated gateway uses
OpenClaw's single-user trust model: the owner trusts the people they invite.
See [OpenClaw compatibility](openclaw-compatibility.md) for the patches used by
the fleet image and their upstream status.

## Moving a user

The fleet controller coordinates a user's agents, chat channels, repositories,
agent stores, and schedules. During a move, it prevents two gateways from
serving the user at once and transfers responsibility for scheduled work.
Operators initiate moves through the Admin API or `octogee-fleet`.

Applications built on this platform can add policies such as automatic scaling
or moving idle users back to shared infrastructure. The platform provides the
placement and migration operations those policies use.

## Explore the platform

- [Getting started](getting-started.md): message an agent on a local foundation.
- [Full platform on kind](kind.md): create users and operate shared gateways.
- [Contributing](../CONTRIBUTING.md): work on a package or improve a guide.
