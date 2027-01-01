# Admin API routes for automation

The fleet controller makes no decision about when to add, drain or retire a
shared gateway. A program that does, such as a product's own controller, is an
Admin API client like `octogee-fleet`. It sends an OIDC ID token whose
verified email is in the fleet controller's `fleetIdentity.operatorEmails`, or
an operator JWT bound to `FLEET_OPERATOR_TOKEN_AUDIENCE`. `/api/admin/*`
enforces pre-auth and post-auth rate limits (`DEFAULT_ADMIN_RATE_LIMIT_MAX = 600`
requests/minute per authenticated operator).
The [`octogee-fleet` Admin API contract](https://github.com/octogee-ai/octogee-fleet/blob/main/docs/admin-api.md)
covers identity, errors, `Idempotency-Key` and `dryRun`, which apply here too.

Products using the platform API with an application user's bearer token can
[verify the signed-in administrator and deployment](admin-identity.md)
before sending a command. That endpoint belongs to the platform API. The
fleet controller has its own operator authentication as described above.

Every route below that changes state writes an operations-journal audit under
the caller's identity. A route that finds its precondition no longer holds
writes nothing else and answers `409` with `"code": "precondition-failed"`.
The client reads the fleet again and decides afresh.

## Shared gateway automation state

The fleet controller keeps one record for shared gateway automation: an
`actionSequence`, the time of the last action, and the replacements in
progress, each `{sourceGatewayId, targetGatewayId, updatedAt}`. It stores the
record and never reads it to decide anything. A change carries
`automationState: {expectedSequence, replacements}`; the change applies only
while the stored sequence equals `expectedSequence` (`null` when no record
exists), and it writes the sequence plus one and the given replacements in the
same transaction.

Shared gateways that automation adds are recorded as added by automation, and
the routes below act only on those.

## `GET /fleet/state`

The [fleet state JSON Schema](contracts/fleet-state.schema.json) defines the
response envelope and the fields needed to identify each record. Its `examples`
array contains a full snapshot and a filtered operation read. Use the schema
from the same Cloud revision as your deployment. The handler tests exercise
the schema with each selector and a target-bound release assessment.

A full read returns one consistent snapshot. Additional fields may appear.
For a filtered read, compare the returned `sections` with the set you asked
for. Check operation statuses and any requested target SHA before acting on a
snapshot. The response schema alone cannot verify what you requested.

An invalid selector or malformed SHA returns HTTP 400 with the error shape in
`#/$defs/error`. A target lookup can also return 404 for a missing manifest,
409 for a mismatched manifest or 503 if the release authority is unavailable.
Treat these as failed reads. An empty fleet is a successful read with empty
collections.

`config.sharedGatewayAutoscaling` is `null` when the stored dial is malformed.
`operations` holds the operations in the statuses named by
`?operationStatus=` (default `pending,running`). `latestReleasePayloadHashes`
covers shared gateways only and is `null` for one whose latest release has no
readable payload. `platformCurrentSharedGatewayIds` contains gateways with the exact
platform release and those verified to run equivalent Shared software and configuration.
For a build-tag change, verification requires matching immutable gateway and edge
images, OpenClaw source, installed intent, override bytes and the complete rendered
manifest at the deployed Helm revision. Without that proof, rollout follows the normal
replacement path. The durable release hashes retain their original values.
Each user includes `uid`, `slug`, `admitted`,
`accountLifecycle`, `provisioning.status`, `gateway.gatewayId`,
`openclaw.managedBy` and its restore and source-transfer fences.

### Selecting sections

`?sections=` names the sections to answer, comma-separated, from `config`,
`sharedPoolAutomation`, `users`, `gateways`, `releases`, `assignments`,
`runtimes`, `operations`, `migrations` and `placementAutomation`. Without it the answer is the one
described above. With it the answer always carries `generatedAt`,
`fleetControllerStartedAt` and `sections` (the selection in the order listed
here), then each selected section, all from one read-only transaction that
reads only the records those sections need. An unknown or empty name, or a
repeated `sections` parameter, answers `400`.

```json
{
  "generatedAt": 1794268800000,
  "fleetControllerStartedAt": 1794268000000,
  "sections": ["users", "gateways", "releases", "migrations"],
  "users": [],
  "gateways": [],
  "platformArtifactHash": null,
  "latestReleasePayloadHashes": {},
  "platformCurrentSharedGatewayIds": [],
  "gatewayReleases": {},
  "migrations": []
}
```

- `config`, `sharedPoolAutomation`, `assignments`, `runtimes` and `operations`
  are the fields of the same name above; `operations` still follows
  `?operationStatus=`.
- `users`: each user carries the fields above, plus what placement reads:
  - `provisioning.startedAt`
  - `openclaw.status`
  - `gateway`: the full gateway mirror (`gatewayId`, `gatewayAssignedAt`,
    `gatewayProfile`, `controlUiEnabled`), or `null`
  - `activationLease`: the stored lease (`leaseId`, `generation`, `status`,
    `targetGatewayId`, `sourceGatewayId`, `sourceAssignmentEpoch`,
    `lastActiveAt`), or `null`
  - `fences`: every fence the user holds (`restoreFence`,
    `computerRecovery`, `migration`, `pendingNativeSchedulerRetirement`,
    `runtimeReset`)
  - `home`: the user's home record (`computer`, `homeCheckpoint`, `homeDisk`,
    `homeStorage`, `homeMigration`, `homeErasure`, `homeCapacity`,
    `projectStorageNativeBoot`), each present only when stored
- `gateways`: each gateway root, plus its Kubernetes reading:
  ```json
  {
    "kubernetes": { "status": "ready", "totalPods": 1, "readyPods": 1, "ageMs": 30000 },
    "kubernetesObservedAt": 1794268770000
  }
  ```
  `status` is `ready`, `not-ready`, `missing` or `unknown`. The fleet
  controller observes every gateway's pods and stores the result on the
  runtime, rewriting it at least every two minutes. A stored observation older
  than four minutes is reported as `unknown` with its `ageMs` and
  `kubernetesObservedAt` kept, and its pod counts `null`. A gateway with no
  runtime, no observation, a malformed one or one stamped in the future is
  `unknown` with `ageMs` and `kubernetesObservedAt` `null`. The reading is never
  inferred from anything else.
- `releases` returns `platformArtifactHash`, `latestReleasePayloadHashes`,
  `platformCurrentSharedGatewayIds` and `gatewayReleases`. The last is keyed by
  nonretired gateway ID and contains the latest and live release numbers and
  verified payload hashes. An absent `installedPayloadHash` means no installation
  reading was supplied. An explicit `null` means installation was unverified.
  Without a platform artifact, `platformCurrentSharedGatewayIds` is empty.
  Add `&targetSourceSha=<full source SHA>` to a request selecting `releases`
  to include `gatewayReleaseAssessment`. The authenticated
  `GET /release-status?targetSourceSha=<full source SHA>` returns just this
  field. Both routes resolve the immutable release and return its `sourceSha`,
  `payloadHash` and a `gateways` map keyed by every nonretired gateway ID.
  Each entry has a `state`, `action`, human-readable `reason` and optional
  `since` in epoch milliseconds. The product applies its pins and operator
  exclusions separately.

  Only `current` proves installation. Shared requires the target live release,
  verified deployed software and a converged runtime. A retained VM requires
  a live release with matching isolated gateway and edge image digests and
  OpenClaw source, plus an installed image receipt for that instance.
  A suspended guest can retain its receipt while parked. A running guest needs
  a fresh receipt. A successful operation alone never proves installation.

  Act only on `pending` rows with action `prewarm` (empty suspended Builder)
  or `reconcile-live` (serving Builder with an active lease). Shared replacement
  remains with the pool controller. Other states carry action `none`.
  `queued`, `upgrading` and `superseded` indicate work in flight.
  `deferred`, `blocked` and `failed` explain why to wait or investigate.
  A recorded refusal on the last environment prewarm holds the same guest
  target and allocation for 15 minutes or until the owner or gateway changes.
  Failed attempts and older refusals without reasons have a five-minute retry
  delay.
