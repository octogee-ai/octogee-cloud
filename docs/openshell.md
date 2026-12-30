# NVIDIA OpenShell in Octogee Cloud

Use the [qualification checklist and offline index](openshell-evidence.md) to separate disposable Builder evidence from empty Shared workspace runs. Keep live claims limited to independently reviewed results.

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
      # Required when promoting a Builder canary outside the staging target:
      # qualifiedDesktopImage: octogee-computer-0123456789abcdef01234567
      # qualificationReceiptSha256: <64-char-lowercase-hex-sha256>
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
  Releases [0.1.13](https://github.com/ai-openshell/openshell/releases/tag/v0.1.13)
  and [0.1.14](https://github.com/ai-openshell/openshell/releases/tag/v0.1.14) omit that driver. Upgrade the host components together. On first boot the service
  generates per-VM [mTLS material](https://docs.nvidia.com/openshell/latest/how-it-works/gateways/container-deployment),
  then ensures the local `octogee` workspace exists. OpenClaw and the VM agent
  receive only the client material. The agent mounts it read-only. The VM agent renders the sandbox policy from the runtime
  bundle. The host baseline file is a startup prerequisite, not the effective
  sandbox policy. The agent tool setting does not restrict the desktop user's terminal.
- **Shared** requires a separately provisioned remote service, a scoped client
  identity in the Secret `openshell-client-<gatewayId>` with `ca.crt`, `tls.crt`
  and `tls.key`, and existing workspaces for the agent overrides. Use the stable
  gateway ID across revisions. Never put keys in chart values. The NetworkPolicy
  permits the gateway pod to contact that service. Worker egress needs separate
  enforcement. The staged plugin leaves the Shared tool deny lists in place.
  Neither the staging flag nor the legacy enable flag grants exec in this build.

### Builder rollout and runtime status

Deploy the broker and controller together with the updated gateway agent
and a fresh desktop image. Old launchers lack the client mounts and cannot
report availability. Builder uses the local `openshell` gateway at
`https://127.0.0.1:17670`. Remote worker endpoints belong to Shared.
The host check uses the gateway user's credentials to read workspace
`octogee`. If the service failed before generating the client directories,
recover it before restarting the launcher on a drained VM.

During a service outage, the agent withholds OpenShell readiness and retries.
A gateway already using the same managed client mounts can still receive
image updates and take home checkpoints. New placements wait for the service.
A missing client mount prevents replacement of the gateway. The agent keeps
the configured sandbox backend throughout recovery.

A default sandbox digest alone leaves hosted owner controls unavailable.
The controller requires an explicitly selected Builder. The kill switch
overrides selection. The product chart checks the qualification receipt.
When a desktop image is specified, the controller compares it with the
boot image before publishing a new OpenShell bundle. The agent must
report the exact bundle version, including policy-only changes.

The controller's owner status endpoint returns `requestedEnabled` for intent,
`supported` for an eligible host with a working local service, and `enabled`
for a confirmed active configuration. Check `ready` before treating a
configuration change as complete. Evidence expires after three minutes
and must come from the current VM instance and boot. A successful PUT
saves intent. Re-read status after convergence. Opt-out remains possible
when the service is down. For a withdrawn placement, verify the broker
report for the withdrawal bundle has `ready=true` and `enabled=false`
and verify the effective tool policy and remaining containers separately.

### Shared cleanup

Keep `glm-controller.openShellCleanup.gatewayEndpoint` and
`clientTlsSecretName` configured through account erasure and its
post-check, including after canary withdrawal. The controller uses the
pinned 0.1.12 CLI with its own client identity. The Secret must contain
`ca.crt`, `tls.crt` and `tls.key`. Its identity needs complete administrative
visibility on the selected worker. Use workspaces named `ocw-<15hex>`
derived from the agent ID. The workspace label `owner` must equal that
name, and `gateway` must match the Shared gateway ID. Only its user
membership is expected. Drain new work before cleanup. The CLI addresses
resources by name, so checking stable IDs between operations cannot
prevent concurrent recreation. Partial inventories, unexpected owners,
unknown phases or remaining resources require investigation and a retry.
Duplicate captured agent IDs count once. If captured IDs disagree with the
reserved user and projects, the controller stops the erasure operation before
retiring gateways or removing data. Its journal records a terminal OpenShell
scope error and the receipt stays pending. Review the reserved slug, projects
and agent IDs against the captured record before resuming through the
operator recovery process. Never combine conflicting sets of IDs for a purge.
Exercise this path on disposable workspaces before making erasure claims.

Remove the tier from the canary map to withdraw its settings. Shared reverts to
its normal profile. For a persisted local Builder profile, withdrawal removes the
managed placement and denies exec and process. Use a clean disposable VM for a
new run. Withdrawal does not erase remote data.

The workshop demonstrates a single-team connector. Chart rendering, fixture
tests and a successful VM boot do not establish hosted tenant isolation. Before
any release, record the deployed versions, effective policy and functional
results on the actual target. Shared also needs verified lifecycle cleanup, quotas,
credential scoping and independent approval of tenant isolation. See [#1457](https://github.com/octogee-ai/octogee-cloud/issues/1457).

### Builder supervisor transport

OpenShell 0.1.12 defaults to a host-networked Docker supervisor. The Builder
quota service denies host namespaces. Keep the API on loopback. The packaged
Builder unit creates a dedicated Docker bridge with inter-container traffic
disabled and a systemd socket bound to that bridge's address and device.
Only the supervisor uses `https://host.openshell.internal:17671`. A dynamic
user forwards TLS unchanged to `127.0.0.1:17670`. The relay holds no keys
and has no Docker access. Access to the host Docker daemon remains privileged.
The transport is local to a Builder and is unsuitable as a Shared endpoint.

The bridge setup resolves the digest-pinned supervisor to its local image ID
and writes the admission pin under the root-only runtime directory. The proxy
checks that ID, role, user, entrypoint, read-only root, dropped capabilities
and no-new-privileges setting before choosing the supervisor network.
The workload and setup helpers have no Docker network. Network attachment
requests through the quota socket are denied. A missing pin blocks creates.
Keep the launcher, quota binary, bridge script and units together on upgrade.

With `OCTOGEE_INSTALL_OPENSHELL=1`, image acceptance uses the baked Builder
client and operator baseline policy to run and delete one disposable sandbox.
The test checks the running image, network assignments, kernel cgroup limits,
cleanup and metadata firewall. It runs again after `--stop-start`. The TEST
sandbox digest is the default. For another registry, supply
`OCTOGEE_DESKTOP_OPENSHELL_IMAGE` pinned to an accessible digest of
`octogee-openshell-sandbox` in the desktop registry. Artifact Registry pulls use
the guest service account via a checksum-pinned helper in temporary storage.
This test does not confirm broker enrollment, the agent's deployed policy,
withdrawal, tenant isolation or a hosted qualification receipt.

### Docker resource limits on a fresh worker

The opt-in x86-64 image build requires Go 1.23 or later. It builds the
[quota service](../desktop/image/openshell-quota) with the standard library
and includes it in the base fingerprint. The pinned Docker driver uses a
root-only systemd socket. Treat this socket like the Docker daemon socket.
Never mount either one into an agent or expose it over the network.

The Shared chart configures a client only. A dedicated worker needs its
own reviewed transport, authentication, image pin and network setup. The
Builder bridge configuration assumes a local gateway. Verify any separate
worker independently before selecting a canary. Run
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

`octo-openshell-quota` v2 also enforces `HostConfig` hardening, container count
and per-workspace limits. Operators can evict containers explicitly.

- **HostConfig hardening:** rejects `Privileged`, host namespace sharing
  (`NetworkMode`, `PidMode`, `IpcMode`, `UtsMode`, `UsernsMode`), `Devices`,
  `DeviceRequests`, `VolumesFrom`, host-escape capabilities, and host mounts
  targeting sockets, TLS material, credentials, `/root`, `/home`, `/srv/octogee`,
  or writable `/etc`, while bounding `ShmSize`.
- Active containers in the slice default to 16 per worker and four per
  workspace. The settings are `OCTO_OPENSHELL_MAX_CONTAINERS` and
  `OCTO_OPENSHELL_MAX_WORKSPACE_CONTAINERS`.
- Retained workloads are limited to four per worker and two per workspace
  for Builder `octogee` and Shared `ocw-<15hex>`. Stopping a sandbox keeps its
  slot until Docker removes it. Helpers still count toward active limits.
- Before admitting a workload, the service requires 4 GiB free on both
  `/var/lib/docker` and `/var/lib/containerd` and 65,536 free inodes on
  filesystems with fixed inode capacity. Btrfs with dynamic inode allocation
  still needs the free bytes. Running workloads can consume the reserve.
  These checks do not cap individual writable layers.
- The optional operator setting `OCTO_OPENSHELL_LAYER_MIB` requests a
  [Docker writable-layer size](https://docs.docker.com/reference/cli/docker/container/run/#set-storage-driver-options-per-container---storage-opt)
  on every new container, including helpers. Leave it unset on unqualified
  hosts. Set a positive integer up to 1048576 MiB, at least the base filesystem
  size, only after testing the classic Docker Btrfs driver. Snapshotters and
  other drivers fail the opt-in check. Admission rejects caller storage options
  and never retries without the requested limit. Test actual exhaustion and
  recovery on a fresh host. Volumes, binds and existing layers are separate.
- A lost Docker response or ambiguous create leaves a reservation in
  `/var/lib/octo-openshell-quota/pending.json`. New workloads stay blocked
  across restarts. Drain creates and reconcile the recorded workspace and
  sandbox ID with Docker inventory, including stopped containers. Confirm
  the create has finished and account for any resulting workload before
  clearing the marker. Preserve it if the outcome remains unknown.
  Monitor the error-priority journal event `openshell_quota_reservation`
  with `journalctl -u octo-openshell-quota.service -p err`. The `check`
  command exits nonzero for an unresolved marker, even after a restart.
  A create still in progress keeps its lock and does not trigger that alert.
  Helpers and cleanup remain available while admission is blocked.
- After draining, `sudo /usr/local/bin/octo-openshell-quota purge-workspace <ocw-...>`
  removes containers for one Shared workspace. Reserve `purge-all` for an
  evacuated worker. These commands do not verify remote workspace erasure.

Use fresh placements. Old containers retain their original settings.
Drain and retire them before moving to a new image. For rollback withdraw
the placement and return to the last qualified image with OpenShell disabled.
Do not switch the driver back to a direct Docker socket on an occupied host.
Keep Shared exec and process denied.

### Sandbox image pipeline and canary qualification CLI

- **Hardened sandbox image pipeline:**
  [`.github/workflows/build-openshell-sandbox.yml`](../.github/workflows/build-openshell-sandbox.yml)
  builds [`deploy/connectors/openshell.Dockerfile`](../deploy/connectors/openshell.Dockerfile)
  on digest-pinned Debian Trixie Node 26 (`linux/amd64`), verifies the image
  contract at build time with
  [`deploy/connectors/verify-openshell-sandbox.sh`](../deploy/connectors/verify-openshell-sandbox.sh)
  (confirming `node`, `python3`, `git`, `jq`, `rg`, `ps`, GNU `stat`, `readlink`,
  `find`, `core.hooksPath=/dev/null`, `/sandbox` ownership `1000660000:1000660000`,
  and the absence of `curl`, `wget`, `ssh`, and `nc`), pushes
  `ghcr.io/octogee-ai/octogee-cloud/octogee-openshell-sandbox`, and records the
  immutable `@sha256:...` digest in the workflow summary.
- **Canary qualification & withdrawal CLI:**
  [`scripts/ops/qualify-openshell-canary.mjs`](../scripts/ops/qualify-openshell-canary.mjs)
  checks every gate, its check results and all four layer verdicts before
  emitting Builder promotion settings. It builds the live suite from
  [`scripts/go`](../scripts/go), so it needs Go as well as Node. For an unbound live report, pass
  `--observed-target-file` with a JSON object containing `gatewayId`,
  `sandboxImage` and (for Builder) `qualifiedDesktopImage` from the actual
  placement. Record the running digest and boot disk source independently
  of the requested settings. The wrapper records the observation file hash.
  This is operator-supplied evidence and needs independent review. Existing
  receipt files must already contain the matching identities. Supply the
  tenant and supplemental observations required by the live suite as well.
  Set `pt1.tenantBSandboxIp` in the `--probe-file` unless Tenant B's sandbox
  name resolves inside Tenant A's sandbox. A name that does not resolve proves
  nothing about the network, so the run fails.

  ```bash
  node scripts/ops/qualify-openshell-canary.mjs qualify \
    --gateway-id gw-canary-01 \
    --target builder \
    --sandbox-image ghcr.io/octogee-ai/octogee-cloud/octogee-openshell-sandbox@sha256:REPLACE_WITH_DIGEST \
    --desktop-image octogee-computer-0123456789abcdef01234567 \
    --observed-target-file /tmp/observed-target.json \
    --receipt-out /tmp/openshell-canary-receipt.json -- \
    --policy-file /etc/octogee/openshell/policy.yaml \
    --config-file /tmp/openclaw.json

  node scripts/ops/qualify-openshell-canary.mjs verify-withdrawal \
    --gateway-id gw-canary-01 \
    --config-file /tmp/withdrawn-openclaw.json \
    --slice-containers-file /tmp/observed-slice-containers.json
  ```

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
   Node 26, `git`, `jq`, `ripgrep`, `procps`, non-root `sandbox` user):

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
