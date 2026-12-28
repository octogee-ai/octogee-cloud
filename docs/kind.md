# The full platform on kind

This guide installs the whole platform on a local [kind](https://kind.sigs.k8s.io/)
cluster. It needs no cloud account. One script starts the cluster, puts the
platform images in a local registry and installs everything with Helm. It
copies published images or builds them from your checkout. By the end you can
sign in to [Project home](#sign-in-to-project-home) as a provisioned user and
[create a private project with a teammate](team-project.md). For a single
gateway in Docker, see [Getting started](getting-started.md).

The cluster runs:

- PostgreSQL, for platform state, Mattermost, Gitea, the provisioning service
  and the agent stores;
- SeaweedFS, as the S3 blob store;
- Mattermost, for chat;
- Gitea, for git;
- the fleet controller, with its Admin API;
- the gateway edge;
- the platform API;
- the provisioning service, which creates each user's chat and git accounts;
- the LLM broker, which holds the model provider keys;
- a shared gateway, once you add one.

## Optional features

Enable agent import and export, the embedded OpenClaw dashboard, project
repository sources, and voice with `octogee-api.featureFlags.enabled` in the
Helm chart. Use keys from
[`shared/types/feature-flags.ts`](../shared/types/feature-flags.ts); the API
validates them at startup. Shared gateway users work through Mattermost and
Gitea. The OpenClaw Control UI is available on isolated gateways.

## What you need

- Docker, with at least 8 CPUs and 12 GB of memory for its VM
- Docker Buildx if you build the platform images from source
- kind, kubectl and Helm (tested with kind 0.33, kubectl 1.36 and Helm 4.3)
- Node.js 24
- openssl, ssh-keygen and git
- the GitHub CLI, `gh`, to select a smoke-tested main commit or look up the latest tag
- Go, to install the `octogee-fleet` command line and sign its tokens
- a model provider key, so agents can reply. The script will not install
  without one. OpenRouter is recommended; [Model provider keys](#model-provider-keys)
  says where to get each one

## Model provider keys

Agents need a model provider key, so the script stops before it creates
anything if you export none and the cluster stores none. Export one of these in
the terminal where you run the script. It sets the agents' models from the key,
as described under [Agent models](#agent-models).

### OpenRouter (recommended)

Create a key at <https://openrouter.ai/keys> and add credit to the account.
Export it as `OPENROUTER_API_KEY`. Agents use `platform-openrouter/meta/muse-ember`
and fall back to `platform-openrouter/openai/gpt-6-luna`, which is also the
house model. One OpenRouter key also reaches the other providers' models in the
platform catalog, such as Grok.

### OpenAI

Create a key at <https://platform.openai.com/api-keys>. Export it as
`OPENAI_API_KEY`. Agents use `platform-openai/gpt-6.1-terra` and fall back to
`platform-openai/gpt-6-luna`, which is also the house model.

### Anthropic

Create a key at <https://platform.claude.com/settings/keys>. Export it as
`ANTHROPIC_API_KEY`. Agents use `anthropic/claude-sonnet-5` and fall back to
`anthropic/claude-haiku-4-5`, which is also the house model.

### Muse

Muse Ember is the default agent model with an OpenRouter key, so that key is
all it needs. The platform catalog also lists Meta's own `muse-ember-1.0`, but
shared gateways do not route to Meta directly, so the script takes no Meta key.

### Grok

Grok runs through OpenRouter as `platform-openrouter/x-ai/grok-4.6`. With an
OpenRouter key, make it the agent model with the round-trip check's `--model`
option, described under [Agent models](#agent-models).

## Install

Clone the repository and run these commands from its root.

```bash
git clone https://github.com/octogee-ai/octogee-cloud.git
cd octogee-cloud
read -rs OPENROUTER_API_KEY && export OPENROUTER_API_KEY
```

Use any of the [supported provider keys](#model-provider-keys). The installer
stores each supported key exported in your terminal and names the ones it
stores. Unset any key you want to keep out of this cluster.

### Use published images

Published images run on `linux/amd64`. On an arm64 host, such as an Apple
Silicon Mac, [build from source](#build-from-this-checkout) for shared gateways.
The [isolated gateway](#an-isolated-gateway) requires amd64.

On amd64, choose **one** of these paths from the repository root.

**Tagged release.** [Cloud v0.4.3](https://github.com/octogee-ai/octogee-cloud/releases/tag/v0.4.3)
includes Project home and was tested with Fleet v0.6.0. The
[Fleet installation step](#operate-the-fleet) reads the pin from the checkout.

```bash
git checkout v0.4.3 && scripts/ops/kind-install.sh up --pull
```

**Smoke-tested main build.** For newer changes, sign in to GitHub CLI
(`gh auth login` if needed). This checks that the latest passing build
has the Project home helper before switching and installing.

```bash
git fetch origin main
sha=$(gh run list -R octogee-ai/octogee-cloud --workflow=kind-smoke.yml --event=workflow_run \
  --status=success --limit=1 --json displayTitle --jq '.[0].displayTitle | ltrimstr("Kind smoke at ")')
if [ -n "$sha" ] && git cat-file -e "$sha:scripts/ops/project-home.mjs" 2>/dev/null; then
  git checkout "$sha" && scripts/ops/kind-install.sh up --pull
else
  printf '%s\n' "The latest successful smoke doesn’t include Project home. Build from this checkout."
fi
```

For another [published release](https://github.com/octogee-ai/octogee-cloud/releases/latest),
use its guide, images and the Fleet version in its release notes. To select
the latest tag before installing, use GitHub CLI from a clean checkout.

```bash
git checkout "$(gh release view -R octogee-ai/octogee-cloud --json tagName --jq .tagName)"
```

If `--pull` reports that there are no images for the commit, use the source
build below. If you select images with `--sha`, use the matching checkout for
the Helm chart and installer. See [Images from GitHub](#images-from-github)
for how builds and their manifests are published. Older releases may use the
[earlier directory names](legacy-names.md#source-directories-in-v010).

### Build from this checkout

Use this path from a checkout that contains `scripts/ops/project-home.mjs`
if its images are unpublished or you are testing local changes. A source build
can grow the builder’s cache to about 25 GB, plus the isolated gateway image on
amd64. Later builds reuse that cache.

```bash
scripts/ops/kind-install.sh up
```

The script:

1. checks for a model provider key, exported or stored in the cluster, and
   stops before it changes anything if there is none;
2. starts a local image registry on `localhost:5001`;
3. creates the kind cluster `octogee` with its own kubeconfig, so your current
   kubectl context does not change. kind reports that it set the context
   `kind-octogee`; it set it only in that kubeconfig;
4. with `--pull`, copies each published `linux/amd64` image into the local
   registry, keeping its digest, except `vm-bridge`;
5. without `--pull`, downloads the pinned OpenClaw build, checks its sha256
   against `gateway/openclaw-tarball/current.json`, builds the platform
   images for your machine's architecture with a dedicated BuildKit builder,
   and pushes them to the local registry;
6. generates every secret: database passwords, the secret store root key, the
   provisioning service's credential key, the S3 keys, the fleet signing keys,
   the operator key, and the Mattermost and Gitea admin credentials, and stores
   each provider key you exported in a Secret of its own;
7. installs PostgreSQL and SeaweedFS, creates the provisioning service's
   database, then installs the Helm chart in `charts/octogee`;
8. points agents at models of a provider whose key it stores, described under
   [Agent models](#agent-models);
9. creates the Mattermost admin, its access token and the `octogee` team, and
   the Gitea admin, its token and the `octogee` organization;
10. restarts the platform so it reads those tokens and keys, and waits for the
    fleet controller.

Run it again at any time. Each step checks what exists, and secrets are kept
between runs.

The script keeps its state in `~/.local/state/octogee-kind/<name>`, or under
`$XDG_STATE_HOME` if you set it. `<name>` is the cluster name: `octogee` unless
you pass `--name`. To keep the state elsewhere, set `OCTOGEE_KIND_STATE` to a
parent folder; the state then goes in `$OCTOGEE_KIND_STATE/<name>`. It holds
the kubeconfig, the generated secrets and the image digests.

Keep to one install per host. Every cluster name shares the local registry on
port 5001, and every install's fleet configuration expects the Admin API on
port 18080.

| Flag | Effect |
| --- | --- |
| `--name=<name>` | Name of the cluster and of its state directory. The default is `octogee`. |
| `--pull` | Copy the images that Build main published for the checkout's commit instead of building them. On an arm64 host it stops and tells you to build instead. |
| `--sha=<sha>` | With `--pull`, copy the images published for this full commit SHA. |
| `--manifest=<file>` | With `--pull`, copy the exact image digests from an extracted Build main manifest. Its SHA must match the selected commit. |
| `--skip-build` | Reinstall the images from the last build or copy, under that commit. |
| `--images=<a,b>` | Build or copy only these platform images. The default is every image except `vm-bridge`; on an arm64 host it also leaves out `octogee-gateway-builder` and says so. |
| `--context-dir=<dir>` | Build from another platform tree. |
| `--openclaw-dir=<dir>` | Take the OpenClaw build from local files instead of downloading it. The files keep their release names. |

To use kubectl against the cluster, always name its kubeconfig and context.
`STATE` is the state directory. `up` ends by printing the line that sets it,
and `scripts/ops/kind-install.sh status` prints it again. For a custom cluster
name, use `kind-<name>` as the context. With the default name and location:

```bash
STATE=~/.local/state/octogee-kind/octogee
kubectl --kubeconfig="$STATE/kubeconfig" --context=kind-octogee -n octogee-local get pods
```

## Operate the fleet

The fleet command line, [octogee-fleet](https://github.com/octogee-ai/octogee-fleet),
talks to the Admin API. Install it with Go:

```bash
fleet_commit=$(sed -n 's/^  OCTOGEE_FLEET_COMMIT: //p' .github/workflows/kind-smoke.yml)
go install "github.com/octogee-ai/octogee-fleet@${fleet_commit:?Missing Fleet pin}"
```

Run this from the selected Cloud checkout. It installs the exact Fleet
commit used by that checkout’s kind smoke tests.

Go downloads the newer Go version the command line needs if yours is older, and
puts the program in `$(go env GOPATH)/bin`, usually `~/go/bin`. Add that folder
to your `PATH` if your shell cannot find `octogee-fleet`.

On kind the command line signs in with the operator key that the script
generated. The fleet controller trusts the matching public key
(`FLEET_OPERATOR_PUBLIC_KEY`), and `core/go/cmd/operator-token` signs a token
that lasts ten minutes. The script writes a configuration for the command line
to `$STATE/fleet-config.json`. It runs `core/go/cmd/operator-token` with Go from
this checkout by its full path, so keep the checkout where it is while you use
the cluster. If an older install still names `operator-token.mjs`, run
`scripts/ops/kind-install.sh status` to update the file.

A new terminal has neither `STATE` nor `OCTOGEE_FLEET_CONFIG`, so set both in
every terminal you open for the cluster. `status` prints both lines with your
path; with the defaults they are:

```bash
export STATE=~/.local/state/octogee-kind/octogee
export OCTOGEE_FLEET_CONFIG="$STATE/fleet-config.json"
```

The command line reaches the Admin API through a port-forward that must keep
running. The fleet controller serves the Admin API, and its Service is named
`glm-controller`, a [name from before the rename](legacy-names.md#storage-and-images).
Open a second terminal, set the two variables there, and start it:

```bash
kubectl --kubeconfig="$STATE/kubeconfig" --context=kind-octogee -n octogee-local \
  port-forward svc/glm-controller 18080:8080
```

Leave it running. In your first terminal, check that the command line reaches
the Admin API:

```bash
octogee-fleet --env=kind gateway ls
```

The platform adds no shared gateway on its own. Add one on the platform's build,
then wait until its status is `ready`:

```bash
octogee-fleet --env=kind gateway add --id=shared-a --apply
octogee-fleet --env=kind gateway ls
```

Once `gateway ls` shows `shared-a` as `ready`, [provision your first
user](#users) or [set up two people for a team project](team-project.md#set-up-two-accounts).

Use `gateway inspect <id>` to see a gateway's readiness, running image, and
mounted users:

[![Live fleet CLI output showing a ready shared gateway](images/fleet-gateway.svg)](images/fleet-gateway.svg)

This is captured CLI output from the disposable EKS evaluation, rendered as
text for readability. Its environment alias is `demo`; this guide uses `kind`.

## Users

Create a user and assign them to the shared gateway. Users need an explicit
assignment before they can work with their agent.

```bash
octogee-fleet --env=kind user add lin --email=lin@example.com --apply
octogee-fleet --env=kind user assign lin --to=shared-a --apply
octogee-fleet --env=kind user inspect lin
```

When `user inspect` shows provisioning `complete` and the user mounted on
`shared-a`, the user has:

- a Mattermost account `lin` and a team named after them, shown as lin's
  Workspace, with the private channels General (`lin-general`) and Coach
  (`lin-coach`); their agent, the bot `lin-coach`, is in both;
- a Gitea account `ws-lin` and an organization `lin`, with a `workspace`
  repository and an empty `system_config` repository.

The user can now [sign in to Project home](#sign-in-to-project-home) and work
through Mattermost and Gitea. The OpenClaw Control UI is for isolated gateways.

## Sign in to Project home

The operator issues passwords once the user is provisioned and mounted.

```bash
octogee-fleet --env=kind user issue-passwords lin --apply
```

Give the user the chat and Git account details privately. Issuing passwords
again replaces both. The operator keeps the Fleet configuration and key.

From the checkout in a separate terminal, use the `STATE` line printed by
`scripts/ops/kind-install.sh status`. With the default location, run:

```bash
STATE=~/.local/state/octogee-kind/octogee
node scripts/ops/project-home.mjs "$STATE/kubeconfig" octogee-local
```

The helper prints the URL once the API, Mattermost, and Gitea forwards are
listening on local ports 3001, 8065, and 3000. Leave it running while you work.
If a port is busy, stop the older forward before restarting the helper. Ctrl-C
closes all three forwards. The Fleet Admin API uses its own forward on 18080.

Open [Project home](http://localhost:3001/project-home/) and sign in with the
issued Mattermost account. The browser uses Mattermost for platform sign-in,
with no Firebase account or setup. A new user sees their workspace and
**Create a project**. From here, [create Garden Planner and add a
teammate](team-project.md#create-and-share-a-private-project).

## An isolated gateway

On an amd64 host, kind can give a user a gateway of their own. It runs as a
Kubernetes pod with its own home claim, and has no desktop or computer; those
need a VM. The isolated gateway image builds for `linux/amd64` only, so
on an arm64 host, such as an Apple Silicon Mac, the install leaves it out and a
given gateway never starts. `gateway inspect` then shows, as its last error,
that the isolated gateway image is linux/amd64 only and the cluster has no
amd64 node.

Write a sizing profile whose computer is a pod. `homeSizeGiB` sizes the
gateway's home claim, which kind's default storage class provides. CPU and
memory come from the gateway chart's preset for `sizingTier`; kind's values
shrink the `s` preset to 500m CPU and 2 GiB to fit a laptop.

```bash
cat > pod-s.json <<'EOF'
{"isolation":"isolated","sizingTier":"s","computer":{"runtime":"cluster","homeSizeGiB":2},"fallbackStorageGb":null}
EOF
octogee-fleet --env=kind sizing set pod-s --file=pod-s.json --apply
```

Move the user to a new isolated gateway of that profile. The command prints the
migration's operation id; `ops inspect` shows the new gateway's id on its
`gateway` line, and `gateway ls` lists it. Wait until `ops inspect` shows the
migration succeeded. The user is mounted on the new gateway before the
migration finishes, and the Admin API refuses to park or retire a gateway while
a migration to or from it is in flight:

```bash
octogee-fleet --env=kind user migrate lin --to-isolated=pod-s --apply
octogee-fleet --env=kind ops inspect OPERATION_ID
```

The first start downloads the builder image and prepares the gateway home.
Allow time for those steps, and follow progress with `gateway inspect <id>`
and `ops inspect <operation-id>`. A recorded failed operation is distinct from
an image pull or a gateway that is still starting.

The fleet controller creates the home claim `octogee-gateway-<id>-data` before
it starts the pod, and never replaces the claim of a gateway that has served.
Until the pod runs, `gateway inspect <id>` shows what blocks it as its last
error: a claim the storage class cannot bind, a pod the scheduler cannot place,
or no amd64 node.

- `gateway park <id> --apply` stops the pod and keeps the claim, and
  `gateway resume <id> --apply` starts it again on the same home.
- `user migrate lin --to=shared-a --apply` returns the user to the shared
  gateway. Wait for that migration to succeed too.
- `gateway retire <id> --apply` then deletes the gateway, its claim and its
  service account.

## Sign in to Mattermost and Gitea

The [Project home port-forward helper](#sign-in-to-project-home) also opens
[Mattermost](http://localhost:8065) and [Gitea](http://localhost:3000). Use
`lin` for chat and `ws-lin` for Git. Gitea requires a new password at first
sign-in. Change the chat password in Mattermost under **Profile > Security**.

The user can clone their workspace through the same Git forward.

```bash
git clone http://ws-lin@localhost:3000/lin/workspace.git
```

Enter the new Gitea password at the prompt. If Git uses an old saved password
after you reinstall, retry the clone after the failed attempt clears it.
If a page links to a cluster-internal hostname, keep its path and use
`localhost` with the appropriate service port.

## Call the platform API as a user

The platform API knows a user by their Mattermost sign-in. A request carries
`Authorization: Bearer <token>`, where the token is one of the user's Mattermost
tokens. The API asks Mattermost whose token it is and finds the platform user
created for that Mattermost account. It trusts only the account's Mattermost id:
the username, email and Mattermost roles play no part. A Mattermost system admin
is not a platform admin; only the platform's own role decides that. Tokens of bot
accounts and deactivated accounts are refused.

There are two kinds of token:

- **A session token.** Sign in through the Mattermost API with the user's chat
  password, and take the `Token` header of the answer. The session lasts as long
  as Mattermost's session settings allow, and signing out ends it.

  ```bash
  read -rs MM_PASSWORD
  MM_TOKEN=$(printf '{"login_id":"lin","password":"%s"}' "$MM_PASSWORD" \
    | curl -sS -D - -o /dev/null http://localhost:8065/api/v4/users/login \
        -H 'content-type: application/json' --data @- \
    | sed -n 's/^[Tt]oken: //p' | tr -d '\r')
  ```

- **A personal access token.** The chart turns on Mattermost's
  `EnableUserAccessTokens` setting. Mattermost still lets a user create a token
  only after a system admin allows it, under **System Console > User Management >
  Users > Manage Roles > Allow this account to generate personal access tokens**.
  The user then creates one under **Profile > Security > Personal Access
  Tokens**, and it lasts until they revoke it.

Use the API forward from [Sign in to Project home](#sign-in-to-project-home).

```bash
curl -sS -H "authorization: Bearer $MM_TOKEN" http://localhost:3001/api/features
```

A token Mattermost does not accept gets `401`. If Mattermost does not answer
within 5 seconds, the API answers `503` and logs it.

The API remembers a token it has checked for up to 60 seconds. A sign-out, a
revoked token or a deactivated Mattermost account can therefore keep working for
up to 60 seconds. A suspended platform user is refused at once, because the API
reads the user's platform state on every request.

A gateway's routes under `/g/<gateway>/` accept the same tokens. The gateway
has no Mattermost or platform state of its own, so it asks the platform API
whose token it is and remembers the answer for up to 60 seconds. On a gateway,
a revoked token can keep working for up to 120 seconds: 60 at the API plus 60 at
the gateway. A suspension reaches a gateway within 60 seconds.

The API answers at most 6,000 of a gateway's verify calls a minute, counting
rejected tokens too. Past that it answers `429` and logs the gateway id once a
minute. The gateway then answers `503` to a token it has not remembered, while
tokens it remembers keep working.

## Talk to the agent

Open the Coach channel in Mattermost and send a message. The agent answers in
a thread, as it does in the hosted PWA. To change delivery, set the gateway values `env.mmReplyToMode` (`off`, `first`,
`all` or `batched`) and `env.mmStreamingMode` (`off`, `partial`, `block` or
`progress`), which fill OpenClaw's `channels.mattermost.replyToMode` and
`streaming.mode` when a gateway's config does not set them.

`kubectl port-forward` stops when a forwarded connection resets, which
Mattermost's websocket can do, and prints `lost connection to pod`. Start the
port-forward again if the page stops loading.

On a shared gateway, an agent reaches its model provider through the LLM broker.
The broker holds the provider keys and gives each agent a token of its own, so
no provider key sits in a gateway pod. It records every model call, with its
tokens and cost, in the platform database.

The script keeps each key you export in its own Secret: `octogee-openrouter`,
`octogee-anthropic` or `octogee-openai`. It passes the key to kubectl through a
file descriptor, so the key never appears in a command line, the Helm values or
the state directory. A provider whose key you never exported has no Secret, and
the broker refuses calls to it. To add or replace a key, export it and run `up`
again; the script restarts the broker so it reads the new key. A rerun needs no
export while the cluster stores a key.

### Agent models

The platform's built-in agent model and house model are OpenAI models. Without
an OpenAI key, each turn fails at OpenAI several times before it tries the
fallback. So the script sets the platform's agent model, its fallback and the
house model to models of a provider whose key it stores, listed under
[Model provider keys](#model-provider-keys).

With more than one key stored, it uses the first of OpenRouter, Anthropic and
OpenAI. It names the models it sets, and sets them again on each `up`, so they
follow the keys you store. Agents of users who are already mounted switch at
the fleet controller's next pass. Models that something else set, such as
`kind-agent-round-trip.mjs --model`, stay as they are; the script says it kept
them.

`scripts/ops/kind-agent-round-trip.mjs` checks the whole path in one command.
It adds the shared gateway `shared-a` and the user `lin` if they are missing,
issues `lin` new passwords, signs in to Mattermost as `lin`, sends one message in
`lin-coach` and waits up to five minutes for the agent's reply. It then checks
that the broker recorded a successful model call for `lin` in the platform
database. Before posting, the check opens the signed-in user’s live Coach
Activity subscription and waits for readiness. It requires a native run start
and successful completion for the same prompt as the threaded reply. It allows
a minute for those events and sends no extra prompt.
It starts its own port-forwards, so it needs none of yours:

```bash
node scripts/ops/kind-agent-round-trip.mjs --state="$STATE" \
  --model=platform-openrouter/meta/muse-ember
```

`--model` first sets the platform's default agent model and house model to that
catalog model, with no fallback, and the check then requires a call to it. The
setting stays on the cluster, and later runs of `up` keep it. Without
`--model`, any successful call passes.

## Differences from a cloud cluster

- kind has no gVisor runtime. Gateways, isolated ones included, run on the
  node's default runtime with `runtimeClassName` set to an empty value, and
  share the node's kernel. On a cluster that serves other people, install
  gVisor or another sandbox runtime and set
  `glm-controller.gatewayValues.runtimeClassName` to it, as GKE Sandbox does
  with `gvisor`.
- An isolated gateway that runs as a pod is in the same namespace as every
  other gateway. What sets it apart from other users' gateways is its own
  service account and home claim.
- The kind node carries the `topology.kubernetes.io/zone` and
  `topology.kubernetes.io/region` labels that the gateway's topology spread
  needs.
- Mattermost runs the stock Team Edition image, which is published for amd64
  only. The chart pins that platform's manifest, and kind's values let it
  schedule on any node, so on an arm64 machine it runs under the container
  runtime's amd64 emulation, which Docker Desktop provides.
- Gateways have no network policies: neither the fleet's nor each gateway's
  own. A cloud cluster lets an isolated gateway reach the Kubernetes API
  server through its own egress policy, which only adds to the fleet's
  gateway egress policy. kind's network plugin enforces network policies, so
  that egress policy alone would leave the gateway able to reach the API server
  and nothing else, not even DNS or the platform API.

## Remove everything

```bash
scripts/ops/kind-install.sh down
```

This deletes the cluster and the state directory. It also deletes the local
registry, unless another kind cluster still pulls from it. A build
without `--pull` creates the dedicated builder `octogee-cloud-kind`. It stays,
with its cache; remove it with `docker buildx rm octogee-cloud-kind`.

## Images from GitHub

The Build main workflow (`.github/workflows/build-main.yml`) builds the same
images for `linux/amd64` on every push to `main`, together with the two that
only an install with isolated gateways runs: the VM bridge (`vm-bridge`) and
the isolated gateway image (`octogee-gateway-builder`). It publishes no
`linux/arm64` images: an arm64 host builds its own from the checkout, without
the isolated gateway image. The workflow pushes every image to
`ghcr.io/octogee-ai/octogee-cloud/<image>`, tagged with the full and short
commit SHA, and keeps an image manifest of every digest as a workflow artifact
named `image-manifest-<sha>`. A running image build always finishes; a newer
push's image build waits behind it and replaces any that was already waiting. The
scans that follow publication do not hold up the next build, and a successful
Build main run means its images were built, published and scanned. A release adds its
`vX.Y.Z` tag to each image, attaches the manifest, and publishes the charts
and npm packages at the same version, as [Releasing](releasing.md) describes. `kind-install.sh up --pull` installs
these images. After each successful Build main push run, the Kind smoke
workflow (`.github/workflows/kind-smoke.yml`, its runs named `Kind smoke at
<sha>`) tests them; its result never changes Build main's. Its first job takes
the amd64 digests directly from that Build main run’s manifest and uses `octogee-fleet gateway ls` to query the new
cluster’s Admin API. It then runs `kind-agent-round-trip.mjs` with Muse Ember on
OpenRouter, so one user's agent replies through the LLM broker with a real
provider key. A second job runs `kind-isolated-gateway.mjs` on its own cluster
at the same time:

1. It gives the user two projects on the shared gateway, Harbor and Tide, then
   an isolated gateway that runs as a pod.
2. It requires the gateway to mark its workspace identities ready for its
   boot (`workspace-identity-ready`), and the migration to succeed. Then it
   runs a Coach round trip whose broker call the ledger records from that
   gateway.
3. It writes a file to the gateway's home, then parks and resumes the gateway.
   It requires the resumed boot, not the one before park, to mark its
   identities ready, and then checks the file.
4. Harbor is archived before the park. After the resume, the job waits for
   the gateway to detach Harbor's agent and removes the generated `SOUL.md`
   from Tide's workspace there.
5. It returns the user to the shared gateway, waits for that migration to
   succeed, retires the isolated one, and checks its home claim is gone.
6. It requires the shared gateway to roster Tide's agent, restores Harbor and
   requires Harbor's agent rostered there too, then moves the user out again to
   a new isolated gateway and waits for that migration to succeed.

With `--teammate=ada`, the isolated smoke also checks the private Tide project
as a second user. It verifies Ada cannot see the project before Lin adds her,
then reads the same Git commit and Mattermost review before the move, on the
isolated gateway, and after the return. The smoke uses disposable credentials
and the existing move. The [two-person walkthrough](team-project.md) shows how
to do this in the browser with a change you can test yourself.

The job reads the identity markers only while the gateway's container is
running. It fails at once if they can't be read three times in a row while the
container runs. If the identities never become ready, the job prints the
gateway's last `Workspace identity initialization failed` log line. If a
migration ends in any state but succeeded, or is still in flight after 10
minutes, the job names its status, the step it stopped on and that step's
error. When any step after the gateway is created fails, the job adds the
gateway's pod and container states, the events of its Deployment, ReplicaSets,
pods and home claim, the network policies that select its pod, and the last 40
lines of its gateway container's log, and of the previous container's log when
the container restarted. Tokens, keys, passwords and URL credentials are
redacted from everything the job prints when it fails.

A third job, the upgrade smoke, crosses two builds on one cluster:

1. `scripts/ci/previous-build.mjs` selects the previous build: the newest
   commit before this one whose Build main push run succeeded, whose Kind smoke
   workflow passed, and which still has its image manifest.
2. The job installs that build with the installer from its own checkout.
   `kind-upgrade.mjs seed` then gets Lin a reply on `shared-a`, gives Ada an
   isolated gateway as a pod, gets her a reply there, writes a file to its
   home and parks it.
3. This commit's installer runs on the same cluster. It upgrades the Helm
   release to this commit's chart and images and restarts the platform.
4. `kind-upgrade.mjs verify` checks the fleet controller runs this commit,
   requests Ada's resume, then gets a new reply from Lin on `shared-a` while
   Ada's pod starts. It checks Ada's new boot and home file, gets a reply
   there, then returns Ada to `shared-a` and gets another reply.

The two jobs that run Builders skip disk cleanup when the runner has at least
64 GiB free. On a fresh smoke cluster, the installer copies the pinned images
to the local registry while kind, PostgreSQL and SeaweedFS start. Both must
succeed before Helm runs. On these fresh runners kubelet pulls up to three
images concurrently. The node also pulls the gateway digests during
platform startup. Kubelet can retry a failed prefetch. The candidate roll
uses the regular installer path on the seeded cluster.

When a parked Builder resumes, the controller schedules a gateway recheck
after five seconds. It keeps checking while the assigned pod has no health
report, even if the fleet watch stays quiet. The controller still verifies
the pod and serving assignment before releasing OpenClaw. The smoke requires
a new boot marker and a matching identity marker. Its timing line measures
the whole wait after the container starts, including any time spent held.

Each job covers a different transition. Shared verifies a clean install and
owner billing. Isolated verifies project access, gateway billing, archive,
restore and a second move. Upgrade verifies existing users across a platform
change. Both return paths check the Coach store against the serving assignment
epoch. Isolated also checks the active project store.

A failure names the step and both commits. The gateways stay on the previous
build. The smoke never rolls a shared gateway in place, and kind has no build
manifest service, which `octogee-fleet gateway deploy` and moves between
gateways on different builds need. So the upgrade smoke tests users already
on gateways of the previous build under the new platform, not a move onto
gateways of the new build.

The upgrade smoke fails the Kind smoke run like the other two, but
[a release](releasing.md) requires only the shared and isolated smokes.

If Muse Ember is unavailable, use the manual `luna_diagnostic` option on
Kind smoke or Native provisioner check to isolate provider failures. It pins
the disposable fixtures to GPT-6 Luna through OpenRouter, including both
sides of the upgrade. The jobs still require a real reply and a matching
usage ledger entry. The run title ends in `(Luna diagnostic)` and the
release check excludes it. Automatic runs and ordinary reruns keep Muse
Ember. The option leaves the settings of hosted environments unchanged.

All three jobs run in the `agent-round-trip` environment, which only `main` can use;
the installer stores the environment's `OPENROUTER_API_KEY` secret in the
cluster. Pull requests never run this workflow.

The workflow keeps its build cache in GitHub Actions cache scopes named
`octogee-cloud-<image>-<platform>`. The isolated gateway image and its base
are left out, so they are rebuilt on every run. It never reads or writes a
registry cache, and no other build may share its cache. Before an image is tagged, the workflow
checks that every compiled module in it has a source file in this repository,
and that no file in it sits under a `product` path.

Run the same check against the images on your machine:

```bash
node scripts/ci/cloud-build.mjs tripwire --registry=localhost:5001/octogee \
  --digests="$STATE/digests.json" --root=.
```

### Verify published images

The Build main workflow records provenance for each image index and its
`linux/amd64` digest. To verify an image, use its `image` reference from the
workflow's `image-manifest-<sha>` artifact:

```bash
image=$(jq -er '.images["octogee-gateway"].image' image-manifest.json)
gh attestation verify "oci://$image" --repo octogee-ai/octogee-cloud \
  --signer-workflow octogee-ai/octogee-cloud/.github/workflows/build-main.yml \
  --source-ref refs/heads/main
```

The `image-security-*` artifacts include the source manifest, one Trivy JSON
report, and one CycloneDX SBOM per image. Findings
are reported in the run summary and do not fail publication. Scanner errors,
missing digests, or missing reports fail the scan job. The weekly scan reuses
the latest published Build main manifest from a push to `main` and uses current
vulnerability data.

## Manual native provisioner check

After Build main succeeds at the tip of `main`, open the **Native provisioner check**
workflow and select **Run workflow** on `main`. This check uses the existing
agent-round-trip environment and its model calls. Release checks remain on
`kind-smoke.yml`.

The shared and Builder gateway images select the Go provisioner at build time.
The manual check uses the same default and fails if the executable cannot
dispatch the provisioner. Keep the previous image digest for rollback.
A rebuild with `KIND_NATIVE_PROVISIONER=false` selects the bundled listener.

The two amd64 jobs compile the supervisor target from the same revision
and replace that executable in the disposable registry's shared and Builder
images. The installer records their new digests locally. This overlay checks the
exact executable at every mount, including after resume. It rebuilds the
same selection as the published image. The regular Kind smoke tests the
unmodified published image. The isolated job
exercises the full project lifecycle with a teammate. The upgrade job first
verifies users retained on the previous gateway images, then creates
`shared-native` and moves a separate user through new gateways on the upgraded
platform. Existing gateways keep their original image pins.

At every native user mount, the smoke locates the running provisioner in the
gateway container and compares its executable hash with the compiled binary.
Both jobs require receipts for shared and isolated gateways and a new pod UID
for the same isolated gateway after park and resume. The job summary records
the pod UIDs and digests. A passing check leaves the published images and
the deployed provisioner selection unchanged.
