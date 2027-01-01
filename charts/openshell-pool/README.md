# OpenShell workspace controller for TEST

This standalone chart is off by default. It runs one controller for empty workspaces and usage observations. Shared exec and process stay disabled. The private VM realms remain external. A separately enabled [trusted placement audit](#trusted-placement-audit) runs only inside the controller.

Use the dedicated `octogee-openshell-test` namespace in the selected TEST Autopilot cluster. Verify the cluster identity independently. Helm checks supplied values and namespace only. Use GKE Dataplane V2 with Kubernetes 1.33 or newer and no service mesh injection. The native [Cloud SQL Auth Proxy sidecar](https://docs.cloud.google.com/sql/docs/postgres/connect-kubernetes-engine) uses a local Unix socket and a [loopback startup check](https://github.com/GoogleCloudPlatform/cloud-sql-proxy/blob/v2.28.4/cmd/root.go). The controller runs its own readiness check after initialization.

## Inputs

Supply the non-secret Terraform `helm_values` output as the first values file. It carries `projectId`, `databasePrivateIP` on `10.89.0.0/16`, and `workers` keyed by worker ID with `realm` and `address` on the TEST [us-central1 subnet](https://docs.cloud.google.com/vpc/docs/subnets). Keep the operator overlay separate. Use the following fields.

| Field | Value |
|---|---|
| `enabled` | Boolean true after approval |
| `image` | Full controller image under `us-central1-docker.pkg.dev/<project-id>/` pinned with `@sha256:` and the digest |
| `databaseSecret` | Existing Secret name with key `url` for the dedicated `openshell_pool_test` database using socket directory `/cloudsql/<project-id>:us-central1:octogee-platform-test` |
| `serverCASecret` | Independent trust bundle `ca.crt` used by clients to verify the pool server |
| `serverTLSSecret` | Existing Secret name with `tls.crt` and `tls.key` for `openshell-pool.octogee-openshell-test.svc` |
| `clientCASecret` | Existing Secret name with `ca.crt` for verified client identities |
| `clients` | Array of `role` and `sha256` (lowercase hex DER leaf fingerprint). Include separate controller and verifier pins. A dedicated optional [`fleet` pin](../../docs/openshell-fleet.md) shares controller socket limits and permits only workspace claims, conditional reservations, admissions, renewals and releases. A worker also needs `workerId`, a reporter needs `tenantId`. |
| `routeAuth` | One entry per worker ID with `secretName`, `adminSHA256` (independently verified lowercase SHA-256 of the admin leaf DER for that realm), `adminSubject`, `adminRole`, `identityProvider`, `sentinelName`, `sentinelId`. Use a separate existing admin Secret per realm with worker server roots `ca.crt`, admin client roots `admin-ca.crt`, client chain `tls.crt` and matching `tls.key`. Require the worker IP in its server certificate. |

Keep credentials out of values and ConfigMaps. The controller copies each route into a private, per-process XDG directory on the memory-backed temporary volume. It verifies the snapshot pin before startup and checks the certificate again before each CLI call. A mounted Secret change takes effect on restart. An expired worker identity disables its route while the shared readiness probe checks serving credentials, client trust and database availability. Supply intermediates with each leaf, and keep only the independently verified roots in CA files. Use immutable versioned Secret names to trigger a restart during rotation. Configuration changes replace the immutable ConfigMap and recreate the single controller, causing a short interruption. Keep all historical routes available until verification and retirement.

A controller holds a dedicated PostgreSQL advisory lock until its handlers and queue have drained. A second pod fails startup while that session survives. The lock uses one of the twelve connection slots. Session loss initiates shutdown. Durable placement guards remain necessary for uncertain outcomes. Keep the pod's memory-backed temporary volume private. The controller locks this directory before clearing credentials.

Keep the controller as the direct entrypoint and PID 1 in its private container PID namespace. Reject injected process wrappers or shared host or pod PID namespaces. The Pod shares one Workload Identity between controller, proxy and any trusted meter sidecar. Restrict the linked Google service account to Cloud SQL Client on the TEST instance. Only the controller mounts the database, serving and provider credentials. Reserve the namespace for trusted operators, keep gateway pods out and restrict use of both the service account and the `openshell.octogee.ai/client: "true"` pod label. Same-namespace labeled pods can reach port 9443 with mTLS. Review other NetworkPolicies for additive grants. The allowed destinations include [GKE metadata](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/network-policy), the [restricted Google APIs VIP](https://docs.cloud.google.com/vpc/docs/configure-private-google-access) mapped for `sqladmin.googleapis.com` in this Pod, and specific worker and SQL addresses.

## Trusted placement audit

Omit `trustedRuntime` for the normal workspace service. No gateway, client request or tenant can select this operation. It checks the lease, binding and provider grant of one existing workspace. This is controller work only. It creates no sandbox, runs no tenant code and cannot demonstrate customer runtime or physical erasure.

For a separately authorized TEST qualification run, use a single disposable route, `observeAllocations: true`, a dedicated worker client pin and the [existing render test](checks/render_test.rb) as an input reference. Require a trusted dedicated Linux node, independently verified boot UUID and no other source for the same worker. Never pair this mode with the standalone collection chart. Require approval of the controller and meter images as one trust boundary. The sidecar shares the pod network and cloud identity. It receives only its own client credential, configuration, journal, intake status and a read-only socket mount.

| Field under `trustedRuntime` | Requirement |
| --- | --- |
| `enabled`, `workerId` | Explicit true and the sole registered route |
| `node`, `bootId` | Verified Kubernetes node name and Linux boot UUID of the controller node running the operation |
| `ownerClaim`, `meterClaim` | Separate encrypted, retained ReadWriteOncePod claims for this worker and boot |
| `credentialSecret` | Immutable versioned Secret with the meter's client `tls.crt`, `tls.key` and serving roots `ca.crt` |
| `serverSHA256`, `meterDigest` | Verified serving leaf DER and openshell-meter image SHA-256 in lowercase hex |
| `assignment` | Omit for delivery only. A run requires a tenant-scoped reporter plus verified placementId, epoch, workspaceId, tenantId, builderId, workloadId and a unique sessionId. Use opaque, non-secret identifiers. |

Use [Autopilot workload separation](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/workload-separation). Reserve a dedicated group with the rendered `openshell-audit=<projectId>-<workerId>` label and matching `NoSchedule` taint. Before replacing a controller, check admission of the rendered pod and verify a single reserved node, its capacity, boot identity and volume topology. Budget for the cluster's separation minimums. A group can scale or rotate. Both processes compare the downward API node name with the approved node at startup and independently check the Linux boot ID. A mismatch stops service and requires recovery. Never update the expected identity just to clear readiness.

The SQL proxy must pass its startup check first. The meter starts next and retries the absent observer socket. As a [native sidecar without a startup probe](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/#sidecar-containers-and-pod-lifecycle), it lets the controller start as soon as the meter process is running. The controller creates the socket. The meter probe gates Pod readiness. The controller also requires a fresh reply on its own connection before reporting readiness, claiming an assignment or dispatching it.

1. Check the volume driver honors `OnRootMismatch`. Preconfigure each volume root with group 65532, setgid and mode 2770 to prevent recursive ownership changes. On the owner claim provision `evidence/` and `journal/` with 59244:65532 mode 0700 and `socket/` with 59244:65532 mode 0750. On the meter claim provision `journal/` with 65532:65532 mode 0700. Check ownership after mounting. Require filesystem sync, locks and Unix sockets.
2. Start with delivery only. Check both probes and database ownership. The meter connects to the local pod address on 9443 using the pinned service identity. It has no DNS fallback. Its probe confirms the local socket handshake only. Before dispatch verify the assignment can survive the short interruption during controller replacement. Retain the same authoritative database, claims and boot.
3. The assignment is immutable for one controller start. Use a fresh session ID for each audit across the entire controller database. The controller durably binds that ID to the full assignment, worker and boot before its one attempt. Changing the placement cannot free a session ID. A lost reply or failed admission leaves an unresolved claim. Do not delete that claim or reissue the work with a fresh ID. Reconcile the provider, owner and collector evidence first. A confirmed audit stores a [controller inventory receipt](../../docs/openshell-runtime.md#verify-a-controller-inventory-receipt) with the claim. Use opaque identifiers only. The result contains those identifiers and sensitive timing evidence. Restrict database reads to approved operators. Readiness and a completed claim cannot establish successful collection.
4. Confirm both journals drained, check the authenticated tenant report against independent timing evidence and follow [runtime recovery](../../docs/openshell-runtime.md) on any ambiguity. Withdraw the assignment before rotation. Preserve the full evidence and database on shutdown. Reboot requires prior-boot recovery and a new pair of claims. Keep billing and Shared execution disabled.

## Retire a previous project identity

On rollover or uninstall, retain the old Kubernetes ServiceAccount only through drain and rollback. Compare the release manifests, project and namespace. Confirm zero pods, including terminating pods, and no workloads referencing the old account. Match its UID to the old project's `controller_ksa_uid`. Clear that variable in the old root, review and apply the impersonation grant removal, then verify revocation. Recheck pod references and UID before deleting that exact retained account. Stop on mismatches.

## Retire the previous network policy

A worker or SQL address change creates a new policy and pod label. Helm retains the previous policy through Recreate so the draining controller can finish cleanup. After a successful upgrade or rollback, identify the previous policy name from the previous manifest. Confirm the current Deployment uses another network label and no pods, including terminating pods, match `openshell.octogee.ai/network=<previous-policy-name>`. Only then delete the unused NetworkPolicy in the release namespace. Apply the same check after uninstall. Never remove a policy while its pods exist. Require a namespace default deny before installation.

## Recover a previous release

Use Helm release history for rollback. An upgrade prunes the old hash-named ConfigMap. Deployment-only rollback with `kubectl rollout undo` cannot restore it, so the chart retains no inactive ReplicaSets after a successful rollout. Keep the last known-good Helm revision, its image digests and versioned Secrets available. Check its routes against every unretired worker, confirm database compatibility and verify certificate dates and client pins. Do not reinstate revoked credentials. If those checks fail, repair forward.

Pause admissions and inspect `helm history <release> -n octogee-openshell-test` and `helm get manifest <release> -n octogee-openshell-test --revision <revision>`. Compare both manifests with the live NetworkPolicies, including after a failed upgrade. A retained target policy may be absent from the failed manifest. Verify that its Helm release owner and namespace match, and that its selector and rules match the intended revision. Stop on drift or conflicting ownership. Keep both policies while any matching pods exist.

Use Helm 4.3.3 with server-side apply for install, upgrade and recovery. This lets Helm reconcile the retained target against its live state. Run `helm rollback <release> <revision> -n octogee-openshell-test --server-side=true --wait --timeout 5m` to restore the complete release, including its ConfigMap. Expect downtime under Recreate. On a field conflict, stop and inspect ownership before retrying. Never force replacement or prune a policy to make rollback succeed. Confirm the mounted config name, readiness and a verified mTLS inspection before resuming admissions. Rollback leaves the database, disks and worker identities intact.

## Offline checks

From this directory run `helm lint --strict .` and `ruby checks/render_test.rb` with Helm, Ruby, Psych and Minitest. The tests render synthetic credentials and endpoint metadata only. Verify admission, proxy connectivity, certificate rotation and cleanup with a dedicated TEST fixture before relying on the service.
