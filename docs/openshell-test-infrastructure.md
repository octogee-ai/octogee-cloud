# Shared OpenShell TEST infrastructure

The [empty workspace service](openshell-pool.md) defaults off in Terraform and Helm. It adds no public listener, gateway credentials, deployment pipeline, customer routing, Shared exec, process tools or billing. Builder VMs are unchanged. **The worker candidate cannot serve. Do not provision it.**

## Offline checks

Run from the Cloud repo without cloud credentials.

```sh
terraform -chdir=terraform/openshell-test fmt -check -recursive
terraform -chdir=terraform/openshell-test init -backend=false -input=false -lockfile=readonly
terraform -chdir=terraform/openshell-test validate
terraform -chdir=terraform/openshell-test test
helm lint --strict charts/openshell-pool
ruby charts/openshell-pool/checks/render_test.rb
```

[PR checks](../.github/workflows/openshell-infrastructure.yml) build disposable images, replay observations over mTLS with PostgreSQL 16 and verify controller startup, readiness and routes with fixtures. They neither publish images nor qualify the live proxy, worker or GKE policy.

## Scope and capacity

Use the [standalone root](../terraform/openshell-test) in the default workspace with `-backend-config=bucket=<state-bucket>` and its exclusive `test-openshell-pool` prefix. Keep inputs and plans private. Verify backend, TEST project, default VPC, private PostgreSQL and cluster before planning. Require Workload Identity, Dataplane V2, pod CIDR `10.117.0.0/17`, Private Google Access, routed pod sources and a trusted dedicated namespace. Check higher-priority policies. Review every plan and stop on unexpected changes.

Start with one e2-medium and balanced persistent boot and state disks. Staging reserves an IP and bills for state storage. Four non-retired realms maximum including staging. Reserve one for rotation. No autoscaling. Controller plus native proxy request 250m CPU and 512 MiB before Autopilot adjustments. Measure admitted requests, RSS, CLI peaks, database connections, disk and startup latency before resizing.

## Provisioning gates

1. Independently qualify a Secure Boot image for OpenShell 0.1.12 with SSH, metadata scripts and workload creation disabled. Verify provenance, numeric ID and labels `role=openshell-worker`, `environment=test`, `mode=workspace-only`, `openshell=0-1-12`. Never use a generic gateway or Builder image.
2. Stage the IP, state disk, database and controller identity using verified values in place of these examples.

```hcl
enabled    = true
project_id = "example-test"
workers = {
  alpha = {
    realm               = "test-alpha"
    image_name          = "octogee-openshell-worker-abc123"
    image_id            = "1234567890123456789"
    bootstrap_secret_id = "openshell-test-alpha-bootstrap"
    bootstrap_version   = 7
  }
}
```

