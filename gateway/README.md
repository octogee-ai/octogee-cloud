# Gateway image

The container image every gateway runs: OpenClaw, the provisioner that sets up
the users assigned to the gateway, and the platform's OpenClaw extensions. A
shared gateway and an isolated gateway run different builds of it.
[Architecture](../docs/architecture.md) shows where a gateway sits, and
[OpenClaw compatibility](../docs/openclaw-compatibility.md) lists the
patches the OpenClaw build carries. To run a gateway locally, follow
[Getting started](../docs/getting-started.md), or
[the full platform on kind](../docs/kind.md) for the fleet image.

A gateway holds no admin credentials and no model provider keys. It asks the
platform API's brokers and the LLM broker for what it needs, as itself.

## Default configuration

Shared and isolated seeds, class policy, and generated agent entries must use the
current native OpenClaw config schema. During a runtime recut, validate the
materialized defaults against that exact built source; update their writers
instead of relying on Doctor to translate them at every boot. Pre-boot supplies
runtime bindings and reconciles platform-owned policy. Native startup validation
and CUA driver-artifact lint remain enabled. Explicit source repair and migration
paths invoke Doctor.
Older or hand-edited isolated gateway configuration may still need native Doctor repair;
the no-transformation requirement applies to freshly authored platform defaults.

## Isolated toolchain dependency audit

GHSA-g3hv-75wg-m249 covers minimatch `>=7.0.0 <11.0.1`. The legacy minimatch
3.1.5, 5.1.9, and 6.2.3 copies that native consumers still require sit outside
that range. The isolated toolchain dependency graph uses glob 14.0.3 and
minimatch 11.0.4, and `npm audit` reports no advisories against its lock.

## Build

Build main (`.github/workflows/build-main.yml`, running `scripts/ci/cloud-build.mjs`)
builds the gateway image with its immutable input-keyed OpenClaw base, reusing
the base when its artifacts are unchanged.

## Images

| Image | What it is |
| --- | --- |
| `ghcr.io/octogee-ai/octogee-cloud/octogee-gateway` | The shared gateway build, from `Dockerfile` on `Dockerfile.base` |
| `ghcr.io/octogee-ai/octogee-cloud/octogee-gateway-builder` | The isolated gateway build, which adds the toolchain from `Dockerfile.isolated-base`. `linux/amd64` only. The name is a [legacy name](../docs/legacy-names.md). |

## Run it

The fleet controller installs a gateway from the `charts/octogee-gateway` chart
when an operator adds one; nobody installs that chart by hand.
[The full platform on kind](../docs/kind.md) builds this image from your
checkout, or copies the published one, and adds a gateway with it.

Each gateway is one Deployment from that chart, with a `gateway` container
running this image and a `gateway-edge` sidecar. The chart's
[`values.yaml`](../charts/octogee-gateway/values.yaml) documents what the fleet
controller sets per gateway: the image, the gateway class, the sizing tier and
the `env` block of service URLs. On an isolated gateway that runs on a
virtual machine, the same containers run in Docker on the VM; see
[`desktop/`](../desktop/README.md).

## What it talks to

| Peer | For |
| --- | --- |
| Mattermost | Each agent's bot account, over the Mattermost API and WebSocket |
| The platform API | The provisioner's fleet broker calls (including short-lived Gitea HTTP tokens), and the brokers/ledgers behind the platform's OpenClaw extensions |
| The LLM broker | Model calls, with the agent's own credential |
| PostgreSQL | Each agent's store in the user's assigned agent-store cell (`agent_store_01..N`), using per-slot `octogee_shared_<hash>` owner roles on shared gateways and per-gateway logins (80 connections per Shared login and 40 per isolated login) |
| The fleet controller | It polls the provisioner on the fleet port, 3003 by default, and drives `user-migration-v2` moves through v1 method/path/timestamp-bound HMAC RPCs |

## Test

All 9 platform extensions under `extensions/platform/` are part of the root
`pnpm@12.23.0` workspace and compile strictly (`tsc --noEmit`, zero
`@ts-expect-error`) against the self-contained `@octogee/openclaw-plugin-types`
declarations in `gateway/openclaw-plugin-types/`:

```bash
pnpm install --frozen-lockfile
pnpm run build:libs
pnpm --filter ./gateway/extensions/platform/octogee-chat-tools test
node gateway/verify-all-plugin-contracts.mjs 2>/dev/null || pnpm --filter @octogee/scripts test -- openclaw-plugin-types
```

The specs for `entrypoint.sh`, `apply-gateway-class-policy.mjs` (including the
26-tool shared-gateway deny policy and `commands.restart: false`), and the other
scripts here are in [`scripts/__tests__/`](../scripts/__tests__/). The image build runs
`verify-extension-bundles.mjs` and `verify-config-templates.mjs` against what
it built.

## Key files

| File | Purpose |
|------|---------|
| `Dockerfile` | The gateway image, layered on the OpenClaw base |
| `Dockerfile.base` | The OpenClaw base image |
| `Dockerfile.isolated-base` | The base of the isolated gateway image, with its toolchain |
| `openclaw-tarball/current.json` | The pinned OpenClaw build |
| `openclaw-plugin-types/` | Self-contained `@octogee/openclaw-plugin-types` `.d.ts` declarations emitted from the pinned OpenClaw SDK |
| `entrypoint.sh` | Container entrypoint: boot steps, the provisioner, then the gateway |
| `openclaw.template.json`, `openclaw.isolated.template.json` | Gateway configuration seeds for the two kinds of gateway |
| `apply-gateway-class-policy.mjs` | Re-applies the policy of the gateway's kind at boot (including the 26-tool shared-gateway deny policy and `commands.restart: false`) |
| `extensions/platform/` | The 9 platform OpenClaw extensions |
