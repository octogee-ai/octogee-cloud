# Shared OpenShell workspace service in TEST

This prototype provisions **empty workspaces** and collects usage observations in an isolated TEST realm. It has no command execution, workload creation, token issuance, settlement, or production listener mode. Keep Shared exec and process denied. Keep isolated Builders on their local VM path. Nothing in this PR installs the controller, changes Helm values, creates a standing pool or routes customer traffic.

Use this service to qualify the lifecycle protocol before choosing the compute backend. The original [worker proposal](https://github.com/octogee-ai/octogee-cloud/issues/1457) left placement and backend operations open. A worker here is one independently inventoried realm with a fixed capacity and endpoint. Do not load-balance independent Docker databases behind one route. A future Kubernetes backend needs separate capacity, workload isolation, node autoscaling, durable storage and failover tests. Coordinate through the placement record, independent of where a sandbox runs.

## Running a private fixture

Build with Go from `core/go` using `go build -o openshell-pool ./cmd/openshell-pool`. Start as a dedicated unprivileged UID using the controller as PID 1 in a private Linux container PID namespace. Use the binary directly as the entrypoint with `/etc/octogee/pool.json` as its argument. Keep host PID access, pod PID sharing and init wrappers disabled. Losing namespace PID 1 terminates surviving subprocesses independently of CLI threading or image replacement. The command refuses other launch modes. Supply only dedicated, disposable TEST resources. The environment check cannot identify cloud projects from arbitrary endpoints. Use network isolation and separate credentials to prevent access to other environments. No Docker socket is needed.

- Use a private listener with TLS 1.3. Pin each client leaf certificate by the lowercase hex SHA-256 of its DER bytes and supply a separate trust root. Role pins allow overlapping old and new certificates during rotation. Reload by restart. Do not terminate TLS upstream. The server permits 48 sockets including handshakes. Authenticated sessions are limited to eight connections per pin and totals of 12 controller, eight verifier, 16 worker and eight reporter connections across pins. A single reporting tenant can use at most four connections across all its pins. Quota accounting starts when the TLS handshake succeeds, even for idle clients. The transport closes on certificate chain expiry or after 15 seconds without a first request. Restrict incoming connections separately at the network boundary.
- Supply a restricted file containing a PostgreSQL URL for a dedicated database with schema creation rights, using a private Unix socket or verified TLS with `sslmode=verify-full`. This prototype creates the `openshell_test` schema and owns it. Run one trusted writer installation per database. The controller uses a 12-connection limit. Embedded callers require three connections plus one per configured worker for two provider calls, independent renewals and a control operation. The replay ledger is logically append-only. Separate migration, collector and reporting permissions are still needed before general use.
- Each route requires an exclusive OpenShell 0.1.12 realm with mTLS, enforced admin/user separation, immutable endpoint and a permanent memberless inventory marker with an independently pinned provider ID. Configure an audited admin identity. Do not issue its credentials to gateways. Point ClientTLSDir at the CLI's XDG configuration root, containing `openshell/gateways/<Gateway>/mtls`. Mount that bundle read-only and provide a private known-hosts directory. Install a digest-verified, operator-owned CLI. Do not allow a legacy cleaner or another provisioning service to mutate these workspaces.
- Provision the marker separately. The adapter checks its identity and membership alongside admin role and identity on every inventory. Missing visibility, foreign memberships, incomplete pages, unknown labels, retained workloads and ambiguous provider replies prevent completion. Use one inventory page of at most 100 workspaces including default and marker. Reserve headroom for any other permanent workspace. A route change requires a new worker and realm. Keep historical routes until retirement.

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

Send JSON POSTs with Content-Type application/json. The controller is a trusted internal principal. It must derive tenant, agent, Builder, Shared gateway ID, region, resource class and epoch from authoritative assignments. Never forward customer-supplied identity or budgets.

1. Use `/v1/command` with op `configure` for the per-tenant ceiling, then `register` per configured worker with workerId, realm, region and resources. All six fields are positive integers. For example, one experimental reservation uses `{"milliCPU":500,"memoryMiB":1024,"tasks":512,"slots":1,"diskMiB":512,"inodes":5000}`. Account for supervisor, images, helpers, retained storage and cleanup headroom before declaring capacity. These are admission counters. Kernel and storage enforcement remain backend responsibilities.
2. Reserve with op `reserve`, one slot and a unique placementId, tenantId, builderId, agentId, gatewayId, region and epoch. Retry with the same request. Capacity exhaustion returns 429 with Retry-After. The durable reservation precedes any provider call. Use a new generation only after verified cleanup. Epochs increase per workspace. Never use a fresh ID to retry an uncertain create.
3. Reconciliation runs in the background. For a synchronous attempt POST `{"placementId":"p1"}` to `/v1/reconcile`. Inspect through `/v1/inspect` with the same payload. A confirmed empty workspace gets exactly one placement-derived user grant. The service never issues this user's credentials. A lost reply is reconciled by labels, generation, inventory and immutable provider identity.
4. Renew active placements with op `renew` using the current expiresAt plus placementId, workerId, realm and epoch. Renewal and explicit reconciliation of an active lease recheck the pinned workspace, admin identity, sentinel, empty inventory and user grant without creating or repairing anything. Command decoding is bounded separately from dispatch. Four HTTP renewals can run alongside the three controller operations. Each worker has a dedicated renewal slot with a ten-second deadline. The service remembers the highest observed lifecycle time even on rejection, so a database clock rollback cannot revive an observed expiry. A busy renewal budget returns 429. A concurrent release or expiry still wins. Leases expire after two minutes. Release uses the same binding with op `release`. Draining takes workerId and realm and fences all leases on that worker. Expiry and release both retain capacity. The retry queue alternates fenced and reserved work and refills free slots on completion. Creation is bounded by the remaining database lease. Shutdown stops dispatch immediately and gives in-flight queue work up to 15 seconds to finish. A transport error or 409 requires inspection before retry. Never fall back to direct host execution.
5. Reconciliation revokes access and removes only empty correctly attributed workspaces. A separate verifier uses `/v1/inspect` to check `removedAt` and `placement.removalGeneration`. Include the observed generation as `removalGeneration` in the receipt. An omitted generation means zero for the first observation only. Require independent quiescence of outstanding operations, complete administrative inventory, retained artifact and volume checks and workspace absence before submitting the [receipt](../core/go/openshellpool/pool.go) to `/v1/verify`. Verification time must follow observed removal and cover all committed usage. If a late create appears, the controller can POST the placementId to `/v1/recheck` to withdraw an earlier observation and retry removal. Withdrawing an observation increments the generation even if the subsequent removal fails. Old evidence stays invalid across clock changes. A successful receipt frees capacity and survives retries. Retire a drained, empty worker with op `retire`. On move, retirement or erasure reconcile **every historical placement**. A missing realm, uncertain create or old worker outage blocks completion. The existing account erasure workflow has not yet been connected.
6. The provider CLI deletes by name. The Linux amd64 and arm64 launcher binds CLI lifetime to its parent with SIGKILL and installs a no-child seccomp filter before executing the CLI. It allows threads, requires the clone fallback for clone3 and fails closed if the filter cannot be installed. macOS is restricted to qualification. A supervisor watches the controller’s pipe and stops the no-fork CLI on EOF. The real fixture allows outbound connections only to loopback port 36547. Use a dedicated, trusted host for this local proof. An independent local guard creates a private session and monitors the same liveness pipe. If the supervisor is suspended when the controller exits, the guard can still terminate the group. Confirm all processes have exited before reusing the endpoint. The macOS harness cannot qualify hosted process containment. Local containment cannot withdraw an already sent provider request. Database serialization alone cannot cancel a remote operation after a connection loss. Do not sign a receipt for an uncertain operation until backend quiescence is independently proved. Receipts in this prototype are authenticated assertions. They do not constitute independent hosted qualification.

## Usage and reporting

A worker submits up to 256 [events](../core/go/openshellusage/usage.go) from one boot via `/v1/collect`. Route and immutable ownership must match. Sequence starts at 1 and spans all tenants on that worker boot. The collector records each worker’s latest accepted timestamp in the same transaction. A clock rollback blocks backdated lifecycle changes until the database clock catches up. Use one reconciled UTC anchor plus monotonic milliseconds. Emit transitions from a durable trusted producer, with a new attempt ID on resume. Never infer activity from messages, VM uptime or heartbeats. No prompts, commands or credentials belong in these events.

The collector accepts late facts within historical placement bounds. Gaps keep the affected boot pending across reporting periods until reconciliation. New starts at or beyond the fence or lease expiry and session stops after the cutoff remain in sequence but leave the affected attempt pending. A start already recorded before a same-millisecond fence keeps its original classification on replay. Stop older collectors and reporters before upgrading. Do not roll back to a version that ignores the late-start markers or removal generations. Authenticated, correctly bound observations dated after a committed cleanup receipt are acknowledged for sequence continuity and marked separately in `usage_post_receipt`. They never contribute duration. Investigate them against the worker journal. An observation committed before verification still blocks a receipt that predates it. Conflicting payloads and inconsistent clocks quarantine a source boot. Each owner sees its disputed attempts as pending even when another owner supplied the first payload for that sequence. Further observations from a disputed boot remain quarantined and are stored in a separate indexed table. Upgrade all controllers together before accepting receipts. Older binaries cannot see these later disputes. Reconcile previously rejected batches from the original trusted journals. Unknown stops contribute no duration. Replays cannot overwrite previous observations. The reporter submits environment, tenantId, builderId, fromMs and toMs to `/v1/report`. Reports use half-open UTC periods of at most 31 days. Each quantity is integer milliseconds. Sum before dividing by 1000 for display.

| Field | What counts |
|---|---|
| sessionMs and sessions | Union per logical session, summed across sessions |
| builderMs | Union across the Builder, counting concurrent activity once |
| runningMs | Sum by worker, boot, placement, epoch and workload ID including idle time |
| allocatedMs | Sum of observed retained allocation time per placement |
| pending | Number of unresolved attempts that can affect the period |

These are provisional reports. No pricing, billing or credit writer exists here. Live event producers, clock reconciliation, immutable payer mapping, finalization, retention, compact rollups and corrections are outstanding. Above 50,000 facts for a tenant and Builder the reader returns HTTP 422 and requires compaction. Only one report is materialized at a time. Never charge TEST usage or convert historical observations into charges. Any future settlement needs a prospective policy selecting one quantity, stable settlement IDs, explicit authorization and independent reconciliation.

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
