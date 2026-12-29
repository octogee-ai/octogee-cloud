# The full platform on GKE

This guide installs the whole platform in one Google Cloud project, from an
empty project to an agent that replies in Mattermost. It uses only what this
repository publishes: the images Build main pushes to GitHub's container
registry, the Helm chart in `charts/octogee`, and the
[octogee-fleet](https://github.com/octogee-ai/octogee-fleet) command line. One
script, `scripts/ops/gke-install.sh`, creates the cloud resources and installs
the chart. For the same platform on your own machine, see
[The full platform on kind](kind.md).

The project runs:

- a zonal GKE Standard cluster with private nodes, Dataplane V2 network
  policies and Workload Identity, and a second node pool that runs gateways
  under GKE Sandbox (gVisor);
- Cloud SQL for PostgreSQL 16, on a private address that takes encrypted
  connections only, for platform state, Mattermost, Gitea and the agent stores;
- two Cloud Storage buckets, reached through Cloud Storage's S3 interface, as
  the blob store;
- Cloud NAT, so the private nodes reach GitHub's container registry and the
  model providers;
- in the cluster: Mattermost, Gitea, the fleet controller with its Admin API,
  the gateway edge, the platform API, the LLM broker, and the gateways you add.

Nothing is exposed to the internet. kubectl reaches the cluster's control plane
through its DNS endpoint, which checks your Google Cloud credentials, so the
script sets no authorized networks. You reach Mattermost, Gitea and the Admin
API through `kubectl port-forward`, as on kind. The OpenClaw Control UI uses
the gateway router on the API origin.

Every connection to Cloud SQL is encrypted, but no client verifies the server's
certificate: Mattermost and Gitea connect with `sslmode=require`, the platform
with `require`, and the agent stores with `no-verify`. Something that could
answer on the database's private address inside the network could stand in for
it. Giving each client Cloud SQL's server CA to verify against would close
that; the platform already takes `verify-full` with a CA, but this install does
not set it up yet.

## What you need

- A Google Cloud project with billing on, and an account that is an owner of
  it. The script creates everything inside that one project.
- The Google Cloud CLI with `gke-gcloud-auth-plugin`, kubectl, Helm (tested
  with Helm 4.3), Docker (only `docker buildx imagetools`, to read image
  digests), Node.js 24, openssl, ssh-keygen and git. The smoke-tested main
  path also uses GitHub CLI (`gh`).
- Go, to install `octogee-fleet` and sign its tokens.
- A model provider key. OpenRouter is recommended;
  [Model provider keys](kind.md#model-provider-keys) says where to get each one
  and which models it gives agents.

These are billable resources that run until you remove them. With the defaults
below, the cluster runs two to five on-demand `e2-standard-4` nodes. The
platform uses one or two system nodes. The gateway pool keeps one node warm
and grows to three nodes as gateways need them. Add the `db-custom-1-3840`
database, Cloud NAT and the cluster's management fee, and check current list
prices before you start.

## Install

Sign in, then clone the repository and work from its root:

```bash
gcloud auth login
```

```bash
git clone https://github.com/octogee-ai/octogee-cloud.git && cd octogee-cloud
```

Name your project and export your model provider key. `read -s` keeps the key
out of your shell history:

```bash
export GCP_PROJECT=your-project-id
```

```bash
read -rs OPENROUTER_API_KEY && export OPENROUTER_API_KEY
```

The script stores every provider key exported in its environment:
`OPENROUTER_API_KEY`, `OPENAI_API_KEY` and `ANTHROPIC_API_KEY`. Unset any you
do not mean to give the cluster before you run it.

Choose a checkout before starting the installer. For the Medium gateway
and OpenClaw UI, [Cloud v0.4.3](https://github.com/octogee-ai/octogee-cloud/releases/tag/v0.4.3)
includes Project home and the Medium profile. Its smoke tests use Fleet v0.6.0.

```bash
git checkout v0.4.3
```

For newer changes, select a [smoke-tested main build](getting-started.md#run-a-medium-gateway-on-gke-or-eks)
instead. In either case, run the installer from the selected checkout so
the chart and published images match.

```bash
scripts/ops/gke-install.sh up
```

If your commit has no images, the script stops before it creates anything and
says so.

A first run takes about 20 minutes, most of it the cluster and the database.
The script:

1. checks for a model provider key, exported or stored in the cluster;
2. reads the `linux/amd64` digest of each image published for the commit,
   from `ghcr.io/octogee-ai/octogee-cloud`;
3. enables the Compute, Kubernetes Engine, Cloud SQL, Service Networking,
   Cloud Storage and IAM APIs;
4. creates the network `octogee` with Cloud NAT and a private services range
   for Cloud SQL;
5. creates the cluster `octogee` in `GCP_ZONE` with one system node, and the
   node pool `gateways`, which runs pods under gVisor;
6. creates the Cloud SQL instance `octogee`, private address only, encrypted
   connections only;
7. creates the buckets `<project>-octogee-assets` and
   `<project>-octogee-workspaces`, the service account `octogee-blob-store`
   with access to those two buckets only (their objects, and reading each
   bucket's settings), and an HMAC key for it;
8. generates every secret, as on kind, and stores each provider key you
   exported in a Secret of its own;
9. creates the databases and their accounts;
10. installs the Helm chart with `scripts/ops/gke/values.yaml` and the
    project's own addresses;
11. points agents at models of a provider whose key it stores;
12. creates the Mattermost and Gitea admins, their tokens, the `octogee` team
    and the `octogee` organization;
13. restarts the platform so it reads those tokens and keys.

Run it again at any time; each step checks what exists. The script keeps its
state in `~/.local/state/octogee-gke/<project>`: the kubeconfig, the generated
secrets and the image digests. Set `OCTOGEE_GKE_STATE` to keep it elsewhere.

| Setting | Default | Effect |
| --- | --- | --- |
| `GCP_PROJECT` | none | The project to install into. Required. |
| `GCP_REGION` | `us-central1` | Region of the network, NAT, database and buckets. |
| `GCP_ZONE` | `<region>-a` | Zone of the cluster and the database. |
| `MACHINE_TYPE` | `e2-standard-4` | System nodes. |
| `GATEWAY_MACHINE_TYPE` | `e2-standard-4` | Machine type for the on-demand gVisor pool when the installer creates it. The default fits a medium gateway pod. |
| `SQL_TIER` | `db-custom-1-3840` | Cloud SQL machine. |

| Flag | Effect |
| --- | --- |
| `--sha=<sha>` | Install the images published for this full commit SHA. The default is the checkout's commit. |
| `--manifest=<file>` | Take the image digests from an extracted Build main `image-manifest-<sha>` artifact instead of the registry. |

## Operate the fleet

Install the command line:

```bash
fleet_commit=$(sed -n 's/^  OCTOGEE_FLEET_COMMIT: //p' .github/workflows/kind-smoke.yml)
go install "github.com/octogee-ai/octogee-fleet@${fleet_commit:?Missing Fleet pin}"
```

Run this from the selected Cloud checkout. It installs the exact Fleet
commit used by that checkout’s kind smoke tests. If the shell cannot find
`octogee-fleet`, add Go’s binary directory (usually `~/go/bin`) to your
`PATH`. Check the installed version with `octogee-fleet --version`.

`up` ends by printing the variables to set in every terminal you use for the
cluster, and the port-forward the command line needs. With the default
location they are:

```bash
export STATE=~/.local/state/octogee-gke/$GCP_PROJECT
export OCTOGEE_FLEET_CONFIG="$STATE/fleet-config.json"
```

The command line signs in with the operator key the script generated. It runs
`core/go/cmd/operator-token` from this checkout with Go. If an older install still
names `operator-token.mjs`, run `scripts/ops/gke-install.sh status` to update its
configuration. Keep the Admin API forwarded
in a second terminal. The fleet controller serves it, and its Service is named
`glm-controller`, a [name from before the rename](legacy-names.md#storage-and-images):

```bash
kubectl --kubeconfig="$STATE/kubeconfig" -n octogee port-forward svc/glm-controller 18080:8080
```

Then add a shared gateway, a user, and place the user:

```bash
octogee-fleet --env=gke gateway add --id=shared-a --apply
octogee-fleet --env=gke gateway ls
octogee-fleet --env=gke user add lin --email=lin@example.com --apply
octogee-fleet --env=gke user assign lin --to=shared-a --apply
octogee-fleet --env=gke user inspect lin
```

Everything from [Users](kind.md#users) onward in the kind guide applies here,
with `--env=gke`, namespace `octogee` and the kubeconfig in `$STATE`.

## Open Project home

Once `user inspect lin` shows Lin is provisioned and mounted, issue Lin’s
passwords. Give Lin the chat and Git credentials privately. Reissuing them
changes the passwords.

```bash
octogee-fleet --env=gke user issue-passwords lin --apply
```

For a local preview of a build with Project home, open the browser services
from the repository root in a second terminal. Keep it running.

```bash
node scripts/ops/project-home.mjs "$STATE/kubeconfig" octogee --openclaw
```

Open <http://localhost:3002/project-home/> and sign in with Lin’s Mattermost
credentials. Lin can now create a private project. To bring in a second person,
follow [Build with a teammate](team-project.md). For colleagues on other
machines, use the [hosted installation settings](team-project.md#configure-a-hosted-installation).

## Talk to the agent

The same helper opens Mattermost at <http://localhost:8065>. Sign in as Lin.
Open the Coach channel (`lin-coach`) and send a message. The agent answers in
the channel, usually within a few seconds.

## A project

If you created Garden Planner in Project home, open its channel and repository
from the project card. To create it from an API client instead, use the same
browser helper, which exposes the platform API on port 3002.

Take a Mattermost session token for `lin` as in
[Call the platform API as a user](kind.md#call-the-platform-api-as-a-user),
then create the project:

```bash
curl -sS -H "authorization: Bearer $MM_TOKEN" -H 'content-type: application/json' \
  -d '{"name":"Garden Planner","slug":"garden","tagline":"Plan a vegetable garden"}' \
  http://localhost:3002/api/projects
```

The project's channel is `Garden Planner` (`lin-proj-garden-general`), and
the repository is `lin/garden`. Select **Refresh projects** in Project home.
Once the agent is ready, ask it in the channel to write `plan.md` with three
vegetables to plant. The gateway saves the project to Gitea every 30 seconds.
The browser helper already forwards Gitea to port 3000.

Gitea refuses the issued git password until it is changed. Sign in once at
<http://localhost:3000> as `ws-lin` with that password and set a new one, then
clone the repository with the new password:

```bash
git clone http://localhost:3000/lin/garden.git && git -C garden log --oneline
```

## An isolated gateway

Use the on-demand `gateways` pool for a medium isolated pod. It is the same
gVisor pool that serves shared gateways. Keep the default `e2-standard-4`,
or set `GATEWAY_MACHINE_TYPE=e2-standard-4` before the first install. Rerunning
the installer reuses an existing pool and does not change its node type.
Check its settings with your cluster zone:

```bash
gcloud container node-pools describe gateways --project "$GCP_PROJECT" \
  --cluster octogee --zone "${GCP_ZONE:-${GCP_REGION:-us-central1}-a}" \
  --format='yaml(config.machineType,config.spot,config.preemptible,config.sandboxConfig,autoscaling)'
```

The installer creates standard on-demand nodes with gVisor, with no Spot or
preemptible option. `e2-standard-4` provides four vCPUs and 16 GB of memory.
A tier `m` gateway container requests 2 vCPUs and 8 GiB. Its edge adds
100m CPU, 64 MiB of memory, and 1 GiB of ephemeral storage, for a pod total
request of 2.1 vCPUs, 8 GiB plus 64 MiB of memory, and 6 GiB of ephemeral
storage before node and sandbox overhead. A two-vCPU node cannot fit the pod,
even before GKE reserves capacity for its system components. Check allocatable
capacity and existing system workload requests with `kubectl describe node`
if you select a different shape. On an Autopilot cluster without bursting
support, GKE sets each memory limit to its request, so raise the edge's memory
request there rather than rely on its 512 MiB limit.
[Compute Engine E2 machine types](https://docs.cloud.google.com/compute/docs/general-purpose-machines#e2_machine_types) ·
[GKE node reservations](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/plan-node-sizes#gke_resource_reservations) ·
[GKE Sandbox overhead](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/sandbox-pods)

The gateway chart schedules one gateway pod per node. A shared gateway
defaults to the same medium container tier, so budget a second gateway node
for the isolated pod while the shared gateway is still running. The reference
pool can grow from one to three nodes.

Register the [medium pod profile](examples/pod-m.json) from this checkout and
move Lin to a new isolated gateway:

```bash
octogee-fleet --env=gke sizing set pod-m --file=docs/examples/pod-m.json --apply
octogee-fleet --env=gke user migrate lin --to-isolated=pod-m --apply
octogee-fleet --env=gke ops inspect OPERATION_ID
```

The isolated gateway runs as a Kubernetes pod with a persistent 50 GiB
home claim. OpenClaw Control UI is available in the browser. The profile also
carries a 500 GB fallback storage setting for product integrations. Its stock
home claim size comes from `homeSizeGiB`.

Use the operation ID printed by the migration and wait for it to succeed.
`user inspect lin` then shows Lin on the isolated gateway. Sign in to
Mattermost as Lin and ask the agent for another change in the same project
channel. Then [open Garden Planner in the OpenClaw Control UI](getting-started.md#open-garden-planner-in-the-openclaw-control-ui)
as Lin. The gateway router must serve the `/g/` path on the configured API
origin for the dashboard and its WebSocket connection.

Return the user with `user migrate lin --to=shared-a --apply`. Wait for the
return to succeed, then retire the isolated gateway with
`gateway retire GATEWAY_ID --apply`. Find its ID in the original move's
`ops inspect` output.

## Install limits

- **Changing a gateway's settings.** The fleet controller applies
  `glm-controller.gatewayValues` when it renders a gateway's release, so a
  change reaches only gateways added after it. Restarting the controller or
  the gateway does not apply it. Add a new shared gateway, move its users to
  it and retire the old one.
- **Builds and deploys.** `builds ls`, `gateway deploy` and `gateway add
  --sha` need immutable build manifests, which this install does not provide,
  and the Admin API refuses them. Every gateway runs the platform's build:
  the one `up --sha` installed.
- **Logs.** `octogee-fleet logs` is not configured here; read gateway logs
  with `kubectl logs`.

## Remove everything

```bash
scripts/ops/gke-install.sh down
```

This deletes the namespace, the cluster, the disks that it made for its
volumes, the database, both buckets, the blob store service account and its
keys, the network and its NAT, and the state directory. The data goes with
them. Cloud SQL can keep the network's service networking connection in use
long after the database is deleted. When Service Networking reports that,
`down` removes the network's own side of the peering and goes on to delete the
address range, the router and the network; any other error stops it at once
with the gcloud error. The state directory goes last, after `down` has looked
up every resource again and found none. A stopped `down` lists what is left and
keeps the state directory. Run it again; it skips what is already gone. A
volume with reclaim policy `Retain`, a disk that you bound to a volume yourself
and a volume of another storage driver are kept: `down` does not delete them,
and lists them at the end, because they can still cost money. A volume that you
bound with policy `Delete` can go with its claim, as Kubernetes does with any
such volume.

If the cluster no longer answers, `down` stops, because it cannot list the
volumes. Delete the cluster yourself:

```bash
gcloud container clusters delete octogee --project "$GCP_PROJECT" --zone "${GCP_ZONE:-${GCP_REGION:-us-central1}-a}"
```

Then run `down` again, and check for leftover disks.

If the project exists only for the
platform, deleting the project removes everything at once:

```bash
gcloud projects delete "$GCP_PROJECT"
```
