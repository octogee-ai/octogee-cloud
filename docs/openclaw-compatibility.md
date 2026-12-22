# OpenClaw compatibility

The [single-agent foundation](getting-started.md#choose-your-installation)
runs a stock OpenClaw image. The full fleet uses a public set of changes
(the overlay) for shared gateways, isolated gateways and moves between them.
We have not tested the complete fleet workflow on a stock OpenClaw release.

## Which build does the fleet use?

The [latest refresh](../gateway/openclaw-tarball/README.md#current-gateway-overlay)
records the frozen upstream and signed overlay commits for each package pair.
The [package pin](../gateway/openclaw-tarball/current.json) gives the release
tag and SHA-256 hashes for OpenClaw and its Mattermost plugin.

## What octogee-cloud needs from OpenClaw

| Operation | What the overlay adds | When we can remove it |
| --- | --- | --- |
| Prepare an agent database at startup | [#226726](https://github.com/openclaw/openclaw/pull/226726) (closed fork-only) retries once when a valid file appears between an unclaimed absence observation and the worker open. Explicit creation witnesses still fence competing writers. This is a fork-only exception to [upstream’s ownership policy](https://github.com/openclaw/openclaw/issues/183449#issuecomment-6525221697). | Native preparation accepts the valid concurrent file, refuses foreign bytes and preserves existing creation claims and owner boundaries. |
| Reload plugins across agent workspaces | [#226727](https://github.com/openclaw/openclaw/pull/226727) reuses resolved regular POSIX parent paths during discovery (`-23.3%` reload after dropping the regressing uncaptured derived-index cache), [#230560](https://github.com/openclaw/openclaw/pull/230560) caches per-workspace metadata inputs on miss, and [#211122](https://github.com/openclaw/openclaw/pull/211122) reuses plugin metadata on agent-only reloads. | Upstream removes the repeated workspace/path work while preserving workspace selection, changed manifests, symlink handling and Doctor fleet reuse. |
| Select an OpenShell workspace and image | Keep per-agent placement settings and the original placement metadata for later sandbox operations. | Upstream supports equivalent overrides, isolated workspaces and persisted placement. |
| Move an agent | Preserve PostgreSQL identity and history, release detached database handles and allow a return to the previous gateway. | Upstream transfer passes the same move, return and rollback checks. |
| Retire an agent | Block retirement while replies are pending and prevent new deliveries during cleanup. | Upstream deletion protects the same queue and preserves delivery receipts. |
| Hot-reload config during agent drain | [#230553](https://github.com/openclaw/openclaw/pull/230553) (`Closes #230538`) skips agents whose work admissions are closed with `AgentDeletionPendingError` during prepared model runtime refreshes (including mid-batch races, rollback demand recovery, and auth publication) and omits those unpublished owners from reply dispatch publication, so live agents converge without triggering a gateway recovery restart. Non-deletion database errors still fail and trigger recovery restart. | Upstream prepared model runtime reload skips or defers deletion-draining agents cleanly and passes the concurrent drain regression without calling `scheduleRecoveryRestart`. |
| Closed-database memory watch/session loop | [#230523](https://github.com/openclaw/openclaw/pull/230523) observes `MemoryIndexDatabase.onClose()` with a one-shot latch to stop watch handlers, unsubscribe session listeners, and refuse to arm the 5-minute session recovery timer once `publishedDatabase.isOpen` turns `false` (`terminalSignal` abort / `postgres-closed`), retiring watch resources without masking real errors on active agents. | Upstream `extensions/memory-core` stops watch/recovery loops when `publishedDatabase.isOpen` becomes `false` and passes the closed-database scheduling and orchestration regressions. |
| Transfer schedules | Hold jobs during transfer, activate them on the destination and restore them on rollback. | Upstream migration supports the same handoff and recovery across both storage engines. |
| Restore older stores | [#230591](https://github.com/openclaw/openclaw/pull/230591) (`Closes #230578`, zero CLI flags) fixes PostgreSQL pre-bootstrap engine selection and first-write config-health baseline; the fork also checks recognized legacy schedule formats before offline repair and retains intentional offline config reductions. | Upstream repair handles these inputs or Cloud retires the older formats. |
| Read PostgreSQL history | Refresh a long-lived reader’s schema checks before opening its next transaction. | The [reader regression](../gateway/openclaw-tarball/README.md#retained-postgresql-transcript-readers) passes upstream. |
| Change a shared gateway account | [#167431](https://github.com/openclaw/openclaw/pull/167431) scopes channel reloads to affected accounts, [#211130](https://github.com/openclaw/openclaw/pull/211130) skips model rebuilds on agent-only removals, and [#230576](https://github.com/openclaw/openclaw/pull/230576) (`Closes #219752`) prevents waiting-root deadlocks on superseded config reloads; the fork also waits for startup and cleanup when stopping an account. | Upstream passes the same reload, interrupted startup, superseded-tail and sibling-account checks. |
| Reclaim workers | Share one deadline with the worker and reject late authorization. | Upstream workers enforce the same deadline and cancellation checks. |
| Manage chat access | Revoke grants even when the new membership list is empty. Keep one session per Mattermost channel while preserving reply threads. | Upstream supports equivalent revocation and session scope, or Cloud adopts thread sessions. |
| Bun 1.5 AOT runtime carry patches | Applied at AOT build time from [`gateway/openclaw-tarball/aot/patches/`](../gateway/openclaw-tarball/aot/patches): `0001` ([#228198](https://github.com/openclaw/openclaw/pull/228198)) bounds launcher inspection, `0002` ([#228206](https://github.com/openclaw/openclaw/pull/228206)) scans bundled JS plugins for standalone support staging, `0003` (paired with [oven-sh/bun#51326](https://github.com/oven-sh/bun/pull/51326)) handles lazy plugin imports and file-URL query resolution, and `0004` adds the standalone Node host launcher entry. | Each `.patch` retires independently once upstream OpenClaw (or Bun 1.5+) ships the fix and the AOT archive verification passes without it. |

Other changes support Mattermost actions and multi-file sends ([#186893](https://github.com/openclaw/openclaw/pull/186893)),
final-reply notifications ([#230582](https://github.com/openclaw/openclaw/pull/230582)),
stable FTS5 SQLite catalog fingerprints ([#219359](https://github.com/openclaw/openclaw/pull/219359)),
persistent backup-engine SQLite reads ([#211128](https://github.com/openclaw/openclaw/pull/211128)),
voice relay, desktop control and diagnostics. The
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
