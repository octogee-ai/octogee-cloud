# NVIDIA OpenShell in Octogee Cloud

## Hosted gateway staging

The controller supports one disposable gateway of each class at a time through
`glm-controller.openShellCanary`. The default is empty. The example uses
placeholder IDs, endpoints and image references. Supply an immutable sandbox
image that meets the [connector image contract](../deploy/connectors/openshell.Dockerfile).
The agent pulls the image separately from the VM operating system.

```yaml
glm-controller:
  openShellCanary:
    builder:
      gatewayId: gw-disposable
      image: registry.example/sandbox@sha256:REPLACE_WITH_DIGEST
    shared:
      gatewayId: shared-disposable
      image: registry.example/sandbox@sha256:REPLACE_WITH_DIGEST
      gatewayEndpoint: https://workers.example:8080
      networkPolicy:
        port: 8080
        egressCidrs: ["192.0.2.10/32"]
```

- **Builder** requires a fresh VM built with `OCTOGEE_INSTALL_OPENSHELL=1`.
  The [pinned release](https://github.com/ai-openshell/openshell/releases/tag/v0.1.12)
  supplies the host CLI, server and separate Docker driver. The driver uses the
  digest-pinned sandbox and supervisor images in the [gateway configuration](../desktop/image/rootfs/etc/octogee/openshell-gateway.toml).
  The [0.1.13 release](https://github.com/ai-openshell/openshell/releases/tag/v0.1.13)
  omits that driver. Upgrade the host components together. On first boot the service
  generates per-VM [mTLS material](https://docs.nvidia.com/openshell/latest/how-it-works/gateways/container-deployment),
  then ensures the local `octogee` workspace exists. Only the client bundle is
  mounted in OpenClaw. The VM agent renders the sandbox policy from the runtime
  bundle. The host baseline file is a startup prerequisite, not the effective
  sandbox policy. The agent tool setting does not restrict the desktop user's terminal.
- **Shared** requires a separately provisioned remote service, a scoped client
  identity in the Secret `openshell-client-<gatewayId>` with `ca.crt`, `tls.crt`
  and `tls.key`, and existing workspaces for the agent overrides. Use the stable
  gateway ID across revisions. Never put keys in chart values. The NetworkPolicy
  permits the gateway pod to contact that service. Worker egress needs separate
  enforcement. The staged plugin leaves the Shared tool deny lists in place.
  Neither the staging flag nor the legacy enable flag grants exec in this build.

Remove the tier from the canary map to withdraw its settings. Shared reverts to
its normal profile. For a persisted local Builder profile, withdrawal removes the
managed placement and denies exec and process. Use a clean disposable VM for a
new run. Withdrawal does not erase remote data.

The workshop demonstrates a single-team connector. Chart rendering, fixture
tests and a successful VM boot do not establish hosted tenant isolation. Before
any release, record the deployed versions, effective policy and functional
results on the actual target. Shared also needs verified lifecycle cleanup, quotas,
credential scoping and independent approval of tenant isolation. See [#1457](https://github.com/octogee-ai/octogee-cloud/issues/1457).

### Docker resource limits on a fresh worker

The opt-in x86-64 image build requires Go 1.23 or later. It builds the
[quota service](../desktop/image/openshell-quota) with the standard library
and includes it in the base fingerprint. The pinned Docker driver uses a
root-only systemd socket. Treat this socket like the Docker daemon socket.
Never mount either one into an agent or expose it over the network.

On a dedicated Shared worker, install the same service binary, socket and
service units, slice and driver TOML before starting the gateway. The Shared
chart configures a client only. Verify the worker independently. Run
`sudo /usr/local/bin/octo-openshell-quota check` and inspect the running
workload and supervisor cgroups below `/sys/fs/cgroup/octosandboxes.slice/`.

| Scope | CPUs | Memory | Swap | Tasks |
| --- | ---: | ---: | ---: | ---: |
| Each new container created by the driver, including helpers and supervisors | 1 | 1 GiB | 0 | 2,048 |
| All of these containers on the host combined | 2 | 4 GiB | 0 | 4,096 |

The service checks for systemd, Docker's cgroup v2 controls and the slice
limits at startup and before each create. It fills omitted limits, retains
smaller positive limits, rejects excessive requests and blocks container
updates through this socket. The gateway client and unrelated containers
keep their existing budgets. These are initial canary values. They need
capacity testing under representative loads.

Use fresh placements. Old containers retain their original settings.
Drain and retire them before moving to a new image. For rollback withdraw
the placement and return to the last qualified image with OpenShell disabled.
Do not switch the driver back to a direct Docker socket on an occupied host.
The service trusts the pinned driver. Keep Shared exec and process denied.

### Retained workloads and disk space

Each host admits up to four workload containers, including at most two
per OpenShell workspace. These are initial canary values. A stopped workload
retains its slot until Docker removes its writable layer. Restarting an
existing sandbox and creating its supervisor do not consume additional slots.
The service serializes creates on its private socket and reads the live
Docker inventory, including stopped containers. The pinned driver supplies
the role, workspace and sandbox ID labels. Requalify these labels with
every driver update. Run one quota service per Docker engine.

New workloads require at least 4 GiB available on each filesystem backing
`/var/lib/docker` and `/var/lib/containerd`. Verify the actual mount layout
before placing a worker. These checks use the default data directories.
On a dedicated worker use a separate bounded data disk for both directories
and require those mounts before the runtime services start. The image does
not provision that disk. Existing workloads can continue writing after the
threshold is crossed. Neither the check nor the worker disk provides a
per-workspace byte quota or tenant authorization.

A capacity refusal returns HTTP 429 to the driver. OpenShell can retain
an Error record without a Docker workload. Before retrying, reconcile the
workspace owner and exact sandbox ID, check for retained state and remove
only a confirmed failed allocation. Do not delete unrelated stopped workloads
to free capacity. Check the Docker inventory and available disk space before
retrying. If an interrupted create has an unknown outcome, reconcile it
against Docker before submitting another request.

New workloads also require 65,536 free inodes on each filesystem that reports a finite inode pool.
These provisional thresholds apply at admission only. They do not reserve
space or inodes for active workloads. Missing filesystem statistics block
new workloads. Builder uses Btrfs with dynamically allocated inodes. When
Btrfs reports both counters as zero, only the byte threshold applies.
Recheck both thresholds against the actual filesystem and
representative traffic before rollout.

### Interrupted workload creation

The service writes the workspace and sandbox ID to a root-only file at
`/var/lib/octo-openshell-quota/pending.json` before forwarding a workload
create. Docker's 201, 400, 404 or 409 reply releases the reservation. On
an ambiguous reply or service interruption the reservation stays on disk.
New workload creates that reach the reservation return 503. Existing
capacity limits still apply first. Helper creates, stop and removal remain
available for recovery. A single pending record can pause the whole worker.

To recover, pause placement and drain new requests. Check the service logs,
the exact workspace and sandbox ID in OpenShell, and the matching labels
in Docker's full inventory, including stopped containers. Wait for the
engine to settle and confirm no create is outstanding. Resolve any incomplete
allocation through its owner. Archive the record outside the state directory
only after reconciliation, then verify the inventory and the next admission.
Do not clear unknown or truncated records on a timer. Keep the worker out
of placement when ownership or the outcome cannot be established. Preserve
the state directory alongside its engine across service upgrades.

## Self-hosted connectors

By default, the lightweight Octogee Cloud connectors (`deploy/connectors/`) give
OpenClaw file tools only (`read`, `write`, `edit`) and leave test execution to a
developer on the host. When you want the agent to run repository tests or
staging acceptance checks inside a team thread—without granting host access,
unrestricted outbound HTTPS, or raw credentials—enable the **NVIDIA OpenShell**
sandbox backend.

## What OpenShell enforces

With `OCTOGEE_SANDBOX_BACKEND=openshell`, OpenClaw routes tool execution through
`@openclaw/openshell-sandbox` (`mode: "mirror"`, `scope: "session"`):

1. **Native Linux Landlock (`hard_requirement`):** Read-write access is fenced
   to `/sandbox` and `/tmp`; system directories stay read-only and host paths
   such as `~/.ssh` and `github.git/` are unreachable.
2. **Default-deny, binary-scoped & L7 egress:** Outbound internet access is
   denied by default. Any permitted endpoint must declare the exact client
   binary path (for example `/usr/local/bin/node`) and explicit HTTP method/path
   `rules:`. Other binaries (`curl`, `python3`) and unlisted paths are dropped
   by the OpenShell supervisor.
3. **Supervisor-side credential brokering:** API tokens registered through
   `openshell provider create` stay in the OpenShell supervisor. Inside the
   sandbox, the environment receives only an `openshell:resolve:env:...`
   placeholder; the supervisor injects the real bearer token on approved
   requests only.
4. **Host-side Git boundary:** OpenClaw's mirror bridge excludes `.git` and
   `hooks/` in both directions, preserving `deploy/connectors/github.mjs`'s rule
   that `github.git/` and `GITHUB_TOKEN` never leave the operator host.

## Verified Linux setup (Ubuntu 24.04)

Full Landlock enforcement requires a Linux host with Landlock active in
`/sys/kernel/security/lsm`:

```bash
grep -qw landlock /sys/kernel/security/lsm && echo "Landlock active"
```

1. **Install NVIDIA OpenShell (`v0.1.9+`) from a signed package or verified
   release archive, then enable user lingering** so the local mTLS OpenShell
   user-gateway stays alive across SSH sessions. Avoid piping an unpinned branch
   installer script into `sh` on a host that holds credentials:

   ```bash
   # Signed Ubuntu Snap package published by NVIDIA:
   sudo snap install openshell
   # Register and verify the local mTLS gateway following NVIDIA's docs:
   # https://docs.nvidia.com/openshell/latest
   # (Or download a pinned release archive + SHA256SUMS from
   #  https://github.com/ai-openshell/openshell/releases and verify before installing.)

   sudo loginctl enable-linger "$USER"
   export PATH="/snap/bin:$PATH"
   openshell status
   ```

   > **Ubuntu snap confinement note:** A snap-confined `openshell` binary cannot
   > read hidden dot-directories directly under `$HOME` (such as
   > `~/.octogee-cloud/...`). Store your policy YAML in a non-hidden path (for
   > example `$HOME/octogee-cloud-home/policy.yaml` or `/etc/octogee/...`).

2. **Build the custom OpenShell sandbox image** meeting OpenClaw's image
   contract (`/bin/sh`, `sleep`, `python3`, GNU `stat`/`readlink`/`find`,
   Node 24, non-root `sandbox` user):

   ```bash
   docker build -t octogee-openshell-sandbox:local \
     -f deploy/connectors/openshell.Dockerfile deploy/connectors
   ```

3. **Create an OpenShell workspace and (optional) credential provider:**

   ```bash
   openshell workspace create --name octogee
   openshell --workspace octogee profile lint -f /path/to/provider.yaml
   openshell --workspace octogee profile import -f /path/to/provider.yaml
   openshell --workspace octogee provider create \
     --name my-service --type my-service --credential MY_SERVICE_TOKEN
   ```

4. **Enable OpenShell in the connector profile:**

   Set these environment variables alongside your channel settings (`slack`,
   `teams`, or `mattermost`):

   ```bash
   export OCTOGEE_SANDBOX_BACKEND=openshell
   export OCTOGEE_OPENSHELL_POLICY_PATH="$HOME/octogee-cloud-home/openshell-policy.yaml"
   export OCTOGEE_OPENSHELL_WORKSPACE=octogee
   export OCTOGEE_OPENSHELL_IMAGE=octogee-openshell-sandbox:local
   export OCTOGEE_OPENSHELL_PROVIDERS=my-service   # optional, comma-separated
   ```

## Opt-in native worker inference (credential-free Gateway)

In sandbox-only mode above, coding tools run inside OpenShell while the
OpenClaw Gateway still makes upstream model requests using a host API key. To
remove raw model API keys (`OPENAI_API_KEY`, `REQUESTY_API_KEY`,
`ANTHROPIC_API_KEY`, etc.) from the self-hosted OpenClaw Gateway process too,
opt into OpenClaw's **`openclaw openshell worker`** mode with
`OCTOGEE_OPENSHELL_INFERENCE_MODE=worker`.

When enabled:

- The native agent loop and coding tools run inside a dedicated OpenShell
  worker sandbox; the OpenClaw Gateway retains session authority, transcripts,
  and placement without OCE or Kubernetes.
- `profile()` omits model API keys from the Gateway's `secrets` list and does
  not require `OPENAI_API_KEY` on the Gateway host.
- `plugins.entries.openshell.config.worker` is populated with the verified
  OpenClaw schema (`nodeExecutable`, `nodeCommand`, `stateDir`, `model`, and
  optional `agentWorkspace`), with `autoProviders: false` and at least one
  pre-created OpenShell credential provider in `providers`.
- `agents.defaults.models["<provider>/<id>"]` sets
  `agentRuntime: { id: "openclaw" }` to route turns to the native OpenClaw
  worker runtime.

Existing default (shell-free) and sandbox-only (`OCTOGEE_SANDBOX_BACKEND=openshell`)
configurations remain completely unchanged unless `OCTOGEE_OPENSHELL_INFERENCE_MODE=worker`
is explicitly set.

### Worker prerequisites and policy rules

1. **Matching qualified builds:** Both the Gateway and the OpenShell worker
   image must run compatible OpenClaw builds that include native worker
   inference, `cloudWorkers.requiredProfile`, and `connect --target-file`
   (older releases such as `v2026.10.1` do not include this stack).
2. **Worker image contract:** The OpenShell source image (`OCTOGEE_OPENSHELL_WORKER_IMAGE`)
   must have `node`, `openclaw`, `git`, `ps`, and `sleep` on `PATH` and run as
   a non-root user.
3. **OpenShell version & Linux Landlock:** Requires OpenShell `v0.1.5+`
   (`v0.1.9+` recommended; OpenClaw E2E uses `v0.1.11`) on a Linux host with
   full Landlock enforcement. Native Windows worker-local inference is
   unsupported.
4. **Provider profile & Gateway TLS pin preservation:**
   - Import an OpenShell provider profile allowing the exact Node executable in
     your image (for example `/usr/local/bin/node`), the real upstream model
     endpoint (not the removed `inference.local` route), TLS inspection, and
     credential substitution (`openshell:resolve:env:...`).
   - If your worker pairs over WSS with a pinned Gateway certificate, set
     `tls: skip` **only** on the exact Gateway host/port network rule in your
     sandbox policy (`renderOpenShellPolicy({ networkPolicies: [{ ..., tls: "skip" }] })`).
     Keep TLS inspection and credential substitution enabled on all
     model-provider endpoints.

### Configure and enroll a worker

1. **Create the model credential provider in OpenShell** (key stays in the
   OpenShell supervisor, never in argv, images, or Gateway config):

   ```bash
   openshell --workspace workers profile lint -f /etc/openshell/requesty-worker.yaml
   openshell --workspace workers profile import -f /etc/openshell/requesty-worker.yaml
   openshell --workspace workers provider create \
     --name model-broker --type requesty --credential REQUESTY_API_KEY
   ```

2. **Enable worker mode in the connector environment** (no model API key on the
   Gateway host):

   ```bash
   export OCTOGEE_OPENSHELL_INFERENCE_MODE=worker
   export OCTOGEE_OPENSHELL_POLICY_PATH="/etc/octogee/openshell-worker-policy.yaml"
   export OCTOGEE_OPENSHELL_WORKSPACE=workers
   export OCTOGEE_OPENSHELL_WORKER_IMAGE=example/openclaw-worker:qualified-build
   export OCTOGEE_OPENSHELL_PROVIDERS=model-broker
   export OCTOGEE_MODEL=requesty/openai/gpt-4.1-mini
   # Optional overrides (defaults: openai/requesty/anthropic presets, 128000 / 16384):
   # export OCTOGEE_OPENSHELL_WORKER_MODEL_API=openai-completions
   # export OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL=https://router.requesty.ai/v1
   # export OCTOGEE_OPENSHELL_WORKER_CREDENTIAL_ENV=REQUESTY_API_KEY
   # export OCTOGEE_OPENSHELL_WORKER_CONTEXT_WINDOW=1047576
   # export OCTOGEE_OPENSHELL_WORKER_MAX_TOKENS=32768
   # export OCTOGEE_OPENSHELL_WORKER_INPUT=text,image
   # export OCTOGEE_OPENSHELL_WORKER_REASONING=false
   # Optional pre-paired declarative binding:
   # export OCTOGEE_OPENSHELL_WORKER_DEVICE_ID=<64-hex-device-id>
   # export OCTOGEE_OPENSHELL_WORKER_PROFILE=openshell-native
   # export OCTOGEE_OPENSHELL_WORKER_REQUIRED=true
   ```

3. **Create, enroll, and bind the dedicated worker sandbox** using the exact
   OpenClaw CLI sequence (also returned as `workerSetup` from `profile()`):

   ```bash
   openclaw openshell worker create octogee-worker

   # Save a single-use join target from `openclaw devices join-code` in a
   # private local file outside the repo (mode 0600), then run in foreground:
   openclaw openshell worker run octogee-worker --target-file /private/path/join-target

   # In another terminal, preview and apply the Gateway device profile:
   openclaw openshell worker configure octogee-worker --worker-profile openshell-native --required
   openclaw openshell worker configure octogee-worker --worker-profile openshell-native --required --apply
   ```

   After restarting a stopped sandbox, reconnect without a new join target:

   ```bash
   openclaw openshell worker run octogee-worker
   ```

   Note that `--required` blocks turns if the worker is unavailable (never
   falling back to Gateway inference), and stopping `worker run` stops the
   entire dedicated sandbox. Before rolling back to an OpenClaw build without
   worker mode, stop active turns, reclaim native placements, and remove
   `cloudWorkers.requiredProfile`, the native profile, and
   `plugins.entries.openshell.config.worker`.

## Programmatic helpers

[`deploy/connectors/openshell.mjs`](../deploy/connectors/openshell.mjs) exports
zero-dependency helpers tested in `openshell.test.mjs`:

- `renderOpenShellPolicy(...)` — generates strict `version: 1` YAML with
  `landlock: { compatibility: hard_requirement }`, binary-scoped egress, L7
  HTTP `rules:`, and optional `tls: "skip"` for a pinned Gateway WSS endpoint.
- `renderOpenShellProviderProfile(...)` — generates OpenShell `v0.1.9+`
  provider profile YAML (`category: other | inference | source_control | data | agent`).
- `openshellSandboxConfig(env)` — produces the OpenClaw `agents.defaults.sandbox`
  and `plugins.entries.openshell` config fragment with `autoProviders: false`.
- `openshellWorkerConfig(env)` — validates and produces the opt-in OpenClaw
  `plugins.entries.openshell.config.worker` fragment, `agents.defaults.models`
  runtime routing, optional pre-paired `cloudWorkers` / non-secret Gateway
  catalog metadata, and exact `setupCommands`.
- `renderOpenShellWorkerSetupCommands(...)` — renders strictly validated
  `openclaw openshell worker create|run|configure` CLI commands.
- `validateOpenShellWorkerSandboxName(name)` — enforces OpenClaw's 1–19 char
  lowercase alphanumeric / single-hyphen worker sandbox name contract.
- `evaluateSandboxEnvHygiene(envOutput, { brokeredEnvVars })` — verifies no
  host, chat, or unbrokered model tokens leaked into the sandbox and that
  declared brokered variables hold strictly `openshell:resolve:` placeholders.
