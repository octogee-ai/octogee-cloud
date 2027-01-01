# OpenClaw compatibility

The [single-agent foundation](getting-started.md#choose-your-installation)
runs a stock OpenClaw image. The full fleet uses a public set of changes
(the overlay) for shared gateways, isolated gateways and moves between them.
We have not tested the complete fleet workflow on a stock OpenClaw release.

## Which build does the fleet use?

The [latest refresh](../gateway/openclaw-tarball/README.md#latest-gateway-refresh)
records the frozen upstream and signed overlay commits for the current build.
The [package pin](../gateway/openclaw-tarball/current.json) gives the release
tag and SHA-256 hashes for OpenClaw, Mattermost and the Linux AOT archive.

## What octogee-cloud needs from OpenClaw

| Operation | What the overlay adds | When we can remove it |
| --- | --- | --- |
| Load bundled JavaScript plugins on Bun | AOT 0003 ([#228206](https://github.com/openclaw/openclaw/pull/228206)) follows lazy imports. [Bun #51326](https://github.com/oven-sh/bun/pull/51326) tracks file URL query handling separately. | The native scanner follows the same lazy imports in the compiled runtime without losing query strings. |
| Launch a standalone node host | AOT 0004 (closed [#230685](https://github.com/openclaw/openclaw/pull/230685)) lets a compiled executable start its own child without a JavaScript entry path. | Native child launch succeeds in the standalone image and normal Node launches still use the script entry. |
| Recover and rewrite configuration | [#230591](https://github.com/openclaw/openclaw/pull/230591) selects PostgreSQL before bootstrap and preserves the first accepted config reduction. | Native recovery honors the configured engine and distinguishes accepted first writes from inherited truncation. |
| Reload overlapping config writes | [#230576](https://github.com/openclaw/openclaw/pull/230576) settles superseded writes with waiting roots. | Native reload completes pending writes and leaves sibling runtimes intact under the same concurrency tests. |
| Recover interrupted config reloads | [Fork #17](https://github.com/ceckert/openclaw/pull/17) limits the renewable watcher lease to 60 seconds so an abandoned claim releases promptly after a PostgreSQL interruption. | Native reload rejects stale ownership after a minute without renewal, keeps live drains protected and recovers a single move into a populated gateway after database eviction. |
| Deliver Mattermost replies | [#186893](https://github.com/openclaw/openclaw/pull/186893) supports message actions and multiple attachments. [#230582](https://github.com/openclaw/openclaw/pull/230582) exposes final replies to message hooks. | Native actions, file delivery and final-reply events pass the hosted consumer checks. |
| Order checkpoints across Bun workers | AOT patch 0006 selects a shared monotonic clock on Linux x64 ([#233516](https://github.com/openclaw/openclaw/pull/233516)) and withdraws abandoned requests without masking worker errors ([#233508](https://github.com/openclaw/openclaw/pull/233508)). Local elapsed time is [native](https://github.com/openclaw/openclaw/pull/233507). | Remove after the packaged runtime passes interleaved and rollback probes, delayed authorization tests and PostgreSQL transcript recovery without the patch. |
| Answer the first message after a restart or move | [Compile-time patch](../gateway/openclaw-tarball/aot/patches) 0007 lets the transcript index worker hold a database's first-open turn only while it opens the database. Before, it held the turn for its whole run and while it was queued. If the main thread needed the same turn to store a result, both waited until the 180-second limit. | Upstream passes the regression tests in patch 0007, which invalidate that check before the worker starts, at its first plan and while a second run is queued. |
| Recover when the transcript index is not ready | Patch 0009 rebuilds the index a second time with the same model, for at most 60 seconds. If that fails too, the turn ends with a message instead of trying another model. Model provider errors still use the fallback chain. | Upstream retries locally and does not treat an unavailable index as a model failure. |
| Confirm a retained Mattermost session after VM resume | AOT patch 0010 records the send time of a matching authenticated session ping on GCE. Fleet and Edge check the VM start and clock skew. | Remove when upstream exposes an equivalent post-resume confirmation and a retained socket passes immediate-send and readiness-gated tests. |
| Authorize Ask Ops on a native Mattermost turn | [AOT patch 0011](../gateway/openclaw-tarball/aot/patches/0011-mattermost-run-post-context.patch) passes the input post and root IDs from human messages to the run hook. Edge verifies the input author and thread before it issues a capability. | Remove when upstream supplies both IDs to the hook for new messages and replies, including concurrent threads in one session, and the hosted authorization tests pass. |
| Prepare an agent database at startup | [#226726](https://github.com/openclaw/openclaw/pull/226726) (closed fork-only) retries once when a valid file appears between an unclaimed absence observation and the worker open. Explicit creation witnesses still fence competing writers. This is a fork-only exception to [upstream’s ownership policy](https://github.com/openclaw/openclaw/issues/183449#issuecomment-6525221697). | Native preparation accepts the valid concurrent file, refuses foreign bytes and preserves existing creation claims and owner boundaries. |
| Select an OpenShell workspace and image | Keep per-agent placement settings and the original placement metadata for later sandbox operations. | Upstream supports equivalent overrides, isolated workspaces and persisted placement. |
| Move an agent | Preserve PostgreSQL identity and history, release detached database handles and allow a return to the previous gateway. | Upstream transfer passes the same move, return and rollback checks. |
| Retire an agent | Block retirement while replies are pending and prevent new deliveries during cleanup. | Upstream deletion protects the same queue and preserves delivery receipts. |
| Hot-reload config during agent drain | [#230553](https://github.com/openclaw/openclaw/pull/230553) (`Closes #230538`) skips agents whose work admissions are closed with `AgentDeletionPendingError` during prepared model runtime refreshes (including mid-batch races, rollback demand recovery, and auth publication) and omits those unpublished owners from reply dispatch publication, so live agents converge without triggering a gateway recovery restart. Non-deletion database errors still fail and trigger recovery restart. | Upstream prepared model runtime reload skips or defers deletion-draining agents cleanly and passes the concurrent drain regression without calling `scheduleRecoveryRestart`. |
| Closed-database memory watch/session loop | [#230523](https://github.com/openclaw/openclaw/pull/230523) observes database close via a one-shot `onClose()` latch and centralizes background watch/session recovery retirement once `publishedDatabase.isOpen` turns `false` (`terminalSignal` abort / `postgres-closed`), without masking real errors on active agents. | Upstream `extensions/memory-core` stops watch/recovery loops when `publishedDatabase.isOpen` becomes `false` and passes the closed-database scheduling and orchestration regressions. |
| Transfer schedules | Hold jobs during transfer, preserve the native owner and scope limit, activate on the destination and restore on rollback. | Upstream migration supports the same handoff and recovery across both storage engines. |
| Restore older stores | Check recognized schedule formats before offline repair and preserve intentional configuration reductions across restarts. | Upstream repair handles these inputs or Cloud retires the older formats. |
| Reclaim workers | Share one deadline with the worker and reject late authorization. | Upstream workers enforce the same deadline and cancellation checks. |
| Manage chat access | Revoke grants even when the new membership list is empty. Keep one session per Mattermost channel while preserving reply threads. | Upstream supports equivalent revocation and session scope, or Cloud adopts thread sessions. |
| Suspend and wake isolated Builder gateways | [Fork #16](https://github.com/ceckert/openclaw/pull/16) at `c1f4ef87409b` retains five operator-scoped methods (`channels.mattermost.suspend`, `channels.mattermost.resume`, `database.suspend`, `database.resume`, `cron.reconcileAfterSleep`). They pause Mattermost, release PostgreSQL resources and reconcile cron after wake. [Fork #18](https://github.com/ceckert/openclaw/pull/18) forwards reconciliation through the lazy cron proxy. Mattermost recovery requires socket authentication and complete channel history. The regression suites are `extensions/mattermost/src/mattermost/monitor-sleep.test.ts`, `src/gateway/server-methods/sleep-lifecycle.test.ts` and `src/infra/gateway-postgres-owner.sleep.test.ts`. | Retire when native OpenClaw offers equivalent channel, database and cron lifecycle methods and passes the three regression suites and forwards reconciliation when cron loads lazily. |

Track [#236491](https://github.com/openclaw/openclaw/pull/236491) (dock resize
and reconnect) with the workspace UI. Keep it out of the Gateway series.

Track [#211122](https://github.com/openclaw/openclaw/pull/211122) (agent-only plugin reuse), [#211130](https://github.com/openclaw/openclaw/pull/211130)
(removal-only model refresh) and [#230560](https://github.com/openclaw/openclaw/pull/230560) (workspace caching)
outside the overlay. The latter did not reduce live Gateway load counts.
Keep native plugin path resolution. [#226727](https://github.com/openclaw/openclaw/pull/226727)
saved filesystem calls but rejected valid plugin paths on case-insensitive
and Unicode-normalizing volumes after warming the parent cache.
[Account-scoped channel removal](https://github.com/openclaw/openclaw/pull/167431)
is native, including stopping one account without affecting siblings. The overlay handles overlapping writes and deferred convergence.

Track [#219359](https://github.com/openclaw/openclaw/pull/219359) for SQLite FTS5
fingerprints and [#211128](https://github.com/openclaw/openclaw/pull/211128)
for persistent backup reads independently of the overlay. The native launcher
size guard (#228198) and pruned-workspace staging (#228203) replace AOT
patches 0001 and 0002.

Other changes support voice relay, desktop control and diagnostics. The
[build notes](../gateway/openclaw-tarball/README.md#retained-boundaries-and-removal-conditions)
describe the removal tests. The npm distribution patch is a packaging change.

## What upstream already provides

The December 30 base retries cold-storage discovery once after registry churn
([#217567](https://github.com/openclaw/openclaw/pull/217567)), replacing AOT 0005.
Native PostgreSQL readers refresh admission before transactions and the native
spawn broker clears only its own host. The overlay now uses native scheduled
access conversion ([#233230](https://github.com/openclaw/openclaw/pull/233230))
during transfer and no longer rebuilds saved device sign-ins.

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