- `migrations`: the `migrate-user` operations that are `pending` or
  `running`, whatever `?operationStatus=` says. Each carries
  `sourceRecoveryPending` (see [Source recovery](#source-recovery)).

### Source recovery

`sourceRecoveryPending` is `true` while the operation runner still owns the
source side of a `migrate-user` operation: it may yet resume, roll back or
recover the user on the source gateway, so the target must not be retired and
the lease must not be failed. It is derived from the stored operation alone.
It is `true` when either holds:

- the operation is the activation operation of an activation lease
  (`builder-activate-<gateway>-g<generation>`, source
  `builder-activation-lease`, from a shared gateway, scheduler handoff staged
  after cutover), with no cutover committed, not rolled back, and `pending`,
  `running`, or `failed` after an attempt that held, or may have held, the
  source (a source-only recovery, a forward recovery checkpoint, or attempt
  evidence that is missing or includes `quiesce-source`);
- or the operation is `pending`, `running` or `failed` with a complete
  scheduler handoff that has not been released (`schedulerHandoffReleased`
  is `false`).

The `migrations` section lists only `pending` and `running` operations. A
failed activation still recovering its source is read with
`GET /operations/<id>` or `GET /operations/lookup`, which carry the same
field on every `migrate-user` operation, in every status.

**For client authors:** an absent `sourceRecoveryPending` means unknown, and
the client withholds the cleanup it guards, exactly as for `true`. Only an
explicit `false` lets it proceed. An older server does not send the field.

The read can be stale, so the verbs check it again inside their own
transaction, against the activation operation
`builder-activate-<gateway>-g<generation>` of the lease or allocation they
act on. The verbs refuse every reason.

- `activation-lease/fail` whose `operationId` is that activation operation is
  refused whenever its source recovery is pending.
- `retire-owned` with any reason (including the `parked-computer-replaced`
  retirement that `allocate` makes of an obsolete parked gateway) is refused
  while the activation is `failed` and its source recovery is pending. While
  the activation is `pending` or `running`, first attempt or re-armed
  recovery, `retire-owned` is refused earlier by the in-flight migration
  fence, with `reasonCode` `retirement-blocked` (`user migration is in
  flight for gateway <gateway>`).
- `activation-lease/fail` for another cause and `recover-unreachable` are
  refused while the activation's source recovery is pending and the
  activation is `failed`, or is a re-armed source-only recovery
  (`recoverSourceOnly`) that is `pending` or `running`: that recovery could
  still be paused under it. While a first attempt is `pending` or `running`
  they are admitted.

A refusal answers `409` `precondition-failed` with `reasonCode`
`source-recovery-pending`, dry runs included.

#### A failed activation that cannot recover

For a failed activation, `sourceRecoveryPending` clears only when the
operation is rolled back, commits its cutover, moves to the v2 migration
record, or is re-armed and that recovery finishes. The scheduler release loop
skips these operations, and the fleet controller re-arms one only while it
still owns the source and the target still matches the lease. A failed
activation that can no longer be re-armed keeps the verdict `true`, and every
verb above stays refused for that gateway and generation.

The fleet controller logs this once per operation revision, at warning
level:

```text
[migration-recovery] ⚠ <operation> failed while holding its source and its source recovery cannot be re-armed; sourceRecoveryPending stays true and isolated placement verbs for <gateway> answer source-recovery-pending
```

`GET /operations/<operation>` shows it as a `failed` `migrate-user`
operation with `sourceRecoveryPending: true`. The escape is an operator
retirement of the gateway, `DELETE /gateways/<gateway>`, which does not run
this check. The Admin API has no route that marks an operation rolled back.

## Operation reads

`GET /operations/<id>` answers `{operation}` or `404`. `GET /operations/lookup`
reads up to 200 operations in one request, named as a comma-separated `ids`:

```
GET /operations/lookup?ids=builder-activate-alice-xs-12345678-g3,builder-return-alice-xs-12345678-g3
```

It answers `{operations, missing, generatedAt}`: `operations` holds each
operation that exists, in the order asked, in the shape `GET /operations/<id>`
answers, with `actorEmail` resolved in one account lookup for the batch;
`missing` lists the ids with no operation. It reads operations only, not
audit records. `ids` must be given once and hold 1 to 200 distinct non-empty
ids. Otherwise the call answers `400` with an `error` naming the problem:
`ids` missing, given twice, empty or holding an empty id, repeating an id, or
holding more than 200. It counts as one request against the per-caller limit
of 300 requests a minute.

The request line and headers together must fit the server's 1 MiB header
limit (`http.DefaultMaxHeaderBytes` in Go's `net/http`, since `MaxHeaderBytes`
is not overridden on the fleet controller's `http.Server`); a longer request is
refused with `431` before the route runs. Fronting load balancers or reverse
proxies may enforce a smaller request-line or header limit (for example, the
bound of 200 assumes ids of about 45 characters, the length of the activation
and return operation ids, about 9 KiB of query), so a client asking for longer
ids sends fewer per request.

A refused precondition answers `409` and is logged as the warning
`fleet mutation refused`, with its failed audit entry kept.

## `POST /operations/<id>/cancel`

Cancels a `migrate-user` operation that has not committed. The body is
`{"reason": "..."}`. A pending move that has not been claimed ends `failed`
with no gateway call. A claimed move from a shared gateway, stopped before its
final copy, is handed to the move's own rollback: the next tick releases the
target's copy, resumes the source and restores its schedules if it was
quiesced, clears the migration fence and ends the operation `failed` and
rolled back. When the target is a pod-backed gateway whose pods have all
failed, never started or are gone, the rollback releases nothing on the target
and still finishes; a target pod still running, even while terminating, is
released first. A parked move is resumed for the rollback. The answer is `202`
with `{operationId, cancelled: true}`, and the same answer, with no change,
for a move already cancelled.

Anything else is refused with `409`, `code: "precondition-failed"` and one of
these `reasonCode` values; nothing changes:

- `not-a-move`, `operation-finished`, `move-not-cancellable` (a durable
  rebuild, a superseded move, a move from another controller, or a pending
  move that carries a claim).
- `move-committed`: the cutover committed or forward recovery was recorded.
  The move only finishes forward.
- `final-copy-started`, `return-in-flight`: from the final copy on, and for a
  started return from an isolated gateway, the target may hold the only
  complete copy of the home.
- `source-replaced-after-quiesce`: the source pod observed now is not the one
  the move quiesced.
- `rollback-in-progress`, `source-resume-pending`, `transfer-in-flight`:
  the move is in a step that ends by itself. Cancel again after it.
- `pods-unobserved`: the source gateway's pods could not be observed.
- `operation-changed`: the move advanced while the cancel was recorded. Read
  it again; a move that committed meanwhile is refused.

## `POST /operations/<id>/recover-missing-schedules`

Explicitly recovers a pre-#1583 committed `native_return` (`migrate-user`)
operation stuck in `restore-schedules` after a Shared target pod replacement
when `NativeExport["snapshot"]` is absent and the source `ScheduleCheckpoint`
has already been overwritten. The body is
`{"reason": "...", "confirmEmptySchedules": true}`. Both a non-empty trimmed
`reason` and `confirmEmptySchedules: true` are required (otherwise `400`).
Supports `?dryRun=true` and `Idempotency-Key`.

When all preconditions hold, the handler records an empty portable snapshot
(`version: 1`, matching `operationId` and `agentIds`, empty `jobs` and
`scratch`) alongside `operatorRecoveredAt`, `operatorRecoveredBy`,
`operatorRecoveredReason` and `operatorRecoveredAuditId` on
`ScheduleTransfer.NativeExport`, clears `nextAttemptAt`, updates
`lastProgressAt`, writes a completed audit entry (`forced: true`), and wakes
`journal-operations`. Answers `202` with `{operationId, recovered: true}`. If
the operator recovery snapshot was already written, answers `202` with
`{operationId, recovered: false, alreadyPresent: true}` and makes no change.

Anything else is refused with `409`, `code: "precondition-failed"` and one of
these `reasonCode` values; nothing changes:

- `not-a-move`, `operation-not-running`, `move-not-committed`, `wrong-step`:
  the operation must be a running, committed (`cutoverCommittedAt` set)
  `migrate-user` whose last step is a running `restore-schedules`.
- `target-pod-not-replaced`: `output.replacedPodUid` is missing or empty.
- `not-a-native-return`: `output.returnInstance` is missing or empty.
- `scheduler-migration-missing`: `schedulerHandoff.migrationId` is missing or
  empty.
- `operation-scope-invalid`: `input.uid` or `input.userSlug` is missing or
  mismatched.
- `schedule-transfer-missing`, `schedule-already-restored`,
  `native-export-missing`, `native-export-mismatch`: the `mig-<id>` transfer
  must exist, be unrestored, and carry a `nativeExport` matching
  `schedulerHandoff.migrationId`.
- `native-export-agents-invalid`: `nativeExport.agentIds` must be a non-empty
  unique list of agents owned by `userSlug`, including
  `octogee-<userSlug>-coach`.
- `snapshot-already-present`: `nativeExport.snapshot` is already present from
  normal `NativeStage` (not a prior operator recovery).
- `operation-changed`: the operation or schedule transfer changed while
  recording recovery.

## `POST /shared-gateways`

Adds a running shared gateway on the fleet controller's platform build and
enqueues its `add-gateway` operation.

```json
{ "gatewayId": "shared-0123456789ab", "reason": "platform-replacement", "replacesGatewayId": "shared-a", "automationState": {} }
```

`reason` is `minimum-replicas`, `scale-out` or `platform-replacement`;
`replacesGatewayId` goes with the last only, and must name a shared gateway
automation added. `gatewayId` is optional. Answers `202` with `gatewayId`,
`operationId` and `automationSequence`.

The add verb creates a shared gateway whenever its preconditions hold. The
platform enforces no pool size: a client is responsible for its own floor and
ceiling. Each add advances the automation sequence, so concurrent or replayed
adds from one read fail closed, but a client that keeps re-reading and adding
grows the pool until its own ceiling stops it.

## `POST /shared-gateways/<gateway>/desired-status`

```json
{ "decision": "begin-drain", "expectedUpdatedAt": 1794268800000, "expectedAssignmentCount": 3, "automationState": {} }
```

`begin-drain` moves a running gateway to draining, `resume-member` a draining
one back to running, and `supersede-replacement` a running or draining one to
running. The gateway's `updatedAt` must be unchanged and, when
`expectedAssignmentCount` is given, its assignment count must match. Journals
operation `shared-pool-scale-<sequence>`.

## `POST /shared-gateways/<gateway>/retire`

```json
{ "expectedAutomationSequence": 4, "expectedUpdatedAt": 1794268800000, "expectedAssignmentCount": 0 }
```

Claims the retirement as `DELETE /gateways/<gateway>` does, with operation
`shared-pool-retire-<gateway>`, after the same checks as `desired-status`.

## `POST /shared-gateways/replacements/<source>/finish`

```json
{ "departedGatewayId": "shared-a", "expectedAutomationSequence": 4 }
```

Drops the replacement of `<source>` once the departed gateway's record is
gone.

## `POST /shared-gateways/<gateway>/add-operations/<operation>/complete`

Marks a running `add-gateway` operation that automation started as succeeded,
when the gateway runs its desired release and its runtime serves it, ready, on
the image the operation added, and the operation was claimed before the
running fleet controller started. This finishes an add whose worker stopped
with a previous fleet controller; an add the running controller claimed stays
with its worker.

## Retired isolated gateways

An isolated gateway allocated to a user keeps its record after its
retirement until a client deletes it. The fleet controller never decides that
on its own.

### `GET /isolated-gateways/retired`

One read-only transaction over every retired isolated gateway that carries an
allocation:

```json
{
  "gateways": [{
    "gatewayId": "alice-xs-12345678",
    "ownerUid": "uid-alice",
    "allocationGeneration": 1,
    "retirementOperation": { "id": "placement-retire-uid-alice-alice-xs-12345678-g1", "kind": "retire-gateway", "status": "succeeded", "placementRetirement": true, "failedRetryably": false },
    "unreleasedHandoffOperationId": null,
    "ownerGatewayId": "shared-a",
    "activationLeases": [{ "uid": "uid-bob", "status": "parked" }]
  }]
}
```

`retirementOperation` is the operation that holds the retirement claim, or
`null` when it is gone. `placementRetirement` says whether that is the
placement retirement of this owner and generation, the only one the verbs
below act on. `failedRetryably` is the fleet controller's own classification:
the stuck-operation reaper failed it, or it failed only because the stopped
gateway's agent-store database sessions were still draining.
`unreleasedHandoffOperationId` names the activation or return operation of
this generation whose scheduler handoff is not released. `ownerGatewayId` is
the gateway the owner's record points at, and `activationLeases` lists every
user whose activation lease targets the gateway, with its status. With no
retired isolated gateway the read touches the gateway roots only.

### `POST /isolated-gateways/<gateway>/retirement/rearm`

```json
{ "ownerUid": "uid-alice", "allocationGeneration": 1 }
```

Returns a placement retirement that failed retryably to `pending`, clearing
its attempt, so the operation runner drives it again. In one transaction it
checks that the gateway is retired, owned by `ownerUid`, an isolated
allocation of `allocationGeneration`, that its retirement claim is the
placement retirement and that operation exists, that the owner's record no
longer points at the gateway, and that the operation failed retryably.

### `POST /isolated-gateways/<gateway>/delete-retired`

Same body. After the same checks, with the retirement `succeeded`, no
unreleased scheduler handoff, and no user holding a `requested`,
`provisioning`, `activating`, `active` or `returning` activation lease on the
gateway, it clears a failed activation preparation of
that generation from the owner, deletes the gateway's recovery operation and
receipt, and deletes the root with its releases, fenced on the
`retirementVersion` it read. These are separate writes, as before the verb
existed. The root delete runs in its own transaction, which checks again that
no user holds a live activation lease on the gateway. A root whose retirement
changed after the checks, or that a live lease now targets, answers `409` and
stays, and a failed write answers `500` and leaves the root for the next
call. The retirement and activation journals stay.

## Placement automation

These verbs carry out the placement steps for users who already have an
assignment, and the shared pool steps. The client decides which step to take
and when; the fleet controller makes no placement decision of its own. Each
verb checks its facts again inside the transaction that writes it, and derives
its operation id from the request, so a repeat is answered with
`already-committed`, `already-enqueued`, `already-scheduled` or
`already-superseded` and writes nothing new.

### Fleet state

The `placementAutomation` section of `/fleet/state` always answers
`{"owner": "client", "phase": "client", "yieldedAt": …}`: the client owns
placement. `yieldedAt` is the stored time of an earlier handover, or `null`.

### What a 409 means

| `code` | Meaning | What the client does |
|---|---|---|
| `precondition-failed` | A fact the client acted on has changed, such as an epoch, a release, the pool, a lease or the target's load. `error` names it for people; `reasonCode` names the cause for machines. | It logs the refusal and decides again from a fresh read on its next tick. It never retries within the same tick. |
| `observation-unknown` | The fleet controller's live read of the gateway's pods failed, or returned no status, an `unknown` status or a malformed one. `error` names the read failure when there was one. Nothing changed. | It tries again on a later tick. |

Every `precondition-failed` from a placement verb carries `reasonCode`, one
of the values below; a new cause gets a new value. `error` stays the
human-readable message, and the isolated verbs keep it in `reason` too. A
client treats an absent or unknown `reasonCode` as an unclassified refusal.

| `reasonCode` | Cause | Verbs |
|---|---|---|
| `migration-terminal` | The migration operation ended and cannot be re-armed. The user stays on the source until an operator retries or moves them; other users can still move. | `placement-migrations` |
| `user-held` | The user's own state blocks a continuous placement or drain move, such as an operator hold, a suspended account or an unconfirmed scheduler retirement. Other users can still move. | `placement-migrations` |
| `shared-drain-superseded` | The shared drain no longer authorizes the migration: its source stopped draining or is restarting, its target stopped running, or their pairing changed. The client stops that drain and goes on with its pass. | `placement-migrations` |
| `gateway-load-changed` | The target has more users assigned or arriving than `expectedTargetUsersAtMost`. | `recover`, `placement-migrations` |
| `gateway-at-capacity` | The target reached the assignment limit of its shared pool. | `recover`, `placement-migrations` |
| `gateway-not-ready` | The target is not ready to take a user. | `recover`, `placement-migrations` |
| `account-not-interactive`, `user-not-admitted`, `user-provisioning-not-started`, `restore-in-progress`, `source-transfer-in-progress`, `runtime-reset-pending`, `migration-in-progress` | The user cannot be placed now; the value names the reason. A drain move answers `user-held` instead. | `placement-migrations` |
| `shared-pool-unconfigured` | The shared gateway pool is not configured. | shared verbs |
| `target-not-shared` | The target is not in the shared gateway pool. | `recover`, `runtime-reset` |
| `source-not-proven-unavailable` | The source is ready, has a fresh heartbeat, still has pods, is in an active roll, or changed too recently. | `recover` |
| `assignment-changed` | The operation id does not match the user's current source assignment. | `placement-migrations` |
| `roll-not-eligible` | The roll recovery is not eligible. | `roll-recovery` |
| `drain-move-not-supersedable` | The drain move cannot be superseded. | `supersede` |
| `fleet-state-changed` | A fleet state fence changed, such as a source epoch, a target heartbeat or a previous recovery. | `recover`, `runtime-reset`, `restore-serving`, `schedule-restore` |
| `source-recovery-pending` | The activation operation is still recovering its source. | `retire-owned`, `activation-lease/fail`, `recover-unreachable`, `isolated-gateway/allocate` |
| `user-slug-missing` | The user has no slug. | `isolated-gateway/allocate` |
| `gateway-not-owned` | The gateway is not owned by the user. | `retire-owned`, `recover-unreachable` |
| `retirement-blocked` | A retirement fence failed; `error` says which. | `retire-owned` |
| `isolated-fence` | A lease or isolated gateway fence changed. | isolated verbs |
| `retained-computer-plan-mismatch` | The user's retained computer does not fit the requested sizing key: the home size, machine type, provisioning model or desktop differs. The answer stays the same until the user's sizing key changes. | `home/prepare`, `isolated-gateway/allocate` |
| `scheduler-retirement-pending` | The user's retained computer was powered off and must start once more before the user can run on a profile without a home disk. The answer stays the same until that computer has started on its own sizing key. | `isolated-gateway/allocate` |
| `source-not-stranded` | The user has no quiescing assignment left by a failed move of that user out of that gateway. | `restore-serving` |
| `migration-in-flight` | The move that closed the source is pending or running again, or another operation for the user or for the source gateway is pending or running. | `restore-serving`, `schedule-restore` |
| `restore-in-progress` | A restore for the user has not settled, even if its operation ended, so the user's gateway cannot be cleared. Let the restore finish. If a schedule restore retry left the fence, confirm its result and call `schedule-restore/release`. | `unassign`, `PATCH /users/<uid>/placement` when parking or releasing |
| `rollback-not-proven` | The failed move committed its cutover, holds forward state, its recorded steps do not show the target unmount tried and only the source ingress left to resume, the target unmount it left unconfirmed has no current target heartbeat to prove it, or an earlier attempt did not finish its rollback. | `restore-serving` |
| `account-not-active` | The user's account is suspended, scheduled for deletion or being erased, so the user is not served. | `restore-serving`, `schedule-restore` |
| `source-gateway-retired` | The source gateway has no root or its desired status is `retired`; its ingress cannot be resumed. | `restore-serving`, `schedule-restore` |
| `source-gateway-paused` | The source gateway's desired status is `paused`; its ingress cannot be resumed until the gateway runs again. | `restore-serving`, `schedule-restore` |
| `schedule-transfer-missing` | The failed move stored no schedule transfer for its latest attempt, so there is nothing to restore. | `schedule-restore` |
| `agent-store-cell-mismatch` | The user, source gateway, and target gateway do not belong to the same PostgreSQL agent-store cell (`agentStoreShardId`). | `placement-migrations` |

A `409` that carries `auditId` and no `code` is an `Idempotency-Key` replay. It
answers with the audit of the earlier call instead of acting twice. With
`?dryRun=true`, a verb runs its whole transaction and then rolls it back. It
answers with the plan, or with the same `409` the real call would give.

### Target load

`expectedTargetUsersAtMost` is the client's own cap for the target gateway; the
platform holds no capacity number. The verb counts the distinct users on the
target other than the user being moved. A user counts if they have an
assignment on the target or a pending or running `migrate-user` operation
toward it. The verb answers `precondition-failed` when that count exceeds the
cap. To leave room for the user being moved, a client with a cap of `N` sends
`N - 1`. A repeat of a step that already took effect is answered `already-*`
before the load is counted, so a target that filled since then does not turn
the repeat into a refusal.

### `POST /shared-gateways/<source>/users/<uid>/recover`

```json
{ "slug": "alice", "toGatewayId": "shared-b", "expectedSourceEpoch": 3, "expectedTargetUsersAtMost": 9, "sourceUnchangedForAtLeastMs": 300000 }
```

Recovers a user off an unavailable shared gateway onto a peer, keeping the
user's home. Operation `recover-shared-<uid>-<source>-<epoch>`.

The client's view that the source is unavailable is advisory. After the owner
check and before the transaction, the fleet controller reads the source's pods
from Kubernetes itself: a live read made for this call, not a cached
observation. In the transaction, a recovery that already committed answers
`already-committed` first, whatever the source looks like now. Otherwise the
verb proceeds only when all of these hold:

| Fact | Refusal when it does not hold |
|---|---|
| Kubernetes reports the source `missing` | `ready`: `precondition-failed`, "observed ready". `not-ready`: `precondition-failed`, "still has Kubernetes pods". No usable read, or a source that does not run as pods (a virtual machine runtime): `observation-unknown`. |
| The source's runtime heartbeat is not fresh (older than the gateway unreachable bound) | `precondition-failed`, "still has a fresh runtime heartbeat". |
| No roll is active on the source (desired release equals live release) | `precondition-failed`, "is in an active roll". |
| With `sourceUnchangedForAtLeastMs`: the source's root has not changed for at least that long (now minus its `updatedAt`) | `precondition-failed`, naming how long ago it changed. |

A dry run makes the same read and gives the same answers. The grace period
after a change to the source's root is the client's number: the platform holds
none and applies none by default. The server measures it against the root's own
`updatedAt`.

The verb also checks, in the same transaction, that:

- the source assignment is serving at `expectedSourceEpoch`;
- the target is in the shared pool, running its live release, serving, ready,
  and has a fresh heartbeat and a fresh ready Kubernetes observation;
- the target load is within the cap;
- the user has no unresolved restore or source transfer;
- a draining source is confirmed missing and its pending moves are unclaimed.

It then moves the assignment to the target at epoch `+1` and records a
succeeded `migrate-user` operation. Answers
`{"operationId", "outcome": "committed", "sourceKubernetesStatus"}`, or
`{"operationId", "outcome": "already-committed"}` for a repeat.

### `POST /users/<uid>/runtime-reset`

```json
{ "slug": "alice", "targetGatewayId": "shared-b", "expectedAssignmentEpoch": 4, "previousRecoveryOperationId": "recover-disposable-..." }
```

Resets the runtime of a user who was recovered from an isolated gateway onto a
shared gateway. Operation
`recover-disposable-reset-<uid>-<target>-<epoch>`. The verb checks that:

- the previous recovery operation is the succeeded isolated recovery that left
  this assignment;
- the assignment is a serving repair at `expectedAssignmentEpoch`;
- no reset is pending;
- the target is in the pool and freshly serving, and does not mount the user.

It then writes the pending reset marker on the user and bumps the assignment
epoch. Answers `{"operationId", "outcome"}`.

### `POST /shared-gateways/<source>/roll-recovery`

```json
{ "targetGatewayId": "shared-b", "expectedLiveRelease": 1, "expectedDesiredRelease": 2 }
```

Supersedes the roll of a shared peer when the roll has no live target and its
source gateway is gone. After the owner check, the fleet controller reads the
source's pods from Kubernetes itself, live, right before the transaction. The
client's own view only tells it when to ask. A read that fails or returns no
usable status, or a source that does not run as pods, answers
`observation-unknown`, except that a recovery already scheduled answers
`already-scheduled` first. In the transaction, the verb checks that:

- the source and the target are running shared pool members;
- the target's live, desired and latest releases match;
- the target serves its live release and every assignment on it;
- no migration involves the target;
- the source's status is `missing` and fresh.

It then appends a release that copies the live one and creates a `rollout`
operation, `recover-shared-roll-<source>-to-<target>-r<desired>-to-r<live>`.
Answers `{"kind": "scheduled" | "already-scheduled", "release", "operationId", "sourceKubernetesStatus"}`.

### `POST /users/<uid>/placement-migrations`

```json
{
  "slug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b",
  "source": "continuous-placement-policy", "operationId": "placement-<digest>",
  "sharedDrain": { "pairedTargetGatewayId": null }, "expectedTargetUsersAtMost": 9
}
```

Enqueues a `migrate-user` operation, which the operation runner drives. There
are three cases:

- **Placement:** `source: "continuous-placement-policy"` without `sharedDrain`.
- **Drain:** `continuous-placement-policy` with `sharedDrain`.
- **Activation or return:** `source: "builder-activation-lease"`. Its
  `operationId` must be the activation operation of `toGatewayId` or the
  return operation of `fromGatewayId`, or the verb answers `400`.

A new continuous operation's id must be the digest of the user, slug, source,
target and the user's current source assignment epoch. Any other id answers
`precondition-failed`. The verb also checks, in the same transaction, that:

- `slug` is the slug on the user's record;
- the user has no other pending or running `migrate-user` operation, or the
  verb answers `precondition-failed` naming it;
- the target load is within the cap;
- no operator holds the user;
- for a drain, the source is still draining and its replacement pairing is
  unchanged;
- for a return, both gateways' desired releases use the same guest images and
  OpenClaw source (except ephemeral-home builders, which cannot upgrade in
  place and require only that each desired release carries verified guest
  images and a valid OpenClaw source SHA, which may differ between the two
  gateways). Otherwise the verb answers `precondition-failed` with "migration
  endpoints not settled" and leaves the lease unchanged, because a `returning`
  lease stops a persistent source from taking the release it needs. Send the
  return again after the releases match.

When the operation exists, the verb does one of three things:

- A pending, running or succeeded operation is left as it is.
- A failed operation is re-armed only for a transient rollback, a pre-RPC authority failure, a completed
  source-only rollback, a repaired source, a startup or revision-not-ready
  return, an operator retry, or a drain move superseded by an activation.
- Any other ending answers `precondition-failed`.

A pending or running operation of the same id is answered `already-enqueued`
before the other-migration and load checks. Answers
`{"operationId", "outcome": "created" | "rearmed" | "already-enqueued"}`.

### `POST /placement-migrations/<operation>/supersede`

```json
{
  "uid": "uid-alice", "slug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b",
  "leaseId": "lease-one", "generation": 1, "targetGatewayId": "alice-xs-1", "activationOperationId": "builder-activate-alice-xs-1-g1"
}
```

Fails a pending drain move that the operation runner never claimed, so that
the user's activation can proceed in its place. The verb checks that the
operation is that never-claimed move, that the user still holds the
`provisioning` lease of that id and generation toward `targetGatewayId`, and
that the source is still draining. It marks the move failed and
`supersededBy` the activation. Answers
`{"operationId", "outcome": "superseded" | "already-superseded"}`.

## Isolated gateway lifecycle

These routes move a user's activation lease and retire the user's isolated
gateway. The caller decides when. The fleet controller re-reads the user and
the gateway, checks the fence the caller states, and performs the write and
any Kubernetes effect in one place.

Every route takes `dryRun` and `Idempotency-Key` as the contract describes,
and writes one journal entry per call under the caller. A dry run evaluates
every fence the real call does, reading only, and writes nothing. A route
whose fence no longer holds answers `409` with `"code": "precondition-failed"`
and a `reason`, writes nothing but the refused journal entry, and the caller
reads the user again. A malformed body answers `400`. Repeating a call whose
effect already applied answers `200` with the same body where the route says
so. Repeating an `Idempotency-Key` follows the contract: `409` with the
journal entry's id and status, not the first answer. A client treats that
`409` with status `completed` as success and reads the user again for the
result.

The lease routes take `leaseId` and `generation`, the lease the caller read.
`advance` and `fail` also take an optional `operationId`, the operation the
step belongs to. It must be one of the canonical ids for the lease's gateway
and generation (`builder-activate-<gateway>-g<generation>`,
`builder-return-<gateway>-g<generation>`,
`builder-recover-<gateway>-g<generation>` or
`placement-retire-<user>-<gateway>-g<generation>`),
`builder-authorization-ended-<gateway>`, or the id of a journal operation of
that user on that gateway, such as a migration the caller adopted. Any other
id answers `400` and writes nothing. The gateway is the lease's target for
`advance` and `targetGatewayId` for `fail`.

### `POST /users/<id>/activation-lease/advance`

```json
{ "leaseId": "lease-1", "generation": 3, "fromStatus": "activating", "toStatus": "active" }
```

Moves the lease one step: `provisioning` to `activating`, `provisioning` to
`active` (the user already runs on the target), `activating` to `active`, or
`active` to `returning`. Reaching `activating` or `returning` records the
given `operationId` as the lease's activation or return operation; without
one, it records the canonical id for the lease's gateway and generation,
`builder-activate-<gateway>-g<generation>` or
`builder-return-<gateway>-g<generation>`. Reaching `active` records the wake
duration once. Answers `{uid, leaseId, generation, status}`; a
lease already at `toStatus` for the same operation answers the same.
`precondition-failed` means the lease is another lease, another generation,
or at neither status.

### `POST /users/<id>/activation-lease/complete`

`{leaseId, generation, targetGatewayId, parked?}`. Closes a `returning` lease
once the user's record points away from `targetGatewayId`, and writes the
user's return receipt. `parked: true` says the gateway is kept for the next
activation, so the receipt names no retirement operation; otherwise it names
the placement retirement the caller starts with `retire-owned`. With demand
pending on the lease, and the user still entitled and on a serving shared
assignment, the next lease is a `requested` lease of the next generation;
otherwise the lease becomes `parked`, with a code saying why when demand was
dropped. Answers the lease now stored,
`{uid, lease: {leaseId, generation, status}}`. `precondition-failed` means
the lease is not that returning lease, or the user has not returned.

### `POST /users/<id>/activation-lease/fail`

`{leaseId, generation, targetGatewayId, message, operationId?}`. Marks a
`provisioning` or `activating` lease `failed`, recording `message` against
`operationId`: the recovery, retirement, authorization-ended or activation
operation that ended it. Without one, it records the canonical activation
operation `builder-activate-<gateway>-g<generation>`.
Answers `{uid, leaseId, generation, status: "failed"}`, also when the lease is
already failed. It refuses with `reasonCode` `source-recovery-pending` and
leaves the lease unchanged while the lease's activation operation still
recovers its source: always when `operationId` is that activation operation,
and for any other `operationId` when the activation has `failed` or is a
`pending` or `running` source-only recovery (see
[Source recovery](#source-recovery)).

### `POST /users/<id>/activation-lease/sizing-transition`

`{leaseId, generation, targetGatewayId, sizingKey}`. For an `active` lease on
`targetGatewayId`, records a return request on the lease (reason
`tier-change`) so the user's next activation uses the sizing profile of
`sizingKey`. The fleet controller reads the user's sizing key itself;
`sizingKey` is the new key the caller saw. Answers
`{uid, leaseId, generation, returnRequested: true}`. The lease stays `active`
with the request on it until the caller returns the user by advancing it to
`returning`. `precondition-failed` means the lease changed, the user is no
longer on that gateway or no longer has interactive access, the user's
current key differs from `sizingKey`, or that key's profile is not isolated.

### `POST /isolated-gateways/<gateway>/retire-owned`

```json
{ "ownerUid": "uid-alice", "generation": 3, "reason": "builder-returned" }
```

Retires an isolated gateway owned by `ownerUid` at allocation `generation`.
`reason` is one of `provisioning-timeout`, `provisioning-target-paused`,
`builder-authorization-ended`, `activation-failed`, `builder-returned`,
`operator-terminated`, `parked-computer-replaced` or `owned-gateway-not-kept`.
Optional fences: `leaseId`; `telemetryFenceOperationId` with
`telemetryFenceStatus` (`succeeded` or `terminal-failure`);
`authoritativeGatewayId` with `authoritativeLeaseStatus` (`provisioning`,
`activating` or `returning`); `zeroWorkloadRecoveryOperationId`.
`telemetryFenceOperationId` follows the operation id rule of the lease routes,
for `ownerUid`, this gateway and `generation`: any other id answers `400` and
writes nothing. The zero-workload receipt must be a succeeded recovery of
this user, gateway, lease and generation.

It claims the retirement and writes the placement retirement operation in one
transaction, and answers `{gatewayId, operationId, retired: true}`. The
operation runner then drains and deletes the gateway; while it runs, the
gateway reads as `retired` with that retirement claim, and
`GET /isolated-gateways/retired` shows its progress. `precondition-failed`
means the gateway is not owned by `ownerUid`, is already retired, is another
generation, a stated fence no longer matches, or a pending telemetry
operation or another retirement claim blocks it; the `reason` says which.
It also refuses with `reasonCode` `source-recovery-pending`, for every
reason, while the activation operation
`builder-activate-<gateway>-g<generation>` has `failed` and still recovers
its source. While that activation is `pending` or `running`, the in-flight
migration fence refuses first with `retirement-blocked` (see
[Source recovery](#source-recovery)).

### `POST /users/<id>/home/prepare`

```json
{
  "leaseId": "lease-1", "generation": 3,
  "sourceGatewayId": "shared-blue", "sourceAssignmentEpoch": 4,
  "sizingKey": "pro", "sizingTier": "m"
}
```

Prepares the user's virtual machine home for a `requested` lease, one step
per call. The body is the allocation body without `parkedGateway`. The fleet
controller re-reads the user and checks that the lease, its generation,
source gateway and epoch, the user's sizing key and tier, and the user's
interactive access all still match; otherwise it answers
`precondition-failed`, "home migration activation authority changed". The
sizing key's profile must run the gateway on a virtual machine.

Each call reads where the user's home is, then does at most the next step of
its migration: start a copy into a disk of the profile's home size, poll the
copy, retry a failed copy, keep the original, release the copy helper, or
attach the verified copy to the user's stopped computer. The original disk is
kept. The answer is `200` with one of:

- `{uid, state: "ready", effects}`: the home is on a disk that fits the
  profile, or the user has no home yet. The user's home migration record is
  now `complete` with `preparedFor: {leaseId, generation, sizingKey}`, which
  `allocate` checks. A record prepared for another lease, generation or
  sizing key does not count; a new migration replaces it. A repeat after
  `allocate` moved that same lease on (`provisioning` through `returning`)
  answers `ready` from the record alone, without a Compute Engine call.
- `{uid, state: "in-progress", step, effects}`: a step ran or is under way.
  The caller calls again.
- `{uid, state: "in-progress", step, lastError: {code}, effects}`: Compute
  Engine was unavailable (`http-429`, `http-5xx` or a network error such as
  `econnreset`) during `step`. Earlier steps stay committed; the caller calls
  again later.
- `{uid, state: "blocked", reason, attempts}`: three copies failed. The
  original is kept and an operator repairs the home; repeating the call
  answers the same.

`effects` lists each Compute Engine change the call made, as
`{name, resource}`. Every call writes one journal entry: `completed` for a
ready call that changed nothing, `partial` for one that changed something or
is in progress, with the answer and `effects` in `partialOutcome.details`, and
`failed` for an unavailable Compute Engine or a blocked home. A fence or owner
refusal after a Compute Engine change still answers `409`, and its failed
entry lists the effects made before it. Any other error answers `500` and is
journaled as failed, with the effects made before it; that includes a
migration still under way for a user whose home disk is gone, which needs an
operator.

The owner check runs again before every Compute Engine call and first in
every write. A dry run checks the fences against the stored record, makes no
Compute Engine call and writes nothing.

The fleet controller mounts this route only when it runs gateways on virtual
machines; without that configuration, like the pod reader rule below, the
route does not exist.

### `POST /users/<id>/isolated-gateway/allocate`

```json
{
  "leaseId": "lease-1", "generation": 3,
  "sourceGatewayId": "shared-blue", "sourceAssignmentEpoch": 4,
  "sizingKey": "pro", "sizingTier": "m",
  "parkedGateway": { "gatewayId": "alice-m-1a2b3c4d", "generation": 2 }
}
```

Starts a `requested` lease on an isolated gateway. `sourceGatewayId` and
`sourceAssignmentEpoch` are the shared gateway and serving assignment the
caller read; `sizingKey` and `sizingTier` are the user's sizing key and its
profile's tier. `parkedGateway`, when given, is the user's kept gateway.

The fleet controller first reads the user's current sizing key, shared
gateway and assignment epoch. When any differs from the request, it writes
the current values onto the lease and answers
`{uid, gatewayId: null, outcome: "refreshed"}`, allocating nothing; the
caller reads the lease again and calls with the new values.

Otherwise it checks the user's home. When the sizing key's profile runs the
gateway on a virtual machine, allocation and resume both need a stored home
preparation for this lease: the user's home migration record is `complete`
and its `preparedFor` names the request's `leaseId`, `generation` and
`sizingKey`. Without it the call answers `precondition-failed`, "home for
<user> is not prepared for lease <lease> generation <n> sizing key <key>",
before any Kubernetes effect, dry runs included. `POST /users/<id>/home/prepare`
writes that record; a fleet controller without it refuses every user whose
profile needs a virtual machine home. A record that names no lease is
prepared again once for the first lease. Profiles that run as pods need no
preparation.

A user can hold a retained computer: the virtual machine and home disk kept
when their last virtual machine gateway was retired. A lease on the sizing
key that computer was built for attaches both again. A lease on a profile
that runs as pods leaves both unused and unchanged, so the user's files on
that home disk are not in the new gateway; they come back with a later lease
on the first sizing key. That lease is refused with `reasonCode`
`scheduler-retirement-pending` while the retained computer is powered off
rather than suspended. A lease on a virtual machine profile with another home
size, machine type, provisioning model or desktop is refused with
`reasonCode` `retained-computer-plan-mismatch`, here and in `home/prepare`.
Neither refusal changes the computer, the home disk or the lease.

Then it allocates. A parked gateway of the same sizing key that runs
the shared gateway's current artifact is resumed and the answer is
`outcome: "resumed"`. One that runs another release, including another
OpenClaw build or gateway image, is first updated on its own VM and home;
until that update is installed the answer is `precondition-failed`, and a
repeat resumes it. When the last update did not start, the answer names why,
and the update's operation records it as `ineligibleReason`. A parked gateway that is obsolete is retired, with
reason `parked-computer-replaced`, and a new gateway is allocated. That
retirement is refused with `reasonCode` `source-recovery-pending` while the
parked gateway's own activation still recovers its source (see
[Source recovery](#source-recovery)). A new
gateway gets its Kubernetes auth secret, after the owner check and never in a
dry run, then, in one transaction, its
root and first release (from the shared gateway's live artifact) and the
lease moved to `provisioning` with the gateway as its target. The answer is
`{uid, gatewayId, outcome: "allocated"}`. The gateway id is derived from the
lease, so a repeat answers the same gateway, without checking the home again.

While Kubernetes brings the gateway up, the lease reads `provisioning`; the
caller advances it once the activation operation starts.
`precondition-failed` means the lease is not that requested lease, the
user lost interactive access or the isolated sizing profile, the shared
gateway is not a running or draining pool member on a converged release, or
its release changed, the assignment
is not serving at that epoch, a parked gateway changed or could not be
retired, another gateway holds the derived id, or the home is not prepared.

Known limit: the auth secret is created
before the allocation transaction. When the lease or its generation changes
between the two, the transaction refuses and the secret stays, orphaned under
an id the next lease no longer derives. A repeat for the same lease reuses
it.

### `POST /isolated-gateways/<gateway>/recover-unreachable`

```json
{
  "ownerUid": "uid-alice", "leaseId": "lease-1", "generation": 3,
  "authoritativeGatewayId": "shared-blue", "sourceUnavailable": true
}
```

Retires the runtime of an isolated gateway that stopped answering, after the
user is back on `authoritativeGatewayId` with a serving assignment. Without
`sourceUnavailable`, a gateway whose runtime is ready again is refused;
with it, the lease must be `returning` for reason `source-unavailable`.

It runs in three steps: reserve, observe, complete.

1. **Reserve.** In one transaction the fleet controller checks the fences,
   records the recovery operation `builder-recover-<gateway>-g<generation>`
   as pending, and pauses the gateway. If a fence fails it answers `409`
   `precondition-failed` and writes nothing. That includes a failed
   activation of this gateway and generation, or a `pending` or `running`
   source-only recovery of it, whose source recovery is pending
   (`reasonCode` `source-recovery-pending`); the check runs again when
   completing.
2. **Observe.** It reads the gateway's pods from Kubernetes.
3. **Complete.** With no pods left, it marks the operation succeeded with a
   zero-pod receipt and answers
   `{gatewayId, state: "recovered", operationId}`.

When the pods cannot be observed (the read failed or reported an unknown
status), the answer is `200`
`{gatewayId, state: "waiting", reason: "observation-unknown", operationId}`;
when pods remain it is the same with `reason: "pods-present"`. The
reservation stays: the gateway stays paused and the operation pending. The
caller repeats the same call later; the repeat re-checks the fences, keeps
the same operation and observes again. The journal entry of a waiting call
has outcome `partial`, with `partialOutcome.summary` `waiting: <reason>` and
the state, reason and operation id in `details`; a recovered call's entry is
`completed`. A fence that fails at completion,
after the reservation, answers `409` `precondition-failed` with the
reservation left in place.

The fleet controller never answers `409` `observation-unknown`: it learns
whether it can observe the pods only by reading them, which comes after the
reservation. Without a pod reader it mounts none of these routes.

A dry run runs the reservation transaction read-only, owner check included.
It neither reserves nor reads the pods.

## Administrative placement

Preview and apply both check the current user, operations and assignments in
a transaction. A pending or running operation, an unsettled restore or a
second assignment blocks changes. Use a fresh preview after a conflict.

| Request | Result |
| --- | --- |
| `POST /users/<uid>/unassign` | Removes the selection and the sole settled Shared assignment of an unfinished signup without stores. |
| `PATCH /users/<uid>/placement` with `{"managedBy":"operator","gatewayId":null}` | Places an operator hold. On Shared it clears routing and retains the assignment, epoch, lease and stores. |
| The same PATCH with `{"managedBy":"cowboy"}` | Releases the hold. It selects the retained gateway again or returns an unplaced signup to automatic placement. |
| The same PATCH with `{"managedBy":"cowboy","expectedGatewayId":"shared-a"}` | Releases an operator hold only if the selected Shared gateway is still shared-a. A stale request cannot undo an explicit park. |

A completed user needs an assignment. A `placement-required` refusal means
the caller must keep custody. Use an operator hold on Shared. For an
`isolated-placement` refusal, park the dedicated gateway or complete a return
to Shared first. Clearing a selection cannot stop a dedicated runtime.

A parked activation lease can coexist with a selected gateway. The lease
describes capacity. A user hold controls routing. Deletion records the prior
gateway for suspension and removes the retained assignment in the same
transaction. Keep deletion and retention outside the move graph.

## `POST /users/<uid>/restore-serving`

No body. Puts a user back on the source gateway of a move that left the
user's assignment `quiescing` there and cannot finish. It covers two shapes:

- **Rollback left the source closed.** The move's rollback could not unmount
  its target, or unmounted it but could not resume the user's ingress on the
  source. It ends `failed` and leaves the
  user's migration fence naming it, so the user gets no answer and a new move
  is refused.
- **Final copy failed between shared gateways.** A legacy move from one shared
  gateway to another flushed the source, then failed at `final-sync-state`,
  and recorded a `source-flushed` forward recovery checkpoint. Forward recovery
  retries only the key copy, so when the source can no longer export the
  user's home (for example after its pod was replaced) the move stays
  `pending` and retries without end; when it ran out of attempts it is
  `failed` without a rollback. Each shared gateway slot now uses its own
  `octogee_shared_<hash>` database role (preserving the legacy shared pool role
  only while draining pre-Wave-1 logins), and moves between shared gateways
  restore source schema ownership on rollback; for a legacy move stopped at `final-sync-state`, schema ownership had
  not yet been handed to another owner, so the source can serve the stores again.

This route works whoever owns placement, and only on a fleet controller: a
host that cannot call a gateway does not mount it.

It restores the source only when all of this holds, checked in one read-only
transaction and again in each transaction that writes:

- The user has exactly one assignment. It is `quiescing` on the gateway the
  user is assigned to, carries the user's slug, and names the operation that
  closed it.
- That operation is a `migrate-user` of this user out of this gateway. It has
  no committed cutover, no forward migration state, no source transfer and no
  cancellation request, and it is not a source-only recovery. The assignment
  has no forward recovery marker.
- For a rollback that left the source closed:
  - The operation is `failed` and holds no forward recovery checkpoint.
  - Its recorded steps end with one failed step, then either
    `rollback:unmount-target` `done` and `rollback:resume-ingress` `failed`
    or `done`, or `rollback:unmount-target` `failed` as the last step: the
    move's rollback stops at a failed target unmount without resuming the
    source. The failed step is `quiesce-source` or `flush-source`, every
    step before it is `done`, `quiesce-source` appears once and no step
    repeats. Such a move that failed at `final-sync-state` or later is
    refused: from the final copy on, the user's agent stores can belong to
    the target's database role, and only the move's own rollback hands them
    back.
  - Every earlier attempt that its attempt history records finished its
    rollback: none has a `rollback:` step that is not `done`, and none reached
    `final-sync-state` without `rollback:resume-ingress` `done`. The last
    history entry counts as the attempt that failed only when it carries the
    operation's attempt number and claim time; after a reaped attempt, which
    records no history, every entry is an earlier attempt.
- For a final copy that failed between shared gateways:
  - The operation is `failed`, or `pending` and not claimed (`startedAt` is
    null). A `running` operation, or a claimed `pending` one, is refused with
    `migration-in-flight`.
  - Its checkpoint is schema 1, phase `source-flushed`, at the assignment's
    epoch, with no source reconcile, offline source recovery or shared target
    import hold. Its scheduler handoff names this user, slug, source and
    target, has no post-cutover stage or source recovery, and is not
    released.
  - Across the attempts its history and current steps record, exactly one
    reached `final-sync-state`. In that attempt `final-sync-state` is the last
    step and `failed`, directly after `flush-source` `done`; every earlier step
    is `done`, none is a `rollback:` step, `quiesce-source` appears once and
    no step repeats. Every later attempt holds only a failed
    `keys-sync-state`. No attempt reached `verify-target` or
    `cutover-firestore`, and every earlier attempt finished any rollback it
    began.
  - Both the source and the target are shared gateways.
  - The target's heartbeat is no older than three minutes and lists the user
    in neither its mounted nor its migrating-in users. The user has no
    assignment on the target.
- The source gateway has a root whose desired status is `running` or
  `draining`. A `paused` gateway is refused with `source-gateway-paused`, a
  `retired` or missing one with `source-gateway-retired`.
- The user's account is active.
- The user has no restore fence and no source transfer fence, and the user's
  migration fence names that operation or is absent.
- No other operation for the user, and no operation on the source gateway, is
  `pending` or `running`.

For a rollback that left the source closed whose `rollback:unmount-target`
`failed`, it first confirms the target no longer serves the user, before
anything changes:

1. It repeats the target cleanup under the move's migration id: it aborts the
   target's `keys`, `pre` and `final` imports and unmounts the user there.
   Each call is idempotent, so a repeat of the repair repeats the
   confirmation. A target that cannot be reached, or answers with an error,
   fails the repair with `target-discard-failed`.
2. It then reads the target's heartbeat. The unmount is confirmed only when
   that heartbeat is no older than three minutes and lists the user in neither
   its mounted nor its migrating-in users. A heartbeat that still lists the
   user is refused with `fleet-state-changed`; a missing or older one with
   `rollback-not-proven`. The move, the assignment and the source stay as
   they are; repeat the call once the target's heartbeat no longer lists the
   user.

It then asks the source gateway to resume the user's ingress under the failed move's migration id. This is the
gateway's `/resume` call alone. It does not hand database ownership of the
user's agent stores back to the source, which is why only failures before the
final copy are admitted. When the gateway confirms, the route restores the
schedules the move took off the source at `quiesce-source`, if the move stored
a schedule transfer that is not yet restored.

For a final copy that failed between shared gateways, it first asks the
source, under the move's migration id, which of the user's home it holds,
through the gateway's export path listing. A source that holds part of the
home (the user's key without the rest, or the reverse) is refused with
`fleet-state-changed` before anything changes: the move, the target's copy and
the assignment stay as they are. Otherwise:

1. It ends a `pending` move in its own transaction: the move becomes `failed`
   with `rolledBack: false`, its next attempt and wait are cleared, and its
   error records that restore-serving ended it. The transaction is fenced on
   the move still being unclaimed, so the move runner cannot claim it
   meanwhile.
2. It discards the copy the move staged on the target: it aborts the target's
   `keys`, `pre` and `final` imports and unmounts the user there, under the
   move's migration id. A target that still had the user mounted is logged as
   a warning.
3. It reopens the source:
   - **The home is present** (the user's key and the rest of the home): it
     resumes the ingress with `/resume`. The final copy released the user's
     agents from the source's roster and kept a rollback activation manifest
     on the source; `/resume` re-activates the user from that manifest, which
     re-attaches the released agents to their stores, and turns the user's
     channels back on. It then restores the move's schedule transfer exactly
     as above.
   - **No home**: it does not call `/resume`. The user's agent stores, repos
     and files are durable, and the source mounts the user from them once the
     assignment serves again. A schedule transfer that holds no schedules is
     recorded restored to the source; one that holds schedules stays
     unrestored and is logged as an error.

In both shapes it then marks the assignment `serving` under the failed
operation, which clears the migration fence. The route acts on the source it
read before it journaled; if that source has changed by the time it acts, it
refuses with `fleet-state-changed` and does not call the gateway. If the move
is `pending` again when the assignment is written, it refuses with
`migration-in-flight`.

The answer is
`{uid, slug, gatewayId, targetGatewayId, state: "serving", failedMoveId, operationId, schedulesRestored, sourceDraining, sourceIngress, endedPendingMove}`.
`operationId` is the journal audit of the repair and `failedMoveId` the
operation of the failed move.

- `schedulesRestored` has four values:

  | Value | Meaning |
  |---|---|
  | `true` | The move's schedule transfer is restored on the source, by this call or already by the move's rollback. |
  | `false` | The transfer is stored and restoring it failed, or it holds schedules and the source holds no home to restore them into. It stays stored under the user, unrestored. |
  | `"none"` | The move stored no transfer. After a failure at `flush-source` this is not expected: its schedule snapshot had finished by then, and a finished snapshot of a move between gateways always stores a transfer. |
  | `"unknown"` | The move failed at `quiesce-source` and stored no transfer. That step is the quiesce call followed by the schedule snapshot, and the snapshot disables each schedule before it answers, so a failure inside it can leave schedules disabled on the source with no record of which. |

  Neither `false` nor `"unknown"` holds the repair back: the user serves
  again. `false` is logged as an error and `"unknown"` as a warning.
- `sourceDraining` is `true` when the source gateway's desired status is
  `draining`. The user then serves again on a gateway that is being emptied,
  and the failed move stays terminal: a placement request for the same source,
  target and assignment epoch names the same operation and is refused with
  `migration-terminal`. Move the user with an operator move.
- `sourceIngress` is `resumed` when the source resumed the user's ingress, and
  `remounts-from-durable-state` when the source held no home and mounts the
  user from durable state.
- `endedPendingMove` is `true` when the repair ended a `pending` move.

The journal audit of a repair ends `completed`. Its outcome is `partial`, with
a `partialOutcome` whose `details` are `{schedulesRestored, sourceDraining}`,
when `schedulesRestored` is `false` or `"unknown"` or `sourceDraining` is
`true`; otherwise it is `completed`.

The call answers after the gateway calls it makes: a resume and, when a
transfer is stored, a schedule restore, each with a 60 second timeout; after a
failed final copy also the target's three import aborts and unmount and the
source's two export path listings, and after an unconfirmed target unmount
the target's three import aborts and unmount. A request can therefore take several
minutes. The fleet controller's HTTP
server sets no response timeout. The charts route `/api/admin/users/*` to the
fleet controller and set a backend timeout only for a Google Cloud load
balancer: the fleet controller's `backendConfig.timeoutSec`, 3600 seconds by
default. With another ingress class the proxy's own timeout applies.

| Answer | Meaning |
|---|---|
| `404` | The user does not exist. Nothing is journaled. |
| `409` `precondition-failed` | A check above does not hold; `reasonCode` is `source-not-stranded`, `migration-in-flight`, `rollback-not-proven`, `fleet-state-changed`, `account-not-active`, `source-gateway-retired`, `source-gateway-paused` or `user-missing`. No record changed, except a `pending` move the repair had already ended. A repeat after a repair answers `source-not-stranded`. |
| `502` `source-resume-failed` | The source gateway answered the resume, or the listing of the user's home, with an error. The assignment did not change. |
| `503` `source-resume-failed` | The source gateway could not be reached. The assignment did not change. |
| `502` `target-discard-failed` | The target gateway answered an import abort or the unmount with an error. The assignment did not change. |
| `503` `target-discard-failed` | The target gateway could not be reached. The assignment did not change. |

A `pending` move that the repair ended stays `failed` when a later step fails
or is refused; repeat the call once the cause is gone.

A refusal found before the journal entry is not journaled. A failed resume,
and a refusal found after the journal entry, are journaled as a failed audit.
A refusal at the write comes after the gateway resumed the ingress, so the
ingress is open while the assignment stays `quiescing`; the call can be
repeated once the cause is gone. With `?dryRun=true` the route runs the
read-only check and answers the plan or the same `409`; it does not call the
gateway.

An `Idempotency-Key` identifies one attempt, not the repair. Once an attempt
is journaled, a repeat with the same key answers `409` with that attempt's
audit, every time, and never calls the gateway again. That holds after a `502`
or `503` too. To try again, send the call without the header or with a new
key.

The fleet controller also makes the first repair itself; a final copy that
failed between shared gateways is restored only by this route. Once a minute
its stuck operation reaper starts a pass over the failed moves whose rollback
reached the source ingress, leaving out any move it re-armed in that tick. The pass
applies the same checks and journals each repair as an audit of its own under
the actor `fleet-controller`. It runs beside the reaper and does not hold it.

- One pass runs at a time and starts at most five repairs, the moves that have
  waited longest first. Each repair can hold for a 60 second resume and a 60
  second schedule restore, so a pass ends within about ten minutes. A user on
  a healthy gateway who is listed behind n untried users on a gateway that
  does not answer waits ceil(n / 5) passes.
- When a tick finds a pass that has run for 15 minutes, it logs an error, and
  again every further 15 minutes. It never starts a second pass.
- After a failed resume it waits one minute, then twice as long each time up
  to 30 minutes, and stops after 12 attempts for that operation until the
  fleet controller restarts. It logs every failed attempt.
- A refusal that can pass later (`migration-in-flight`, `fleet-state-changed`,
  `account-not-active`, `source-gateway-paused`) is checked again on the same
  schedule, without a limit and without calling the gateway. It is logged once
  when the wait starts and once when it ends.
- Any other refusal is logged once and not checked again until the operation
  changes.
- A move that leaves the failed list is forgotten; if it fails again it
  starts a new count.

The pass makes no placement decision and does not take the placement owner
fence: it only completes the rollback the failed move began. This route stays
available throughout.

Known limits:

- A move that failed at `final-sync-state` or later is not repaired, by this
  route or by the pass.
- For a move whose source is not a shared gateway, a failed rollback can be
  retried, so a later attempt may already have handed the agent stores back
  after an earlier attempt left them with the target. The attempt history
  rule still refuses such a move, because the history does not show the
  recovery. That user has no repair verb; the remaining operator action is to
  suspend the account.
- After `schedulesRestored` `false` or `"unknown"`, a repeat of this route
  answers `source-not-stranded`. For `false`, the transfer stays in platform
  state under the user with the migration id `mig-<failedMoveId>`, and
  `POST /users/<uid>/schedule-restore/retry` restores it. For `"unknown"`
  there is no record; a schedule the snapshot disabled is still on the source
  gateway and is enabled again by hand in the agent's scheduler.
- After the repair of an activation move, the failed operation still counts
  as recovering its source, and isolated gateway verbs for its target keep
  answering `source-recovery-pending`. That clears when the fleet controller
  re-arms the operation as a source-only recovery and it completes, which the
  repaired state still allows, or when the failed operation leaves the journal
  30 days after it failed.

## `GET /users/<uid>/schedule-restore`, `POST /users/<uid>/schedule-restore/retry` and `POST /users/<uid>/schedule-restore/release`

Inspect and retry the restore of the schedule transfer a failed move recorded,
once its source serves the user again under that move, as after
`restore-serving` answered `schedulesRestored: false`, and release the fence a
retry left when the gateway's answer was lost.

`GET` and `retry` find the transfer from the user's assignment, checked in one
read-only transaction:

- The user has exactly one assignment, it is `serving`, it is on the gateway
  the user is assigned to and carries the user's slug.
- The operation that last wrote that assignment is a `failed` `migrate-user`
  of this user out of that gateway, with a recorded start. A `pending` or
  `running` one is refused with `migration-in-flight`; anything else with
  `fleet-state-changed`.

The transfer is the one stored under the user with the migration id
`mig-<failedMoveId>`. One restored before the move's latest attempt started
belongs to an earlier attempt and counts as none.

`GET` answers
`{uid, slug, gatewayId, epoch, failedMoveId, migrationId, attemptStartedAt, transfer, schedules, restoreAttemptedAt, restoreFailures, retryFence}`.
`transfer` is `"none"` (the latest attempt stored no transfer), `"unresolved"`
(stored and not restored) or `"restored"`. `schedules` counts the stored
schedules, and `restoreAttemptedAt` and `restoreFailures` come from the last
restore attempt. `retryFence` is `{auditId, takenAt, outcome}` while a retry
holds the user's restore fence, and `null` otherwise. `outcome` is
`"unknown"` after the gateway's answer was lost, and `"pending"` while a retry
runs or after a fleet controller stopped mid-call without recording an
outcome. It changes nothing and journals nothing.

`POST .../retry` takes no body. On top of the checks above it requires the
source gateway's desired status to be `running` or `draining`, an active
account, no restore, source transfer or migration fence on the user, and no
other `pending` or `running` operation for the user or the source gateway. A
transfer of `"none"` is refused with `schedule-transfer-missing`. While a
retry's fence is held, whatever the transfer's state, the retry is refused
with `fleet-state-changed` and an `error` that names the retry's audit and
says that an operator must confirm the gateway finished restoring and release
the fence. A refusal found before the journal entry is not journaled.

It journals the retry as an audit with the mutation `retry-schedule-restore`,
then checks again and refuses with `fleet-state-changed` if the assignment's
gateway, epoch, slug or failed move changed since the first read. A transfer
already `"restored"` answers without calling the gateway, so a repeat is safe.

Otherwise, in the same transaction as that check, it sets the user's restore
fence to `{kind: "schedule-restore-retry", auditId, uid, gatewayId,
failedMoveId, takenAt, outcome: "pending"}`, then asks the source gateway to
restore the transfer's schedules under the move's migration id, with a 60
second timeout. The gateway keeps a schedule that already exists, and the
transfer records the attempt and its failures, and is marked restored when
every schedule is back. While the fence is held, every step that moves the
user refuses, as it does during a restore: a move cannot set its migration
phase or mark the source `quiescing`, so it cannot snapshot the source's
schedules while the gateway may still be adding them.

- When the gateway answers, with every schedule restored, with failures for
  some, or with an error, the retry clears the fence, only if it is still the
  one it set.
- When the answer is lost (a timeout or a transport failure), the gateway may
  still be restoring: it does not stop when the caller goes away. The fence
  stays held with `outcome: "unknown"`, with no expiry, until an operator
  releases it.
- A fence that cannot be cleared or updated is logged as an error and fails
  the audit.

The answer is
`{uid, slug, gatewayId, failedMoveId, operationId, schedulesRestored, alreadyRestored, fence}`.
`operationId` is the journal audit. `schedulesRestored` is `true` when the
transfer is restored, `false` when the gateway did not restore every schedule,
and `"unknown"` when its answer was lost. `alreadyRestored` is `true` when no
gateway call was needed. `fence` is `"released"`, `"held-outcome-unknown"`, or
`"none"` when no fence was taken. The audit's outcome is `partial` unless
`schedulesRestored` is `true`; its `details` are `{schedulesRestored}`, and
`{schedulesRestored: "unknown", fence: "held-outcome-unknown"}` when the
answer was lost.

`POST .../release` takes `{"expectedAuditId": "<audit of the retry>"}`. Before
calling it, confirm the gateway is no longer restoring the user's schedules,
for example from its logs or by checking that the scheduler on the source
gateway holds the transfer's jobs. It clears the user's restore fence only
when the fence is a schedule restore retry's and its `auditId` is
`expectedAuditId`, by compare-and-set, whatever its `outcome`. It does not
check the assignment, the move or the transfer. It journals an audit with the
mutation `release-schedule-restore-fence` and answers
`{uid, releasedAuditId, outcome, takenAt, operationId}`. After it, a retry
can run again; restoring is safe to repeat, because the gateway keeps the
schedules it already restored.

| Answer | Meaning |
|---|---|
| `400` | `release` without a non-empty `expectedAuditId`. Nothing is journaled. |
| `404` | The user does not exist. Nothing is journaled. |
| `409` `precondition-failed` | A check above does not hold; `reasonCode` is `fleet-state-changed`, `migration-in-flight`, `account-not-active`, `source-gateway-retired`, `source-gateway-paused`, `schedule-transfer-missing` or `user-missing`. `GET` refuses only for the assignment and operation checks. `release` refuses with `fleet-state-changed` when the user holds no restore fence, one that is not a schedule restore retry's, or one with another `auditId`. |

With `?dryRun=true`, `retry` and `release` run their checks and answer the
plan or the same `409` without writing anything. An `Idempotency-Key`
identifies one attempt, as for `restore-serving`.

### Retained Builder diagnostics

Authenticated operators can read `GET /users/:uid/retained-release` to see the
Builder a customer has parked while a Shared gateway serves them. It returns:

- `user`: the customer's `uid`, current `gateway.gatewayId` and
  `activationLease` (`targetGatewayId`, `leaseId`, `generation`, `status`).
- `gateways`: each isolated gateway the customer owns that is not retired, with
  its `gatewayId`, `gatewayClass`, `desiredStatus`, `ownerUid`, `liveRelease`,
  `assignmentCount` and `allocation` (`leaseId`, `generation`, `claimedByUid`).
- `runtimes`: the `gatewayId` and `vm` (`instanceName`, `status`) of each of
  those gateways.

An unknown user returns 404.

An assigned Builder can return to a replacement Shared gateway when both
gateways verify the same full OpenClaw source revision. Each gateway must
still match its own immutable release. Cloud checks the revision again
before transferring the agent stores and before committing the move.
A different OpenClaw revision still requires a durable rebuild.

`POST /users/:uid/activation-lease/return/retry` takes only
`{"operationId":"builder-return-iso-ada-g1"}`. Use the current returning lease's
`returnOperationId`. A build mismatch that stopped the return before any
migration step or scheduler handoff can be retried while the Builder still
serves the user. Placement verifies the selected destination again.

For a diskless Builder that failed at `remove-schedules`, first use
`?dryRun=true`. An operator may retry once if the same writer resumed serving,
schedules were restored to the source, and no final transfer began. Placement
rechecks those conditions and the lease, archives the completed transfers and
schedule snapshot under the attempt's `archivedMigrationId`, then starts a
fresh copy. All three changes commit together. A 202 records the request.
Verify that the return succeeds and the user's assignment moves to Shared.

A stale lease, competing migration or ineligible failure
returns 409. Cloud records the authenticated operator and returns 202 with
`{"status":"return-retried","operationId":"builder-return-iso-ada-g1"}`
when it accepts the request. A dry run checks the lease and operation without
writing. If native source recovery is needed, the controller checks scheduler
custody and target retirement on apply and can still refuse the request.
