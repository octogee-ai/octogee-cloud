# Desktop development container

`desktop/Dockerfile` and `docker-compose*.yml` run the
[desktop session](session.md) in Docker, so the session scripts can be changed
and measured without building a VM image. It is a development tool: the
supported image is the [VM image](../image/README.md). Paths that do not start
with `desktop/` are relative to that directory.

## Host requirements

The container needs an x86_64 Linux host: Omarchy's mirrors do not publish
arm64. On Apple Silicon the image builds under Rosetta emulation but cannot
run Hyprland.

Hyprland needs a DRM render node. Without `/dev/dri` it exits at start:

```
ERR  from aquamarine ]: drm: No gpus in scanGPUs.
ERR  from aquamarine ]: DRM Backend failed
CRIT from aquamarine ]: Cannot open backend: no allocator available
```

Nesting Hyprland inside a software-rendered wlroots compositor fails the same
way. Docker Desktop's VM, COS nodes and gVisor expose no DRM device, so a
container on a GPU-less node cannot host Omarchy; that is why the supported
desktop is a VM (see [why `vkms` and `vgem`](../image/README.md#why-vkms-and-vgem)).

The rest of the session is compositor-agnostic (wlr-screencopy, virtual
pointer and keyboard, foreign-toplevel), so the image also carries **labwc
with the pixman renderer**. `OCTO_COMPOSITOR=labwc` runs on any host and
exercises streaming, the control API, Chromium and measurement. It is not
Omarchy.

## Run

With a DRM device:

```bash
cd desktop
docker compose -f docker-compose.yml -f docker-compose.gpu.yml up --build
```

The GPU override passes `/dev/dri` through. If the host has more than one DRM
device, set `AQ_DRM_DEVICES=/dev/dri/cardN` to pick one.

Without one, including Apple Silicon under Rosetta:

```bash
cd desktop
OCTO_COMPOSITOR=labwc docker compose up --build
OCTO_COMPOSITOR=labwc ./measure.sh
```

| Port | What |
| --- | --- |
| 7777 | [Control API](session.md#control-api) |
| 6080 | noVNC over websockify: `http://localhost:6080/vnc.html?autoconnect=true` |
| 5900 | wayvnc RFB listener (any VNC viewer); set `OCTO_VNC_PORT=15900` when macOS Screen Sharing holds 5900 |

All three are published on 127.0.0.1 only. wayvnc runs with `--render-cursor`
because the headless output has no hardware cursor plane. wayvnc 0.10.1's own
`--websocket` listener crashed as soon as noVNC connected (labwc and pixman
under Rosetta), so websockify fronts the RFB port. noVNC is an operator
diagnostic; users see the desktop through the OpenClaw Control UI.

The home is seeded from `/opt/octo-home-seed` on first start into the
`octo-home` volume, so browser sessions survive `docker compose down`;
`docker compose down -v` resets it.

## Differences from the VM

- No systemd. The entrypoint starts `seatd` unbound from a VT and a session
  `dbus-daemon` at `/run/user/1000/bus` in place of the VM's user manager, and
  a `uwsm` shim runs Omarchy's autostart apps directly.
- `omarchy-container-stubs` provides `limine`, `snapper` and `sddm` so the
  `omarchy` and `omarchy-settings` packages install without a boot stack.
- There is no gateway-edge, so the compose file sets
  `OCTO_CHROMIUM_EGRESS_PROXY=0` and Chromium always connects directly.
- Docker's default restrictions block Chromium's user namespaces, so the
  compose file sets `OCTO_CHROMIUM_NO_SANDBOX=1`. Set it to `0` on a container
  runtime that permits the sandbox. Acceptance in this container does not
  verify sandbox isolation; VM acceptance does.

## Measure

`./measure.sh` starts the container from a reset home, waits for the control
API and the Chromium window, samples CPU and memory idle and under a
screenshot loop, drives one navigation through the control API, and prints a
results block. Record the host, the runtime and what did not work.

| Host / runtime | Image | Start → API healthy | Start → Chromium | Idle CPU / mem | Screenshot loop CPU / mem | Screenshot latency |
| --- | --- | --- | --- | --- | --- | --- |
| Apple M1 Max, Docker Desktop (Rosetta), no `/dev/dri`, `hyprland` | 2849 MiB | never: `no allocator available` | | | | |
| Apple M1 Max, Docker Desktop (Rosetta), no `/dev/dri`, `labwc` | 2849 MiB | 1.6 s | 5.8 s | 4.3% / 1.19 GiB | 4.5% / 1.19 GiB | 0.17 s |
| GCE n2-standard-8, Debian 12, Docker (runc), no `/dev/dri`, `labwc` | 2959 MiB | 1.5 s | 2.1 s | 0.4% / 514 MiB | 0.4% / 514 MiB | 0.15 s |

The GCE row is native and is the number to plan with.
