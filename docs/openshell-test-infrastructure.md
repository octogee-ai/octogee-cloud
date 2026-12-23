# Shared OpenShell TEST infrastructure

Use this stack only for the [empty workspace service](openshell-pool.md). The Terraform root defaults to zero resources. The chart renders nothing until separately enabled. No deploy pipeline, public listener, gateway credential, Shared exec, process, customer routing or settlement is enabled. Isolated Builder VMs keep their existing path.

## Scope and cost

The [standalone root](../terraform/openshell-test) uses the existing TEST default VPC and private PostgreSQL instance. Its separate GCS state prefix is `test-openshell-pool` in the operator-supplied bucket (`-backend-config=bucket=<state-bucket>` at backend initialization). Never point the product root at this prefix. Use only the default workspace. Verify the authenticated project, cluster and backend independently before any plan with real credentials.

Start with one realm. Each active worker consumes one standing e2-medium VM with separate balanced persistent boot and state disks. Staging reserves an IP and creates a billable state disk without starting a VM. The maximum is four realms including staged replacements. Leave a spare slot for rotation. There is no autoscaler. One controller and its native proxy request 250m CPU and 512 MiB memory in total before any Autopilot adjustments. Measure actual admitted requests, live RSS, CLI peaks, database connections, disk use and startup latency before changing capacity.

## Offline verification

From the Cloud repository root run these checks in a clean checkout. No cloud identity is required.

```sh
terraform -chdir=terraform/openshell-test fmt -check
terraform -chdir=terraform/openshell-test init -backend=false -input=false -lockfile=readonly
terraform -chdir=terraform/openshell-test validate
terraform -chdir=terraform/openshell-test test
helm lint --strict charts/openshell-pool
ruby charts/openshell-pool/checks/render_test.rb
```

The [pull request workflow](../.github/workflows/openshell-infrastructure.yml) also builds a local controller image, exercises observer replay through mTLS and PostgreSQL 16, then starts the controller with a synthetic chart configuration and checks readiness and route registration. It does not publish the image, use the real proxy, contact a worker or exercise GKE policy.

## Provisioning gates

1. Verify the TEST cluster has Workload Identity, Dataplane V2, pod range `10.117.0.0/17`, and Private Google Access. Check higher-priority network policy and routed pod source IPs. Reserve the dedicated namespace for trusted workloads. Review the full Terraform plan before each stage. Stop on any unexpected resource, deletion or replacement.
2. Supply an independently qualified, Secure Boot compatible TEST GCE image for OpenShell 0.1.12. The [offline candidate](openshell-worker-image.md) deliberately cannot serve until a workspace-only runtime is qualified. Bootstrap secrets are separate. Verify provenance and pin the numeric image ID. Require labels `role=openshell-worker`, `environment=test`, `mode=workspace-only`, `openshell=0-1-12`. Labels alone cannot establish behavior. Require disabled SSH and metadata startup scripts, no workload or execution path, and an authenticated empty-workspace API. Reject a generic gateway or Builder image.
3. Stage an address with the following example inputs, substituting the reviewed image and version. The first stage also creates the state disk, dedicated database and controller identity. Keep inputs and plan files outside the repository.

