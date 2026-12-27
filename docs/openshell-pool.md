# Shared OpenShell workspace service in TEST

This prototype provisions **empty workspaces** and collects usage observations in an isolated TEST realm. It has no command execution, workload creation, token issuance, settlement, or production listener mode. Keep Shared exec and process denied. Keep isolated Builders on their local VM path. The separate [TEST infrastructure](openshell-test-infrastructure.md) is opt-in. No customer traffic is routed to this prototype.

The [original proposal](https://github.com/octogee-ai/octogee-cloud/issues/1457) left backend choice open. Each worker is one inventoried realm with fixed capacity and endpoint. Never load-balance independent Docker databases behind one route. Coordinate via placements. Qualify isolation, capacity, autoscaling, storage and failover separately for any Kubernetes backend.

The separate [trusted Linux worker](openshell-runtime.md) can bind one fixed in-process operation to a verified placement and meter its lifecycle. The workspace API has no route to that worker.

## Lifecycle

Run `go test -race ./openshell... ./cmd/openshell-pool` from `core/go` with OCTOGEE_TEST_POSTGRES_DSN set to a disposable PostgreSQL database. Use one private, pinned mTLS realm per worker. Never share admin credentials with gateways.

Send authenticated [commands](../core/go/openshellpool/pool.go) to `/v1/command`. Configure limits before registering workers. To change limits pass the prior `configRevision` as `expectedConfig`. Reserve one slot per placement and renew the two-minute lease only after live verification. If an active observation holds the placement, retry a renewal conflict within the existing lease. Never assume the observer is still within its deadline. Reconcile lost observations before resuming. Release, drain and expiry fence access. Capacity returns only after independent cleanup proof via `/v1/verify`. Never clear a stranded provider guard without reconciling its identity and proving quiescence. Database locks cannot cancel remote calls. Keep the exact DNS spelling for worker endpoints. An absolute name with a trailing dot is distinct from a search-relative name, but the two spellings cannot count as separate capacity. Reconcile prior bindings that lost the dot before changing the endpoint. No host execution fallback.

## Usage and reporting

Set `observeAllocations: true` in the controller chart only for a coordinated TEST cohort. By default this is off. The controller pins the observer at reservation and atomically records the first confirmed provision and removal with their database transitions. An observed allocation continues through fencing until removal. Toggling the setting affects only new placements. Replaying a reservation never transfers its source. Do not forward allocation events for controller-owned placements. During rollout, authenticated legacy allocation events retain their place in the boot sequence for clock, dispute and receipt checks. Only the controller contributes allocation duration. Conflicting records already visible before the exclusion triggers were installed remain pending once per affected placement and period. Neither clock contributes duration for those conflicts.

The controller compares database timestamps with its wall clock. Differences over two seconds, ambiguous retries, invalidated cleanup and incomplete pairs require reconciliation. These attempts remain pending without adding duration. When a retry or duplicate source is the only uncertainty, a trustworthy removal excludes the placement from later periods. A disputed clock, identity or retracted removal cannot establish that boundary. Allocation records and external events share one repeatable-read snapshot and the same replay limit. Empty workspaces accrue no session, running or Builder time. Upgrade all writers and readers together and preserve the new table on rollback.

A [trusted forwarder](openshell-meter.md) submits up to 256 [events](../core/go/openshellusage/usage.go) from one boot via `/v1/collect`. Route and immutable ownership must match. Sequence starts at 1 and spans all tenants on that worker boot. The collector records each worker’s latest accepted timestamp in the same transaction. A clock rollback blocks backdated lifecycle changes until the database clock catches up. Use one reconciled UTC anchor plus monotonic milliseconds. Emit transitions from a durable trusted producer, with a new attempt ID on resume. Never infer activity from messages, VM uptime or heartbeats. No prompts, commands or credentials belong in these events.

Late facts must fit historical placement bounds. Gaps keep the boot pending across periods. Starts at or after fence or expiry and session stops after cutoff retain sequence but leave attempts pending. Replays preserve same-millisecond fence classification. Post-receipt observations retain sequence with zero duration in `usage_post_receipt`. Investigate against original journals. Earlier committed observations block backdated receipts. Conflicts or clock inconsistency quarantine the boot including subsequent facts. Show disputed attempts as pending to each owner. Unknown stops add no duration. Replays never overwrite evidence. Upgrade controllers, reporters and collectors together before accepting receipts. Avoid versions unaware of later disputes, late starts or removal generations. Reconcile rejected batches from trusted journals. POST environment, tenantId, builderId, fromMs and toMs to `/v1/report` for a half-open UTC period up to 31 days. Sum integer milliseconds before dividing by 1000.

| Field | What counts |
|---|---|
| sessionMs and sessions | Union per logical session, summed across sessions |
| builderMs | Union across the Builder, counting concurrent activity once |
| runningMs | Sum by worker, boot, placement, epoch and workload ID including idle time |
| allocatedMs | Sum of observed retained allocation time per placement |
| pending | Number of unresolved attempts that can affect the period |

The controller handles one report at a time. Each tenant and Builder has a shared budget of 50,000 facts per report. Above that limit the service returns HTTP 422 without partial totals.

- Worker events still require the full visible journal for sequence, conflict and clock checks. Worker history alone can exhaust the budget even for a narrow window.
- Controller allocations count only when they can affect the requested period. A reliable removal at or before `fromMs` or a reliable reservation at or after `toMs` costs nothing. A retained observation counts once, plus one for a recorded stop. Malformed or unreliable evidence stays pending and counts against the budget. Each report rechecks the same snapshot for both sources, so a later dispute can change a previous result.

The controller streams the owner's allocation history with a 30-second scan deadline. Shorter request and database deadlines still apply. Scan cost grows with retained history. A timeout fails the report without partial totals. The optional [offline accounting tool](openshell-accounting.md) produces indexed daily snapshots with correction history, signed clock reconciliation and explicit derived retention. Historical reads are separate from this live projection.

Reports are provisional. No pricing, billing or credit writer. Never charge TEST or historical usage. The [controller audit preview](openshell-accounting.md#preview-a-controller-audit) checks a hypothetical payer mapping and an evidence retention horizon. Hosted customer session sources, operating the independent witness, an authoritative payer registry, finalization and raw journal archival remain open. Future settlement requires a prospective metric, stable IDs, explicit authorization and independent reconciliation.
