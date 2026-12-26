# TEST OpenShell observation forwarder

The forwarder journals confirmed transitions from a trusted observer. It has no execution, pricing or settlement API. Shared execution stays disabled. An opt-in Linux transport accepts transitions over an authenticated local stream. The workspace-only service has no execution backend and emits no session or workload events. Keep this transport off until a trusted producer and its route to the collector are qualified.

## Observer contract

Run one observer per worker. Validate the source, immutable placement, tenant, Builder, epoch and workload before submitting [events](../core/go/openshellusage/usage.go). Never pipe gateway or user-supplied data into the forwarder. Exclude prompts, commands, credentials and filenames.

- Use version 1 and environment `test`. Assign a stable boot ID to each actual worker boot. Begin sequence numbers at one and increase by one across **all** tenants and event types on that boot. Persist sequence assignment with the observations upstream. A forwarder restart keeps the boot ID.
- Derive `unixMs` from a verified UTC anchor plus nondecreasing `monotonicMs`. Pair each confirmed start and stop with the same attempt ID. Use a fresh attempt on resume. Never synthesize a stop from a lease timeout, a heartbeat or a disconnected client.
- Use `session_start` and `session_stop` for acknowledged execution, with both session and workload identifiers. Use `workload_start` and `workload_stop` for running resources with only a workload identifier. Use `allocation_start` and `allocation_stop` for retained resource observations with neither identifier. These quantities stay separate in the [usage report](openshell-pool.md#usage-and-reporting).

## Trusted lifecycle integration

A Linux lifecycle owner can use [RunLifecycle](../core/go/openshellproducer/lifecycle_linux.go) to reconcile its own durable boot log and serve the authenticated local stream. This **requires** a separately qualified lifecycle owner. The current workspace-only service cannot supply execution evidence. No gateway input, stdin, network endpoint or VM route feeds this adapter. The [private TEST chart](../charts/openshell-collection/) defaults off. It mounts the meter identity separately, uses two dedicated UIDs and exposes the socket directory read-only to the meter. It creates no storage or credentials.

The trusted process decodes LifecycleConfig, passes its in-process LifecycleOwner and shuts down on any terminal error. Run one writer per worker and boot. Use the assigned private directories, unique socket, UIDs and actual boot described below. Keep the owner and its callbacks independent of tenant and gateway data. Do not run a second Source or manual writer against the same stream.

1. The owner atomically commits each confirmed transition and its placement snapshot in an authoritative, append-only boot log before exposing it to the adapter. Preserve exact sequence numbers starting at one across all tenants, the worker's actual boot ID, CLOCK_BOOTTIME milliseconds and a single reconciled UTC offset. Use fresh attempts on resume and pair identities before publishing evidence. Log real confirmed stops even after fencing. Do not count disconnects as stops.
2. Confirmation must return the exact requested record once committed. Block at the live tail, return an error on missing historical evidence, and honor cancellation. Placement must independently resolve the placement at that ordinal, including worker, realm, generation, workspace and lease history. Its tenant and Builder supply attribution. Never substitute a current lease for a historical one. Both methods must return promptly on cancellation.
3. At restart the adapter compares the latest source receipt and all pending batches with that log before publishing a socket. It resumes at the next ordinal and retries the same evidence on capacity pressure or transient clock noise. Reconnects replay durable batches. Any terminal error, disputed clock or missing evidence requires stopping new admissions and reconciling before restart. Preserve the entire authoritative log for independent checks beyond the bounded journal. Keep cleanup available.
4. The adapter owns the listener and journal. Skip the manual source instructions below when using it. The meter still requires the pinned observer and collector configurations. An ordinary restart retains the same boot. Follow the previous-boot procedure after a reboot.

## Trusted Linux observer

The optional [Linux source](../core/go/openshellproducer/observer_linux.go) and meter run on the same host in a common user and time namespace. Use two dedicated non-root UIDs, a different private 0700 persistent journal for each process per boot, and a Unix stream socket inside a source-controlled directory. For example, group the source and meter into a dedicated observer group, give the directory mode 0750 and the socket mode 0660, both owned by the source. Reserve UID 59243 exclusively for the OpenShell worker and gateway. Never assign it to either the source or meter. The example assumes UID 59244 is reserved for the observer. No shared gateway, tenant or workload may join that group, use those UIDs, inherit the descriptors or write the parent directories. Set an absolute canonical socket filename of at most 107 bytes, including the directory path. No symlinks, embedded NULs, trailing slashes or abstract sockets are allowed. Both endpoints verify the other process's UID via Linux `SO_PEERCRED`.

Keep the host's [kernel overflow UID](https://docs.kernel.org/admin-guide/sysctl/kernel.html#overflowgid-overflowuid) reserved and stable. Both processes need read access to `/proc/sys/kernel/overflowuid`. Each authentication checks this value again. An unavailable or malformed setting prevents new connections. Stop both processes before changing UID mappings or host identity policy.

Use the following procedure in the trusted lifecycle owner only.

1. Call `openshellproducer.OpenSource(dir, workerID)` once per boot or restart. Keep the same source directory across process restarts on that boot. Retain the authoritative lifecycle log separately for reconciliation.
2. After confirming the immutable placement and actual start or stop, call `source.Record(transition)` once in observation order. The source assigns the worker, Linux boot ID, sequence and clocks under the journal lock. The stream accepts only session and workload transitions. The controller separately records allocation observations when opted in.
3. Keep one private Unix listener. For each accepted connection call `source.Deliver(ctx, conn, meterUID)`, close that connection on return and accept again on disconnect. Run this alongside the recording loop. Never deliver to a gateway. The meter responds with the SHA-256 of the exact canonical single-event JSON batch after durable append. The source retains the batch until that receipt arrives. Empty transport keepalives contribute no facts.
4. On storage failure stop admitting new work, preserve the exact returned event and reopen the journal if needed. For an assigned sequence call `source.Retry(event)` before accepting further changes. Do not reconstruct the event by calling Record a second time. On clock or identity failure reconcile the authoritative log first. Never delay necessary cleanup.
5. Add the following field to the meter configuration below. Set `bootId` to the same host's current `/proc/sys/kernel/random/boot_id`. Omit the observer entirely for the ordinary batch command. Live mode ignores stdin. The chart also sets `observer.readiness` to true and mounts a dedicated, meter-only tmpfs directory at `/run/meter-ready`. Its `openshell-meter ready` probe checks local intake as described in the [chart guide](../charts/openshell-collection/README.md#readiness-and-withdrawal).

```json
"observer": {"socket": "/run/openshell-observer/events.sock", "uid": 59244}
```

Keep a single live Source handle per boot. When Record assigns a sequence but returns a clock error or a full queue, the handle reserves that sequence for the exact returned event. Concurrent Record calls receive `ErrRetryRequired` and no sequence. Preserve blocked transitions in the authoritative lifecycle log. Retrying a different event cannot replace the reservation. An earlier committed replay leaves it intact. Only a successful matching Retry releases it.

The reservation is in memory. A failed Record has no durability guarantee. Persist its exact returned event in the trusted lifecycle log, including a zero UTC stamp if present. After a process restart, reconcile that log against the journal and retry unresolved events on the same boot before allowing any new Record calls. If that Retry encounters another noisy clock, disputed offset or full queue, the handle restores the reservation for the validated next event, including its original zero UTC stamp if applicable. If the original timing or sequence cannot be recovered, keep intake closed for independent reconciliation. Never generate replacement observations.

The source samples UTC against `CLOCK_BOOTTIME` and retains a single offset in its journal. The meter independently checks the offset on receipt. Both endpoints immediately retry a backwards or over-50-ms wall-clock sample up to twice, retaining the original monotonic timestamp. If all three samples are noisy, the meter disconnects without acknowledging and reconnects for replay. At the source, retain the exact transition returned with `ErrClockUnstable` and call `source.Retry` before recording any further transitions. A first transition without an anchor has `unixMs` zero until Retry resolves it. Never send that provisional value to the collector. A future monotonic timestamp blocks ingestion. An offset disagreement over one second returns `ErrClockOffset` at the source. Retain the assigned observation, reconcile the clocks, and retry the same event. At the meter this disagreement keeps the head unacknowledged, retries the connection, and leaves previously accepted evidence free to drain. Never skip the head to deliver later transitions. This detects discontinuities within a boot. Both processes share the host clock, so an independent trusted time service and controller-side reconciliation remain necessary. Never use these observations for settlement.

The meter independently drains pending records on a same-boot restart and retries unconfirmed controller delivery with backoff up to 30 seconds. A missing source or disconnected socket is retried each second. Invalid evidence or authorization stops intake. The meter allows up to three seconds from that failure to drain accepted events, including in-flight delivery and one final retry. It then reports the intake failure and leaves all unacknowledged events in the journal for restart. Normal signal shutdown preserves unacknowledged batches for restart. Preserve both journals across a reboot and follow the recovery procedure below. Never mix these journals with manual or allocation batches. The configured sender still requires a permitted private controller route. The optional collection chart grants the whole pod egress to the same-namespace pool on TCP 9443. Both the owner and the meter can initiate connections. Only the meter mounts the client credentials required for mTLS. No VM upload path is provided.

## Drain a previous boot after a reboot

A source receipt means the meter has durably accepted a batch. The collector may still be unavailable when the machine reboots. Live observation refuses a previous boot ID. Use the existing batch command to drain the meter journal even if the source discarded its copy.

1. Keep the prior meter directory intact and remove it from all live writers. Verify the retained worker ID, prior boot ID and exact volume against the trusted lifecycle log. Use a different empty journal for the new boot.
2. Prepare a recovery configuration using the [batch example](#use). Omit the `observer` field. Keep the original `workerId`, `bootId` and `journalDir`. Verify the current controller pin and credentials for that same worker.
3. Run the following command with empty input. Do not supply events, renumber records or substitute the current boot ID.

```sh
./openshell-meter /etc/meter/previous-boot.json < /dev/null
```

On an unconfirmed delivery, investigate the collector response and repeat this same command after recovery. Only an HTTP 204 advances a batch checkpoint. A successful repeat with no pending events sends nothing. Reconcile the acknowledged sequences against the trusted records before retiring the journal. An empty directory alone cannot establish delivery. Reconcile any separate source records lacking a meter receipt independently.

## Deployment boundaries

Use a dedicated producer pod in `octogee-openshell-test` with label `openshell.octogee.ai/client: "true"`. Permit cluster DNS and TCP 9443 to the [controller](openshell-pool.md). Keep the VM firewall closed. A same-namespace observer needs a separate reviewed way to obtain trusted facts. No direct worker VM to ClusterIP upload path is assumed.

Mount a dedicated client key and certificate and the private service CA read-only. Configure the controller with the client leaf SHA-256 fingerprint, role `worker` and its sole worker ID. Pin the **server** leaf SHA-256 fingerprint separately in the producer. Use lowercase hexadecimal fingerprints of DER bytes. The sender requires TLS 1.3, a verified DNS SAN, the configured CA and a matching server pin. It posts only to `https://openshell-pool.octogee-openshell-test.svc:9443/v1/collect` and ignores proxy settings and redirects. Coordinate certificate rotation with the controller and restart the sender.

Create an empty private directory with mode 0700 on an encrypted persistent Unix volume for each worker and boot. Require a single writer, exclusive file locking, atomic rename and file and directory sync. Never share the directory with workloads or use ephemeral storage. The first valid append binds the worker and boot. Empty drains and rejected batches leave a new directory unbound. If the first checkpoint write is interrupted before rename, reopen with the same worker and boot and retry the original input. Recovery removes only a lone, bounded private initialization file named for that identity. Preserve other checkpoint-less contents for manual reconciliation. Retain the checkpoint until the boot is closed, fully drained and reconciled.

## Use

Use Linux or macOS for the producer and CLI. Build from `core/go` with `go build -o openshell-meter ./cmd/openshell-meter`. The standalone [scratch image](../core/go/cmd/openshell-meter/Dockerfile) builds from the repository root with no module downloads. By default it runs one batch as UID and GID 65532, accepts standard input and exits. Provide the journal on a writable private persistent mount owned by that UID. Mount the rest read-only. Supply the pin and boot ID in the mounted configuration.

```json
{
  "workerId": "west",
  "bootId": "<worker-boot-id>",
  "journalDir": "/var/lib/meter/west/boot",
  "caFile": "/run/meter/ca.crt",
  "certFile": "/run/meter/tls.crt",
  "keyFile": "/run/meter/tls.key",
  "serverSHA256": "<server-leaf-fingerprint>"
}
```

Submit one ordered JSON array on standard input. Each batch holds 1–256 facts up to 512 KiB. Use small batches of transitions. No per-second ticks are needed.

```sh
./openshell-meter /etc/meter/config.json < /run/observer/confirmed-batch.json
./openshell-meter /etc/meter/config.json < /dev/null
```

With a batch on standard input, the command and Go Forward method deliver in order through that batch only. Success means the supplied batch was acknowledged, possibly on an earlier call. The printed count includes only newly acknowledged events. Later batches stay queued so their failures cannot invalidate a successful retry. Use the second invocation with empty input to drain the remaining queue. A long-lived observer can use [Open, Append and Flush](../core/go/openshellproducer/journal.go) directly. Append syncs the batch before returning. Flush serializes delivery and advances the checkpoint only on HTTP 204. Each flush takes a snapshot of the journal tail before waiting for the delivery slot. Concurrent appends remain durable for the next flush. Waiting callers can cancel independently. Closing during delivery releases the directory immediately and prevents the old response from updating the checkpoint. A reopened sender may therefore replay that request. Keep the original batch upstream until durable append or successful command exit. A lost reply can cause replay. The controller deduplicates by environment, worker, boot and sequence.

Retry with the identical batch boundaries and content. The journal recognizes pending batches and retains digests of the last 128 acknowledged batches across restarts. A timed-out submission can therefore retry after a later flush has already delivered it. A changed batch fails validation. A retry older than the retained history returns `ErrRetryExpired`. Reconcile it against the trusted source and collector before proceeding. An older single-batch checkpoint preserves only its last acknowledgment on upgrade. History accumulates with each new acknowledgment. Back off on transport failures, inspect persistent rejections and keep subsequent observations in sequence. Do not renumber disputed facts or skip a rejected batch. Once input is complete, the CLI attempts a durable append before loading credentials or honoring delivery cancellation. A full queue may still require the original input to be retried upstream. On a storage error reopen the journal before retrying. Preserve damaged evidence for independent reconciliation.

At 128 pending batches (at most 64 MiB of payload plus filesystem overhead), append applies backpressure. The command and the Go Forward method try to acknowledge one queued batch, immediately append the new observations and then deliver through the submitted batch. If that first acknowledgment fails, keep the new input upstream and retry it unchanged. Empty input drains the existing queue. The journal reserves 64 KiB plus checksum and filesystem overhead before admitting new batches. A checkpoint can consume that reserve on disk or quota exhaustion. When the full reserve cannot be recreated, the sender stages and syncs just the next checkpoint before delivery. Append waits for capacity and the checkpoint becomes authoritative only after acknowledgment. Leave extra capacity for filesystem metadata and concurrent writes. Pause new metered activity while storage remains full. Cleanup must remain available. A new boot uses a separate directory and the old one still needs draining. A checksum detects accidental corruption. The trusted observer and volume permissions protect integrity.
