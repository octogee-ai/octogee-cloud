---
name: octogee-debugging
description: "Debug octogee-cloud Go services (platform-api, llm-broker, fleet-controller, provisioning-service, gateway-supervisor, gateway-edge), Postgres/catalog issues, gateway boot failures, Helm/Kubernetes state, and CI failures. Choose the narrowest signal before changing code."
---

# Octogee Cloud Debugging

## Default Loop

1. Enable the narrowest signal at the suspected service boundary below.
2. Reproduce with the same config, tenant shape, and service entrypoint.
3. Compare expected and actual state at each hop; fix the **first** wrong decision or operation at the layer that owns it.
4. Repeat the exact failing probe. Broaden only if the contract requires it.

## Service Boundaries

| Symptom | First owner to inspect |
| --- | --- |
| Public/internal HTTP routing, auth, billing, tenant API | `platform-api/go/cmd/octogee-api/main.go` |
| Model routing, provider proxy, token/quota accounting | `llm-broker/go/main.go` |
| Gateway reconciliation, placement, scaling, k8s lifecycle | `fleet-controller/go/main.go` |
| Tenant DB/role/namespace provisioning, Postgres catalogs | `provisioning-service/go/main.go` |
| Container boot, pre-boot config, workspace restore, prestop | `gateway-supervisor/go/main.go` |
| Edge proxy, TLS/routing, browser/websocket forwarding | `gateway-edge/go/cmd/gateway-edge/main.go` |
| Shared TS contracts, invariants, extensions | `core/`, `shared/`, `gateway/extensions/platform/*` |

## Signals and Probes

- **Targeted tests first:**
  - Go: `cd <service>/go && go test -v ./internal/<pkg> -run <TestName>`
  - TS: `pnpm --filter <pkg> test`
- **Postgres & catalog issues:** connect read-only when inspecting live/shared databases; check actual role/schema/table counts and run `EXPLAIN (ANALYZE, BUFFERS)` on the exact parameterized query. Copy data into an isolated local Postgres instance before testing migrations or destructive fixes.
- **Kubernetes / Kind / Fleet:** inspect pod events, container previous logs (`kubectl logs -p`), and `fleet-controller` reconcile output in the isolated namespace before changing Helm charts or manifests. Never restart or mutate live/shared environments without explicit per-task approval.
- **Build / type boundary:** after changing shared libs (`shared/`, `core/`, `core-testing/`) or extension types, rebuild with `pnpm run build:libs` so consumers see updated outputs.
- **Secrets:** check presence only (`test -n "${VAR:-}"`); never print tokens, KMS keys, connection strings, or customer payloads in logs or PRs.
- **CI failures:** bind diagnosis to the exact commit SHA and failing job (`gh run view <run-id> --log-failed`). Distinguish product defects, test-harness drift, infra flakes, and superseded runs before changing code.

## Proof Choice

- Go package bug: `gofmt`, `go vet ./...`, and targeted `go test ./internal/<pkg> -run <Test>` with `-race` when concurrency is involved.
- TS package bug: targeted `pnpm --filter <pkg> test` plus typecheck/lint for touched files.
- Cross-language contract (TS ↔ Go): test the wire format or real Postgres behavior directly — never assert by reading source text with `readFileSync` / `os.ReadFile`.
- Test hygiene or CI script change: `node --test scripts/ci/check-test-hygiene.test.mjs && node scripts/ci/check-test-hygiene.mjs`.
- Docs only: `git diff --check` and link verification.

## Output Habit

State the failing boundary, redacted command and environment, first wrong signal, owning fix location, focused verification result, and any remaining unverified gap.
