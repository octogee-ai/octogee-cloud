# Trusted Shared OpenShell work on Linux

The [worker runtime](../core/go/openshellruntime/) runs a fixed, cooperative Go operation in a trusted process. A controller checks the empty OpenShell workspace before each dispatch. The operation runs in the trusted host process. It receives a bounded context and the expected opaque assignment identifiers. This is suitable only for code reviewed as part of that host. It provides no sandbox for user code. Never accept a command, gateway function, path, user script or tenant-selected handler.

The deployed gateway and [workspace-only image candidate](openshell-worker-image.md) have no path to this dispatcher. Leave Shared exec, process, collection and billing disabled. The [controller chart](../charts/openshell-pool/README.md#trusted-placement-audit) has an opt-in, single-assignment placement audit with a separate meter. This path has no command endpoint. The controller node supplies the clock and boot identity. No activity on the workspace VM is inferred.

## Verify a controller inventory receipt

For the opt-in TEST placement audit, the trusted host uses [AuditPlacement](../core/go/openshellruntime/audit_linux.go) inside a single owner. The immutable assignment names one session. The controller claims its ID before dispatch. Inside that metered session, the operation rereads the lease and calls the [guarded provider check](../core/go/openshellservice/reconcile.go). The [OpenShell client](../core/go/openshellworker/worker.go) verifies the operator, inventory, marker, workspace identity, exclusive grant and empty sandbox list. The check has a three-second deadline within a 30-second job budget and the original lease. Cleanup and evidence confirmation can continue after cancellation.

A successful operation returns a [controller-placement-audit-v1 receipt](../core/go/openshellusage/audit.go). It carries the worker, controller boot, tenant, Builder, placement, epoch, workspace, workload and session identifiers. Its UTC millisecond boundaries cover the lease reread and fresh provider check inside the session. They can coincide. Independent millisecond rounding can shift the measured duration by one millisecond relative to the journal. A backwards interval or elapsed wall time diverging from the local monotonic clock by more than one millisecond invalidates the receipt. The callback samples its own boundaries separately from the meter. Both use the controller node clock. Keep independent clock proofs and the authenticated collector records.

The controller writes the receipt and completion bit together only after both local stops are confirmed. A receipt cannot establish successful collection. On a trusted read-only database connection, bind the opaque session ID as the first text parameter and inspect the claim by primary key.

```sql
SELECT completed, encode(binding, 'hex') AS binding_sha256, result
FROM openshell_test.runtime_claims
WHERE id = sha256(convert_to($1, 'UTF8'));
```

Compare the binding against the original immutable assignment using `TrustedRuntime.Binding`. Check every identifier and compare the interval with the witnessed session in [accounting](openshell-accounting.md). Keep the evidence separate from empty workspace trials and customer reports. This operation measures controller inventory work only. It cannot prove customer execution, isolation or billable seconds.

The first claimed audit after upgrade adds the nullable result column and an owner index. Allow for the schema lock and index scan during maintenance. A completed legacy row without a receipt stays consumed. A failed or ambiguous attempt can have real activity in the journals even without a result. Stop and reconcile any missing or disputed evidence before another assignment. Never delete claim identities or reset completion to retry work. Keep the restricted database, raw journals and receipts through every covering retention period and while any discrepancy is unresolved. No automatic deletion runs here.

## Connect the controller

Use one authority and one private owner per worker boot. Run in the trusted controller boundary with allocation metering enabled and a pinned route. Supply the controller method from [the placement change](https://github.com/octogee-ai/octogee-cloud/pull/1765) directly. The controller retains its own database pool and provider credentials. Never give a workload or the standalone collection chart those credentials.

```go
// fixedOperation has signature func(context.Context, openshellruntime.Request) error.
// dispatch is a trusted host loop. This single-job example drains on return.
return openshellruntime.Serve(ctx, cfg, controller.PlacementAuthority, fixedOperation,
    func(ctx context.Context, submit openshellruntime.Submit) error {
        return submit(ctx, assignment)
    })
```

Use the [meter directory and UID rules](openshell-meter.md#trusted-linux-observer). Set `cfg.Lifecycle` from the private owner configuration, `EvidenceDir` to its own 0700 directory and `Realm` to the registered realm. Choose `MaxConcurrent` from 1 through 32 within the worker's admitted budget. The operator supplies the actual Linux boot ID. A separate dedicated meter UID delivers observations to the collector. Only the meter needs the collector identity.

- Derive the tenant, Builder, placement, epoch and workspace ID from the trusted assignment. Use opaque workload and session IDs. A submit call reserves one slot, rejects a busy placement or workspace and uses new attempt IDs on resume. Bound caller concurrency and join submissions before exiting the dispatch loop.
- The controller resolves ownership, verifies the live provider grant and workspace, then checks the lease again. The runtime requires a confirmed workload start before dispatch. After probing the provider and rereading the lease, it authorizes dispatch through the controller's guarded workspace check. The controller checks the exact binding, serializes provider removal against the grant check and rejects a racing fence. Keep all grant changes under that controller. Out-of-band provider changes cannot be made atomic with a local callback.
- The lease ends at the original controller expiry or after the two-minute slot budget, whichever comes first. A renewal cannot extend the job. An earlier caller deadline cancels the operation independently. Admission and completion check both wall and monotonic time. During work a local timer checks expiry every 250 ms, even while another check is in progress. The provider check runs every five seconds with a three-second deadline. Suspension and scheduling delays can delay cancellation. An operation must honor cancellation and join all children before returning.
- An empty workspace, an idle dispatcher and a rejected preflight create no sessions. Running time measures the occupied workload slot from the start observation through cleanup. Session time begins after provider and lease checks. It covers dispatch, the operation and its cleanup. The runtime samples both stops together when the operation returns. These are elapsed times, independent of CPU usage. Overlapping sessions count once in Builder time. Keep integer milliseconds through aggregation and divide by 1,000 for display.
- A failed call may have run. Never resubmit it automatically. Keep the host running to deliver the journal. A completed submit confirms local evidence only. Check the collector, pending facts and [reports](openshell-pool.md) separately before claiming delivery.

## Handle an interruption

Both workload and session admission end with a guarded provider check after any wait for the writer. A fence observed during start confirmation immediately cancels the affected job, even between periodic checks. The job must finish cleanup before the worker records its stop.

The worker checkpoints both stop observations together before either can be confirmed. A historical fence blocks later admissions even if the admission reader still returns active. If the fence predates an accepted start by more than the controller's two-second clock allowance, the worker stops admitting work and leaves the observations unconfirmed for reconciliation. Within that allowance, the collector still applies the actual cutoff.

After a refused reservation the owner retains a withdrawal generation for that ordinal. Old direct observations cannot occupy it after a restart. Retain the current reader for recovery. Older readers cannot interpret checkpoints with a withdrawal marker or pending dispatch. Once staging or withdrawal metadata is committed, the journal keeps the `openshell-committed-v2` header even when the queue empties. A writable reopen also marks verified older journals containing this metadata. Read-only replay leaves them intact. Keep a compatible recovery binary available before upgrading.

The final admission runs after the provisional session record is synced. A definite refusal restores the prior checkpoint before another job can write. Only the owner can do this during that dispatch. A crash in this window leaves ambiguous evidence for reconciliation. Keep admission fast. The ordered writer allows up to ten seconds for the provider and lease checks. Other jobs capture their stop timestamps immediately and wait in order for persistence. If a stop arrives during session admission, the writer withdraws the reservation, processes earlier stops and repeats admission before dispatch. A crash before that write requires independent reconciliation.

The owner syncs a provisional reservation before admission. It samples the session clock after the checks and hands off without another blocking write. The next confirmation, staging write or clean close persists the effective timestamp. A crash before that write leaves a provisional tail that cannot become a confirmed observation. Up to 96 observations and 480 KiB of pending JSON can wait for confirmation. Budget for the full boot log and both journals too. Stop before consuming the 100,000-record boot limit. A pending head requires a staging-aware reader. A confirmed prefix remains replayable even when the next observation is unresolved.

The runtime retries a timed-out or capacity-limited historical lookup twice with the original observation. A binding mismatch, exhausted retries or a storage fault fences admissions. Keep the original evidence, boot and source volume. Inspect `Owner.Staged()` and `Owner.Status()` under exclusive ownership. Reconcile ambiguous dispatches and missing stops against independent evidence. Only confirm a proven exact pending observation in sequence with its authoritative historical binding. Do not restamp, invent a completion, drop the head or start a second writer. The live runtime refuses to resume with staged observations or open attempts. [Recovery replay](openshell-meter.md#recover-an-interrupted-same-boot-owner) delivers confirmed evidence only.

## Reproduce the isolated check

Use Bash, Python 3.13 or later with `os.waitid` and `WNOWAIT`, Docker and a local Go toolchain matching [the module](../core/go/go.mod). The supervisor checks for these process controls before starting Go. Use a local Docker daemon with access to the temporary directory. For a named Docker context the runner resolves and pins its Unix socket before launching the fixture. An explicit `DOCKER_HOST` without a named context must already point to the intended daemon. Prepopulate the verified Go module cache for the Linux target and the CI-pinned PostgreSQL Alpine image before entering the offline environment. The fixture disables toolchain and dependency downloads, including direct module fetches. Run from the repository root.

```sh
bash scripts/ops/qualify-openshell-runtime.sh postgres@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93
```

The check uses two non-root Linux identities in a disposable container with external networking disabled. Jobs and placement inventory are fixtures. The worker, local socket, meter, loopback mutual TLS, PostgreSQL collector and report code run together. It tests idle accounting, concurrent sessions, cancellation, loss of an acknowledgment after commit and final delivery. Hosted identity isolation, capacity, failover, operator recovery and real workload performance still require separate qualification.
