# TEST OpenShell observation forwarder

The forwarder journals confirmed transitions from a trusted observer. It has no execution, pricing or settlement API. Shared execution stays disabled. The application still needs an authenticated source of real observations and an independent clock reconciliation process.

## Observer contract

Run one observer per worker. Validate the source, immutable placement, tenant, Builder, epoch and workload before submitting [events](../core/go/openshellusage/usage.go). Never pipe gateway or user-supplied data into the forwarder. Exclude prompts, commands, credentials and filenames.

- Use version 1 and environment `test`. Assign a stable boot ID to each actual worker boot. Begin sequence numbers at one and increase by one across **all** tenants and event types on that boot. Persist sequence assignment with the observations upstream. A forwarder restart keeps the boot ID.
- Derive `unixMs` from a verified UTC anchor plus nondecreasing `monotonicMs`. Pair each confirmed start and stop with the same attempt ID. Use a fresh attempt on resume. Never synthesize a stop from a lease timeout, a heartbeat or a disconnected client.
- Use `session_start` and `session_stop` for acknowledged execution, with both session and workload identifiers. Use `workload_start` and `workload_stop` for running resources with only a workload identifier. Use `allocation_start` and `allocation_stop` for retained resource observations with neither identifier. These quantities stay separate in the [usage report](openshell-pool.md#usage-and-reporting).

## Deployment boundaries

Use a dedicated producer pod in `octogee-openshell-test` with label `openshell.octogee.ai/client: "true"`. Permit cluster DNS and TCP 9443 to the [controller](openshell-pool.md). Keep the VM firewall closed. A same-namespace observer needs a separate reviewed way to obtain trusted facts. No direct worker VM to ClusterIP upload path is assumed.

Mount a dedicated client key and certificate and the private service CA read-only. Configure the controller with the client leaf SHA-256 fingerprint, role `worker` and its sole worker ID. Pin the **server** leaf SHA-256 fingerprint separately in the producer. Use lowercase hexadecimal fingerprints of DER bytes. The sender requires TLS 1.3, a verified DNS SAN, the configured CA and a matching server pin. It posts only to `https://openshell-pool.octogee-openshell-test.svc:9443/v1/collect` and ignores proxy settings and redirects. Coordinate certificate rotation with the controller and restart the sender.

Create an empty private directory with mode 0700 on an encrypted persistent Unix volume for each worker and boot. Require a single writer, exclusive file locking, atomic rename and file and directory sync. Never share the directory with workloads or use ephemeral storage. The first valid append binds the worker and boot. Empty drains and rejected batches leave a new directory unbound. If the first checkpoint write is interrupted before rename, reopen with the same worker and boot and retry the original input. Recovery removes only a lone, bounded private initialization file named for that identity. Preserve other checkpoint-less contents for manual reconciliation. Retain the checkpoint until the boot is closed, fully drained and reconciled.

## Use

Use Linux or macOS for the producer and CLI. Build from `core/go` with `go build -o openshell-meter ./cmd/openshell-meter`. The standalone [scratch image](../core/go/cmd/openshell-meter/Dockerfile) builds from the repository root with no module downloads. It runs one batch as UID and GID 65532, accepts standard input and exits. Provide the journal on a writable private persistent mount owned by that UID. Mount the rest read-only. Supply the pin and boot ID in the mounted configuration.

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
