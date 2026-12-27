# Offline OpenShell usage accounting

This operator command produces **provisional TEST snapshots**. It cannot execute workloads, issue credits, set prices or charge anyone. There is no listener. The optional local timer ships uninstalled and requires explicit opt-in. No controller request installs tables, refreshes history or prunes records. Keep Shared execution and billing disabled.

## Prepare a local ledger

Run from `core/go` with a dedicated local PostgreSQL database already initialized by the TEST pool. Use a private Unix socket, an operator-owned environment and the explicit `OCTOGEE_TEST_POSTGRES_DSN`. The command refuses TCP and fallback hosts. Restrict access to trusted operators. This is a database maintenance tool with access to all tenants. Never expose it to a gateway or tenant.

Run `go build -o "$PRIVATE_DIR/openshell-accounting" ./cmd/openshell-accounting` with PRIVATE_DIR set to a private build directory. Each invocation reads one JSON object on stdin and emits JSON on success. Use exact field names, avoid duplicate fields and close stdin within one minute. The database phase then gets a separate one-minute budget. Only scheduled reconciliation reserves an additional 70 seconds for contention before any changes. Use the following requests individually.

```json
{"op":"install","environment":"test"}
```

Installation creates the derived daily, retention, witness withdrawal and last-success tables under `openshell_test`. Run install again on upgrade before using the new command. Existing cutoffs migrate to generation one with unknown prior duration. Older prune commands can no longer change a cutoff. Use a database owner for schema installation. Restrict routine read access to the derived tables, and restrict updates and deletion to the maintenance operator.

### Upgrade historical evidence

Stop older writers before upgrading. The manual-only schema stored digests without individual fingerprints. Existing reads remain available. Installation builds a partial index of unresolved correction rows. Allow for the initial index scan during maintenance. Until every retained correction for a tenant and Builder is indexed, scheduled reconciliation for that owner fails even on a new day. Monitoring reports stale if there was a prior run, otherwise missing. Other owners remain independent.

1. Use `history` and the independent archive to identify each day with multiple revisions. For each such day, run manual `reindex` on revision 1, then 2, continuing in order through the latest. Set `expectedRevision` to the historical receipt being indexed. Pin the original authority using `OCTOGEE_TEST_CLOCK_PUBLIC_KEY` as described below. Include exactly the signed observations that contributed to that receipt's digest. The empty list in this example only works for a receipt with an empty witness set.

   ```json
   {"op":"reindex","environment":"test","tenantId":"owner","builderId":"builder","fromMs":1767225600000,"toMs":1767312000000,"expectedRevision":1,"proofs":[]}
   ```

2. Each request checks signatures and the original digest, and reconstructs withdrawals against the preceding revision in one transaction. It never changes the receipt, totals, revision number or date. A matching retry is harmless. Indexing revision 1 never changes withdrawals, even if an older scheduler has already appended an indexed successor. Later revisions require every predecessor to be indexed. An omitted proof counts as withdrawn, including a masked observation retained by the preceding revision but missing from an older writer’s digest. A later receipt explicitly including it restores it on that day. Review any remaining withdrawals against the independent archive before scheduling.
3. If original evidence is missing, recover it from the independent archive. There is no blanket approval. A normal `refresh` cannot bypass pending earlier corrections on that day. A single-revision day has no prior withdrawal to reconstruct. The scheduler may report it unchanged. Before appending a correction, index it by repeating manual `refresh` with its matching proofs or using `reindex`. The existing retention floor excludes expired days from the migration check.
4. If a missing index on revision 2 or later precedes an already indexed correction, keep scheduling off and restore a consistent history from the independent archive. The command refuses to replay a withdrawal behind later decisions or append corrections across that gap.

## Verify a completed activity report

