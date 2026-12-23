# Shared OpenShell workspace service in TEST

This prototype provisions **empty workspaces** and collects usage observations in an isolated TEST realm. It has no command execution, workload creation, token issuance, settlement, or production listener mode. Keep Shared exec and process denied. Keep isolated Builders on their local VM path. Nothing in this PR installs the controller, changes Helm values, creates a standing pool or routes customer traffic.

The [original proposal](https://github.com/octogee-ai/octogee-cloud/issues/1457) left backend choice open. Each worker is one inventoried realm with fixed capacity and endpoint. Never load-balance independent Docker databases behind one route. Coordinate via placements. Qualify isolation, capacity, autoscaling, storage and failover separately for any Kubernetes backend.

## Running a private fixture

From `core/go` run `go build -o openshell-pool ./cmd/openshell-pool`. Use the binary directly with `/etc/octogee/pool.json` as a dedicated unprivileged Linux PID 1 in a private container PID namespace. No init wrapper, shared PID namespace or Docker socket. Namespace exit kills surviving processes. Isolate networks and credentials to disposable TEST resources. Endpoints cannot prove project identity.

- Terminate TLS 1.3 at the private listener. Pin lowercase DER SHA-256 client leaves with a separate CA. Overlap pins and restart to rotate. Limit ingress separately. Of 48 sockets including handshakes, charge authenticated connections immediately, including idle ones. Caps are eight per pin, 12 controllers, eight verifiers, 16 workers and eight reporters. Across pins allow eight per worker and four per tenant with one buffered report. Close on chain expiry or after 15 seconds awaiting a first request.
- Supply a restricted PostgreSQL URL file, private Unix socket or TLS `sslmode=verify-full`, and CREATE rights for `openshell_test` in a dedicated database. One trusted writer installation, 12 connections. Embedded callers need three plus one per worker for two provider calls, control and renewals. Separate migration, collection and reporting privileges before general use.
- Require an exclusive OpenShell 0.1.12 mTLS realm with immutable endpoint, enforced admin/user separation and dedicated audited admin credentials unavailable to gateways. Mount `openshell/gateways/<Gateway>/mtls` read-only below the CLI XDG root `ClientTLSDir`. Provide private known hosts and an operator-owned digest-verified CLI. Exclude other writers, including legacy cleaners.
- Independently provision and pin a permanent memberless marker. Each inventory verifies admin identity, role and marker. Incomplete visibility, foreign memberships, unknown labels, retained workloads or ambiguous replies block completion. Fit default, marker and all workspaces on one 100-entry page. Change routes via new workers and realms. Preserve historical routes through retirement.

Illustrative configuration with placeholders to replace before use

```json
{
  "environment": "test",
  "listen": "127.0.0.1:9443",
  "clientCA": "/run/pool/clients.pem",
  "serverCert": "/run/pool/server.crt",
  "serverKey": "/run/pool/server.key",
  "databaseURLFile": "/run/pool/postgres",
  "clients": [
    {"sha256": "<controller fingerprint>", "role": "controller"},
    {"sha256": "<verifier fingerprint>", "role": "verifier"},
    {"sha256": "<worker fingerprint>", "role": "worker", "workerId": "node-a"},
    {"sha256": "<reporter fingerprint>", "role": "reporter", "tenantId": "tenant-a"}
  ],
  "routes": {
    "node-a": {
      "Realm": "private-test-a", "Binary": "/usr/local/bin/openshell",
      "Endpoint": "https://worker.test.internal:17670", "Gateway": "openshell",
      "ClientTLSDir": "/run/worker-a", "AdminSubject": "<fixture subject>",
      "AdminRole": "openshell-admin", "IdentityProvider": "mtls",
      "SentinelName": "inventory-sentinel", "SentinelID": "<provider ID>"
    }
  }
}
```

## Lifecycle

POST JSON with Content-Type application/json. Derive identity, region, resource class and epoch from authoritative assignments only.

1. Use `/v1/command` with op `configure` for tenant limits and `register` per worker with workerId, realm, region and six positive resource counters, e.g. `{"milliCPU":500,"memoryMiB":1024,"tasks":512,"slots":1,"diskMiB":512,"inodes":5000}`. Budget images, supervisor, helpers, storage and cleanup. The backend must enforce compute and storage limits.
2. Use `reserve` with one slot, unique placementId, tenantId, builderId, agentId, gatewayId, region and increasing per-workspace epoch. Persist before provider work. Retry identically, including after 429 with Retry-After. Require verified cleanup before a new generation.
3. Reconcile in background or send `{"placementId":"p1"}` to `/v1/reconcile` or `/v1/inspect`. Match labels, generation, inventory and immutable provider ID after lost replies. Grant one placement-derived user on an empty workspace. No credentials are issued.
4. Use `renew` with current expiresAt, placementId, workerId, realm and epoch. Active reconciliation and renewal recheck workspace ID, admin, marker, emptiness and grant without repair. Four renewals, three controller operations, separate decoding, one ten-second renewal per worker. Busy returns 429. Inspect after 409 or transport errors. Never fall back to host execution. Two-minute leases use a durable clock floor including rejected transitions. Creation and commit checks respect expiry. Release with `release` and the same binding or drain by workerId and realm. Both fence leases and retain capacity, as does expiry. Alternate fenced and reserved retries, refill on completion and allow 15 seconds for in-flight work at shutdown.
5. Revoke access and remove only empty attributed workspaces. Independent verifiers inspect removedAt and placement.removalGeneration. Prove quiescence, full admin inventory, workspace absence and artifact and volume cleanup. POST the [receipt](../core/go/openshellpool/pool.go) including removalGeneration to `/v1/verify` after removal and all committed usage. Omission means initial generation zero. For late creation POST placementId and explicit observed generation to `/v1/recheck`. Withdrawal advances generation even on removal failure. Verified receipts free capacity idempotently. Use `retire` only after draining and emptying. Moves, retirement and erasure require every historical placement reconciled. Missing realms, outages and uncertain creates block completion. Account erasure integration is pending.
6. Stop older controllers before upgrading. Durable `openshell_test.provider_writes` guards serialize placement mutations and realm creates through database disconnects. Reconcile preassigned tokens under lock after uncertain commits. Retry release separately from sweeps and on shutdown. Release pins the first observed workspace ID atomically even on later failure. Require that ID for retries. Guards never expire. After controller loss drain, stop dispatchers, independently prove local and remote quiescence and reconcile inventory. Review exact placement and token before clearing stranded guards.
7. CLI deletion uses names. Linux amd64/arm64 binds CLI lifetime to parent death with SIGKILL and requires a seccomp filter allowing threads only via clone fallback. macOS qualification requires a trusted host. A private session guard and supervisor watch controller EOF independently, including during supervisor suspension. The no-fork CLI can reach only loopback port 36547 in the real fixture. Verify exit before endpoint reuse. Neither local containment nor database locks cancel remote requests. Authenticated receipts alone cannot prove hosted quiescence or isolation.

## Usage and reporting

A worker submits up to 256 [events](../core/go/openshellusage/usage.go) from one boot via `/v1/collect`. Route and immutable ownership must match. Sequence starts at 1 and spans all tenants on that worker boot. The collector records each worker’s latest accepted timestamp in the same transaction. A clock rollback blocks backdated lifecycle changes until the database clock catches up. Use one reconciled UTC anchor plus monotonic milliseconds. Emit transitions from a durable trusted producer, with a new attempt ID on resume. Never infer activity from messages, VM uptime or heartbeats. No prompts, commands or credentials belong in these events.

Late facts must fit historical placement bounds. Gaps keep the boot pending across periods. Starts at or after fence or expiry and session stops after cutoff retain sequence but leave attempts pending. Replays preserve same-millisecond fence classification. Post-receipt observations retain sequence with zero duration in `usage_post_receipt`. Investigate against original journals. Earlier committed observations block backdated receipts. Conflicts or clock inconsistency quarantine the boot including subsequent facts. Show disputed attempts as pending to each owner. Unknown stops add no duration. Replays never overwrite evidence. Upgrade controllers, reporters and collectors together before accepting receipts. Avoid versions unaware of later disputes, late starts or removal generations. Reconcile rejected batches from trusted journals. POST environment, tenantId, builderId, fromMs and toMs to `/v1/report` for a half-open UTC period up to 31 days. Sum integer milliseconds before dividing by 1000.

| Field | What counts |
|---|---|
| sessionMs and sessions | Union per logical session, summed across sessions |
| builderMs | Union across the Builder, counting concurrent activity once |
| runningMs | Sum by worker, boot, placement, epoch and workload ID including idle time |
| allocatedMs | Sum of observed retained allocation time per placement |
| pending | Number of unresolved attempts that can affect the period |

Reports are provisional. No pricing, billing or credit writer. Never charge TEST or historical usage. Live producers, clocks, payer mapping, finalization, retention, rollups and corrections remain open. One report at a time. Above 50,000 tenant/Builder facts expect 422 until compaction. Future settlement requires a prospective metric, stable IDs, explicit authorization and independent reconciliation.

## Qualification measurements

On December 22 UTC the private TEST fixture ran one loopback OpenShell 0.1.12 gateway with a synthetic identity discovery endpoint, a PostgreSQL 19 database on a private socket and an unprivileged controller with separate mTLS client roles. The VM had four vCPUs. The controller and its CLI children had a 1.5 CPU and 384 MiB cgroup limit. There was no Shared gateway connection and no workload execution.

These VM results were recorded before the subsequent queue, recheck and per-realm inventory serialization changes. Repeat against the final revision before relying on sizing. Compare the same mix of 21 end-to-end empty workspace lifecycles per configuration, including grant, revoke, separate inventory read and TEST receipt. Each run used 3 operations at concurrency one, 6 at two, and 12 at four. These small samples measure this fixture only. CPU and peak memory exclude the database, OpenShell server, external verifier, Docker and OS.

| Concurrent provider calls | Four-client median | Four-client maximum | Controller peak | Controller CPU time |
|---|---:|---:|---:|---:|
| 4 | 5.617 s | 5.649 s | 16.1 MiB | 36.78 s |
| 2 | 3.723 s | 3.834 s | 12.8 MiB | 28.50 s |

The measured single-worker configuration allowed two regular provider calls, one renewal, four HTTP reconciliation requests and independent verifier capacity. With two provider calls the single-client median was 1.415 s and the two-client median was 1.872 s. The earlier shared request lane caused 429s that delayed verification. All 70 fixture placements, including those recovery cases, reached verified cleanup. The last worker drained with one active placement and retired at zero reserved resources. No Docker workloads remained. Synthetic session evidence through the authenticated API produced 1.100 session seconds and 0.850 Builder seconds after a sequence gap was filled, replayed and the process restarted.

Run `go test -race ./openshell... ./cmd/openshell-pool` from `core/go` with OCTOGEE_TEST_POSTGRES_DSN set to an isolated test database with schema creation rights. The fixture requires an unused openshell_test schema name. Run `go test ./openshell... -run '^$' -bench . -benchmem` to separate placement, CLI fixture, journal and reducer costs. Local M1 Max, PostgreSQL and Go 1.27.5 measurements included 5.52 ms per 256 same-boot appended facts and 80.23 ms to report 10,000 synthetic sessions. The in-memory projection of 10,000 overlapping sessions took 9.28 ms and allocated 2.90 MB. These exclude network and TLS.

Before any persistent rollout, qualify identities, route rotation, multi-worker failover, fair scheduling under sustained pressure, crash recovery, historical cleanup, effective quotas, live collection and independent hosted isolation evidence. Benchmark actual sandbox workloads separately. Keep Shared exec and process denied pending an explicit release decision.
