# Build and review a change with a teammate

> This guide covers the MIT-licensed Enterprise stack with bundled Mattermost
> and Gitea. For Slack or Microsoft Teams with GitHub, use the
> [connector installation](connectors.md) and [feature walkthrough](software-factory.md).

Create a private project, open its chat and Git repository with a teammate,
and review a commit together. In this walkthrough Lin owns **Garden Planner**
and Ada reviews the work. Each uses their own account.

Already have a provisioned account and a Project home URL?
[Create and share a private project](#create-and-share-a-private-project).

## Set up two accounts

The operator runs this setup on the full platform. For local evaluation,
install [the full platform on kind](kind.md#install) and
[bring up a shared gateway](kind.md#operate-the-fleet). To install on [GKE](gke.md) or [EKS](eks.md), use a checkout with
published images that include Project home and follow its matching guide.

In the terminal with `OCTOGEE_FLEET_CONFIG` set, use the Fleet environment
alias for your installation. Skip `user add` for existing accounts. With the
default kind environment:

```bash
export FLEET_ENV=kind
for person in lin ada; do
  octogee-fleet --env="$FLEET_ENV" user add "$person" --email="$person@example.com" --apply
  octogee-fleet --env="$FLEET_ENV" user assign "$person" --to=shared-a --apply
done
octogee-fleet --env="$FLEET_ENV" user inspect lin
octogee-fleet --env="$FLEET_ENV" user inspect ada
```

Once `user inspect` shows each account’s provisioning is `complete` and it is
mounted on `shared-a`, issue their passwords if they need them.

```bash
octogee-fleet --env="$FLEET_ENV" user issue-passwords lin --apply
octogee-fleet --env="$FLEET_ENV" user issue-passwords ada --apply
```

Send each person the Project home URL and their own chat and Git credentials
privately. The command prints the passwords once. Running it again replaces
both. Keep the Fleet configuration, operator key, and model provider key with
the operator.

### Open Project home

For local kind, follow [the port-forward setup](kind.md#sign-in-to-project-home).
For a localhost evaluation on GKE or EKS, open a separate terminal, set
`STATE` to the directory printed by your installer, and run:

```bash
node scripts/ops/project-home.mjs "$STATE/kubeconfig" octogee
```

When the helper prints its ready message, open
[Project home on localhost](http://localhost:3001/project-home/). Leave the
helper running while you work. Use separate browser profiles for Lin and Ada
on one machine. For people on different machines, give them
[a shared HTTPS URL](#configure-a-hosted-installation) they can reach.

## Create and share a private project

1. **Lin** opens Project home and signs in with the Mattermost username and
   password the operator issued. Project home uses Mattermost for end-user
   authentication. It needs no Firebase sign-in or Fleet credentials.
2. Under **Create a project**, enter **Garden Planner** for its name and
   `garden` for its slug. Select the project and use **Refresh projects** if
   it is still being set up. Once ready, enter `ada` under **Add a teammate**
   and select **Add teammate**. The page confirms **Teammate added to Garden
   Planner.**
3. **Ada** signs in with her own Mattermost account and selects **Refresh
   projects** if she was already signed in. **Garden Planner** now appears
   with the **Member** role. Select **Open chat** to participate and **Open
   repository** to read the code. Sign in as `ada` in Mattermost and as
   `ws-ada` in Gitea. Gitea asks her to set a new password at first sign-in.
   Lin retains control of project membership.

[![Lin’s owner view confirms the teammate was added to Garden Planner](images/project-home-owner.png)](images/project-home-owner.png)

[![Ada sees the Member role and links to chat and the repository in Lin’s Garden Planner project](images/project-home-teammate.png)](images/project-home-teammate.png)

The first shared setup is complete when Lin sees the add confirmation and Ada
can open both links in her own browser session. If Project home returns 404,
have the operator check that the API image includes Project home and that
`PROJECT_HOME_ENABLED` is set to `true`.

## Review the first commit

1. **Lin** waits for Project home to indicate that the agent can be messaged.
   In the project’s chat, ask the agent to create `garden.mjs`, exporting a
   function that maps three vegetables to planting months, and
   `garden.test.mjs` using Node’s built-in test runner. Ask it to commit both
   files and post the commit ID in the channel.
2. **Ada** opens that commit in Gitea and reviews the diff. Clone the repository
   and check out the reviewed revision. On kind, use the URL below. Replace
   `COMMIT_ID` with the commit ID from chat, and enter the new Gitea password
   when Git prompts. Use Node.js 24 for the test.

   ```bash
   git clone http://ws-ada@localhost:3000/lin/garden.git
   cd garden
   git switch --detach COMMIT_ID
   node --test garden.test.mjs
   git rev-parse HEAD
   ```

3. **Ada** posts the tested commit ID and test result in the project channel.
   If a test fails, ask the agent for a fix and check out the new commit. On a
   shared gateway, Ada runs the check in her own checkout. An isolated gateway
   gives Lin’s agent shell access to run it too.

## Verify the same work after a move

After the first review, the operator can verify that project access stays the
same across a gateway move. On amd64 kind or a supported cloud cluster, first
register the `pod-s` sizing profile as shown in
[An isolated gateway](kind.md#an-isolated-gateway). On Apple Silicon kind, stop
after the shared project exercise. The isolated image needs an amd64 node.

```bash
octogee-fleet --env="$FLEET_ENV" user migrate lin --to-isolated=pod-s --apply
octogee-fleet --env="$FLEET_ENV" ops inspect OPERATION_ID
```

Replace `OPERATION_ID` with the ID printed by the migration and wait for it to
succeed. **Ada** reopens the same project, finds her review in chat, and opens
the same commit in Gitea. **Lin** asks the project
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

For the OpenClaw Control UI, the API hostname must serve two backends. Route
`/g/` (including WebSocket upgrades) to `gateway-router`, and route
`/project-home/` and `/api/` to `octogee-api`. Keep the browser's original
origin on those requests. The localhost walkthrough uses separate ports to
reach the same services. [Production ingress](production.md#configure-the-public-edge)
· [Medium gateway walkthrough](getting-started.md#open-garden-planner-in-the-openclaw-control-ui)

```yaml
mattermost:
  siteUrl: https://chat.example.org
gitea:
  gitea:
    config:
      server:
        ROOT_URL: https://git.example.org/
octogee-api:
  env:
    PROJECT_HOME_ENABLED: "true"
    API_PUBLIC_URL: https://api.example.org
    MM_PUBLIC_URL: https://chat.example.org
    GITEA_PUBLIC_URL: https://git.example.org
```

On a custom ingress, send `/project-home/` to the same platform API service
as `/api/project-home`. Open `/project-home/` on the API origin. Products that
implement their own invitation policy can leave the stock membership action
disabled.
