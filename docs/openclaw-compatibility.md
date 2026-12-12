# OpenClaw compatibility

The [single-agent foundation](getting-started.md#choose-your-installation)
runs a stock OpenClaw image. The full fleet uses a public set of changes
(the overlay) for shared gateways, isolated gateways and moves between them.
We have not tested the complete fleet workflow on a stock OpenClaw release.

## Which build does the fleet use?

The [December 12 assessment](../gateway/openclaw-tarball/README.md#december-12-refresh)
records the [upstream snapshot](https://github.com/openclaw/openclaw/commit/306570797641bc6fcd8a16cc69826e9f821b7559)
and [overlay commit](https://github.com/ceckert/openclaw/commit/60447d2c5018df0e9949fe59f0544570e6f0bbb3).
The [package pin](../gateway/openclaw-tarball/current.json) gives the release
tag and SHA-256 hashes for OpenClaw and its Mattermost plugin.

## What octogee-cloud needs from OpenClaw

| Operation | What the overlay adds | When we can remove it |
| --- | --- | --- |
| Move an agent | Preserve PostgreSQL identity and history, release detached database handles and allow a return to the previous gateway. | Upstream transfer passes the same move, return and rollback checks. |
| Retire an agent | Block retirement while replies are pending and prevent new deliveries during cleanup. | Upstream deletion protects the same queue and preserves delivery receipts. |
| Transfer schedules | Hold jobs during transfer, activate them on the destination and restore them on rollback. | Upstream migration supports the same handoff and recovery across both storage engines. |
| Restore older stores | Check recognized schedule formats before offline repair and preserve intentional configuration reductions across restarts. | Upstream repair handles these inputs or Cloud retires the older formats. |
| Read PostgreSQL history | Refresh a long-lived reader’s schema checks before opening its next transaction. | The [reader regression](../gateway/openclaw-tarball/README.md#retained-postgresql-transcript-readers) passes upstream. |
| Change a shared gateway account | Limit reloads to affected accounts when possible and wait for startup and cleanup when stopping one. | Upstream passes the same reload, interrupted startup and sibling-account checks. |
| Reclaim workers | Share one deadline with the worker and reject late authorization. | Upstream workers enforce the same deadline and cancellation checks. |
| Manage chat access | Revoke grants even when the new membership list is empty. Keep one session per Mattermost channel while preserving reply threads. | Upstream supports equivalent revocation and session scope, or Cloud adopts thread sessions. |

Other changes support Mattermost actions and file sends, voice relay, desktop
control, final-reply notifications and diagnostics. The
[build notes](../gateway/openclaw-tarball/README.md#retained-boundaries-and-removal-conditions)
describe the removal tests. The npm distribution patch is a packaging change.

## What upstream already provides

The [selected upstream code](../gateway/openclaw-tarball/README.md#upstream-contributions)
includes agent removal improvements, configuration recovery, PostgreSQL idle
reconnects, the schema 40 upgrade fix and deferred startup imports. The
[December 10 refresh](../gateway/openclaw-tarball/README.md#december-10-refresh)
also removed the custom requester fields and Dashboard participant labels.
The [December 11 refresh](../gateway/openclaw-tarball/README.md#december-11-refresh)
explains why the fleet still carries retained-agent handoff.

## Mattermost

Cloud installs the stock Mattermost Team Edition server. Two limits matter for
operators.

- **Concurrent thread replies.** Simultaneous replies to one post can fail or
  leave incorrect reply counts and participants. See
  [the issue](https://github.com/mattermost/mattermost/issues/31650) and
  [the proposed fix](https://github.com/mattermost/mattermost/pull/33825).
- **User limit.** The [v12.0.1 server](https://github.com/mattermost/mattermost/blob/v12.0.1/server/channels/app/limits.go)
  refuses to create or reactivate users at 250 active accounts without a
  license. The count excludes bots and deactivated accounts. Check
  [Mattermost editions](https://docs.mattermost.com/product-overview/editions-and-offerings)
  before planning a larger installation.
