# Build and review a change with a teammate

Lin owns a private project. Ada reviews the agent’s change. Each uses their own
Mattermost and Gitea accounts. At the end Ada can point to the reviewed commit
and reopen it after the operator moves Lin to another gateway.

## Install and provision two people

Use the **full platform** on [kind](kind.md), [GKE](gke.md), or [EKS](eks.md).
Project home ships in the platform API image built from this checkout. Cloud
v0.3.0 predates this feature. For an unreleased checkout, follow the kind
guide’s build-from-source path. For a released version, use its matching guide
and Fleet CLI. The smaller foundation installer runs a single stock gateway.

Follow your install guide through adding a shared gateway and opening the Admin
API port-forward. On a new kind install, set the environment and namespace as
shown. On GKE or EKS use the environment alias from your Fleet configuration,
the namespace `octogee`, and the kubeconfig for that installation.

```bash
export FLEET_ENV=kind
export NS=octogee-local
for person in lin ada; do
  octogee-fleet --env="$FLEET_ENV" user add "$person" --email="$person@example.com" --apply
  octogee-fleet --env="$FLEET_ENV" user assign "$person" --to=shared-a --apply
  octogee-fleet --env="$FLEET_ENV" user inspect "$person"
done
```

Use existing accounts if you have them. Once each account shows provisioning
complete and mounted, issue credentials to each person privately. Issuing
passwords again replaces their current passwords.

```bash
octogee-fleet --env="$FLEET_ENV" user issue-passwords lin --apply
octogee-fleet --env="$FLEET_ENV" user issue-passwords ada --apply
```

For a local evaluation, start one command in another terminal with the
installer's `STATE` directory and the namespace from above. It forwards the
API, chat, and Git ports to loopback and prints the Project home URL when
all three are listening. Ctrl-C closes the forwards. Stop any previous
port-forwards on ports 3001, 8065, or 3000 first.

```bash
node scripts/ops/project-home.mjs "$STATE/kubeconfig" "$NS"
```

Use separate browser profiles for Lin and Ada on one machine. For a team on
different machines, configure HTTPS origins as described below and give each
person the Project home URL.

## Build together

1. **Lin** opens <http://localhost:3001/project-home/> and signs in with the
   issued chat account. Create a project named **Garden Planner** with the slug
   `garden`. Select `lin/garden` and add the existing teammate `ada`.
2. **Ada** signs in to Project home in her own browser profile. Open Lin’s
   `garden` project and follow its chat and repository links. Sign in to
   Mattermost as `ada` and Gitea as `ws-ada`; Gitea prompts for a new password
   on the first sign-in. Ada can participate in the channel and read the
   repository. Lin manages membership.
3. **Lin** waits for the project agent to be ready, then asks it in the project
   channel to create `garden.mjs`, exporting a function that maps the names of
   three vegetables to planting months, plus a `garden.test.mjs` test using
   Node’s built-in test runner. Ask it to save both files in the project.
4. **Ada** opens the commit in Gitea, inspects the diff, then clones the
   repository using the HTTP URL visible to her browser (on kind, use the
   localhost URL below). Enter the new Gitea password at the prompt. With
   Node.js installed, run the check in the checkout.

   ```bash
   git clone http://ws-ada@localhost:3000/lin/garden.git
   cd garden
   git log -1 --oneline
   node --test garden.test.mjs
   git rev-parse HEAD
   ```

5. **Ada** posts the reviewed commit ID and test result in the project channel.
   If a check fails, ask for a fix there, pull the next commit, and repeat
   the review. On a shared gateway the check runs in Ada’s own checkout.
   An isolated gateway gives Lin’s agent shell access to run checks itself.

## Verify the same work after a move

On amd64 kind or a supported cloud cluster, use the pod sizing profile from
[An isolated gateway](kind.md#an-isolated-gateway). Apple Silicon kind can run
the shared project exercise; the isolated image needs an amd64 node.

```bash
octogee-fleet --env="$FLEET_ENV" user migrate lin --to-isolated=pod-s --apply
octogee-fleet --env="$FLEET_ENV" ops inspect <operation-id>
```

Wait for the operation to succeed. **Ada** reopens the same project, finds her
review in chat, and opens the same commit in Gitea. **Lin** asks the project
agent to run the same test and report the result in that channel. If Control UI
access is enabled, the isolated owner can use `/ui` in Mattermost.

## Use the same API from your own client

Use a [platform user bearer token](kind.md#call-the-platform-api-as-a-user).
The reference client uses these requests:

| Request | Result |
| --- | --- |
| `GET /api/project-home` | The caller’s workspace and owned or joined projects. Each project includes its role, setup status, agent readiness and available chat and repository links. |
| `POST /api/projects` with `{"name":"Garden Planner","slug":"garden"}` | Creates a private project for the caller. |
| `POST /api/projects/lin/garden/members` with `{"slug":"ada"}` | Adds the provisioned teammate to the project channel and grants read access to the repository. Only the project owner can add someone. Repeating the same grant is safe. |
| `DELETE /api/projects/lin/garden/members/<platform-uid>` | The owner removes a teammate by their platform UID. A member can also use `POST /api/projects/lin/garden/leave`. |

Mattermost requires team membership to enter the private project channel. While
Ada is on Lin’s team, she can also discover and join its public channels. Use
private channels for conversations restricted to a project. When Ada leaves
her last project on that team, Cloud removes the team access it added for her.
Pre-existing team membership and independently granted access are preserved.

Use `agentReady` to tell someone when to message the agent. The channel and Git
repository can be available earlier. Only use links present in the response.

## Configure a hosted installation

The stock kind, GKE, and EKS walkthroughs enable Project home for localhost
evaluation. To enable it in your own Helm values, expose the platform API,
Mattermost, and Gitea on HTTPS origins reachable by team members. Keep
`MM_INTERNAL_URL` pointing at the Mattermost service the platform trusts.
Configure the external URLs in Mattermost and Gitea to match the public origins.

```yaml
octogee-api:
  env:
    PROJECT_HOME_ENABLED: "true"
    API_PUBLIC_URL: https://api.example.org
    MM_PUBLIC_URL: https://chat.example.org
    GITEA_PUBLIC_URL: https://git.example.org
```

Open `/project-home/` on the API origin. This opt-in enables the stock
owner-to-teammate membership action. Products that implement their own
invitation policy can leave it disabled. Project home uses the user's
Mattermost identity for platform requests. Fleet operator credentials belong
with the operator.
