---
name: octogee-performance
description: "Performance work in octogee-cloud: a slow or heavy Go/TS handler, Postgres query, gateway boot, fleet reconcile, or broker path; writing or reviewing a perf PR; or adding a cache. Count the work, delete waste first, cache last."
---

# Octogee Cloud Performance

Count operations the request can skip. Delete them before considering a cache.

## 1. Measure

Write the acceptance rule in the PR **before** the first run: flow, workload, cardinality, metric, cold or warm, sample count, and what counts as a win or regression.

- **Counts first:** operations per action (SQL round-trips, rows scanned, Kubernetes API calls, HTTP hops, spawns, allocations) before wall time. Counts stay stable on a loaded host. A count that should be zero is the bug.
- **Production-shape cardinality:** seed realistic multi-tenant scale before measuring — e.g., hundreds/thousands of historical Postgres roles, schemas, tables, or tenant records. Empty-table benchmarks hide catalog and sequential-scan regressions.
- **Inspect query plans:** for Postgres queries (especially `pg_catalog` / RLS / provisioning paths), capture `EXPLAIN (ANALYZE, BUFFERS)` at realistic cardinality rather than guessing from code copied across modules or languages (TS → Go).
- **Real flow:** run against the actual Go binary or package entry point under test with real transport/DB, not a mock that skips serialization or planning.
- **Samples:** interleave baseline and candidate (ABAB), at least 5 runs each, cold and warm separated; report median and p95 with spread.
- **Profiles:** Go `go test -bench=. -benchmem -cpuprofile=cpu.prof -memprofile=mem.prof` (inspect with `go tool pprof`), or Node `node --cpu-prof` on TS paths.

Done when the flow has a repeatable command, a baseline table (counts + timing), and a written rule.

## 2. Find waste

Trace each dominant count to its caller and decide whether the request needs it. Check for:

- N+1 Postgres queries, `pg_catalog` scans without selective filters, or repeated schema/role checks on warm connections.
- Unbounded Kubernetes list/watch calls or redundant API round-trips in `fleet-controller/go` or `provisioning-service/go`.
- Repeated config parsing, regex compilation, or catalog rebuilds per request in `llm-broker/go`, `gateway-edge/go`, or `platform-api/go`.
- Serialized independent I/O, unnecessary retries of read-only queries, or full-row fetches for a single field.
- Copying or reparsing large payloads across proxy boundaries or `gateway-supervisor/go` boot steps.

## 3. Fix in this order

1. **Delete** the waste. Keep checks that enforce a tenant/security invariant and prove the invariant still holds.
2. **Once at the owner:** compute and persist the fact once at the owning package/service; callers consume it.
3. **Carry the prepared fact** through the hot path (e.g., precompiled patterns, pre-resolved tenant context, prepared statements).
4. **Batch** independent work (pipelined queries, batched lookups), proving tail latency and memory stay flat or improve.
5. **Cache**, with a written reason why steps 1–4 do not apply. Key by every input that affects the result (including tenant scope), invalidate from the owner's writes, bound size/TTL, and add an interleaved work-count test proving callers do not evict each other or leak across tenants.

Moving work to a goroutine or background queue relocates cost; count both request-path and total work.

Done when the waste is gone from the counts, or the PR states which step stopped and why.

## 4. Land

- Rerun the step 1 workload on baseline and candidate under the same rule.
- **Every user-facing metric holds or improves:** latency, p95/p99, cold boot, CPU, memory, and operation counts. Any regression needs explicit owner acceptance in the PR. Treat a 20% move in a single cell as a stop, not noise.
- Revert changes without a measurable gain.
- Benchmark tables do not replace behavioral regression tests (see [octogee-testing](../octogee-testing/SKILL.md)).
- PR evidence: workload command, acceptance rule, before/after table (counts, median, p95, sample count), waste removed, and any metric that moved the wrong way.
