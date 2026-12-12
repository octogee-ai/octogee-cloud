# Try Octogee in a private Slack channel

Give two teammates access to one agent in a private `#octogee` channel.
Each new mention starts a conversation in a Slack thread. A teammate can
continue it by mentioning the bot **in that thread**. Everyone in the channel
can read the replies, including people outside the list of allowed senders.
Use a test repository and invite only people who may see its contents.

## Create the Slack app

You need permission to install an app in one Slack workspace. Use a new
workspace app for this pilot. The instructions assume a private channel
within that workspace, without Slack Connect or an organization-wide install.

1. Create a private channel called `#octogee` and invite your teammate.
2. Open [Slack apps](https://api.slack.com/apps/new), select **From a manifest**
   and choose that workspace. Paste the [JSON manifest](../deploy/connectors/slack-manifest.json),
   review the permissions and create the app.
3. In **Basic Information → App-Level Tokens**, generate a token with
   [`connections:write`](https://docs.slack.dev/reference/scopes/connections.write/).
   Keep the `xapp-` token for `SLACK_APP_TOKEN`.
4. In **OAuth & Permissions**, install the app to the workspace. Copy the
   **Bot User OAuth Token** beginning with `xoxb-` for `SLACK_BOT_TOKEN`.
5. In `#octogee`, run `/invite @Octogee`. Open the channel details and copy
   its ID (`C…` or `G…`). For each person who can prompt the bot, open their
   Slack profile and choose **More → Copy member ID** (`U…` or `W…`).

The gateway connects outbound using [Socket Mode](https://docs.slack.dev/apis/events-api/using-socket-mode/).
You need no public webhook. The manifest subscribes only to
[`app_mention`](https://docs.slack.dev/reference/events/app_mention/).
`app_mentions:read` delivers those events,
[`groups:read`](https://docs.slack.dev/reference/scopes/groups.read/) lets
OpenClaw identify the private channel, and
[`chat:write`](https://docs.slack.dev/reference/methods/chat.postMessage/)
lets it reply. The app requests no channel history, file access or DM events.

## Start the gateway

From the [Cloud checkout](../README.md), start Docker and set
`OPENAI_API_KEY`, `GITHUB_REPO` and `GITHUB_TOKEN` as described in the
installation guide. In the same Bash shell, replace the example IDs and
paste the two tokens at the hidden prompts.

```bash
export SLACK_CHANNEL_ID=C0123456789
export SLACK_USER_IDS=U0123456789,U0987654321
read -r -s -p 'Slack bot token (xoxb-): ' SLACK_BOT_TOKEN; echo
read -r -s -p 'Slack app token (xapp-): ' SLACK_APP_TOKEN; echo
export SLACK_BOT_TOKEN SLACK_APP_TOKEN
./install.sh --target=slack --check-only
```

The check validates the local settings. A real message tests the tokens,
Slack permissions and the model connection. Once the check passes, run
`./install.sh --target=slack`. Use one gateway per Slack app for this pilot.
Keep the install directory (`$OCTOGEE_HOME`, default `~/.octogee-cloud`)
private. The [connector](../deploy/connectors/slack.mjs) writes environment
references into the OpenClaw configuration.

## Check the conversation

1. Lin posts `@Octogee Customers can edit an address until the warehouse locks the order. Summarize that rule.`
   Select the app from Slack's mention menu. Expect a reply in a thread.
2. Ada replies **in the same thread** with `@Octogee When must we refuse that edit?`
   Expect a reference to the **warehouse lock**. Both allowed people use the same
   [OpenClaw thread session](https://docs.openclaw.ai/channels/slack/threads-and-sessions/).
3. Reply without mentioning the bot. Then have a channel member whose ID is
   absent from `SLACK_USER_IDS` mention it. Neither message should trigger a
   reply. Direct and group DMs are disabled.

If the first mention gets no reply, check that the app belongs to the private
channel, the channel and member IDs match, Socket Mode is enabled and both
tokens belong to the same app. Reinstall the Slack app after changing scopes.
Keep mentions explicit on follow-ups. OpenClaw won't fetch earlier channel
history to reconstruct a discussion from before the bot joined.
