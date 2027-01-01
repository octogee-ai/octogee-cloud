# Isolated gateway VM image

The Google Compute Engine image an isolated gateway boots when its sizing
profile puts it on a virtual machine instead of a Kubernetes pod. It is stock
[Omarchy](https://omarchy.org/), an Arch Linux desktop, installed unattended,
plus a headless desktop session, Docker, and the services that start the
gateway. The user's agent can see and drive the desktop, and the user can
watch it through the OpenClaw Control UI.

It is not a container image and Build main does not build it. It holds no
platform code of its own beyond the desktop session: the gateway that runs on
the VM is the isolated gateway image from [`gateway/`](../gateway/README.md),
pulled and started by an agent that ships inside that image. The VM image runs
on Google Compute Engine.

## What is here

| Path | What it is |
| --- | --- |
| [`image/`](image/README.md) | The reproducible VM image build: `build.sh`, the in-guest `pipeline.sh` and `customize.sh`, the boot test `test.sh`, the guest overlay in `image/rootfs/` (systemd units, Chromium policy, SSH key installer), and Python tests for the overlay's scripts |
| `rootfs/` | The desktop session scripts and assets the VM image and the development container share: `octo-desktop-session`, `octo-desktop-control` (the control API), `octo-desktop-browser`, `octo-desktop-style`, and the session's themes and plugins under `rootfs/usr/share/omarchy/octo-desktop/` |
| `acceptance/` | Acceptance scripts run against a booted desktop: accessibility, browser, native computer use, resize |
| `Dockerfile`, `docker-compose*.yml`, `measure.sh` | The [development container](docs/development-container.md): the same session in Docker, for development and measurement |
| `hobby/` | A separate experiment: an X11 desktop inside the isolated gateway image under gVisor, with its benchmark |
| [`docs/session.md`](docs/session.md) | The desktop session: the Control UI panels, the control API, Chromium, and the OpenClaw browser and computer acceptance |

## How it runs

The fleet controller creates the virtual machine (or claims a pre-booted warm
standby VM via atomic `instances.setMetadata` fingerprint compare-and-swap) from
an image in the family named by the platform chart's `global.computer.vmSpec`
(`imageFamily`), with an attached home disk, and writes the gateway's identity
and image into the instance metadata. At boot, systemd units from `image/rootfs/`
mount the home disk at `/srv/octogee`, start Docker and the desktop, and start
`octo-gateway-agent.service`. That service waits for the `gateway-id`,
`gateway-image` and `octogee-api-url` metadata, pulls the gateway image with
the VM's service account, and runs the VM gateway agent
([`vm-gateway-agent/`](../vm-gateway-agent/), which the gateway image carries at
`/octogee/scripts/lib/vm-gateway-agent/`) from that
image against the host Docker socket. The agent writes host token files with
mode `0o400` and runs the gateway and gateway-edge containers.
[`image/README.md`](image/README.md#what-runs-on-the-vm-at-boot) lists every unit.

The desktop session runs as the user `octo`: Hyprland on a virtual display,
wayvnc, noVNC, Chromium and a control API on `127.0.0.1:7777`. Everything it
serves is bound to loopback. The gateway's desktop node drives the session for
the agent's computer and browser tools.

### Retained Builder updates

Fleet includes the lease and generation in the init container's environment
fingerprint when it reallocates a retained VM. A changed init spec triggers a
full apply. The agent verifies the home owner and writes the new
`builder-claim.json` before starting services. Reconciliation with the same
allocation keeps that fingerprint stable.

The recovery probe reads the bundle version from the gateway container label.
A changed bundle, including an edge-only release on an active Builder, also
replaces the gateway so the label matches. Expect a brief interruption during
that update. Render time alone does not trigger a restart. Check the fresh
recovery report and the claimed generation before migration.

## What it talks to

| Peer | Over | For |
| --- | --- | --- |
| The Compute Engine metadata server | HTTP | Gateway identity, image and API address, SSH keys, the restore gate |
| The container registry | Docker, with the registry's [credential provider](image/README.md#registry-credentials) | The gateway and gateway-edge images |
| Secret Manager | HTTPS, with the VM's service account | The pull credential of a `secret-ref` registry |
| The platform services | The [VM bridge](../vm-bridge/README.md)'s internal load balancer | The platform API, the LLM broker, the npm cache proxy, Mattermost and Gitea, reached by the gateway containers |
| Object storage | Signed URLs from the platform API's fleet broker | Home checkpoints, so a replaced VM restores the user's home |

## Configuration

The VM takes its configuration from instance metadata the fleet controller
writes, not from environment variables. The values an install sets are in the
platform chart under `global.computer`: `enabled`, `projectId`,
`serviceAccountEmail`, `cidr`, `kubernetesApiHost` and `vmSpec` (machine type,
image family, service account and subnetwork). The fleet controller reads them
as `GATEWAY_VM_*` variables; see the
[fleet controller's configuration](../fleet-controller/README.md#configuration).

## Build and test

The image builds on Google Cloud, on a builder VM with nested virtualization:

```bash
desktop/image/build.sh --project <project> --candidate
desktop/image/test.sh --project <project> --image <candidate-name> --stop-start
```

`build.sh` needs the isolated gateway and gateway-edge images by digest in
`OCTOGEE_DESKTOP_GATEWAY_IMAGE` and `OCTOGEE_DESKTOP_EDGE_IMAGE`, and preloads
them onto the boot disk. They must come from the registry named in
`OCTOGEE_DESKTOP_REGISTRY` (default `ghcr.io/octogee-ai/octogee-cloud`). A
Google registry pulls with the VM's identity. A private registry outside Google
pulls with the `username:password` in the Secret Manager secret version named
by `OCTOGEE_DESKTOP_REGISTRY_SECRET`, offered to that registry's host only.
Any other registry pulls anonymously.
[Registry credentials](image/README.md#registry-credentials) describes the
providers.
[`image/README.md`](image/README.md) covers the build
steps, the pins, acceptance and publication to the image family.

The Go tests of the session, image build and VM boot scripts need no VM. They
run the scripts against fake commands, and some of the Python tests under
`image/` with `python3`. Tests that need Bash 5 or GNU `cp` are skipped on
macOS:

```bash
go -C scripts/go test ./desktop ./vm
go -C scripts/go test -run 'DesktopNode|Hobby' ./gateway
```

After a change to a systemd unit or to `octo-scratch-storage`, also run the
tests that boot the image's units with systemd in a privileged Docker
container. They are skipped unless the variable is set. In CI, the
`vm-systemd` check runs them:

```bash
OCTOGEE_NATIVE_SYSTEMD=1 go -C scripts/go test -run Native ./vm
```

The VM agent's own specs run in its workspace package:

```bash
pnpm --filter @octogee/vm-gateway-agent test
```

To run the session in Docker on an x86_64 Linux host:

```bash
cd desktop
OCTO_COMPOSITOR=labwc docker compose up --build
```

[The development container guide](docs/development-container.md) explains the
compositor choice, the ports and how it differs from the VM.