3. Inspect `worker_addresses` and `worker_state_disks` via `terraform -chdir=terraform/openshell-test output -json`. Verify name, zone and disk ID offline. Format only a verified new empty disk as ext4, bind UUID, worker and realm, then detach. Issue the reserved IP SAN. Bind the numeric disk ID into the marker, bootstrap secret and VM metadata. Terraform refreshes it after attachment. Require the worker to check [disk identity and sole attachment](https://docs.cloud.google.com/compute/docs/reference/rest/v1/disks/get) before opening data using its per-disk read grant. The [instance device mapping](https://docs.cloud.google.com/compute/docs/reference/rest/v1/instances/get) also needs a read grant on that VM alone. It becomes available after creation. Require bounded retries and deny startup on mismatch. Never grant project-wide disk or VM access.
4. Outside Terraform create a distinct Secret Manager secret per generation, e.g. `openshell-test-alpha-bootstrap-g7` version 1 only. Terraform checks the latest numeric version with metadata access only. The IAM condition restricts the grant to [one secret version](https://docs.cloud.google.com/secret-manager/docs/access-control). Never append credentials to a granted secret. The worker reads the exact `octogee-bootstrap-version` metadata path via restricted VIP DNS with bounded IAM retries. GCE metadata bypasses VPC filters. Keep untrusted code off workers.
5. Pin `state_disk_id` and `expected_address`, set `provision = true` and `initial_boot = true` and omit `promotion`. Review VM, IAM, disks and firewall. This first apply starts a boot-only VM with no state attachment or bootstrap grant. Check the numeric boot disk and source image. For the next apply clear `initial_boot`, set `maintenance = true`, set `detach_state = true`, supply the verified `drained_instance_id` and keep promotion absent. Block starts and competing disk changes throughout maintenance. Confirm termination, numeric boot and state IDs, deny rules and absence of grants. With exclusive control, independently attach the verified disk read-write as `openshell-state` with auto-delete off. Confirm sole use by the same stopped VM. Clear only `detach_state` and run a fresh maintenance apply to verify the attachment. If verification fails, keep the worker stopped and isolated, reconcile offline and reject every activation plan. Under the same exclusion independently verify and detach a mismatched disk before retrying. Check the recorded `octogee-offline` value matches `<instance ID>:<state disk ID>`. Clear maintenance in a separate fresh plan after verification. Keep the exclusive maintenance window and Terraform state lock through activation. Exclude other start, attach, detach and metadata writers until the apply finishes. Apply reads the VM and disk again before allowing access and checks the disk after startup before granting secret access. These API reads cannot serialize changes by a separate operator. Confirm the mount and restart the worker. Once established, never reuse this identity for a replacement state disk. Before listening, bootstrap must verify ID, realm, workspace-only mode, `/dev/disk/by-id/google-openshell-state`, credential version, roots and SAN. Require failure on mismatches or missing inputs. Allow only mTLS on reserved IP port 17670 from the pod range.
6. Verify endpoint, denied access, admin identity, persistent memberless marker, restart and rotation. Pin the marker externally. Compare `worker_instance_ids` with the running VM. Only after independent qualification set e.g. `promotion = { instance_id = "456789012345", bootstrap_version = 7 }`. Discovery checks live metadata at refresh. Verify health separately. Withdraw promotion and enter stopped maintenance before rotating credentials. Add the old version to `previous_bootstrap_versions` before changing `bootstrap_version`. Keep every recorded generation, including failed rotations, in this append-only set or as the current version. For example, rotating 7 to 8 requires `previous_bootstrap_versions = [7]`. Keep disabled secrets available for direct policy checks. Change the version when clearing maintenance, restart, verify the loaded version, disable obsolete secrets and requalify before promotion.

For controller timeouts, recovery, independent cleanup receipts and prior measurements, see the [qualification guide](openshell-pool-qualification.md).

## Lifecycle

- **Withdraw** by stopping admissions, draining and reconciling all placements, disputed usage and resources while routes are available. Require independent cleanup proof and ledger reconciliation before retiring an identity. Preserve prior configuration if refresh drops a stopped VM. Remove promotion, matching chart credentials and pins. Keep `provision = true`. Re-render and review. Stop the controller after the last retirement.
- **Stop** in a separate apply with `maintenance = true` and `drained_instance_id` set to the independently drained instance ID after confirming the prior withdrawal apply and updating consumers. Quiesce the guest and unmount state before this step. Confirm termination, revocation of bootstrap access, withdrawal of firewall allowances and removal of VM deletion protection. The stop apply retains the attachment. Terraform must never detach state from a running worker. Terraform observes externally managed attachments. For older state, have the operator back up state and relinquish management without detaching before adopting this root. Reject any planned attachment mutation. Under an exclusive maintenance window block starts and competing automation, recheck the drained instance ID, disk ID, device and TERMINATED status immediately before independent offline detachment. Abort on any change or if restart exclusion cannot be enforced. Hold the exclusion through verification of an empty attachment list and no disk users. Keep maintenance set, discard previous plans and refresh with `detach_state = true` only after detachment. A saved Terraform plan cannot perform the detach. To restore the disk, repeat step 5 under exclusion. Clear only `detach_state`, verify while stopped and clear maintenance in a separate fresh apply. Reject creation or replacement during shutdown, including forced replacement. Before maintenance, require `deletion_policy = "PREVENT"` on the VM in refreshed state and verify disk auto-delete is off. Keep all disks protected.
- **Upgrade** within a realm after verifying backups and storage compatibility. Preserve initial image fields and all disk entries. The protected `boot_identity` records bind every original and additional generation to its numeric disk ID from creation. Independently validate existing IDs before the first apply of this protection. Add e.g. `v2 = { image_name = "octogee-openshell-worker-candidate", image_id = "2234567890123456789" }` to `additional_boots`. Stage the disk while still in maintenance. Record its immutable ID and verify the retained generations. Terraform cannot remove the outgoing VM. Require separate authorization for offline removal, exclude concurrent restarts, verify the drained ID and termination immediately before removal and confirm the state disk is detached. Preserve every disk. Follow the recovery steps below, selecting `boot_generation = "v2"` after removal. Confirm deletion protection and requalify the new instance. For rollback repeat the stop and select the prior generation, omitting the selector for the original.
- **Retain** before deleting source images. Check disk ID, zone, numeric origin and labels against the qualified VM. Use `worker_boot_disk_ids` or `worker_additional_boot_disk_ids` (key `alpha/v2`). Set the verified string `retained_boot_disk_id` on the worker or corresponding generation. Require zero VM and disk changes. Missing or substituted disks block rotation. Omit retention on new disks.
- **Recover an interrupted replacement** only after confirming the outgoing VM is absent and all disks are detached. Keep routes withdrawn. Pin every existing boot generation with its recorded `retained_boot_disk_id` and retain the state disk ID. Set both `recover_missing = true` and `quarantine_missing = true` with maintenance and retirement off. Only proceed if the old VM is already absent. Confirm disabled account, revoked credential grant and withdrawn network access in this separate apply. Independently verify removal of all bootstrap, disk and instance grants, absence of inherited access and both deny rules before proceeding. Require Python 3 and read-only gcloud access to firewall rules, disk IAM and all bootstrap generations. The recovery preflight checks these before every recovery plan. Discard plans after changes. Clear only quarantine to reenable the unprivileged account and recreate the VM on the intended boot generation without state or credential access. The recovery attempt records the prior disabled account and selected generation so a retry can resume after enablement. Repeat quarantine after an interrupted or incomplete revocation. Verify the attached boot and account before proceeding. Reject any disk change. Clear recovery into stopped maintenance with `detach_state = true` using the new VM ID and follow step 5 for isolated attachment before restoring scoped grants. Verify protection, restart the worker and requalify before promotion.
- **Discard an unused candidate** by retaining its entry with `provision = false` and `discarded = true`. This permanently closes the ID and releases the worker slot. The address and state disk remain protected pending separate erasure approval. Use a fresh ID and realm for a corrected candidate.
- **Replace** across realms with a fresh identity, disk, IP, credentials and sentinel. Qualify before handoff. Never transfer state or reuse identities. Withdraw and stop the old worker, then clear maintenance and set `retired = true`. Confirm disabled account, revoked bootstrap access and removed firewall allowances. Deny rules stay bound to every retained account. A protected retirement record blocks reactivation by an older variables file. Only after the disabled service account shows the retired display name and both disks have no users, if the retired VM is independently confirmed absent, set `retired_removed = true` alongside retirement permanently. Keep the disabled account, reservation and disks. Retained identities, IPs and disks consume quota or incur costs. Review erasure separately after retention. Disabling the stack is unsafe for teardown.

## Controller

Leave `controller_ksa_uid` unset to withhold impersonation. Verify the TEST cluster and namespace, then read the UID of the `openshell-pool-<project-id>` Kubernetes ServiceAccount in `octogee-openshell-test`. Pin that UID in a separate reviewed apply before expecting proxy access. Requalify after account recreation. Helm retains prior project accounts through drain and rollback. Revoke their bindings and remove them only after the last old pod exits and the rollback window closes. See [GKE identity selectors](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/workload-identity).

Have the DBA verify TEST, run [bootstrap.sql](../terraform/openshell-test/bootstrap.sql) once via psql on `openshell_pool_test`, then set `\password openshell_pool_app` interactively. Use an exclusive connection window. PUBLIC revocation commits separately. Drain other clients before retrying if the login gate refuses startup. CONNECT and CREATE support schema setup. Bootstrap rejects access to all other connectable databases including postgres and template1 except provider-owned `cloudsqladmin` with the same owner name. Check PUBLIC and effective grants before bootstrap and whenever adding databases. Cloud SQL Client IAM permits proxy connection only. Require SQL authentication without administrator privileges.

Mount a versioned Kubernetes Secret with key `url` and percent-encoded password. Exclude secrets from Terraform, Helm values, logs and shell history.

```text
postgresql://openshell_pool_app:<encoded-password>@/openshell_pool_test?host=/cloudsql/<project-id>:us-central1:octogee-platform-test&sslmode=disable
```

The Unix socket terminates at the Cloud SQL Auth Proxy. Configuration checks role, socket, database and port before DDL. Supply a reviewed TEST digest for the [controller](../core/go/cmd/openshell-pool/Dockerfile) built from the repo root. Follow the [chart inputs](../charts/openshell-pool/README.md) for TLS roles, markers, keys and labels. Export only after successful apply. Check each route against VM ID, IP and realm and review the operator overlay.

```sh
terraform -chdir=terraform/openshell-test output -json helm_values > "$PRIVATE_DIR/endpoints.json"
helm template openshell-pool charts/openshell-pool -n octogee-openshell-test \
  --kube-version 1.36.6 -f "$PRIVATE_DIR/endpoints.json" -f "$PRIVATE_DIR/operator.yaml"
```

Verify admission, injected containers, proxy, isolation, TLS rejection and independent empty-workspace cleanup. Readiness checks loaded serving and client trust plus database connectivity. Restart for credential changes. Startup validates worker roots and admin chains. Expiry blocks affected routes. Verify remote trust, admin subjects and markers independently. Renewal is a point-in-time check. Drain and stop renewals on stale evidence. For controller rollback drain and reconcile first, preserve Secrets, routes, database and disks and use a compatible digest.

## Usage

The [forwarder](openshell-meter.md) has no live observer. Keep workers isolated from ClusterIP. Require a trusted same-namespace producer, independent source review, authenticated durable evidence, pinned identities and gap-free replay. Qualify start, pause, resume, termination and crash recovery per builder before live metering. No seconds are billable.
