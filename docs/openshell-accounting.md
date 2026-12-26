# Offline OpenShell usage accounting

This operator command produces **provisional TEST snapshots**. It cannot execute workloads, issue credits, set prices or charge anyone. There is no scheduled task or network listener. No controller request installs tables, refreshes history or prunes records. Keep Shared execution and billing disabled.

## Prepare a local ledger

Run from `core/go` with a dedicated local PostgreSQL database already initialized by the TEST pool. Use a private Unix socket, an operator-owned environment and the explicit `OCTOGEE_TEST_POSTGRES_DSN`. The command refuses TCP and fallback hosts. Restrict access to trusted operators. This is a database maintenance tool with access to all tenants. Never expose it to a gateway or tenant.

Run `go build -o "$PRIVATE_DIR/openshell-accounting" ./cmd/openshell-accounting` with PRIVATE_DIR set to a private build directory. Each invocation reads one JSON object on stdin and emits JSON on success. Use exact field names, avoid duplicate fields and close stdin within one minute. The database phase then gets a separate one-minute budget. Use the following requests individually.

```json
{"op":"install","environment":"test"}
```

Installation creates only the derived daily and retention tables under `openshell_test`. Run install again on upgrade before using the new command. Existing cutoffs migrate to generation one with unknown prior duration. Older prune commands can no longer change a cutoff. Use a database owner for schema installation. Restrict routine read access to these two tables, and restrict updates and deletion to the maintenance operator.

## Capture or correct one closed UTC day

For refreshes pin the independent authority's 32-byte Ed25519 public key in hexadecimal in `OCTOGEE_TEST_CLOCK_PUBLIC_KEY`. Provision it separately from the input. Supply all applicable signed observations. An empty proof list leaves worker attempts pending. The controller's independently observed allocation pairs keep their existing clock and dispute checks.

```json
{"op":"refresh","environment":"test","tenantId":"owner","builderId":"builder","fromMs":1767225600000,"toMs":1767312000000,"expectedRevision":0,"proofs":[]}
```

- Use zero on the initial capture. After a late stop, dispute, corrected witness or removal recheck, refresh every affected day with its latest revision number. A change appends a complete replacement with a database timestamp and evidence digest. An unchanged replacement returns the existing revision. A stale revision fails. After a lost response, read before retrying.
- Existing snapshots are dated observations. They do not auto-refresh or establish finality. If an affected boot cannot be bounded, review and replay the entire retained period. Preserve the original journals, witness bundle and key history independently for investigation.
- A day uses a repeatable-read view of the actual collector and controller journals. It shares the live projection logic, including overlap, late endpoints, sequence gaps and disputes. A failed refresh never publishes partial totals. Bound one offline writer to one minute and 100,000 visible worker facts plus relevant controller facts per capture. The controller allocation scan retains its 30-second deadline. Maintenance transactions enforce server-side limits of 1 second for lock waits, 30 seconds per statement and 60 seconds idle. Shorter operator settings take precedence. The interactive report limit stays at 50,000. Raw worker history above the offline limit still requires a separate compaction protocol.

### Independent clock input

An external authority must independently observe worker identity, boot identity, monotonic time and UTC with bounded uncertainty. The command verifies supplied evidence. It does not operate this authority. Never derive a witness from the observer's UTC or trust a signing key supplied by a worker.

Each proof contains a `sample` object and a base64 `signature`. Sign the bytes of `openshell-test-clock-v1`, a single LF, and the compact Go `encoding/json.Marshal` encoding of [ClockSample](../core/go/openshellservice/accounting.go) with fields in the following order.

```json
{"workerId":"node","bootId":"boot","monotonicMs":20000,"utcMs":1767225620000,"uncertaintyMs":10}
```

The request limit is 4 MiB and 4,096 signed samples. Use distinct monotonic timestamps per worker boot. Only proofs for boots in the owner's visible journal contribute to the revision digest. Invalid signatures, future observations and uncertainty outside 0–100 ms reject the refresh. Every visible worker endpoint for that owner needs a sample on the same boot within 24 hours of monotonic time. All samples on the boot must agree with the endpoint's UTC offset within 1,000 ms including uncertainty. Missing coverage or an inconsistent offset quarantines that boot and increases `unverifiedBoots`. Supply samples across retained history, including attempts crossing midnight.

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

Specify 30–3,650 days. A monotonic cutoff blocks recapture and reads of expired days immediately. A later increase in retention cannot restore them. Physical deletion processes at most 128 days per invocation. Every successful batch advances the generation. Use the returned generation on the next batch until `daysPruned` is zero. On a stale generation or lost response, read the policy again and reconcile with the other operator before resuming. Raw events, placement evidence and clock records stay intact for receipts, replay and disputes.
