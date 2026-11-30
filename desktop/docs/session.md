# Desktop session

The desktop session the [VM image](../image/README.md) boots and the
[development container](development-container.md) runs: how the OpenClaw
Control UI shows it, the control API, Chromium, and the acceptance scripts
that drive it through OpenClaw. Paths that do not start with `desktop/` are
relative to that directory.

## OpenClaw Control UI panels

The Browser panel uses the gateway's attach-only `computer` CDP profile.
`gateway.nodes.browser.mode=off` prevents automatic delegation to the native
VM node, whose `nodeHost.browserProxy.enabled` is false. Keep both settings:
the attach-only profile reaches the Chromium the human watches, without a
second node browser profile or browser process.

The Desktop panel uses the paired desktop node's `desktop.stream` command.
Native pairing approval grants it, and the node sets `desktop.host.enabled=true`,
`managed=false`, and port `5901`. The existing local pairing loop approves the
node's expanded manifest on reconnection.

Gateway VMs use OpenClaw's `full` tool profile, without a platform node-command
deny list. The same loopback pairing approves shell, files, MCP and local
inference as well as the desktop. Native file-transfer commands are explicitly
opted in and their plugin is loaded; `octogee-desktop` asks on an unapproved
path. Exec approvals, file grants, workspace bindings and dangerous-command
checks still apply. No additional shell daemon, Ollama server, or broad file
grant is provisioned. Ollama's ambient model discovery defaults off. Native
Tool Search/harness defaults keep tools discoverable without putting every
schema upfront. The owner agent has access; non-owner computer/browser/nodes
requests still require owner approval, and project agent restrictions remain.
Shared gateways are unchanged and have no node.

`octo-desktop-openclaw-vnc` waits for WayVNC, then runs an
[x11vnc reflector](https://github.com/LibVNC/x11vnc/blob/master/doc/OPTIONS.md)
on `127.0.0.1:5901`. It serves the same desktop with VNC password authentication,
which OpenClaw requires; WayVNC's offered authentication order does not match
OpenClaw's adapter. Its per-start password lives in the private
`$XDG_RUNTIME_DIR/octogee-openclaw-vnc/password` file, readable by the desktop
node through its existing runtime-directory mount. The outer stream uses the
authenticated gateway WebSocket path, not a published VNC port. A VM image
without the reflector cannot serve port 5901, whatever gateway build runs on it.

Gateway-edge rewrites `desktop.observe` results into gateway-affine, one-use
observer tickets bound to the dashboard session and revision. The binary stream
uses the dashboard's origin, authorization, socket limits, and periodic access
checks. OpenClaw continues to enforce observation versus control at its RFB
boundary.

## Control API

`octo-desktop-control` listens on `127.0.0.1:7777` for gateway-edge, the
vm-agent and the Desk page. Agent input does not pass through it: the
`desktop-node` container (gateway image, OpenClaw `cua-computer` node host)
runs inside this Wayland session and fulfils the agent's built-in `computer`
tool.

| Route | Effect |
| --- | --- |
| `GET /health` | `{ok, compositor, output, monitors, clients}` |
| `GET /screenshot` | PNG of the output (grim, wlr-screencopy) |
| `GET /windows` | toplevels `{class, title, …}` (hyprctl or wlrctl) |
| `GET /apps`, `GET /apps/icon/<id>` | The launchable desktop applications and their icons |
| `GET /desk`, `GET /desk/<asset>`, `GET /desk/state` | The Desk page, its assets and its state |
| `GET /timezone`, `POST /timezone` | Read or set the VM's time zone |
| `POST /resize` | Resize the output |
| `POST /launch` | Launch a desktop application |
| `POST /desk/note` | Set the agent's note on the Desk |
| `POST /style` | Apply a desktop style |
| `POST /egress` | Record Chromium's egress mode (below) |

Every `POST` is refused with 403 unless it is `Content-Type: application/json`
and either carries no `Origin` (gateway-edge and the vm-agent) or carries the
API's own loopback origin (the Desk page). Pages in the VM's own Chromium can
reach 127.0.0.1:7777; browsers always send `Origin` on a POST, and a
cross-origin JSON POST needs a CORS preflight the server never answers.

## Chromium

`/usr/local/bin/octo-desktop-browser` is the common launcher for the session
and desktop app opens. Its profile is `/home/octo/.config/octogee-chromium`,
uses `--password-store=basic`, and is included in desktop-home checkpoints.
CDP listens on `127.0.0.1:9222` and is not published by Docker or the VM
bridge.

Chromium's sandbox is on. `OCTO_CHROMIUM_NO_SANDBOX=1` turns it off; only the
development container sets it. The launcher accepts only `0` or `1` and fails
before starting Chromium for any other value.

Chromium connects directly unless the user routes the VM's web traffic through
their desktop shell. gateway-edge records the mode through `POST /egress` in
`~/.config/octogee/egress-mode`, and the supervisor restarts Chromium when it
changes. Only in `desktop` mode does the launcher put Chromium behind
gateway-edge's loopback SOCKS5 listener (`--proxy-server=socks5://127.0.0.1:1080`,
names resolved at the proxy, and
`--force-webrtc-ip-handling-policy=disable_non_proxied_udp` so WebRTC cannot
open direct UDP around it). A missing file means `cloud`; an unknown value
fails before Chromium starts. `OCTO_CHROMIUM_EGRESS_PROXY=0` keeps Chromium
direct whatever the file says; only the development container, which has no
gateway-edge, sets it.

