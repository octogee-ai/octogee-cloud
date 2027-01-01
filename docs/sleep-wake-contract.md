# Sleep & Wake Wire Contract (Wave 1 Frozen)

**Status:** Frozen for Wave 1 parallel implementation (`WS-1A` through `WS-1F`) and Wave 2 drivers (`WS-2A` through `WS-2D`)  
**Schema Source of Truth:** Migrations #43 (replay boundary) and #39 (`gateway-sleep-state`) in [`core/go/platformstate/migrations.go`](../core/go/platformstate/migrations.go) and [`core/go/platformstate/sleep_state.go`](../core/go/platformstate/sleep_state.go)

This document pins the exact HTTP paths, authentication boundaries, SSE wire format, JSON payloads, Go driver interfaces, and OpenClaw RPCs shared across `fleet-controller`, `gateway-router`, `mattermost-callback-router`, `platform-api`, `llm-broker`, `gateway-supervisor`, `gateway-edge`, and OpenClaw.

---

## 1. Persistent State Machine (`gateway_sleep_state`)

Valid `sleep_state` values and legal transitions:

```text
awake ──(BeginSleepPrep, epoch++)──► sleeping_prep ──(CommitSleeping, same epoch)──► sleeping
  ▲                                        │                                            │
  │                                        └──(AbortSleepPrep, same epoch)──► awake     │
  │                                                                                     ▼
  └──────────────────────────(CommitAwake, same epoch)─────────────────────────────── waking ◄──(BeginWake, epoch++)
                                                                                        │
                                                                                        └──(AbortWake, same epoch)──► sleeping
```

### Hard Invariants

1. **Epoch fencing:** Every transition into an in-flight state (`BeginSleepPrep`, `BeginWake`) atomically increments `sleep_epoch`. Every completion or abort (`CommitSleeping`, `AbortSleepPrep`, `CommitAwake`, `AbortWake`) fences on both `sleep_state` and `sleep_epoch`.
2. **Single-use snapshot consumption:** `CommitAwake` atomically sets `snapshot_ref = NULL`, `snapshot_payload_hash = NULL`, `snapshot_release = NULL`, `next_scheduled_wake_at = NULL`, `transition_* = NULL`, `last_woke_at = nowMs`, and advances `last_activity_at = GREATEST(last_activity_at, nowMs)`.
3. **Rolling release invalidation:** When a gateway's desired release rolls past `snapshot_release` / `snapshot_payload_hash`, `InvalidateSnapshot` sets `snapshot_ref = NULL`, `snapshot_payload_hash = NULL`, `snapshot_release = NULL`, and `wake_mode = 'cold_upgrade'` while preserving `last_seen_posts_json`.
4. **Erasure custody (`ON DELETE RESTRICT`):** `gateway_sleep_state.gateway_id` references `gateways(gateway_id) ON DELETE RESTRICT`. `DeleteRow` refuses deletion (`FenceMismatchError` on `snapshotRef`) while `snapshot_ref IS NOT NULL`. Account erasure must call `SandboxSleepDriver.DeleteSnapshot` → confirm deletion → `ClearSnapshotRef` → `DeleteRow` before deleting the `gateways` row.
5. **Change propagation:** `gateway_sleep_state_change` writes to `change_log` with `aggregate = 'sleepState'`, `record_key = gateway_id`, `filter_keys = {gateway_id, sleep_state}`, and notifies `platform_state` with payload `'sleepState'`.
6. **Leader transition recovery:** `ListExpiredTransitions` reaps `sleeping_prep` and `waking` rows whose `transition_deadline_at <= nowMs` on leader startup and periodic tick.

---

### Mattermost delivery during sleep

Before disconnecting, the controller records the start of preparation in
`replay_from_ms`. Restore and recovery use that same lower bound through retries,
release changes and leadership changes. Legacy snapshots replay conservatively from gateway
creation because the previous controller clock could have been fast. A successful wake or aborted preparation clears it.

