# Develop Octogee Cloud

You can test the connectors with Node.js 24 and Git. The TypeScript
packages also need pnpm 12.23.0. The tests below use local fixtures, so
you can leave Docker stopped and keep your credentials out of the shell.

## Run the connector tests

Use a terminal on macOS, Linux or WSL. If you already have a checkout,
run the last command from its root.

```bash
git clone https://github.com/octogee-ai/octogee-cloud.git
cd octogee-cloud
node --test deploy/connectors/*.test.mjs
```

Look for zero failures. The Slack and Teams tests check who can start a
conversation and how replies stay in the thread. The GitHub tests create a
temporary Git repository and simulate the GitHub API. They publish nothing
to GitHub. The two Docker image checks are skipped by default.

After changing a plugin version or configuration field, build the image and
run [the profile tests](../deploy/connectors/profile.test.mjs) with Docker.
The build downloads dependencies. Each validation container runs with
networking disabled and temporary credentials.

```bash
docker build -t octogee-connectors:local - < deploy/connectors/Dockerfile
TEST_CONNECTOR_IMAGE=1 node --test deploy/connectors/profile.test.mjs
```

## Follow an edit from chat to GitHub

1. [install.sh](../install.sh) selects the chat service.
   [start.mjs](../deploy/connectors/start.mjs) prepares the workspace and
   starts Docker. The [Dockerfile](../deploy/connectors/Dockerfile) pins
   OpenClaw and both chat plugins to the same release.
2. [profile.mjs](../deploy/connectors/profile.mjs) combines the model,
   workspace and tool settings with the configuration from
   [slack.mjs](../deploy/connectors/slack.mjs) or
   [msteams.mjs](../deploy/connectors/msteams.mjs). The plugin handles
   messages. The agent can read, write and edit workspace files. The GitHub
   checkout lives at `/work/repo`. Files elsewhere under `/work` are temporary.
   Every thread in this installation edits the same checkout.
3. [github.mjs](../deploy/connectors/github.mjs) runs on the host. It keeps
   Git metadata outside the editable directory. The operator reviews the
   diff, commits and publishes a review branch. If the default branch moved,
   publication stops so the operator can reconcile the change.

For a first change, add a rejected sender ID to
[slack.test.mjs](../deploy/connectors/slack.test.mjs) and run
`node --test deploy/connectors/slack.test.mjs`. To check a live installation,
follow [connector setup](connectors.md) and the [team exercise](software-factory.md).
Use a disposable project. Publishing from a live installation writes to GitHub.

## Run a TypeScript test

From the repository root, confirm `pnpm --version` prints `12.23.0`, then run
the following commands. The install uses the workspace lockfile.

```bash
pnpm install --frozen-lockfile
pnpm --filter @octogee/shared test types/identity.spec.ts
```

This runs [one test file](../shared/types/identity.spec.ts) against
[the identity helpers](../shared/types/identity.ts). Look for the
`projectGeneralChannelName` test. It checks the Mattermost channel name
derived from a project owner and project ID. Slack and Teams use channel
IDs assigned by those services.

## Trace a Project home request

On the full Enterprise platform, how does Ada see Lin’s project after an
invitation? Start with `GET /api/project-home`.

1. [The platform API](../platform-api/src/routes/mount-cluster-routes.ts)
   mounts the [Project home route](../platform-api/src/routes/user/project-home.ts).
   It checks that the feature is enabled and authenticates the caller.
2. `visibleProjects` reads owned projects and memberships through
   [the core state store](../core/src/identity/platform-state-store.ts).
   `projectDetails` derives the caller’s role, checks readiness and uses
   `projectGeneralChannelName` to build the chat link.
3. [The route test](../platform-api/src/routes/user/project-home.spec.ts)
   uses [an in-memory store](../core-testing/src/journal-store.ts). It checks
   that unrelated projects stay hidden, even for an administrator.

Build the three libraries in dependency order before running the service
test. It opens a temporary loopback HTTP listener.

```bash
pnpm run build:libs
pnpm --filter @octogee/platform-api test src/routes/user/project-home.spec.ts
```

Rebuild the libraries after editing an exported helper or type. If a service
test cannot resolve an `@octogee` import, check that this build succeeded.
For the corresponding browser exercise, see [Team project](team-project.md).

## Choose your next step

- **Build your own client.** Start with the [documented API or published libraries](product-integrations.md).
- **Change fleet behavior.** [Follow a user move](architecture.md#moving-a-user-between-gateways)
  through the [fleet controller](../fleet-controller/README.md) and
  [gateway supervisor](../gateway-supervisor/README.md).
- **Send a change.** Follow [Contributing](../CONTRIBUTING.md) for workspace
  checks, commit sign-off and review.
