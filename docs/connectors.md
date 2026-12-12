# Connect OpenClaw to a repository and a team

Use this path on a Linux, macOS or WSL2 Docker host. Each installation
runs a single upstream OpenClaw gateway for one team, one chat channel and
one nonempty GitHub.com repository. Budget for model calls. The first build
downloads the pinned Node base image, OpenClaw and both channel plugins.
Only the selected channel runs.

## Decide who belongs in the room

Everyone who can prompt the bot has the same file tools. Everyone who can
read its replies can see material from the repository. Use one trusted
group, a repository without secrets and a model provider approved to process
that code. Review the repository's instructions, CI triggers and access
policy first. Start with a test repository if a push can deploy code.

This install uses a local Docker daemon, Node.js 24, Bash and Git. Run it
as a non-root Docker user on a host you control. Docker administrators can
inspect the container environment. Treat them as operators with access to
the chat and model credentials.

## Set up the host

Clone the source and run the following from the checkout in Bash. Replace
the repository slug. Inject secrets from a secret manager, or use the
hidden prompts for a short pilot.

```bash
git clone https://github.com/octogee-ai/octogee-cloud.git
cd octogee-cloud
export GITHUB_REPO=your-org/orders
export OCTOGEE_HOME="$HOME/.octogee-cloud"
read -r -s -p 'GitHub read token: ' GITHUB_TOKEN; echo
read -r -s -p 'OpenAI API key: ' OPENAI_API_KEY; echo
export GITHUB_TOKEN OPENAI_API_KEY
```

Use a [fine-grained GitHub token](github.md#connect-the-repository) scoped
to the selected repository with Contents read access. Keep the write token
separate until review. The default model is `openai/gpt-5-mini`. Set
`OCTOGEE_MODEL` to another available `openai/<model>` if necessary.
Choose a new private directory per installation, outside the source tree.
The installer creates it with mode `0700`.

## Pick one channel

| Service | Setup | Local preflight |
| --- | --- | --- |
| Slack | [Create an app and invite it to a private channel](slack.md) | `./install.sh --target=slack --check-only` |
| Teams | [Register an Azure Bot and route the HTTPS callback](teams.md) | `./install.sh --target=teams --check-only` |

Follow the selected guide in the same shell. The check validates local
settings, Git and Docker without fetching code, authenticating or sending
a message. Run the same command without `--check-only` to install.
Confirm the plan, then unset the GitHub token. For unattended installation,
use an explicit target with `--yes --no-prompt`.

The installer fetches the default branch, records its commit, validates
the configuration with the installed OpenClaw CLI and starts the container.
Check the channel guide's two-person test before using real work. A healthy
container alone cannot verify app scopes, tenant policy or model access.

```bash
unset GITHUB_TOKEN
gateway=octogee-slack  # use octogee-teams for Teams
docker logs --tail=40 "$gateway"
docker exec "$gateway" node -e 'fetch("http://127.0.0.1:18789/readyz").then(r => console.log(r.status))'
```

Wait for `[gateway] ready` and HTTP 200. First startup can take several
minutes while the plugin loads. The earlier `/healthz` response only
confirms that the HTTP server is up. Keep logs private. If the gateway is
restarting, check directory ownership, model access and plugin logs. For
Teams, also check the proxy route and bot endpoint. For Slack, check Socket
Mode and app membership. Test a sender outside the allowlist before expanding
the pilot.

## Where the work lives

| Host path under `OCTOGEE_HOME` | What it contains |
| --- | --- |
| `workspace/` | The only repository files the gateway sees, mounted at `/work/repo`. Ask the agent to work under `repo/`. Other files in `/work` are temporary. |
| `github.git/` | The operator's Git database and review branch, outside the container |
| `state/` | OpenClaw sessions and runtime data. Protect and back this up as sensitive data. |
| `project.json` and `openclaw.json` | Project binding, sender IDs and configuration with secret references |

Use one active change per workspace. Threads have different conversations
but edit the same files. Stop the gateway while you [review and publish](github.md#inspect-and-commit-on-the-host).
A subsequent start preserves the checkout. Use a fresh directory for the
next feature after merge. Don't reuse state with another team.

## Change access or retire the pilot

To pause access, run `docker stop "$gateway"`. Resume with
`docker start "$gateway"`. To rotate credentials or revise the sender list,
stop the container, back up the entire private directory, then remove the
stopped container with `docker rm "$gateway"`. Update the environment and
rerun the installer against the same home. Changing a shell variable alone
cannot update an existing container. Revoke old tokens at their providers.
Remove people from the channel separately to revoke read access.

To retire the pilot, stop and remove its container, remove the Slack app
or Teams bot and proxy route, revoke credentials, and retain or securely
dispose of the host data according to your policy. Review branches and PRs
remain in GitHub.

Need per-user placement, managed projects or bundled chat and Git?
Use the [Enterprise deployment guides](README.md#enterprise-deployments).
There is no automatic migration of existing project history or memberships
between installations.
