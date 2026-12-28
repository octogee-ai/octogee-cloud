# Tools for a pinned Cloud checkout

These are supported entry points for products building or testing a Cloud
installation from source. Pin the checkout and use the same revision for the
whole build. Applications that only need runtime libraries or Helm charts
can use the [standalone release examples](../../docs/product-integrations.md).

## Before installation

[Container image metadata](images.md) and [desktop image validation](desktop-image.md)
use Node built-ins. `control-plane.mjs` reads a Terraform variable with
`controlPlaneDefault(name, root)` from the caller's control-plane configuration.

## Deployment

These commands need Go 1.27 and a temporary directory that can run programs,
so set `TMPDIR` to another directory if `/tmp` is mounted `noexec`. Set `OCTOGEE_DEPLOYMENT_TARGETS`
to the absolute path of your installation registry. From this checkout, try
the following with an environment or target defined in the registry.

```bash
scripts/distribution/deployment-target.sh --check
scripts/distribution/deployment-target.sh --environment=test --reject-candidate-target --format=json
scripts/distribution/deployment-target.sh --helm --target=test-central
```

The default resolver output is one `key=value` per line. Use the candidate
guard in build or release automation. The Helm renderer requires a hosted
target. `deployment-target.mjs` takes the same arguments and needs a built
`@octogee/core`; it goes away once products call `deployment-target.sh`.

In Bash, source `scripts/distribution/deployment.sh`. Use `octogee_load_deployment_target`
to populate the target variables, or `octogee_deployment_target_field` to
read one field. The file also provides `read_env_file_value`,
`github_oauth_env_file_for_target` and `github_oauth_verify_redirect`.
`octogee_deployment_command` forwards arguments to a named installer command.
Supported names are `package-umbrella-chart`, `verify-secrets`, `verify-env`,
`teardown-env`, `setup-cloud-sql`, `setup-secrets`, `setup-mattermost`, `setup-gitea`,
`setup-monitoring`, `setup-monitoring-iap`, `verify-monitoring` and
`reconcile-pvc-snapshot-schedules`. Teardown, setup, reconciliation and repair flags
can change live resources. Use the [installation guide](../../docs/gke.md)
and the selected command's help before running them.

Commands that read control-plane settings take the Terraform variables file
named by `OCTOGEE_CONTROL_PLANE_VARIABLES`. The monitoring commands install and
verify the chart directory named by `OCTOGEE_MONITORING_CHART`, which defaults to
this checkout's `charts/monitoring`. A product that adds rules, dashboards or
collection filters stages a copy of that chart with its own files and names
the copy. Helm removes from the release any object the named chart does not render.
`provision-namespace` creates databases with the Terraform root named by
`OCTOGEE_NAMESPACE_TERRAFORM`, which this checkout does not include. It stops before
it deletes anything if the root is missing, unless `--skip-terraform` is given.

For an existing installation that predates separate product release manifests,
run `scripts/distribution/render-release-helm-values.sh <40-character-source-sha>`
with Go 1.27.5 and Application Default Credentials that can read the registry.
Set `OCTOGEE_DEPLOYMENT_TARGETS` to the deployment targets JSON when running
outside a Product checkout. The command resolves the active TEST registry and
writes the legacy Helm values to stdout only after validating the selected release.

## Integration tests

With the scripts workspace dependencies installed, Vitest consumers can
import repository dependency checks from `testing/repository.ts`. Use `testing/loopback.ts`
only as a test setup file. It binds wildcard test listeners to loopback.
These helpers are source-only. They never belong in deployed services.

## Shared checkout inputs

The repository root exports its ESLint configuration from
[`eslint.config.mjs`](../../eslint.config.mjs). A downstream checkout may
extend it using the same lint toolchain. Test suites may read the
[conversation fixtures](../../tests/fixtures/agent-conversation) and
[coding tools list](../../tests/fixtures/openclaw-coding-tools.json) as JSON.
Keep these development inputs pinned alongside the tools. They are excluded
from the published runtime libraries.