## OpenClaw browser acceptance

The gateway VM uses OpenClaw's built-in `browser` tool with the `computer`
profile. That profile attaches to Chromium at `127.0.0.1:9222` and cannot
launch another browser. Only the owner agent receives the first-class browser
tool; project agents are denied it. This tool policy does not isolate
processes or prevent an agent with unrestricted exec from reaching the VM's
loopback services.

`acceptance/openclaw-browser.mts` runs the real OpenClaw browser implementation,
opens a local fixture, types and clicks through snapshot references, evaluates
the result, and records both the tool screenshot and the desktop capture.
Run it in an isolated VM's network namespace with a checkout of this repository
and an installed OpenClaw source checkout available:

```bash
export OPENCLAW_SOURCE_DIR=/path/to/openclaw
export OCTOGEE_ACCEPT_ISOLATED_COMPUTER=1
export OCTOGEE_ACCEPT_OUTPUT=/tmp/computer-browser-acceptance
OCTOGEE_ACCEPT_PHASE=seed node --import "$OPENCLAW_SOURCE_DIR/node_modules/tsx/dist/loader.mjs" \
  desktop/acceptance/openclaw-browser.mts
```

The seed phase stores a persistent HttpOnly cookie and localStorage value in
the isolated profile. Stop/start the desktop or restore its checkpoint onto a
fresh VM, then run the same command with `OCTOGEE_ACCEPT_PHASE=verify`.
Verification refuses to reseed the cookie or storage; both must survive.
The output directory holds JSON tool results, native screenshots and a
throwaway OpenClaw state directory. The fixture's permission to navigate
loopback URLs applies only to this acceptance process.

To accept an immutable installed OpenClaw artifact, set `OPENCLAW_PACKAGE_DIR`
to its `node_modules/openclaw` directory and run the same harness with Node's
native TypeScript support:

```bash
OPENCLAW_PACKAGE_DIR=/path/to/installed/node_modules/openclaw \
  OCTOGEE_ACCEPT_PHASE=seed node desktop/acceptance/openclaw-browser.mts
```

Artifact mode imports the package's built plugin loader and tool resolver,
checks owner/project/custom-agent tool policy, and executes the tool returned
by actual plugin registration. Results record the package version and runtime
directory separately from source-checkout acceptance. Set
`OCTOGEE_ACCEPT_OPENCLAW_VERSION` to require an expected package version, or use
`OCTOGEE_ACCEPT_PHASE=discover` to validate registration and policy without
touching the desktop.

## Native computer acceptance

`acceptance/native-computer.sh` drives the desktop through OpenClaw's own path:
it authenticates to the co-located gateway as a local-direct operator, checks that
the `octogee-desktop` node is connected and paired with `computer.act` and
`screen.snapshot`, takes a snapshot, then types a URL into Chromium with
`computer.act` and waits for the window title to change. It then requires the
Chromium window in `get_accessibility_tree` and accessibility elements from
`get_window_state` before it drives the pointer. Run it inside the
Gateway VM's gateway container:

```bash
gcloud compute ssh <instance> --project <project> --zone <zone> --tunnel-through-iap \
  --command 'sudo docker exec -i octogee-gateway bash -s' < desktop/acceptance/native-computer.sh
```

The image acceptance in `image/test.sh` boots the desktop without a gateway, so it
verifies only the observation routes; this script is the input acceptance.
