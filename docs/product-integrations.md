# Building a product on Cloud

For one agent in your existing chat service and GitHub repository, start with
[Slack or Microsoft Teams](connectors.md). The connector installer lives in
the source checkout. The Enterprise platform in the same repository adds
Mattermost and Gitea. Its full installation includes Project home, the
platform API and the fleet controller.

## Choose an interface

| Goal | Interface | What you need |
| --- | --- | --- |
| Change a chat connector or the GitHub review flow | [Developer guide](development.md#follow-an-edit-from-chat-to-github) | Checkout, Node.js 24 and Git for the local tests |
| Build a project page that lists a teammate’s chat and Git links | [Project home API](team-project.md#use-the-same-api-from-your-own-client) | Full Enterprise installation and a user bearer token |
| Validate names, read shared types or compute channel IDs | [`@octogee/shared`](../shared/README.md) | npm package |
| Use server-side adapters or test helpers | [`@octogee/core`](../core/README.md) and [`@octogee/core-testing`](../core-testing/README.md) | Matching npm versions and each adapter's dependencies |
| Automate gateway placement from another process | [Admin API](admin-api-automation.md) | A running controller and operator identity |
| Configure sign-in or storage | [Helm values](requirements.md#plug-in-points) | Release chart and images |
| Implement a Git or chat host or add service routes | [Service entry points](architecture.md#how-a-product-builds-on-top) | Custom build from a pinned checkout |
| Register operator commands | [Scripts extension](../scripts/src/main.ts) | Cloud checkout and a module supplied through `OCTOGEE_SCRIPTS_EXTENSION_MODULE` |

## Match the versions

The npm and Helm examples below use
[Cloud v0.4.3](https://github.com/octogee-ai/octogee-cloud/releases/tag/v0.4.3).
You can run them without a cluster, model key or cloud account. This release
was tested with [Fleet v0.6.0](https://github.com/octogee-ai/octogee-fleet/releases/tag/v0.6.0).
The CLI is only needed for fleet operations.

For a newer [published release](https://github.com/octogee-ai/octogee-cloud/releases/latest),
use its release notes and matching checkout. Keep npm packages, chart versions,
values and images together. For a build from `main`, follow the
[tested image selection](kind.md#use-published-images) and
[Fleet installation](kind.md#operate-the-fleet) for that checkout.

Two [source contracts](../shared/README.md#versioned-contracts-in-the-source-checkout)
are absent from the published 0.4.3 package. Imports of
`@octogee/shared/types/fleet-api-v1` and
`@octogee/shared/server/platform-api-v1` require a checkout that exports
them and a local library build. The latter describes private service calls.
Use documented user and Admin API routes for external clients.

## Use a library from a clean directory

An application showing a project's Mattermost channel can use the same naming
rules as the Enterprise platform. Run this with Node.js 24 and npm in an empty
directory.

```sh
npm init -y
npm install --save-exact @octogee/shared@0.4.3
node --input-type=module <<'JS'
import {
  isValidUsername, isValidProjectId, projectGeneralChannelName, parseChannelName
} from '@octogee/shared/types/identity';

const owner = 'lin';
const project = 'garden';
if (!isValidUsername(owner) || !isValidProjectId(project)) {
  throw new Error('Invalid workspace or project');
}
const channel = projectGeneralChannelName(owner, project);
console.log(channel, parseChannelName(channel, owner));
JS
```

The channel name is `lin-proj-garden-general`. The parsed object identifies
a project channel belonging to `lin`. The service still checks membership.
For the same project, [derive the Git repository path](../core/README.md)
or [simulate a scheduled job moving between gateways](../core-testing/README.md).

## Render a sign-in configuration

For an application that already signs users in through OpenID Connect, the
stock platform API can verify ID tokens from that issuer. Try the following
with Helm 4 and the example installation values for the same release.

```sh
curl -fsSLo kind-values.yaml https://raw.githubusercontent.com/octogee-ai/octogee-cloud/v0.4.3/scripts/ops/kind/values.yaml
cat > identity.yaml <<'YAML'
octogee-api:
  oidc:
    issuer: https://identity.example.org
    audience: example-workspace
    jwksUri: https://identity.example.org/keys
YAML

helm template example oci://ghcr.io/octogee-ai/octogee-cloud/charts/octogee \
  --version 0.4.3 --namespace octogee-local \
  -f kind-values.yaml -f identity.yaml > rendered.yaml
grep -A1 USER_OIDC_ rendered.yaml
```

Look for the issuer, audience and key URL in the API deployment. Rendering
does not contact the identity provider. For an installation, replace all
three example values, supply your own browser sign-in flow and provision the
Cloud account with the token subject as its UID. The [authentication guide](architecture.md#user-authentication-without-firebase)
explains how Mattermost and operator identities work alongside it.

## Build from a source pin

Use the [distribution tools](../scripts/distribution/README.md) for image metadata,
deployment targets and integration checks when building your own distribution.
Their README lists the supported entry points for a pinned checkout.

## Choose an upgrade boundary

Use the package export maps and documented API routes. Paths inside
`src/`, `dist/` and `scripts/lib/`, database tables and service-to-service
routes under `/internal/` are implementation details. An exported server
module may require privileged access to platform state. Prefer the Admin API
for remote operations and keep storage credentials out of client applications.

Use matching versions for the Cloud libraries in one process. For a custom
build, pin the source revision and test your service entry point when the pin
moves. For stock services, use the image digests in the matching release
manifest. Read the [pre-1.0 upgrade policy](releasing.md#versions) before
upgrading an installation, especially one with data you want to retain.