Successful Mattermost mutations and signed webhook events advance the due wake
deadline for a sleeping, preparing or waking gateway. The earliest request wins
even if the snapshot finishes later. A controller restart can rediscover it
through the scheduled wake loop. A failed proxy-side wake write cannot roll back
a committed Mattermost post. The webhook returns 503 on persistence failure.
The proxy uses up to 64 concurrent writers with 256 outstanding hints. Hints
above that limit are dropped and logged. Configure the signed webhook for
independent retryable delivery of the wake event. On every retry, the sender
must refresh the signed delivery timestamp and signature while preserving
the event and its original `occurredAtMs`. If both database writes fail,
another replica cannot distinguish a reused signature from a slow sender.

A live owner automation ticket without a next run time prevents idle sleep.
A controller unable to read the schedule ledger defers sleep as well.

On lost preparation acknowledgement or failed freeze, the controller asks the
supervisor to resume before advertising the gateway as awake. Failed compensation
leaves the transition for leader recovery. The sampled wake time caps cron
catch-up only. Mattermost reconnects and authenticates before fetching
history from the replay start with no upper cutoff. This includes posts
accepted between the cron timestamp and socket readiness.

## 2. `fleet-controller` Sleep Control API (`/internal/sleep/*`)

### 2.1 Authentication, Authorization & Routing

| Property | Requirement |
| :--- | :--- |
| **Transport & Routing** | Served on `fleet-controller` internal HTTP listener via the **leader-only Service/DNS endpoint**. Standby replicas MUST NOT execute sleep/wake transitions; they return `503 Service Unavailable` with headers `Retry-After: 1` and `X-Octogee-Leader-Required: true`. |
| **Auth Mechanism** | Projected Kubernetes ServiceAccount JWT in `Authorization: Bearer <token>`, verified via `core/go/k8sauth.KubernetesTokenReviewer` with exact audience **`octogee-fleet-sleep`**. |
| **Forbidden Auth** | **`InternalServiceKey` MUST NOT be accepted on `/internal/sleep/*`**, and sleep callers MUST NOT hold `InternalServiceKey` (prevents compromised edge routers from escalating to `/admin/*`). |
| **Caller Allowlist** | Enforced by both `NetworkPolicy` and verified Kubernetes SA subject (`system:serviceaccount:<ns>:<sa>`): `gateway-router`, `mattermost-callback-router`, `octogee-api` (`platform-api`), and optional `builder-wake-relay`. |
| **Router Zero-DB Rule** | `gateway-router` and `mattermost-callback-router` remain **Go stdlib-only** with zero PostgreSQL access and consume sleep state exclusively via `GET /internal/sleep/events`. |

### 2.2 `GET /internal/sleep/events` (SSE State Stream)

