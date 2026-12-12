# Try Octogee in a Microsoft Teams channel

Let two teammates ask one agent about a test repository in a standard Teams
channel. Use a team whose members may all see the answers. The sender list
controls who can prompt the bot. Everyone who can read the channel can see
its replies.

Use a standard channel with the **Posts** layout for this pilot. You need
permission to register an Azure Bot in your tenant and install a custom Teams
app. Your Docker host also needs a public HTTPS address for one callback.

## Register the bot and route its callback

1. [Create an Azure Bot](https://portal.azure.com/#create/Microsoft.AzureBot)
   with **Single Tenant** and a new Microsoft App ID. In the associated
   Microsoft Entra app registration, copy the **Application (client) ID**
   and **Directory (tenant) ID**. Under **Certificates & secrets**, create a
   client secret and save its **Value** immediately. The secret ID cannot
   authenticate the bot.
2. In the Azure Bot resource, open **Channels** and enable **Microsoft Teams**.
   Set **Configuration → Messaging endpoint** to
   `https://bot.example.org/api/messages`, replacing the hostname with yours.
3. Point that hostname at your HTTPS proxy. Forward only `POST /api/messages`
   to the local Gateway. Preserve the request body and `Authorization` header.
   The Teams SDK verifies the incoming token. Keep the Gateway UI and all
   other paths private.

For example, if [Caddy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)
runs on the Docker host, use this site block with your own domain.

```caddyfile
bot.example.org {
    @teams {
        method POST
        path /api/messages
    }
    handle @teams {
        reverse_proxy 127.0.0.1:18789
    }
    handle {
        respond 404
    }
}
```

The installer leaves DNS and TLS to you. Its [Docker image](../deploy/connectors/Dockerfile)
installs `@openclaw/msteams` alongside the matching `openclaw` release.
The [connector](../deploy/connectors/msteams.mjs) uses the Gateway listener
and disables the legacy port. See [OpenClaw’s Teams setup](https://docs.openclaw.ai/channels/msteams/setup).

## Add the app to one team

Prepare your [Teams app icons](https://learn.microsoft.com/en-us/microsoftteams/platform/concepts/build-and-test/apps-package)
as PNGs, 192 × 192 pixels for color and 32 × 32 for the outline.
Use a developer name of up to 32 characters and public HTTPS URLs for your
organization’s website, privacy policy and terms.

From the Cloud checkout, set the following in Bash. Replace the example
client ID with the Azure Bot’s Entra application ID. Generate the separate
`MSTEAMS_MANIFEST_ID` once for a new Teams app and save it for future updates.
Use the existing Teams app ID if you already have one.

```bash
export MSTEAMS_APP_ID=11111111-1111-1111-1111-111111111111
export MSTEAMS_MANIFEST_ID="$(node -p 'crypto.randomUUID()')"
export MSTEAMS_ORG_NAME='Example Organization'
export MSTEAMS_WEBSITE_URL='https://example.org'
export MSTEAMS_PRIVACY_URL='https://example.org/privacy'
export MSTEAMS_TERMS_URL='https://example.org/terms'
export MSTEAMS_COLOR_ICON="$HOME/icons/color.png"
export MSTEAMS_OUTLINE_ICON="$HOME/icons/outline.png"
node deploy/connectors/package-teams.mjs "$HOME/octogee-teams.zip"
```

The [packager](../deploy/connectors/package-teams.mjs) uses Node.js 24 and
`/usr/bin/zip`. It checks the IDs, URLs, PNG structure and dimensions,
then writes a new archive locally. It needs no credentials or npm install.
Choose a fresh output path for another run.

**Manual alternative.** Copy the [manifest template](../deploy/connectors/teams-manifest.json)
to an empty folder as `manifest.json`. Replace `id` with the Teams app GUID,
`bots[0].botId` with the Entra client ID and `developer` with your organization
details. For an update, increase `version`. Add `color.png` and `outline.png`
to that folder. Zip those three files at the archive root with
`zip octogee-teams.zip manifest.json color.png outline.png`.

[Upload the custom app](https://learn.microsoft.com/en-us/microsoftteams/platform/concepts/deploy-and-publish/apps-upload)
and add it to the pilot team. If your organization restricts uploads, ask
the Teams administrator to publish the package for the team.

The template requests only the `team` bot scope. It needs no Microsoft Graph
permissions or permission to read every channel message. Keep mentions
explicit, including follow-ups. Direct messages and group chats are outside
this pilot.

## Select the channel and people

In Teams, copy a link to the **team** and another to the **channel**.
URL-decode the segment after `/team/` and `/channel/` respectively.
For example, `19%3AExample%40thread.tacv2` becomes
`19:Example@thread.tacv2`. Preserve case. Ignore the `groupId` query parameter
and omit any message suffix. For each allowed person, copy their user
**Object ID** in the bot’s Entra tenant. See
[OpenClaw’s Teams access rules](https://docs.openclaw.ai/channels/msteams/access-control).

Start Docker. From the [Cloud checkout](../README.md), set `OPENAI_API_KEY`,
`GITHUB_REPO` and `GITHUB_TOKEN` as described in the installation guide.
Keep `MSTEAMS_APP_ID` set to the bot’s Entra client ID from the packaging
step. If you packaged the app manually, export that variable now. Replace
the IDs below and paste the client secret value at the hidden prompt.

```bash
export MSTEAMS_TENANT_ID=22222222-2222-2222-2222-222222222222
export MSTEAMS_TEAM_ID='19:TeamExample@thread.tacv2'
export MSTEAMS_CHANNEL_ID='19:ChannelExample@thread.tacv2'
export MSTEAMS_USER_IDS='33333333-3333-3333-3333-333333333333,44444444-4444-4444-4444-444444444444'
read -rs -p 'Bot client secret: ' MSTEAMS_APP_PASSWORD
echo
export MSTEAMS_APP_PASSWORD
./install.sh --target=teams --check-only
```

The check validates local settings. Once it passes, run
`./install.sh --target=teams`. Keep the installation directory
(`$OCTOGEE_HOME`, default `~/.octogee-cloud`) private. OpenClaw resolves
the bot secret through an environment reference.

## Verify the pilot

1. Lin starts a post called **Address corrections**. In a reply, Lin chooses
   **Octogee** from the mention picker and sends
   `@Octogee Customers may correct a shipping address only before the fulfillment lock. What should we test?`
   Look for a reply inside the post.
2. Ada replies in the **same thread** with
   `@Octogee At exactly that cutoff, should we accept a correction?`
   Expect a rejection at the fulfillment lock. This checks that both people can
   continue the [thread](https://docs.openclaw.ai/channels/msteams/messaging).
3. Try a message without a mention, an @mention from an unlisted person,
   and an @mention in another channel. None should trigger an agent reply.

If the first message fails, check whether your proxy received a Teams POST.
No request suggests an app installation, Teams channel or endpoint problem.
A 502 suggests the proxy cannot reach the Gateway. For authentication errors,
check the tenant, bot ID, secret expiry and forwarded header. If the request
arrives but the agent stays silent, recheck the two conversation IDs and
the sender’s Entra object ID. Keep tokens and message bodies out of logs.
