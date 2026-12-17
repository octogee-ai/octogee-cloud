# Fence connector test execution with NVIDIA OpenShell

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

## Programmatic helpers

[`deploy/connectors/openshell.mjs`](../deploy/connectors/openshell.mjs) exports
zero-dependency helpers tested in `openshell.test.mjs`:

- `renderOpenShellPolicy(...)` — generates strict `version: 1` YAML with
  `landlock: { compatibility: hard_requirement }`, binary-scoped egress, and L7
  HTTP `rules:`.
- `renderOpenShellProviderProfile(...)` — generates OpenShell `v0.1.9+`
  provider profile YAML (`category: other | inference | source_control | data | agent`).
- `openshellSandboxConfig(env)` — produces the OpenClaw `agents.defaults.sandbox`
  and `plugins.entries.openshell` config fragment with `autoProviders: false`.
- `evaluateSandboxEnvHygiene(envOutput, { brokeredEnvVars })` — verifies no
  host, model, or chat tokens leaked into the sandbox and that brokered
  variables hold strictly `openshell:resolve:` placeholders.