- **Request headers:** `Authorization: Bearer <token>`, `Accept: text/event-stream`, optional `Last-Event-ID: <xid8-cursor>`.
- **Response headers:** `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `Connection: keep-alive`, `X-Accel-Buffering: no`.
- **Keepalive:** Server writes `: keepalive\n\n` every `15s` when idle.
- **Activity-only coalescing:** `fleet-controller` suppresses `update` emission when only `last_activity_at` changed (i.e., `sleepState`, `sleepEpoch`, `wakeMode`, and `origin` are unchanged).

#### Wire Events

Each `GatewaySleepSummary` object in `snapshot` and `update` carries:

```json
{
  "gatewayId": "gw-starter-1",
  "sleepState": "awake",
  "sleepEpoch": 43,
  "wakeMode": "snapshot",
  "origin": "http://10.4.2.19:3001",
  "lastStateChangeAt": 1798216900123
}
```

(`origin` is omitted or `""` when not `awake`.)

1. **`event: snapshot`** — Sent immediately on connect and after every `resync`:
   ```text
   id: 1048576
   event: snapshot
   data: {"cursor":"1048576","gateways":[{"gatewayId":"gw-starter-1","sleepState":"sleeping","sleepEpoch":42,"wakeMode":"snapshot","origin":"","lastStateChangeAt":1798216000000}]}

   ```
2. **`event: update`** — Sent for each added or modified gateway sleep state:
   ```text
   id: 1048591
   event: update
   data: {"gatewayId":"gw-starter-1","sleepState":"awake","sleepEpoch":43,"wakeMode":"snapshot","origin":"http://10.4.2.19:3001","lastStateChangeAt":1798216900123}

   ```
3. **`event: remove`** — Sent when a `gateway_sleep_state` row is deleted:
   ```text
   id: 1048600
   event: remove
   data: {"gatewayId":"gw-starter-1"}

   ```
4. **`event: resync`** — Sent when the PostgreSQL `change_log` cursor expired or the backend restarted; client clears local map and awaits the immediately following `snapshot`:
   ```text
   event: resync
   data: {"reason":"cursor-expired"}

   ```

### 2.3 `POST /internal/sleep/{gatewayId}/wake`

Idempotent, single-flighted wake request on the leader `fleet-controller`.

**Request JSON:**
```json
{
  "reason": "http",
  "timeoutMs": 15000,
  "async": false
}
```

- `reason` (required): `"http" | "ws" | "mattermost_post" | "mattermost_callback" | "schedule" | "migration" | "admin"`
- Async Mattermost wakes can carry `occurredAtMs`. The API uses signed event age and a sampled PostgreSQL clock. A second sample narrows the uncertainty of a slow query. If the event could be inside the replay window, prefer waking. PostgreSQL pins the signed event fingerprint and earliest observed time before channel lookup. Successful resolution attaches the gateway for deletion on retirement. A lookup failure returns 503. A confirmed unknown channel returns 202 without a wake. A proxy response with matching post metadata uses the mutation time for the same fingerprint. When the proxy arrives first, the response header time is the safe upper bound. If preparation overlaps that request, an extra wake is preferable to losing the post. When the schedule write fails after recording a receipt, the API still attempts a cycle-checked immediate wake and returns 503. If recording the receipt failed, the API retries just the receipt with an independent one-second deadline. A bounded cache keeps up to 1,024 pending or failed timestamps on that replica. When storage is unavailable and a retry cannot use that cache, a reused signature can cause an extra wake. The API collects expired fingerprints on later deliveries after the ten-minute signature window. The controller ignores events before the active replay window. A gateway already sleeping during upgrade replays from creation or an earlier recorded transition, so the first recovery may include older events. During rolling upgrades the durable deadline still works if a previous controller rejects the new field.
- `timeoutMs` (optional): positive integer, default `15000`, server ceiling `30000`.
- `async` (optional): boolean, default `false`. When `true` (used by `octogee-api` post-2xx speculative wake), starts the wake asynchronously and returns `202 Accepted` without blocking for readiness.

**Responses:**

- **`200 OK`** (awake and `:3001` ready, or already awake):
  ```json
  {
    "gatewayId": "gw-starter-1",
    "sleepState": "awake",
    "sleepEpoch": 43,
    "origin": "http://10.4.2.19:3001",
    "wakeMode": "snapshot",
    "cacheTier": "warm",
    "wakeLatencyMs": 2450
  }
  ```
  `cacheTier`: `"already_awake" | "warm" | "gcs_stream" | "cold_upgrade" | "cold_boot"`.
- **`202 Accepted`** (only when `async: true` and gateway is waking):
  ```json
  {
    "gatewayId": "gw-starter-1",
    "sleepState": "waking",
    "sleepEpoch": 43
  }
  ```
- **`400 Bad Request`**: malformed JSON, unknown `reason`, or invalid `gatewayId`.
- **`401 Unauthorized` / `403 Forbidden`**: missing/invalid `octogee-fleet-sleep` SA token or disallowed caller SA.
- **`404 Not Found`**: gateway does not exist (`{"error":"...","code":"gateway_not_found"}`).
- **`409 Conflict`**: gateway cannot be woken (e.g., `desired_status` is `draining`/`retired`, or erasure in progress: `{"error":"...","code":"gateway_not_wakeable"}`).
- **`429 Too Many Requests`**: per-gateway wake thrash budget exceeded or hold queue full (`Retry-After` header set, `{"error":"...","code":"wake_rate_limited"}`).
- **`502 Bad Gateway`**: the wake was attempted and failed. The caller that started it and the callers that joined it get the same answer (`{"error":"...","code":"wake_failed"}`).
- **`503 Service Unavailable`**: standby replica (`X-Octogee-Leader-Required: true`) or leader not ready.
- **`504 Gateway Timeout`**: wake did not reach `awake` + `:3001` readiness within `timeoutMs` (`{"error":"...","code":"wake_timeout"}`).

### 2.4 `POST /internal/sleep/activity`

Batched activity heartbeat flushed by `gateway-router` every `15s` (max `500` entries per request). Calls `SleepStateRepo.TouchActivityBatch`.

**Request JSON:**
```json
{
  "gateways": {
    "gw-starter-1": 1798216000000,
    "gw-starter-2": 1798216001500
  }
}
```

**Response (`200 OK`):**
```json
{
  "accepted": 2
}
```

### 2.5 Edge Proxy & Broker Security Invariants

1. **Auth-before-wake (`gateway-router`):** `gateway-router` MUST validate the caller's signed edge cookie or gateway ticket *before* calling `POST /internal/sleep/{gatewayId}/wake`. Unauthenticated `/g/<gwId>/*` requests MUST NEVER wake a sleeping Builder.
2. **Pre-hijack WS hold (`gateway-router`):** WebSocket upgrades MUST await `Wake()` before hijacking the client connection, and active-connection + byte-transfer counters must feed `/internal/sleep/activity`.
3. **Origin CIDR validation (`gateway-router`):** Returned `origin` from `Wake()` MUST be validated against the configured cluster pod/VM CIDR allowlist before dialing.
4. **Safe 502 retry (`gateway-router`):** A single wake-and-retry on `502`/connection-refused is allowed ONLY for zero-body idempotent requests (`GET`/`HEAD`/`OPTIONS` with `Content-Length == 0` and no body, never `/openclaw/launch/*`).
5. **Sign-after-wake (`mattermost-callback-router`):** `mattermost-callback-router` MUST complete `Wake()` *before* computing the Ed25519 callback signature (prevents signature timestamp expiry during wake), capped at `4000ms` with an ephemeral "Waking your Builder…" response on cold miss.
6. **Speculative wake (`platform-api`):** `OnPostCreated`, reactions, edits, and `/ui` launch fire `POST /internal/sleep/{gatewayId}/wake` with `"async": true` **after** Mattermost returns `2xx`.
7. **Asleep token rejection (`platform-api` & `llm-broker`):** Gateway-scoped `platform-api` (`Fresh: true`) and `llm-broker` requests MUST reject calls when the gateway's `sleep_state != 'awake'` (prevents stolen `ogk_` / broker tokens from being abused while a Builder is asleep).

---

## 3. `gateway-supervisor` Lifecycle Endpoints

Served on `gateway-supervisor`'s internal provisioner HTTP listener and authenticated with the existing supervisor fleet internal auth (same trust boundary as `/surge-ready` and internal provisioner routes).

### 3.1 `POST /internal/lifecycle/prepare-sleep`

Invoked by `fleet-controller` after `BeginSleepPrep` succeeds and before `SandboxSleepDriver.Freeze`.

**Request JSON:**
```json
{
  "epoch": 42,
  "gatewayId": "gw-starter-1",
  "idleSinceMs": 1798215900000,
  "force": false
}
```

**Success Response (`200 OK`):**
```json
{
  "ready": true,
  "epoch": 42,
  "lastSeenPostByChannel": {
    "ch_abc123": "post_9876"
  },
  "nextScheduledWakeAt": 1798216800000,
  "walCheckpointed": true,
  "databaseSuspended": true,
  "mattermostSuspended": true
}
```

- `nextScheduledWakeAt`: epoch milliseconds or `null`. **Security rule:** `fleet-controller` treats in-container `nextScheduledWakeAt` as advisory only and derives the authoritative `next_scheduled_wake_at` from the PostgreSQL schedule ledger (preventing untrusted UID 1000 code from scheduling wake storms).
- Required steps before returning `200 OK`:
  1. Require an isolated gateway with a Builder identity. Check Edge activity, OpenClaw sessions, terminals and provisioning. A forced request can skip the Edge check. Active turns, terminals and provisioning still return `409 Conflict`.
  2. Call OpenClaw `channels.mattermost.suspend` (abort with `409 Conflict` reason `external_channel_active` if active Slack/Discord/Telegram/WhatsApp sockets exist and `!force`).
  3. Recheck active turns after closing Mattermost. Call OpenClaw `database.suspend` (`checkpointWal: true`, draining all 4 `pg.Client` sync workers and releasing the PostgreSQL advisory lock).
  4. Call `gateway.suspend.prepare` with `drain: false` and `terminalPolicy: "preserve"`. Verify `gateway.suspend.status` reports a ready, unexpired lease. Only suspension control methods remain available at this point. Unwind a refusal in reverse order.
  5. Flush in-memory short-lived credentials/tokens (Gitea HTTP token, platform-api capability token, cached K8s SA tokens) so they are not frozen into snapshot RAM.

**Busy Response (`409 Conflict`):**
```json
{
  "ready": false,
  "reason": "busy",
  "active": ["llm_turn", "terminal_pty", "edge_ws"],
  "detail": "1 active terminal session"
}
```

Allowed `active` tokens: `"llm_turn" | "exec_process" | "terminal_pty" | "edge_ws" | "desktop_stream" | "voice_session" | "project_build" | "external_channel_active"`.  
`fleet-controller` caps consecutive `409 busy` deferrals to prevent a rogue UID 1000 process from pinning compute forever.

### 3.2 `POST /internal/lifecycle/post-wake`

Invoked by `fleet-controller` (or the sleep driver) immediately after compute resumes, before `CommitAwake` opens external traffic.

**Request JSON:**
```json
{
  "epoch": 43,
  "gatewayId": "gw-starter-1",
  "wakeMode": "snapshot",
  "sleptAtMs": 1798216000000,
  "wokeAtMs": 1798216900000,
  "lastSeenPostByChannel": {
    "ch_abc123": "post_9876"
  }
}
```

**Success Response (`200 OK`):**
```json
{
  "ready": true,
  "epoch": 43,
  "podUid": "9f2b1c4d-0000-4000-8000-000000000001",
  "tokensRefreshed": true,
  "databaseResumed": true,
  "mattermostResumed": true,
  "replayedPosts": 2,
  "cronReconciled": true,
  "dashboardBridgeRefreshed": true
}
```

Required steps before returning `200 OK`:
1. Re-read Pod UID from the mounted Kubernetes Downward API file (not frozen `os.Getenv("POD_UID")`) and re-bind `ProcessGate` / readiness probes.
2. Reload all 5 projected ServiceAccount tokens from disk before making any control-plane or broker calls.
3. Notify `gateway-edge` to flush all monotonic-clock / authorization / ticket caches (all security TTLs MUST use wall-clock Unix timestamps, never `time.Since` across freeze) and synchronously rewrite `dashboard_bridge.capability.json` (eliminating the 5s ticker stall).
4. Release any retained native suspension through `gateway.suspend.resume` before calling `database.resume` and `channels.mattermost.resume` (with `sinceMs: sleptAtMs`, `lastSeenPostByChannel`, `immediateReconnect: true`). Require a nonempty channel scan and live Coach confirmation since sleep before `cron.reconcileAfterSleep`. A cold boot has no native suspension lease.
5. Verify `:3001` (`gateway-edge`) and `:18789` (OpenClaw `/healthz`) are ready.

---

## 4. `gateway-edge` Activity Summary Endpoint

### `GET /internal/activity-summary`

Protected by `auth.RequireGatewayInternalAuth` (called locally by `gateway-supervisor` during `prepare-sleep`).

**Response (`200 OK`):**
```json
{
  "activeWebSockets": 0,
  "activeControlUISessions": 0,
  "activeDesktopStreams": 0,
  "activeVoiceSessions": 0,
  "activeExecStreams": 0,
  "activeHttpRequests": 0,
  "lastActivityAtMs": 1798215900000,
  "busy": false,
  "busyReasons": []
}
```

- `busy` is `true` iff any active counter is `> 0` (excluding the `/internal/activity-summary` request itself).
- `busyReasons` uses the same reason vocabulary as `prepare-sleep` (`"edge_ws"`, `"desktop_stream"`, `"voice_session"`, `"exec_process"`).

---

## 5. `SandboxSleepDriver` Go Interface (`fleet-controller/go/internal/sleepdriver`)

```go
package sleepdriver

import "context"

type GatewaySleepTarget struct {
	GatewayID      string
	Namespace      string
	PodName        string
	PodUID         string
	Release        int64
	PayloadHash    string
	SleepEpoch     int64
	WakeMode       string            // "snapshot" | "cold_upgrade" | "cold_boot"
	PreviousOrigin string
	LastSeenPosts  map[string]string
}

type SnapshotRef struct {
	Driver      string // "gke-pod-snapshot" | "k8s-checkpoint" | "kata-clh" | "noop"
	ID          string // PodSnapshot name, OCI checkpoint ref, or GCS/NVMe URI
	PayloadHash string
	Release     int64
	NodeHint    string
	CreatedAt   int64
	SizeBytes   int64
}

type WakeResult struct {
	Origin        string // e.g. "http://10.4.2.19:3001"
	PodName       string
	PodUID        string
	WakeLatencyMs int64
	CacheTier     string // "warm" | "gcs_stream" | "cold_upgrade" | "cold_boot"
}

type SandboxSleepDriver interface {
	Name() string
	// Freeze snapshots an active Builder workload and releases compute (e.g. postCheckpoint: stop / scale to 0).
	Freeze(ctx context.Context, target GatewaySleepTarget) (SnapshotRef, error)
	// Restore resumes a Builder from ref (or performs a cold_upgrade / cold_boot when ref.ID == "") and waits for :3001 readiness.
	Restore(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) (WakeResult, error)
	// DeleteSnapshot removes persisted snapshot artifacts. Must be idempotent when already deleted.
	DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error
}
```

Driver-specific Wave 2 rules:
- `gke-pod-snapshot` uses `podsnapshot.gke.io/v1` (`PodSnapshotStorageConfig` with `tokenSource: federatedP4SA` + GCS HNS bucket + KMS, `PodSnapshotPolicy` with `groupByLabelValue`, `PodSnapshotManualTrigger`, `postCheckpoint: stop`, and a dedicated `machineFamily: n2` Spot `ComputeClass`).
- `noop` returns `ErrSleepUnsupported` from `Freeze` so dev/`kind` clusters fall back cleanly to existing lifecycle behavior.

---

## 6. OpenClaw Gateway Control RPCs (`WS-1A`)

Invoked by `gateway-supervisor` over the local OpenClaw control RPC interface.

### 6.1 `channels.mattermost.suspend`

- **Params:** `{}`
- **Behavior:** Gracefully pauses outbound Mattermost WebSocket(s) without tearing down registered slash commands or bot config; records latest post ID per joined channel; reports any active non-Mattermost external socket channels.
- **Result:**
  ```json
  {
    "suspended": true,
    "suspendedAtMs": 1798216000000,
    "lastSeenPostByChannel": {
      "ch_abc123": "post_9876"
    },
    "activeExternalChannels": []
  }
  ```

### 6.2 `channels.mattermost.resume`

- **Params:**
  ```json
  {
    "sinceMs": 1798216000000,
    "lastSeenPostByChannel": {
      "ch_abc123": "post_9876"
    },
    "immediateReconnect": true
  }
  ```
- **Behavior:** Reconnects Mattermost WebSocket with `0ms` initial backoff (when `immediateReconnect: true`), enumerates all current bot channels (including channels joined while asleep), fetches posts/edits/reactions since `sinceMs` (deduplicating against `post.id` and `lastSeenPostByChannel`), and synthesizes normal inbound envelopes so zero messages, edits, or reactions are dropped.
- **Result:**
  ```json
  {
    "resumed": true,
    "reconnectedMs": 42,
    "channelsChecked": 3,
    "replayedEvents": 2
  }
  ```

### 6.3 `database.suspend`

- **Params:**
  ```json
  {
    "checkpointWal": true
  }
  ```
- **Behavior:** Executes `PRAGMA wal_checkpoint(TRUNCATE)` on local SQLite (when `checkpointWal: true`), drains and closes the 4 `postgres-sync` `pg.Client` workers cleanly, and pauses the `gateway-postgres-owner` 10s heartbeat loop + releases the advisory lock so freeze never triggers an ownership kill on thaw.
- **Result:**
  ```json
  {
    "suspended": true,
    "walCheckpointed": true,
    "advisoryLockReleased": true
  }
  ```

### 6.4 `database.resume`

- **Params:** `{}`
- **Behavior:** Re-establishes `postgres-sync` pool connections, re-acquires the `gateway-postgres-owner` PostgreSQL advisory lock, and restarts the heartbeat loop.
- **Result:**
  ```json
  {
    "resumed": true,
    "advisoryLockAcquired": true
  }
  ```

### 6.5 `cron.reconcileAfterSleep`

- **Params:**
  ```json
  {
    "sleptAtMs": 1798216000000,
    "wokeAtMs": 1798216900000
  }
  ```
- **Behavior:** Re-evaluates scheduled jobs using wall-clock Unix time (`wokeAtMs`), enqueues due jobs that crossed their fire time during `[sleptAtMs, wokeAtMs]`, and returns the next upcoming fire time (or `null`).
- **Result:**
  ```json
  {
    "reconciled": true,
    "dueJobsEnqueued": 1,
    "nextScheduledWakeAt": 1798220400000
  }
  ```

## Isolated GCE Builder idle sleep

To enable a canary, first deploy the Mattermost wake recorder and the
gateway supervisor with OpenClaw suspension and post-wake recovery.
Configure `glm-controller.idleSleepVMGateways` with explicit gateway IDs
(for example, `["builder-demo"]`). This sets `SLEEP_VM_GATEWAYS` on the
fleet controller. The default list is empty. Removing a gateway wakes an
auto-parked guest on reconciliation. An explicit operator pause stays in
force.

The guest must own a serving isolated Builder assignment and its active
lease. The reconciler starts measuring inactivity on enrollment, with a
15-minute default controlled by `SLEEP_IDLE_MS`. A busy supervisor or
imminent or unknown scheduled work prevents suspension. Shared gateways,
empty prewarms, and guests retained after a return do not participate.

The existing VM checkpoint and suspend path owns GCE power changes.
`fleet_registry.vm_home.idleSleep` records the owner, assignment, instance,
lease, replay boundary, and pending wake across controller restarts. Its
read-only fleet view uses the `gce-suspend` driver. The VM does not use a
pod snapshot or require the pod reaper. Successful Mattermost writes and
the inbound webhook record wake demand without waiting for GCE. A lease
return also requests wake and retries after the same owner has resumed.
After resume, the supervisor must confirm Mattermost recovery, database
access, and cron reconciliation before the VM can be routed again.
The controller sends a zero `wokeAtMs` so the supervisor records the first
accepted wake time. Retries use the same epoch, start time, and cursors.
This covers jobs due between a controller interruption and first delivery.

Before enrollment and before claiming an idle cycle, the controller reads
the VM supervisor's existing `GET /health` response. It requires a ready
guest advertising `idleSleepSupported: true`. A missing flag defers sleep.
If a previously enrolled guest cannot recover, a new desired release may
begin rolling out after 90 seconds of failed wake attempts. The route stays
closed until recovery succeeds. Removing a lease retires its sleep receipt.
A new lease for the same owner on the same VM must still complete post-wake
recovery before routing. A different owner must present a fresh Coach
observation for the new assignment.
