# Shared OpenShell controller qualification in TEST

Use an isolated private fixture only. Keep Shared execution and billing disabled. See the [service contract](openshell-pool.md) for scope and provisional usage semantics.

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

1. Use `/v1/command` with op `configure` for tenant limits and `register` per worker with workerId, realm, region and six positive resource counters, e.g. `{"milliCPU":500,"memoryMiB":1024,"tasks":512,"slots":1,"diskMiB":512,"inodes":5000}`. For limit changes send the previous `configRevision` as `expectedConfig`. Identical limits return the current revision. Budget images, supervisor, helpers, storage and cleanup. The backend must enforce compute and storage limits.
2. Use `reserve` with one slot, unique placementId, tenantId, builderId, agentId, gatewayId, region and increasing per-workspace epoch. Persist before provider work. Retry identically, including after 429 with Retry-After. Require verified cleanup before a new generation.
3. Reconcile in background or send `{"placementId":"p1"}` to `/v1/reconcile` or `/v1/inspect`. Match labels, generation, inventory and immutable provider ID after lost replies. Grant one placement-derived user on an empty workspace. No credentials are issued.
4. Use `renew` with current expiresAt, placementId, workerId, realm and epoch. Active reconciliation and renewal recheck workspace ID, admin, marker, emptiness and grant without repair. Four renewals, three controller operations, separate decoding, one ten-second renewal per worker. Busy returns 429. Inspect after 409 or transport errors. Never fall back to host execution. Two-minute leases use a durable clock floor including rejected transitions. Creation and commit checks respect expiry. Release with `release` and the same binding or drain by workerId and realm. Both fence leases and retain capacity, as does expiry. Alternate fenced and reserved retries, refill on completion and allow 15 seconds for in-flight work at shutdown.
5. Revoke access and remove only empty attributed workspaces. Independent verifiers inspect removedAt and placement.removalGeneration. Prove quiescence, full admin inventory, workspace absence and artifact and volume cleanup. POST the [receipt](../core/go/openshellpool/pool.go) including removalGeneration to `/v1/verify` after removal and all committed usage. Omission means initial generation zero. For late creation POST placementId and explicit observed generation to `/v1/recheck`. Withdrawal advances generation even on removal failure. Verified receipts free capacity idempotently. Use `retire` only after draining and emptying. Moves, retirement and erasure require every historical placement reconciled. Missing realms, outages and uncertain creates block completion. The disabled [fleet integration](openshell-fleet.md) gates erasure for enrolled accounts. Live qualification remains pending. Retain the [evidence packet](openshell-evidence.md) for each run.
6. Stop older controllers before upgrading. Durable `openshell_test.provider_writes` guards serialize placement mutations and realm creates through database disconnects. Reconcile preassigned tokens under lock after uncertain commits. Retry release separately from sweeps and on shutdown. Release pins the first observed workspace ID atomically even on later failure. Require that ID for retries. Guards never expire. After controller loss drain, stop dispatchers, independently prove local and remote quiescence and reconcile inventory. Review exact placement and token before clearing stranded guards.
7. CLI deletion uses names. Linux amd64/arm64 binds CLI lifetime to parent death with SIGKILL and requires a seccomp filter allowing threads only via clone fallback. macOS qualification requires a trusted host. A private session guard and supervisor watch controller EOF independently, including during supervisor suspension. The no-fork CLI can reach only loopback port 36547 in the real fixture. Verify exit before endpoint reuse. Neither local containment nor database locks cancel remote requests. Authenticated receipts alone cannot prove hosted quiescence or isolation.

## Qualification measurements

On December 22 UTC a four-vCPU TEST VM ran a loopback OpenShell 0.1.12 gateway, synthetic identity endpoint, private PostgreSQL 19 and unprivileged mTLS controller with separate roles. No Shared traffic or workload execution.

Repeat before sizing. Results predate queue, recheck and realm serialization changes. Each configuration ran 21 empty lifecycles with grant, revoke, independent inventory and TEST receipt (3 serial, 6 at concurrency 2 and 12 at 4). CPU and peak memory cover controller and CLI only, capped at 1.5 CPU and 384 MiB.

| Concurrent provider calls | Four-client median | Four-client maximum | Controller peak | Controller CPU time |
|---|---:|---:|---:|---:|
| 4 | 5.617 s | 5.649 s | 16.1 MiB | 36.78 s |
| 2 | 3.723 s | 3.834 s | 12.8 MiB | 28.50 s |

Two provider calls, one renewal, four HTTP reconciliations and dedicated verification yielded medians of 1.415 s and 1.872 s for one and two clients. Earlier shared verification capacity caused 429s. All 70 placements including recoveries reached verified cleanup. The final worker drained one active placement and retired with zero reservations. No Docker workloads remained. Synthetic replay after gap fill and restart yielded 1.100 session and 0.850 Builder seconds.

From `core/go` run `go test -race ./openshell... ./cmd/openshell-pool` with OCTOGEE_TEST_POSTGRES_DSN pointing to an isolated database with CREATE rights and no openshell_test schema. Benchmark via `go test ./openshell... -run '^$' -bench . -benchmem`. Local M1 Max, PostgreSQL, Go 1.27.5 excluding network and TLS measured 5.52 ms per 256 facts, 80.23 ms per 10,000-session report and 9.28 ms / 2.90 MB for 10,000 overlapping sessions in memory.

Before rollout test identity and route rotation, multi-worker failover, sustained fairness, recovery, historical cleanup, effective quotas, live collection and independent hosted isolation. Benchmark real workloads separately. Keep Shared exec and process disabled.
