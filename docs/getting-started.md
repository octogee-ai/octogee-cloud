# Getting started

> This guide covers the MIT-licensed Enterprise stack with bundled Mattermost
> and Gitea. For Slack or Microsoft Teams with GitHub, use the
> [connector installation](connectors.md) and [feature walkthrough](software-factory.md).

Lin has a planting calendar to build. Ada wants to review the exact change before
using it. They start in a private project. Lin opens the **OpenClaw Control UI**
on a Medium gateway, asks the project agent to write and test the calendar, and
hands Ada a Git commit she can run herself.

## Run a Medium gateway on GKE or EKS

Allow for a billable cloud installation. This walkthrough brings up the full
platform, a shared gateway for onboarding, and an isolated, on-demand Medium
gateway for Lin. Ada stays on the shared gateway and keeps her own identity.
For a local installation, see [full platform on kind](kind.md) or jump to the
[single-agent foundation](#choose-your-installation).

```text
                  Operator provisions Lin and Ada
                               |
                               v
                 Project home  [Garden Planner]
                               |
             +-----------------+------------------+
             |                                    |
      Lin / isolated Medium                Ada / shared gateway
             |                                    |
      Mattermost: /ui                         Project chat
             |                                    ^
             v                                    |
      OpenClaw Control UI                         |
      Garden Planner agent --> Gitea commit --> review + test result
```

**Size the worker for the pod and its sidecar.** The Medium gateway container
requests and limits **2 vCPU and 8 GiB RAM**. Its edge sidecar and Kubernetes
also need resources. Use one gateway per worker. The supplied
[Medium profile](examples/pod-m.json) uses an isolated cluster pod, a 50 GiB
persistent home, and a 500 GB fallback-storage setting. The latter is profile
metadata and does not provision another disk. On demand here means regular
cloud capacity that stays billable while provisioned.

| Select one deployment | On-demand worker for each gateway | Platform services |
| --- | --- | --- |
| [GKE](gke.md) | `e2-standard-4`, 4 vCPU / 16 GB. The gateway node pool scales up for Lin’s isolated pod. | GKE system pool, Cloud SQL for PostgreSQL and Cloud Storage |
| [EKS](eks.md) | `m6i.xlarge`, 4 vCPU / 16 GiB. Use two gateway workers for this exercise. | EKS system node group, RDS for PostgreSQL, S3 and EBS |

**1. Get the matching installer and images.** Start with a billing-enabled
Google Cloud project or AWS account, a model provider key, and the tools in
your provider guide. Both paths use Bash, Node.js 24, kubectl, Helm, Docker
Buildx, git, OpenSSL, and ssh-keygen. GKE also needs the Google Cloud CLI
and its GKE auth plugin. EKS needs the AWS CLI and eksctl. Install Go for the
Fleet CLI. Choose one of the two paths below to match Cloud, images and Fleet.

**Tagged release.** [Cloud v0.4.3](https://github.com/octogee-ai/octogee-cloud/releases/tag/v0.4.3)
includes Project home and the Medium profile. Its release notes and smoke tests
specify Fleet v0.8.1. Use that version here. The v0.4.3 copy of this page
lists an older CLI. From a fresh directory, run the following in Bash.

```bash
git clone --branch v0.4.3 https://github.com/octogee-ai/octogee-cloud.git
cd octogee-cloud
go install github.com/octogee-ai/octogee-fleet@v0.8.1
export PATH="${GOBIN:-$(go env GOPATH)/bin}:$PATH"
octogee-fleet --version
```

**Smoke-tested main build.** To try newer changes, sign in to GitHub CLI
(`gh auth login` if needed). Start in a fresh directory, or skip the first
two lines if you are already at the root of a clean Cloud checkout.

```bash
git clone https://github.com/octogee-ai/octogee-cloud.git
cd octogee-cloud

git fetch origin main
sha=$(gh run list -R octogee-ai/octogee-cloud --workflow=kind-smoke.yml \
  --event=workflow_run --status=success --limit=1 --json displayTitle \
  --jq '.[0].displayTitle | ltrimstr("Kind smoke at ")')
if [ -n "$sha" ] && git cat-file -e "$sha:docs/examples/pod-m.json" 2>/dev/null; then
  git checkout "$sha" && (
    fleet_commit=$(sed -n 's/^  OCTOGEE_FLEET_COMMIT: //p' .github/workflows/kind-smoke.yml)
    go install "github.com/octogee-ai/octogee-fleet@${fleet_commit:?Missing Fleet pin}"
  ) && export PATH="${GOBIN:-$(go env GOPATH)/bin}:$PATH" && octogee-fleet --version
else
  printf '%s\n' 'Wait for the Medium walkthrough build to pass Kind smoke before installing.'
fi
```

Continue only after checkout and Fleet installation succeed. The provider
installer fetches the images for your checkout. Export a supported model
provider key in the same shell.
For OpenRouter, run `read -rs OPENROUTER_API_KEY && export OPENROUTER_API_KEY`,
paste the key, and press Enter. The installer uses all supported keys exported
in that shell. [Model provider options](kind.md#model-provider-keys)

**2. Install the platform on one provider.** Use a dedicated project or
account and region for this installation. The installers create Kubernetes,
the database and storage, install Mattermost, Gitea, the Fleet controller,
platform API, gateway routing and model broker, and bootstrap service
credentials. Keep the state directory and kubeconfig the installer prints.

**GKE** — substitute your billing-enabled project ID.

```bash
gcloud auth login
export GCP_PROJECT=your-project-id GCP_REGION=us-central1 GCP_ZONE=us-central1-a
export MACHINE_TYPE=e2-standard-4 GATEWAY_MACHINE_TYPE=e2-standard-4
scripts/ops/gke-install.sh up
export FLEET_ENV=gke
export STATE="${XDG_STATE_HOME:-$HOME/.local/state}/octogee-gke/$GCP_PROJECT"
```

**EKS** — sign in to your AWS account with your normal CLI profile and select
a region with capacity for the two system workers and two gateway workers.

```bash
export AWS_REGION=us-west-2
aws sts get-caller-identity
export INSTANCE_TYPE=m6i.xlarge GATEWAY_INSTANCE_TYPE=m6i.xlarge
export SYSTEM_NODES=2 GATEWAY_NODES=2
scripts/ops/eks-install.sh up
export FLEET_ENV=eks
account=$(aws sts get-caller-identity --query Account --output text)
export STATE="${XDG_STATE_HOME:-$HOME/.local/state}/octogee-eks/$account-$AWS_REGION"
```

The examples use the default state directories. If you set a custom directory,
use the installer’s printed `STATE` instead. Verify the deployments and keep
the Admin API forwarded while using Fleet.

```bash
export OCTOGEE_FLEET_CONFIG="$STATE/fleet-config.json"
kubectl --kubeconfig="$STATE/kubeconfig" -n octogee get deployments
kubectl --kubeconfig="$STATE/kubeconfig" -n octogee port-forward svc/glm-controller 18080:8080
```

Look for ready replicas for `glm-controller`, `octogee-api`, `gateway-router`,
`llm-broker`, `mattermost`, and `octogee-gitea`. The installer’s final
output gives the state directory and connection details for this cluster.

**3. Provision the two people.** In a second terminal at the repository root,
export the same `FLEET_ENV`, `STATE`, and `OCTOGEE_FLEET_CONFIG`. Repeat the
`PATH` export from step 1 if needed. Create a shared gateway and wait for
`gateway ls` to show `shared-a` is ready.

```bash
octogee-fleet --env="$FLEET_ENV" gateway add --id=shared-a --apply
octogee-fleet --env="$FLEET_ENV" gateway ls
```

```bash
for person in lin ada; do
  octogee-fleet --env="$FLEET_ENV" user add "$person" --email="$person@example.com" --apply
  octogee-fleet --env="$FLEET_ENV" user assign "$person" --to=shared-a --apply
done
octogee-fleet --env="$FLEET_ENV" user inspect lin
octogee-fleet --env="$FLEET_ENV" user inspect ada
```

Once both users are provisioned and mounted, issue their credentials and send
each person their own chat and Git passwords privately. Reissuing changes them.
Start the browser helper with the installer’s kubeconfig.

```bash
octogee-fleet --env="$FLEET_ENV" user issue-passwords lin --apply
octogee-fleet --env="$FLEET_ENV" user issue-passwords ada --apply
node scripts/ops/project-home.mjs "$STATE/kubeconfig" octogee --openclaw
```

Keep the helper running. For this localhost walkthrough use separate browser
profiles for Lin and Ada. In each, open <http://localhost:3002/project-home/>
and sign in with that person’s Mattermost credentials. Lin creates **Garden
Planner** with slug `garden`, selects the project and adds `ada`. Ada selects
**Refresh projects**, opens Garden Planner, and sees **Member**, **Open chat**,
and **Open repository**. The [illustrated sharing steps](team-project.md#create-and-share-a-private-project)
show both roles. Teams using different computers need reachable HTTPS origins.
[Hosted settings](team-project.md#configure-a-hosted-installation)

**4. Give Lin a Medium gateway.** From a terminal with the Fleet environment
set, register the profile and move Lin. This creates the isolated gateway on
regular cloud capacity and carries Lin’s workspace across.

```bash
octogee-fleet --env="$FLEET_ENV" sizing set pod-m --file=docs/examples/pod-m.json --apply
octogee-fleet --env="$FLEET_ENV" user migrate lin --to-isolated=pod-m --apply
octogee-fleet --env="$FLEET_ENV" ops inspect OPERATION_ID
octogee-fleet --env="$FLEET_ENV" user inspect lin
```

Replace `OPERATION_ID` with the ID the migrate command prints. Continue when
the operation succeeds and Lin is mounted on the new isolated gateway. Use
**Refresh projects** to check readiness. Ada can still open the same project
and repository from her shared gateway.

## Open Garden Planner in the OpenClaw Control UI

The project agent can recall its earlier Mattermost conversations when Lin opens
a new session in the Control UI. See [Builder agent memory](builder-memory.md).

1. As **Lin**, open the project chat in Mattermost and send `/ui`. Select
   **Open your Control UI** in the private reply. The link works once. Request
   a fresh one if it expires. The isolated gateway owner can open this dashboard.
2. In the **OpenClaw Control UI**, start a new session and select Garden
   Planner’s project agent, `octogee-lin-proj-garden-coach`. Give it a task
   with a result Ada can check.

   > Create garden.mjs with a planting month for carrots, peas and spinach.
   > Write garden.test.mjs using Node’s test runner. Run node --test garden.test.mjs,
   > fix any failures, and commit both files to this project’s Git repository.
   > Tell me the commit ID and test result.

   [![OpenClaw's agent picker shows Garden Planner selected and a draft planting-calendar request in the composer.](images/openclaw-garden-planner.png)](images/openclaw-garden-planner.png)

   The screenshot shows the pinned OpenClaw UI with example accounts and a
   draft prompt. Select the send arrow to run your own request.

3. Lin copies the commit ID and test result into the project’s Mattermost
   channel. As **Ada**, open **Open repository**, sign in to Gitea as
   `ws-ada`, change the issued password at first sign-in, and inspect that
   commit’s diff. Clone and run the same test independently using the
   [review commands](team-project.md#review-the-first-commit), then post the
   result in the project channel.

The handoff is complete when Lin sees the agent’s result in OpenClaw and Ada
can identify the same tested commit in Git and chat. For an evaluation, export
the work you want to keep and follow your provider’s teardown guide when
finished. Teardown deletes the installation and its data. [GKE teardown](gke.md#remove-everything)
· [EKS teardown](eks.md#remove-everything)

## Choose your installation

The walkthrough below installs the single-agent local foundation. For a different
installation, choose a guide from the table.

| Installation | Use it to | Guide |
| --- | --- | --- |
| Local foundation | Talk to an agent and explore chat and Git | Continue below |
| Full platform on kind | Manage users, shared gateways, and model access | [Full platform guide](kind.md) |
| Full platform on GKE or EKS | Manage a fleet with cloud databases and storage | [GKE guide](gke.md) or [EKS guide](eks.md) |
| Production deployment | Plan ingress, regional capacity, upgrades, and recovery | [Production guide](production.md) |
| Cloud foundation on GKE or EKS | Run chat, Git, and one gateway with managed databases and storage | [Cloud guide](running-in-the-cloud.md) |

Both local installations use kind, which runs Kubernetes in Docker. The
foundation installer is `install.sh`. The full platform installer is
`scripts/ops/kind-install.sh`; it adds the fleet controller, platform API, and
model broker. Each guide lists its requirements and verification status.

To contribute without installing a cluster, start with
[Contributing](../CONTRIBUTING.md).

## What you need to sign up for

The installer creates the chat, Git, database, and storage services. Bring a
model provider API key so the agent can reply.

### Model access

Choose a provider you already use, or create an API key with one below.
Provider billing and model availability apply to calls made by your agents.

| Provider | Export the key as | Installation |
| --- | --- | --- |
| [OpenAI](https://platform.openai.com/api-keys) | `OPENAI_API_KEY` | Foundation and full platform |
| [Anthropic](https://platform.claude.com/settings/keys) | `ANTHROPIC_API_KEY` | Foundation and full platform |
| [OpenRouter](https://openrouter.ai/keys) | `OPENROUTER_API_KEY` | Foundation and full platform |
| [Google Gemini](https://aistudio.google.com/apikey) | `GEMINI_API_KEY` | Foundation |

This walkthrough uses [Meta Muse Ember through OpenRouter](https://openrouter.ai/meta/muse-ember)
with maximum reasoning. Enter your OpenRouter key before running the installer:

```bash
read -rs OPENROUTER_API_KEY && export OPENROUTER_API_KEY
export AGENT_MODEL=openrouter/meta/muse-ember
export AGENT_THINKING=max
```

Paste the key and press Enter. The input stays hidden and the key stays out of
shell history. `AGENT_MODEL` selects the model and `AGENT_THINKING` selects its
reasoning level. For another provider, use its key from the table and its
OpenClaw model ID, or omit these two settings to use the installer's defaults.
The installer copies supported keys exported in that terminal into the cluster.
Export only the keys you want it to use.

For Gemini, review the provider's
[model pricing and data-use terms](https://aistudio.google.com/docs/pricing)
when choosing between free and paid access. The full platform's
[model provider guide](kind.md#model-provider-keys) explains its model selection.

### Cloud hosting

For Google Cloud or AWS, use a cloud account with billing enabled, permission
to create the resources in the [cloud guide](running-in-the-cloud.md), and a
domain whose DNS records you can manage. Supply an email address for
certificate notices.

Cloud charges cover the cluster, virtual machines, database, storage, and
networking while resources exist. Check your provider's pricing and set a
budget before installation. The cloud guide includes sizing and removal steps.

### To manage gateways with `octogee-fleet`

The stock kind, GKE and EKS installers write a Fleet configuration that uses
a generated operator key. Set `OCTOGEE_FLEET_CONFIG` to the printed path in
your operator shell. Users sign into Project home with their Mattermost accounts.
The single-agent foundation below can be run without installing Fleet.
[Operator setup](kind.md#operate-the-fleet) · [Fleet CLI](https://github.com/octogee-ai/octogee-fleet)

## Install

For the single-agent foundation, use a terminal on macOS or Linux, or WSL2
on Windows. **If you already have a Cloud checkout**, run the installer
from its root and skip the download. The installer uses that checkout.

**For a fresh install**, download the installer into an empty directory
outside any checkout. Review it before running it.

```bash
curl -fsSLo install.sh https://raw.githubusercontent.com/octogee-ai/octogee-cloud/main/install.sh
cat install.sh
```

From either location, check prerequisites without installing anything.

```bash
bash install.sh --target=enterprise-local --check-only
```

Once the checks pass, start the installer. It shows what it will create
and asks for confirmation.

```bash
bash install.sh --target=enterprise-local
```

For an unattended install, use this command instead of the interactive one.

```bash
bash install.sh --target=enterprise-local --yes --no-prompt
```

Run the remaining `deploy/` commands from the checkout printed by the
installer. If you downloaded the installer and used the default location,
run `cd ~/octogee-cloud` first.

| Your machine | Where to run the installer |
| --- | --- |
| macOS | Any terminal, with Docker Desktop running |
| Linux, including Omarchy and other Arch systems | Any terminal, with Docker Engine running |
| Windows | Inside WSL2, not PowerShell or Git Bash |

[Requirements](requirements.md) lists the tools. The installer gives you the
install command for each one on your system.

### Windows

1. In PowerShell as Administrator, run `wsl --install`, then restart.
2. Install Docker Desktop. Under **Settings > Resources > WSL integration**,
   turn on your Ubuntu distribution.
3. Open Ubuntu and run the install command there.

Keep the checkout in your Linux home folder, which is the default. Files under
`/mnt/c` are slow and lose their permissions.

## Use it

The local install takes five to ten minutes the first time, mostly downloading
images. When it finishes:

1. Open <http://chat.localhost:8088>.
2. Sign in as `platformadmin`. Get the password from your checkout:

   ```bash
   ./deploy/local/credentials.sh
   ```

3. Send a direct message to `@agent`.

You can also invite `@agent` to a channel and mention it in a message:

[![Mattermost conversation with a real Muse Ember reply](images/mattermost-chat.png)](images/mattermost-chat.png)

This conversation was captured on the GKE foundation installation. Click the
image to view it at full size.

The installer lists exported model keys before you confirm and copies them
into the cluster. To update the key or model, run the recipe again:

```bash
read -rs OPENROUTER_API_KEY && export OPENROUTER_API_KEY
export AGENT_MODEL=openrouter/meta/muse-ember
export AGENT_THINKING=max
./deploy/local/up.sh
```

Without `AGENT_MODEL`, the installer selects a default model from the first
available key in this order: Anthropic, OpenAI, Gemini, OpenRouter.

Git is at <http://git.localhost:8088> with the same username and password.

To open the OpenClaw Control UI, start a port-forward and go to
<http://localhost:18789>. The gateway token is in the output of
`credentials.sh`.

```bash
kubectl --kubeconfig ~/.kube/octogee-cloud-local -n octogee-cloud-local port-forward deploy/gateway 18789
```

Use another local port if `18789` is already in use, for example
`18790:18789`, and open `http://localhost:18790`. You can share that local link
in Mattermost with someone running the same port-forward. Each browser signs
in with the gateway token; keep the token out of chat messages and screenshots.

[![The same Mattermost conversation in OpenClaw, with Muse Ember and Maximum reasoning selected](images/openclaw-control-ui.png)](images/openclaw-control-ui.png)

The foundation Control UI, opened from a link in Mattermost through a local
port-forward to the GKE gateway. The fleet's isolated-gateway `/ui` command is
a separate flow described in the [full platform guide](kind.md).

Everything runs inside a kind cluster with its own kubeconfig at
`~/.kube/octogee-cloud-local`. The installer does not change your current
Kubernetes context. Only localhost can reach the ports.

Check the install at any time:

```bash
./deploy/local/check.sh
```

## Run the foundation in the cloud

[Running the foundation in the cloud](running-in-the-cloud.md) covers GKE and
EKS with managed PostgreSQL and object storage. It installs the same foundation
as the local install, not the full platform.

## Work on the code

[Contributing](../CONTRIBUTING.md) covers checkout setup, Node.js 24, package
checks, and pull requests. [AGENTS.md](../AGENTS.md) maps the packages and their
engineering conventions.

## Remove it

This deletes the local cluster and all of its data.

```bash
./deploy/local/down.sh
```