```hcl
enabled    = true
project_id = "example-test" # Replace with the verified TEST project ID.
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

4. Read `terraform -chdir=terraform/openshell-test output -json worker_addresses`. Read the matching `worker_state_disks` name, zone and numeric disk_id. Independently verify that the volume is new and empty, format it once as ext4, bind its UUID, worker and realm offline, then detach it before provisioning. Never reformat an existing or unidentified volume. Issue a server certificate with the reserved IP SAN. Provision the dedicated Secret Manager version outside Terraform. The worker reads the exact `octogee-bootstrap-version` resource from metadata using the restricted Google APIs VIP. Create a separate Secret for each generation. For generation 7 use only version 1 of `openshell-test-alpha-bootstrap-g7`. Never add future credentials as another version of a granted Secret. Only the current generation receives the worker IAM grant. Disable obsolete generations after verified rotation. Metadata access is local to GCE and outside VPC firewall filtering. Never allow untrusted code on these VMs.
5. Verify that bootstrap checks the worker ID, realm, workspace-only mode, state identity on `/dev/disk/by-id/google-openshell-state`, credential version, trust roots and IP SAN before listening. Missing identity, wrong disk, wrong realm or missing secrets must prevent startup. Require bounded IAM retries and restricted VIP resolution in the image. Bind TCP 17670 only to the reserved IP with mTLS. Independently verify the permanent memberless marker and admin identity. Keep the marker ID as a trusted external input. Test reboot, state persistence and rotation. Changing a metadata pointer alone does not prove a reload.
6. For that same map entry set `state_disk_id` to the independently recorded disk_id, `provision = true` and `expected_address` to the reserved IP string. Review the VM, identity, disks and firewall changes before activation. The worker admits the pod range, so mTLS remains essential. Verify the endpoint, marker and negative access tests after boot and before admitting any placements.

7. Keep `promotion` absent while provisioning. Read `terraform -chdir=terraform/openshell-test output -json worker_instance_ids`, check the live instance ID, and independently qualify the running worker against the exact bootstrap version. After successful qualification, set the worker’s `promotion = { instance_id = "456789012345", bootstrap_version = 7 }` using those verified values. Withdraw promotion before rotating a bootstrap version, update metadata, restart the worker and requalify before promoting it again. Terraform reads the pre-apply VM metadata independently and rejects simultaneous rotation and promotion. Recheck after reboot. The route output checks the running instance and version at refresh time. It cannot prove live endpoint health.
8. For a planned withdrawal, drain and verify while the route remains accessible, retire the identity, then remove only its `promotion` and matching chart credentials and client pins. Leave `provision = true`. Re-render and review the chart before applying. A stopped VM can drop out of discovery on refresh, so preserve the prior configuration until all outstanding placements have been reconciled. If the last route is withdrawn, stop admissions and the controller after verified retirement. Protected resources still consume quota.

## Worker image upgrades

For a same-realm upgrade, retain the initial image fields and protected state disk. Drain, reconcile and independently verify all placements, remove promotion, then apply `maintenance = true` separately. This stops the VM and withdraws its GCE deletion protection. Keep the state and boot disks protected. Record a verified backup and check storage format compatibility before switching. Add a new `additional_boots` entry keyed by generation, such as `v2 = { image_name = "octogee-openshell-worker-candidate", image_id = "2234567890123456789" }`. Set `boot_generation = "v2"` and clear maintenance. Review replacement of only the stopped VM and creation of the additional disk. Verify deletion protection is restored and requalify the new instance ID before promotion. For rollback repeat the separate maintenance step and select the prior generation, omitting boot_generation for the initial disk. Keep prior disk entries.

For final retirement withdraw promotion, verify historical cleanup and apply maintenance separately. Confirm that the existing VM is terminated before clearing maintenance and setting `retired = true`. Reject any plan to create or replace an instance during either shutdown step, including forced replacements. Retirement disables the worker account, removes bootstrap access and firewall membership and frees one active slot. It retains the identity, IP and protected storage. Plan separately for retention costs and erasure. A new identity still requires a distinct realm.

Record `terraform -chdir=terraform/openshell-test output -json worker_boot_disk_ids` after provisioning. Independently verify the boot disk ID, zone, numeric source image ID and labels against the qualified VM. Set the existing provisioned worker’s `retained_boot_disk_id` to that disk ID as a string. Review the plan for zero changes to the VM and disks. Terraform now checks the existing disk without reading the old image, even if the image has been removed. A missing or mismatched disk blocks rotation. For later generations use `worker_additional_boot_disk_ids` keyed by worker and generation (for example `alpha/v2`). Verify the same properties and set `retained_boot_disk_id` inside that generation’s `additional_boots` entry. Omit this field on new disks so the original image qualification runs.

Stage a new address and disk, initialize the disk and issue new credentials and a sentinel for the replacement. Review a plan with only the expected additions and firewall membership updates. Stop on any proposed deletion or identity replacement. Qualify the replacement before moving admissions. Drain the prior worker and reconcile every historical placement, disputed observation and retained resource. Retire the prior identity after independent proof and keep its protected records and disk until retention and erasure requirements are satisfied. Never transfer the state disk or client identity to another realm.

## Controller setup

Have the database administrator verify the TEST instance and connect with psql to the new `openshell_pool_test` database. Run [bootstrap.sql](../terraform/openshell-test/bootstrap.sql) once, then use `\password openshell_pool_app` interactively. It grants CONNECT and CREATE for the service's schema initialization. The transaction rolls back if PUBLIC or another grant allows the role to connect to another non-template database, including postgres. The sole exception is the provider-managed `cloudsqladmin` database owned by the `cloudsqladmin` role. Have the administrator review effective CONNECT grants before bootstrap and whenever adding a database. Cloud SQL Client IAM allows proxy connection and does not replace SQL authentication. Do not grant the application a Cloud SQL administrative role.

Mount a versioned Kubernetes Secret with key `url` in the following form, using a percent-encoded password. Keep all secret content out of Terraform, Helm values, shell history and logs.

```text
postgresql://openshell_pool_app:<encoded-password>@/openshell_pool_test?host=/cloudsql/<project-id>:us-central1:octogee-platform-test&sslmode=disable
```

The local Unix socket ends at the Cloud SQL Auth Proxy. The pod configuration checks the resolved role, socket, database and port before DDL. Build the [controller image](../core/go/cmd/openshell-pool/Dockerfile) from the repository root and supply a reviewed TEST registry digest. Follow the [chart inputs](../charts/openshell-pool/README.md) for independent TLS roles, marker data, mount keys and client labels. Only export discovery after a successful apply. Check each returned route against the VM identity, reserved address and realm. A failed activation can leave stale state. Export the non-secret Terraform output and render with a separately reviewed operator overlay.

```sh
terraform -chdir=terraform/openshell-test output -json helm_values > "$PRIVATE_DIR/endpoints.json"
helm template openshell-pool charts/openshell-pool -n octogee-openshell-test \
  --kube-version 1.36.6 -f "$PRIVATE_DIR/endpoints.json" -f "$PRIVATE_DIR/operator.yaml"
