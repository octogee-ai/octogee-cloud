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
| Load bundled JavaScript plugins on Bun | AOT 0003 ([#228206](https://github.com/openclaw/openclaw/pull/228206)) follows lazy imports. [Bun #51326](https://github.com/oven-sh/bun/pull/51326) tracks file URL query handling separately. | The native scanner follows the same lazy imports in the compiled runtime without losing query strings. |
| Launch a standalone node host | AOT 0004 (closed [#230685](https://github.com/openclaw/openclaw/pull/230685)) lets a compiled executable start its own child without a JavaScript entry path. | Native child launch succeeds in the standalone image and normal Node launches still use the script entry. |
| Recover and rewrite configuration | [#230591](https://github.com/openclaw/openclaw/pull/230591) selects PostgreSQL before bootstrap and preserves the first accepted config reduction. | Native recovery honors the configured engine and distinguishes accepted first writes from inherited truncation. |
| Reload after agent removal | [#211130](https://github.com/openclaw/openclaw/pull/211130) avoids a full model rebuild. [#230576](https://github.com/openclaw/openclaw/pull/230576) settles superseded writes with waiting roots. | Native reload completes pending writes and leaves sibling runtimes intact under the same concurrency tests. |
| Deliver Mattermost replies | [#186893](https://github.com/openclaw/openclaw/pull/186893) supports message actions and multiple attachments. [#230582](https://github.com/openclaw/openclaw/pull/230582) exposes final replies to message hooks. | Native actions, file delivery and final-reply events pass the hosted consumer checks. |
| Archive transcripts while agents start | AOT patch 0005 retries read-only discovery once after a registry change. It refreshes custody before archival starts. | Remove after a single concurrent registration succeeds upstream and repeated changes safely defer writes. |
| Order checkpoints across Bun workers | AOT patch 0006 selects a shared monotonic clock on Linux x64, keeps local waits on elapsed time and withdraws abandoned requests. | Remove after the packaged runtime passes interleaved and rollback probes, delayed authorization tests and PostgreSQL transcript recovery without the patch. |
| Answer the first message after a restart or move | [Compile-time patch](../gateway/openclaw-tarball/aot/patches) 0007 lets the transcript index worker hold a database's first-open turn only while it opens the database. Before, it held the turn for its whole run and while it was queued. If the main thread needed the same turn to store a result, both waited until the 180-second limit. Patch 0008 logs which operation invalidated the schema check that makes the turn necessary. | Upstream passes the regression tests in patch 0007, which invalidate that check before the worker starts, at its first plan and while a second run is queued. |
| Recover when the transcript index is not ready | Patch 0009 rebuilds the index a second time with the same model, for at most 60 seconds. If that fails too, the turn ends with a message instead of trying another model. Model provider errors still use the fallback chain. | Upstream retries locally and does not treat an unavailable index as a model failure. |
| Confirm a retained Mattermost session after VM resume | AOT patch 0010 records the send time of a matching authenticated session ping on GCE. Fleet and Edge check the VM start and clock skew. | Remove when upstream exposes an equivalent post-resume confirmation and a retained socket passes immediate-send and readiness-gated tests. |
| Prepare an agent database at startup | [#226726](https://github.com/openclaw/openclaw/pull/226726) (closed fork-only) retries once when a valid file appears between an unclaimed absence observation and the worker open. Explicit creation witnesses still fence competing writers. This is a fork-only exception to [upstream’s ownership policy](https://github.com/openclaw/openclaw/issues/183449#issuecomment-6525221697). | Native preparation accepts the valid concurrent file, refuses foreign bytes and preserves existing creation claims and owner boundaries. |
| Reload plugins across agent workspaces | [#226727](https://github.com/openclaw/openclaw/pull/226727) reuses resolved regular POSIX parent paths during discovery (`-23.3%` reload after dropping the regressing uncaptured derived-index cache), [#230560](https://github.com/openclaw/openclaw/pull/230560) caches per-workspace metadata inputs on miss, and [#211122](https://github.com/openclaw/openclaw/pull/211122) reuses plugin metadata on agent-only reloads. | Upstream removes the repeated workspace/path work while preserving workspace selection, changed manifests, symlink handling and Doctor fleet reuse. |
| Select an OpenShell workspace and image | Keep per-agent placement settings and the original placement metadata for later sandbox operations. | Upstream supports equivalent overrides, isolated workspaces and persisted placement. |
| Move an agent | Preserve PostgreSQL identity and history, release detached database handles and allow a return to the previous gateway. | Upstream transfer passes the same move, return and rollback checks. |
| Retire an agent | Block retirement while replies are pending and prevent new deliveries during cleanup. | Upstream deletion protects the same queue and preserves delivery receipts. |
| Hot-reload config during agent drain | [#230553](https://github.com/openclaw/openclaw/pull/230553) (`Closes #230538`) skips agents whose work admissions are closed with `AgentDeletionPendingError` during prepared model runtime refreshes (including mid-batch races, rollback demand recovery, and auth publication) and omits those unpublished owners from reply dispatch publication, so live agents converge without triggering a gateway recovery restart. Non-deletion database errors still fail and trigger recovery restart. | Upstream prepared model runtime reload skips or defers deletion-draining agents cleanly and passes the concurrent drain regression without calling `scheduleRecoveryRestart`. |
| Closed-database memory watch/session loop | [#230523](https://github.com/openclaw/openclaw/pull/230523) observes database close via a one-shot `onClose()` latch and centralizes background watch/session recovery retirement once `publishedDatabase.isOpen` turns `false` (`terminalSignal` abort / `postgres-closed`), without masking real errors on active agents. | Upstream `extensions/memory-core` stops watch/recovery loops when `publishedDatabase.isOpen` becomes `false` and passes the closed-database scheduling and orchestration regressions. |
| Transfer schedules | Hold jobs during transfer, activate them on the destination and restore them on rollback. | Upstream migration supports the same handoff and recovery across both storage engines. |
| Restore older stores | Check recognized schedule formats before offline repair and preserve intentional configuration reductions across restarts. | Upstream repair handles these inputs or Cloud retires the older formats. |
| Read PostgreSQL history | Refresh a long-lived reader’s schema checks before opening its next transaction. | The [reader regression](../gateway/openclaw-tarball/README.md#retained-postgresql-transcript-readers) passes upstream. |
| Change a shared gateway account | Limit reloads to affected accounts when possible and wait for startup and cleanup when stopping one. | Upstream passes the same reload, interrupted startup and sibling-account checks. |
| Reclaim workers | Share one deadline with the worker and reject late authorization. | Upstream workers enforce the same deadline and cancellation checks. |
| Manage chat access | Revoke grants even when the new membership list is empty. Keep one session per Mattermost channel while preserving reply threads. | Upstream supports equivalent revocation and session scope, or Cloud adopts thread sessions. |
| Suspend and wake isolated Builder gateways | `ceckert:feat/gateway-sleep-lifecycle` (fork-only for now; staged on `ceckert:gateway-refresh-20261226`, not upstreamed yet) adds five operator-scoped sleep/wake lifecycle RPCs (`channels.mattermost.suspend`, `channels.mattermost.resume`, `database.suspend`, `database.resume`, `cron.reconcileAfterSleep`) so `gateway-supervisor` can cleanly park and resume Mattermost WebSockets (with catch-up replay), Postgres pools/bridges, and cron timers across Pod Snapshots / suspend cycles. Verification tests: `extensions/mattermost/src/mattermost/monitor-sleep.test.ts`, `src/gateway/server-methods/sleep-lifecycle.test.ts`, `src/infra/gateway-postgres-owner.sleep.test.ts`. | Upstream OpenClaw provides equivalent channel/database/cron quiesce and resume RPCs and passes the sleep-lifecycle regression suites. |

Track [#219359](https://github.com/openclaw/openclaw/pull/219359) for SQLite FTS5
fingerprints and [#211128](https://github.com/openclaw/openclaw/pull/211128)
for persistent backup reads independently of the overlay. The native launcher
size guard (#228198) and pruned-workspace staging (#228203) replace AOT
patches 0001 and 0002.

Other changes support voice relay, desktop control and diagnostics. The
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