Use the manual `verify` operation after the trusted runtime drains and the bound collector acknowledges every journal entry. Wait for any controller allocation to close. Keep all credentials and evidence private. Use the local ledger and [independent clock input](#independent-clock-input) described here. No daily snapshot or enabled timer is needed. The accounting schema must already exist. Use a local database identity with read-only access.

1. Record the intended TEST tenant, Builder and closed half-open UTC millisecond window as a [report query](../core/go/openshellusage/usage.go) in `query.json`. Derive the scope independently from the trusted assignment. Request that query using the tenant-scoped reporter on `/v1/report`. Save its authenticated JSON response unchanged in `report.json`.
2. Save the independent signed clock proof array in `proofs.json`. Pin its public key separately. Run the comparison with the strict query and saved evidence.

   ```sh
   python3 -I -c '
   import json, sys
   def read(name, kind):
       with open(name, "rb") as f:
           data = f.read(4194305)
       if len(data) > 4194304:
           raise ValueError(name)
       raw = data.decode("utf-8").strip(" \t\r\n")
       if not isinstance(json.loads(raw), kind):
           raise ValueError(name)
       return raw
   query = read("query.json", dict)
   report = read("report.json", dict)
   proofs = read("proofs.json", list)
   sys.stdout.write(query[:-1] + ",\"op\":\"verify\",\"report\":" + report + ",\"proofs\":" + proofs + "}")
   ' | "$PRIVATE_DIR/openshell-accounting"
   ```

   Preserve each original JSON value. The Python 3 command checks the file boundaries without reserializing numbers or discarding duplicate keys. The strict Go decoder rejects duplicates and invalid syntax. Retain the original records for independent review.
3. Require exit zero. The response includes the exact report, its read snapshot time, visible witness digest, `provisional: true` and `builderSeconds` as a decimal string with three fractional digits. Overlapping sessions count once in Builder time. Never sum session durations to obtain that value.

The comparison uses one read-only repeatable-read snapshot and the live replay limit. It rejects future windows, expired history, unresolved historical corrections, withdrawn proofs, incomplete clocks, journal gaps, pending attempts and mismatches including session IDs and durations. It requires positive Builder time and running time at least as large as session time. Use the [empty-workspace procedure](openshell-evidence.md) for idle runs.

This checks the report against retained collector facts and an independent clock. It cannot prove a worker submitted every fact or validate the authenticity of a saved HTTP response. Review source journals, omitted or post-receipt observations and independent session boundaries separately. Repeat after late arrivals or corrections. Nothing here enables collection, Shared execution or billing.

## Preview a controller audit

Use `preview` to reconcile completed [placement audits](openshell-runtime.md) against both the controller's recorded operation and the signed-clock journal. This measures a trusted controller checking workspace inventory. It says nothing about customer compute on the workspace VM. Every successful result has `kind: controller-placement-audit-v1`, `provisional: true` and `billable: false`. No price, credit, payment account or billing API participates.

1. Use the local, read-only procedure above, including an independent clock authority. Grant the operator read access to `openshell_test.runtime_claims` as well. Preserve the exact query, reporter response, clock bundle and original controller evidence outside the ledger.
2. Select one independently reviewed, effective mapping from the operator's private policy history. Supply it separately through `OCTOGEE_TEST_AUDIT_POLICY` as one JSON object, at most 4 KiB. Use a non-sensitive opaque reporting reference, for example a hypothetical team ID. Never supply an actual financial identifier. Keep this environment separate from the reporter, controller and gateway.

   ```json
   {"environment":"test","tenantId":"owner","builderId":"builder","payerRef":"future-team","revision":1,"fromMs":1767225600000,"toMs":1769904000000,"keepDays":90}
   ```

   Use a positive revision and UTC millisecond boundaries. The mapping must cover the full half-open query for exactly one tenant and Builder. Reject overlapping mappings in the operator registry. Preserve earlier revisions and select the one effective during the activity. The command validates the supplied scope and interval. It cannot authenticate the operator's registry or discover a newer revision. Do not assign historical TEST activity to a future bill.
3. Run the `verify` example above with only the operation name changed to `preview`. Choose a closed interval containing whole workloads. Keep all activity in that window to successful audits. Require a unique session per invocation. A later session can reuse a finished workload ID. Partial attempts, failed claims with metered activity, missing receipts, substituted bindings and unmatched completed audits in the window block comparison. An incomplete claim with no visible facts still needs a separate operational review. The read uses the same snapshot for the historical placement, claim, retention policy and journal. The existing 50,000-fact bound applies, with a separate 50,000 completed receipt cap per owner across retained history.
4. Inspect `builderSeconds` for the union of metered dispatch intervals. `auditMs` sums only the controller samples inside the callbacks, including overlaps. A sub-millisecond check may contribute zero. The matcher allows two milliseconds of truncation between the independently sampled callback and the metered session without changing either observation. The meter itself must preserve one UTC offset from the boot clock. Keep a complete workload in one window. The full metered workload determines window ownership even when callback rounding crosses an edge. A zero-length workload belongs to the window opening at that instant. A zero-length session still requires a matching receipt and contributes zero active time. The window as a whole requires positive Builder time. An unmatched callback retains its own interval and blocks comparison. Unmatched points belong to the window that opens at that instant. The historical cap covers all retained owner receipts, while only relevant receipts require the original placement binding. Treat larger clock drift as unresolved. The callback and meter share a host, so these measurements still need an independent clock and external review. `evidenceDigest` fingerprints the policy, projected report, witness digest and matching ordered controller and journal observations. Repeating the same evidence preserves this digest. It provides no proof of authenticity.

### Retain the evidence

`keepDays` must be 30–3,650. The preview rejects a configured derived retention period that cannot cover every selected day through `retainUntilMs`, including migrated policies with unknown duration. The returned minimum horizon is midnight UTC after the final covered day plus the requested days. No existing retention policy means no scheduled expiration. A preview does not create a hold or prevent later administrative changes. Before any manual prune, compare every outstanding horizon with the planned cutoff and preserve all required independent copies.

Keep raw journals, signed clock inputs, full controller results and placement evidence indefinitely until a separate archive and deletion policy has been approved. Never retire them on the strength of the minimum horizon. Preserve disputes and incomplete work for reconciliation and retain the durable controller claim identity and completion status across any later redaction. Neither preview nor derived retention deletes the raw evidence. If a correction arrives, preserve the earlier preview, regenerate the report and compare the new evidence before relying on it.

## Capture or correct one closed UTC day

For refreshes pin the independent authority's 32-byte Ed25519 public key in hexadecimal in `OCTOGEE_TEST_CLOCK_PUBLIC_KEY`. Provision it separately from the input. Supply all applicable signed observations. An empty proof list leaves worker attempts pending. The controller's independently observed allocation pairs keep their existing clock and dispute checks.

```json
{"op":"refresh","environment":"test","tenantId":"owner","builderId":"builder","fromMs":1767225600000,"toMs":1767312000000,"expectedRevision":0,"proofs":[]}
```

- Use zero on the initial capture. After a late stop, dispute, corrected witness or removal recheck, refresh every affected day with its latest revision number. A change appends a complete replacement with a database timestamp and evidence digest. An unchanged replacement returns the existing revision. A stale revision fails. After a lost response, read before retrying.
- Existing snapshots are dated observations. Without an opted-in timer every correction is manual. If an affected boot cannot be bounded, review and replay the entire retained period. Preserve the original journals, witness bundle and key history independently for investigation.
- A day uses a repeatable-read view of the actual collector and controller journals. It shares the live projection logic, including overlap, late endpoints, sequence gaps and disputes. A failed refresh never publishes partial totals. One writer gets one minute per invocation. The controller allocation scan retains its 30-second deadline. Maintenance transactions enforce server-side limits of 1 second for lock waits, 30 seconds per statement and 60 seconds idle. Shorter operator settings take precedence. The interactive report limit stays at 50,000.

### Independent clock input

An external authority must independently observe worker identity, boot identity, monotonic time and UTC with bounded uncertainty. The command verifies supplied evidence. It does not operate this authority. Never derive a witness from the observer's UTC or trust a signing key supplied by a worker.

Each proof contains a `sample` object and a base64 `signature`. Sign the bytes of `openshell-test-clock-v1`, a single LF, and the compact Go `encoding/json.Marshal` encoding of [ClockSample](../core/go/openshellservice/accounting.go) with fields in the following order.

```json
{"workerId":"node","bootId":"boot","monotonicMs":20000,"utcMs":1767225620000,"uncertaintyMs":10}
```

The request limit is 4 MiB and 4,096 signed samples. Use distinct monotonic timestamps per worker boot. Duplicate timestamps reject only projections that use that boot. Only proofs for boots in the owner's visible journal contribute to the revision digest. Every submitted proof is still verified. Invalid signatures, future observations and uncertainty outside 0–100 ms reject the refresh. Every visible worker endpoint for that owner needs a sample on the same boot within 24 hours of monotonic time. All samples on the boot must agree with the endpoint's UTC offset within 1,000 ms including uncertainty. Missing coverage or an inconsistent offset quarantines that boot and increases `unverifiedBoots`. Supply samples across retained history, including attempts crossing midnight.

When a controller allocation supersedes the last visible worker observation on a boot, manually refresh with the complete witness bundle. A still-supplied proof from that day stays associated in a separate masked index, capped at 4,096 fingerprints per revision. It contributes no duration or witness digest while hidden. Scheduled replays of that day must still supply every masked proof, including when the boot becomes visible again. A replacement proof alone fails the whole job. An unrelated fleet observation never enters the index. For a pre-index day that lost visibility, supply the exact original owner-specific observations to reconstruct the recorded digest.

A later manual omission of a formerly visible proof records a withdrawal even if the boot remains masked. This evidence-only change consumes one revision. Scheduled jobs cannot withdraw a proof, and unrelated or masked samples cannot reinstate a withdrawal. If the boot becomes visible again, manually restore a withdrawn sample on the original day before relying on it in another scheduled report.

## Bounded replay and compaction

The first pass accepts 100,000 facts per owner, including relevant controller allocation facts. Above that bound, the same repeatable-read transaction retries with [ordered compaction](../core/go/openshellservice/compact.go). The second pass accepts up to 250,000 combined facts. PostgreSQL can spill the ordered owner stream to local disk. Limit its temporary storage independently. Test host resource use before sizing or scheduling multiple owners.

- Scan the visible journal, including endpoints outside the requested day. Pair each activity by worker, boot, placement generation and attempt. Retain only the spans that contribute to the day and the information needed to reject or count disputed attempts. A last-row clock dispute withdraws every span on that boot. Sequence gaps keep overlapping attempts pending. Union active intervals across all workers before recording Builder milliseconds.
- Compaction is temporary. Each correction starts from raw evidence and the latest placement decisions. No archive watermark lets a late dispute bypass earlier attempts. Raw records and old snapshot revisions remain available under their respective retention policies.
- Above the second bound, on a timeout or on insufficient disk, the entire refresh fails. Preserve journals, alert an operator and defer further captures pending separately qualified archival capacity. Never split sessions into independently summed pages, truncate the raw history or infer zero activity from a failed capture.

## Optional local schedule and monitoring

The [systemd examples](../core/go/cmd/openshell-accounting/systemd/) are for an isolated operator host with a private filesystem PostgreSQL socket. No pipeline installs them. Keep the service and timer disabled during the TEST hold. They have no worker route or deployment credentials.

For a future approved installation, review the local binary at `/opt/octogee/bin/openshell-accounting` and use a nonprivileged `openshell-accounting` user. Keep one root-managed directory per opaque instance under `/etc/octogee/openshell-accounting/<instance>/`. Keep all files read-only to the accounting user. Each instance selects one tenant and Builder pair.

1. Put the explicit socket DSN, key and opt-in flag in `ledger.env`. Use peer authentication without a password. The required names are `OCTOGEE_TEST_POSTGRES_DSN`, `OCTOGEE_TEST_CLOCK_PUBLIC_KEY` and `OCTOGEE_TEST_ACCOUNTING_SCHEDULE=enabled`. Grant read access to the necessary journals, placements and derived tables. Grant the maintenance lock privilege, read access to withdrawal fingerprints, insert on daily rows and insert/update on `usage_runs`. Only manual operators need to write `usage_withdrawals` or populate pre-upgrade indexes. Reserve schema installation and pruning for a separate operator.
2. Replace `job.json` atomically with a reviewed request and complete signed proof bundle. The empty proof list below only works for an owner without visible worker facts. The timer calls `openshell-accounting --scheduled` after 00:15 UTC with up to 20 minutes of jitter. The process refuses any operation except `reconcile` in this mode. It also refuses this operation without both the flag and opt-in variable. Stagger writers. If another job holds the initial maintenance lock, scheduled reconciliation releases its connection and retries with jittered backoff for up to 70 seconds. Manual requests continue to fail fast. No failed replay, committed warning or non-lock error is retried. Operational failures require investigation.
3. Reconcile the latest one to three complete UTC days in one transaction. A missed timer only catches up within this window. Review older gaps manually. A failed day rolls back all replacement rows and the success marker. Incomplete clock coverage rejects the run. Each revision retains an ordered index of authority-bound witness fingerprints, up to 128 KiB. A strict extension of the recorded observations can publish a correction even as new boot samples arrive. Every run checks all applicable fingerprints, including on a new day or an unchanged replay, against indexed withdrawals for the same tenant and Builder. A manual removal on any retained day makes the last run stale. To reinstate a sample, manually approve it with the expected revision on **each day that withdrew it**. Approval on another day cannot clear that decision. Removing, replacing or reinstating a withdrawn witness requires manual `refresh` with an expected revision. The same rule applies to authority changes and any previous clock quarantine, even if a controller allocation has since superseded the worker observations. Preserve the full independent witness bundles separately. A changed digest consumes a revision even when all durations match.

```json
{"op":"reconcile","environment":"test","tenantId":"owner","builderId":"builder","lookbackDays":2,"proofs":[]}
```

Run the read-only check separately on the same owner after the timer window, for example after 00:40 UTC. No clock key or scheduled flag is required.

```json
{"op":"monitor","environment":"test","tenantId":"owner","builderId":"builder","lookbackDays":2}
```

Alert on nonzero exit. Exit 1 means the command failed. Exit 2 emits a JSON status requiring investigation. A scheduled run with pending days or revision pressure commits the provisional result before exiting 2. A database clock more than two seconds out of agreement fails before publication. If commit crosses UTC midnight, the completed window stays recorded and the process reports stale. Run again for the new cutoff. The monitor reports the last successful cycle. Check failed job exits separately because the last success can still be current when a repeat fails.

| State | Operator action |
| --- | --- |
| `missing` | Check setup and whether this owner has ever completed a cycle. |
| `stale` | Inspect the UTC cutoff, lookback, clock agreement and manual revisions. The server timestamp must fall within the request interval allowing two seconds of skew. A reply crossing UTC midnight requires a new check for the newly closed day. |
| `pending` | Reconcile unresolved evidence. Count affected days only. |
| `revision_pressure` | Review a day at 60 or more revisions before reaching the limit of 64. |
| `healthy` | Exit 0. The last cycle completed without these warnings. Independently verify source completeness. |

Status includes no tenant, Builder, session, clock proof or usage duration. Healthy status does not establish a live activity source or permission to charge.

## Report and retain

```json
{"op":"read","environment":"test","tenantId":"owner","builderId":"builder","fromMs":1767225600000,"toMs":1767312000000}
```

Use complete half-open UTC days, up to 31 at once. A missing day is an error. Reads use the tenant, Builder, day and revision index without replaying journals. Use `history` to inspect every replacement in ascending order. Keep only the latest revision for each day when totaling. Each day supports 64 revisions. An exhausted history requires operator review.

For Builder active seconds, sum `builderMs` across the selected days and divide once by 1,000. Concurrent sessions contribute only once to this number. Keep `sessionMs`, `runningMs` and `allocatedMs` [separate](openshell-pool.md#usage-and-reporting). Do not add daily pending counts across periods. A single unresolved attempt may affect multiple days. Derived rows contain no session IDs.

Retention is off by default. This operation irreversibly expires **all** prior revisions older than the requested number of complete UTC days for one owner. Verify the owner, policy and external audit copies first. Inspect the existing policy and supply its generation on the next prune. Zero applies only to an owner without a policy.

```json
{"op":"retention","environment":"test","tenantId":"owner","builderId":"builder"}
```

```json
{"op":"prune","environment":"test","tenantId":"owner","builderId":"builder","keepDays":90,"expectedGeneration":0}
```

Specify 30–3,650 days. A monotonic cutoff blocks recapture and reads of expired days immediately. A later increase in retention cannot restore them. Withdrawals apply until the withdrawing day expires under the same floor. Once that day expires a proof is eligible again unless a different retained day also withdrew it. Preserve permanent revocations outside the ledger and remove them from incoming bundles. Physical deletion processes at most 128 days and 8,192 withdrawal records per invocation. Every successful batch advances the generation. Use the returned generation on the next batch until both `daysPruned` and `withdrawalsPruned` are zero. On a stale generation or lost response, read the policy again and reconcile with the other operator before resuming. Raw events, placement evidence and clock records stay intact for receipts, replay and disputes.