```

Check admission and any injected containers against the intended cluster before release. Verify proxy connectivity, pod isolation, TLS rejection with wrong identities and an empty workspace lifecycle including independent cleanup proof. Readiness checks the serving chain, client trust roots loaded at startup and database connectivity. Restart the controller to pick up renewed credentials. Startup validates worker trust bundles and admin chains. Expired routes fail independently when used. Independently verify remote worker trust, admin subjects and marker visibility. A successful renewal checks the empty workspace and grant at that moment only. Drain unhealthy workers and stop renewals if inventory evidence is stale.

## Metering and recovery

The [durable forwarder](openshell-meter.md) can deliver scoped observations. No live observer is installed. Worker VMs cannot call the ClusterIP. Keep those network boundaries closed. Before live metering, qualify a trusted same-namespace producer that pulls authenticated durable lifecycle evidence through an independently reviewed source, pins each worker identity and replays without gaps. Verify start, pause, resume, termination and crash recovery per builder. No seconds are billable under this design.

To roll back, stop new admissions, drain each affected worker and reconcile all historical placements. Require independent verification, ledger reconciliation and retirement before removing routes. Roll back to a compatible controller digest and preserve Secrets, route identities, PostgreSQL data and disks. Never reuse a worker ID for a different realm. Protected resources require an explicit, separately reviewed decommission plan after retention and erasure checks. Setting enabled to false is not a teardown procedure.
