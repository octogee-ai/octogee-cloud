# Go broker TEST checklist

The Go platform API now registers the product routes in shared/server/platform-api-v1.ts. The route check verifies the HTTP method and path. The remaining checks concern behavior. Keep unverified operations on the existing service until they pass an integration test.

## Exercised locally
- [x] Boot the combined octogee-api binary and read /health.
- [x] Decode real Go handler responses with the supervisor provisioner and gateway edge consumers.
- [x] Exercise assignment roster, snapshot, watch cancellation, checkpoint fencing, VM migration holds, bootstrap identity and project-agent readiness.
- [x] Test workspace includes, membership records, Mattermost lookups and Gitea collaborators using fake upstream services.
- [x] Read Gitea and ready GitHub working-copy commits with tree SHA, stream archives for exact refs, reject unavailable copies.
- [x] Test project provisioning with starter files, identity updates, agent activation, handoff and duplicate delivery recovery.
- [x] Exercise schedule authorization, owner/instance checks and single-use VM review grants through the producer and consumer handlers.
- [x] Exercise activation requests, parked wakeup, demand during return and monotonic activity updates with generation and status checks.
- [x] Exercise account appearance, default agent identity synchronization flags, model subscription summaries and role-based actor checks.
- [x] Exercise integration metadata, connectors, disconnect and connect-flow records in disposable PostgreSQL, and contextual and legacy Cloud KMS envelopes against a fake endpoint.
- [x] Exercise connector refresh, refresh races, stale credentials and GitHub summaries with fixture providers. Reject a stale refresh update against PostgreSQL. Verify project ownership, clone identity and public-canvas paths.
- [x] Validate standard OpenClaw boot claims, healthy build SHA, VM image, disk, preemption and boot recovery reports, revision guards, bundle reads and checkpoint cursor delivery. Includes a disposable PostgreSQL 16 test for build SHA, image observations, bundle and cursor.
- [x] Read directories and files, create and replace files, and verify repository permissions against Gitea fixtures. Exercise issue list, detail, create, edit, move to Done, comment and PR exclusion with Gitea and GitHub fixtures.
- [x] Verify queued GitHub export using local Git history and fixture providers, including changed base, stale checkout, reserved file changes and duplicate pull request recovery.
- [x] Verify archive, restore, project deletion, grant cleanup, channel retirement and agent revocation with fixture providers and disposable PostgreSQL.
- [x] Verify conversation authorization with a Mattermost fixture and exercise typed control session creation and idempotent attachment revocation.
- [x] Test BYOT model sync dispatch, waits and asynchronous responses, model policy, isolated VM and Kubernetes routing and signature verification with a fixture gateway.
- [x] Verify the supervisor Git request payload, standby scopes, checkpoint repositories and provisioning service repository checks. A local Git HTTP test in the supervisor also checks authenticated clone, staged checkout, no overwrite, receipt and checkpoint branch.
- [x] Verify agent binding and fresh project account activation reports in the supervisor. Apply model policy on mount and signed sync under the supervisor config lease.
- [x] Exercise concurrent self-deletion requests, a single suspension, delayed erasure, lifecycle and assignment changes, audit and connector revocation with PostgreSQL and a fixture provider. Verify deferred migration cancellation.
- [x] Exercise workspace upload, ZIP extraction, repository import, channel session transitions, Project Home and issue attachments using fixture providers.
- [x] Check workspace and automation principals, chat history and search, web research grant enforcement and ledger idempotency using disposable PostgreSQL.
- [x] Reject invalid OIDC identities, test subscription rotation and provider model-token issuance against PostgreSQL, and verify voice ticket replay protection.
- [x] Build the amd64 runtime image and verify the Go health endpoint, Project Home HTML and JavaScript, unauthenticated admin response, connector adapter and native Obsidian database binding in an isolated container.
- [x] Verify operator and application-admin access to fleet state, placement automation, release and shared gateway routes against the TypeScript fleet HTTP server. Render both ingress modes and verify fleet paths precede the API fallback.
- [x] Exercise service callback delivery against local fixtures with the opt-in TEST service, namespace and address checks. Verify disabled delivery when configuration is absent or inconsistent.

## Runtime and deployment boundaries

The platform image starts the Go API directly. Its health probe is `/health`. The image retains Node for the connector registry and Obsidian Headless, plus their dependencies and compiled shared libraries. Project Home ships as static assets. TypeScript API source, package exports and development commands remain for legacy package consumers and side-by-side tests. The image omits the TypeScript API build and distribution.

Fleet owns the operator routes. The API validates the database deployment target for `/api/admin/identity` and serves platform model and connector configuration. Both ingress templates send gateway, placement, user and operation administration to the fleet controller. Existing callers bypassing ingress must address the fleet service for those operations.

The Product ingress owns `/api/projects` and its subpaths. The platform handles Product's internal project operations and the standalone project creation and repository-source endpoints. Standalone deployments still need the legacy public handlers for retry, members, join and leave, agent management, settings and GitHub pull requests. Verify project ownership and limits against Product before rollout. The default cloud policy has no workspace storage cap callback.

Event delivery is off by default. Use `productEventsTestNamespace` and `productEventsTestClusterIP` only with the approved TEST service and the existing webhook URL and signing key. Chat post delivery also requires the existing opt-in. Verify the three supported event types with disposable accounts. A service address change requires updating the private TEST value. Production event delivery and a budget-interruption event have no approved destination.

Model and web ledger writes are wired. The generic usage endpoint returns a service-unavailable response without a product recorder. PostgreSQL default-agent identity persists the external ID and timestamps. Verify UI appearance through the configured profile provider. Legacy SSH-based Git and older builder runtime-state clients still require a compatibility check. Use the HTTP Git broker with the Go supervisor.

## Remaining behavior checks

- [ ] Exercise activation requests against a live fleet controller, including source assignment changes and duplicate demand during a return.
- [ ] Verify the fleet workers for suspend-user and erase-user, provider suspension and display fields for the default agent. Current PostgreSQL identity rows persist the external ID and timestamps only.
- [ ] Exercise BYOT sync and provider refresh in TEST. Test OAuth profile restoration and isolated runtime provider materialization. A changed checkout source needs reconciliation before the supervisor accepts it.
- [ ] Validate project lifecycle and GitHub export against disposable TEST repositories.
- [ ] Verify control session expiration and end-to-end conversation delivery in TEST.
- [ ] Check isolated diskless migration preflight, durable restore authorization and prelaunch placement. Verify shared-source Doctor recovery with current restart custody and stale claim rejection.
- [ ] Exercise callback delivery for a newly provisioned user and observe any missing integration events.
- [ ] Verify a fresh admission from Product to the fleet provisioning watch and workspace projection, including the initial bot credentials, replay after restart and a restored gateway snapshot.
- [ ] Verify ordinary and durable migration claims, target acknowledgements and anchor receipts with a live supervisor.

## TEST release gates
- [x] Exercise accounts, activation leases, agent lookups, project membership, schedule tickets, concurrent one-use ticket redemption and attachment revocation against disposable PostgreSQL 16.
- [ ] Exercise concurrent project delivery against TEST with a real chat service.
- [ ] Verify provider writes, retries, cleanup, gateway rollout and rollback with disposable TEST tenants.
- [ ] Compare TypeScript and Go externally visible behavior and measure latency, memory and cold test runtime under the same load.
