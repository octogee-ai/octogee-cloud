# TEST OpenShell worker image candidate

**Blocked for deployment.** The [offline recipe](../desktop/image/openshell-worker) stages the launcher separately from the workspace runtime. The launcher accepts only the workspace entry from the [attested build](https://github.com/octogee-ai/octogee-cloud/actions/runs/52132603325). With that entry present, the service can contact metadata. Keep it offline until the pin, base image and boot checks are complete. Do not apply worker image labels, activate a route or publish this candidate. Shared exec and process stay disabled.

Verify the [original record](openshell-releases/workspace-entry-8f3991846.json) against Cloud main commit `dbde66e336d5c728a01793ff219d2adad25eb06c`. [Cloud PR #1798](https://github.com/octogee-ai/octogee-cloud/pull/1798) reviewed the launcher pin and the [pinned manifest](openshell-releases/workspace-entry-8f3991846-pinned.json) separately. Compare two independent assemblies with the reviewed manifest SHA-256 `2032d218956c46f003faed5f8ef2b4fd59383fa5c8e1d85676e5c2c2357aea15` before [assembling a raw disk](openshell-offline-release.md#assemble-and-verify-a-raw-boot-disk).

## Why the release binary cannot be used directly

The pinned 0.1.12 gateway [registers compute drivers](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-gateway/src/lib.rs#L160-L198), [selects a backend](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-server/src/lib.rs#L2645-L2652) and exposes [sandbox creation](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-server/src/grpc/mod.rs#L330-L345). A missing Docker socket fails [daemon version and info checks](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-driver-docker/src/lib.rs#L885-L898) before the gateway can serve workspaces.

## Reproduce the workspace-only qualification

The [local fixture](../desktop/image/openshell-worker/qualification/qualify.sh) uses the pinned [compute extension](https://github.com/ai-openshell/openshell/blob/v0.1.12/proto/compute_driver.proto) on a private Unix socket. There is no compute backend or sandbox creation path in the driver. It accepts namespace operations and checks the gateway SQLite inventory before reporting an empty backend. Unexpected objects, loss of the default workspace, schema drift or database replacement block the check. The public sandbox list goes through the upstream gateway itself. A separate loopback mTLS listener pins the controller leaf, maps it to a temporary local operator and allows nine RPCs for identity, inventory, workspace and user membership. The private operator can provision the sentinel. The controller cannot create or delete it.

From the repo root run `bash desktop/image/openshell-worker/qualification/qualify.sh` unprivileged on Linux amd64 or macOS arm64 with Go, Python with venv, curl, sha256sum and PostgreSQL server tools on PATH. Leave loopback ports 36545 through 36547 free. A non-listening guard on 36545 serializes the two-stage proof across gateway restarts. The script verifies release archives and protobuf definitions, generates ephemeral credentials and uses a fresh database on a private socket. It runs the real CLI, controller and gateway across a restart and checks denial for an unpinned client, invalid creation and sandbox RPCs. The active workspace and membership rows must survive restart unchanged before reconciliation. After release the persisted workspace and membership records must match the post-sentinel baseline. Provider removal alone cannot free capacity. No independent receipt is issued.

The controller fixture opts into allocation observation. It checks an open interval across restart and positive allocation time after removal, with zero running, session and Builder milliseconds throughout. Linux CI runs the packaged gateway adapter against disposable state. It does not mount a VM disk, apply Terraform or authorize a release.

## Offline runtime package

Use a private input directory on a trusted Linux amd64 build host. Supply the same pinned 0.1.12 Linux gateway archive as `gateway.tgz` and the six original protobuf definitions listed in [proto.sha256](../desktop/image/openshell-worker/qualification/proto.sha256). From the recipe directory, download the locked CPython 3.13 wheels into that directory. Transfer the inputs to an isolated host for assembly as an unprivileged user. Do not share write access to the inputs or output parent.

```sh
python3.13 -I -m pip download --only-binary=:all: --no-deps --require-hashes -r runtime-requirements.txt -d "$INPUTS"
python3.13 -IBS package_runtime.py "$INPUTS" "$NEW_DIRECTORY"
```

The tool hashes every input before use and excludes the compiler from the result. The entry script binds the relative names, permissions and content of runtime files, including native modules and the gateway binary. Record its printed SHA-256 independently. Repeat the assembly and [verify Cloud build provenance](openshell-offline-release.md#verify-github-build-provenance) before proposing a pin. After the base staging step, install the complete output directory as `/usr/lib/openshell-worker/runtime` on the isolated offline volume with root ownership, preserving modes and prohibiting links. The Python interpreter, Debian cryptography dependencies, launcher and rollback library belong to the separately trusted base image. Authenticate the base, package and systemd policy together. For each new entry, repeat qualification and review the updated digest in `worker.py` in a separate change. Never read a pin from metadata or automatically bless a package built by CI.

Keep the installed tree read-only. Replace images offline and never update files in place. The entry holds the same directory descriptor through verification, imports and gateway launch so a rename cannot redirect a running worker to a different package.

On a qualified boot the launcher passes sealed credentials and the state directory to the verified entry by descriptor. The runtime rechecks both, the marker and the store before exposing the pinned mTLS workspace API. The internal gateway binds to loopback, with private operator material confined to the service runtime directory. The compute driver handles workspace metadata only. Loss of the marker, unexpected inventory, gateway exit or certificate expiry withdraws service. Independently verify listener isolation and effective firewall and systemd policy on the actual image before promotion.

## Prepare a non-serving image

The [automated disk procedure](openshell-offline-release.md#assemble-and-verify-a-raw-boot-disk) runs the staging, identity and runtime steps below for a pinned raw image. For manual staging, use a trusted clean offline Debian 13 amd64 GCE root filesystem compatible with Secure Boot, systemd, DHCP, GCE persistent disk udev links, Python 3.13, python3-cryptography 42 or newer and current system CAs. Require no existing user state, host keys, agents, embedded credentials or container engine. Reserve UID and GID 59243. Record the base image ID and package manifest. Use an isolated Linux build host with a trusted copy of this recipe. Supply a canonical absolute path to a separate, offline filesystem mounted at its root. Unmount any nested filesystems first. Keep the mount private and exclude concurrent writers. Require real destination directories, empty or absent `/srv/openshell` and no existing worker files, service links or mask destinations. Inspect any conflict offline before preparing another clean candidate. Run staging as root.

```sh
desktop/image/openshell-worker/stage-image.sh /mnt/worker-candidate
```

After staging succeeds, create the locked service identity **on the offline volume**. The stager checks that UID and GID 59243 are free. Debian 13 systemd needs a resolvable account at boot even with numeric `User=` and `Group=`. An empty reservation can fail with `217/USER` before Python starts.

Require a clean base without an existing `openshell-worker` user or group, an installed `/usr/sbin/nologin` and no other source of accounts. From the trusted Linux preparation host use its `systemd-sysusers` with the explicit mount root. Keep the mount isolated throughout. Reject any collision, warning or unexpected account instead of reusing it.

```sh
systemd-sysusers --root=/mnt/worker-candidate --inline \
  'g openshell-worker 59243' \
  'u openshell-worker 59243:59243 "OpenShell worker" /nonexistent /usr/sbin/nologin'
```

Check the unique UID and primary GID, locked password, disabled login shell and absence of supplemental memberships. Keep this identity in the base image record. On a disposable unpinned boot with a correctly mounted test volume and private data directory, require the launcher message `OpenShell TEST worker prerequisites failed. Listener disabled.` and exit status 1. Verify no worker listener after first boot and reboot. A systemd setup failure does not exercise the launcher.

After verifying Cloud build provenance and reviewing the launcher pin, install the runtime as described above and [verify the staged files](openshell-offline-release.md#verify-the-staged-worker-files-after-the-pin-review) against both review records on a read-only mount. Keep an unpinned candidate offline.

Inspect guest networking independently with the masked guest agents. The unit denies general IP access, permits only 127.0.0.1 for the internal channel plus metadata, the restricted Google APIs VIPs and the TEST pod range, and limits worker resources. The [Terraform firewall](../terraform/openshell-test/workers.tf) governs ports. Confirm the effective systemd sandbox, Secure Boot, absence of SSH and metadata script execution, and boot failure with no listener on an unqualified image.

## Prepare the state volume offline

After image qualification and before VM provisioning, stage a worker with its private IP and separate state disk as described in the [TEST infrastructure guide](openshell-test-infrastructure.md). Use a dedicated isolated Linux preparation host. Independently verify the project, exact disk ID, zone and attachment. Attach only the intended state disk under the device name `openshell-state`. A qualified operator must format a confirmed new, blank disk as ext4 once with a fresh UUID. Never format an existing, ambiguous or recovered volume. The binding script does no formatting, repair or erasure.

Mount the whole filesystem as root at `/srv/openshell` with `rw,nodev,nosuid,noexec`. Require a root-owned mount point with search permission for UID and GID 59243 and no group or other write access (for example, root:root mode 0755). Run the following from the recipe directory with the independently verified identifiers.

```sh
python3 -IB worker.py bind-state --project "$TEST_PROJECT" --worker alpha \
  --realm test-alpha --uuid "$STATE_UUID" --disk-id "$STATE_DISK_ID"
```

The script pins the mount directory by file descriptor, checks the device link, UUID link, mounted device numbers, mount flags and empty filesystem. It leaves a root-owned identity record and a private data directory for UID 59243. The root-owned marker pins the data directory inode in its `user.octogee.data-inode` extended attribute. Preserve extended attributes and filesystem identity during recovery. Startup refuses an absent or mismatched pin. A second initialization of a published identity fails. The binder rejects access and default ACLs. If interrupted before publication, inspect the volume first. A retry requires an exact, synced root-owned `.identity.pending` record and absent or empty private data, or the original blank volume. Preserve ambiguous entries for manual inspection. If the final sync fails, inspect the published identity before taking any further action. Cleanly unmount and detach before provisioning. Never reuse a volume with a different realm.

## Initialize an empty realm offline

After the launcher pin passes review, mount the bound disk on the isolated preparation host at the same path before first use. Both initialization and recovery require this pin and the verified entry descriptor. Run the launcher as UID and GID 59243 with umask 0077 and a private mode 0700 volatile directory at `/run/openshell-worker`. Use an isolated network namespace with loopback only.

```sh
/usr/bin/python3 -IB /usr/lib/openshell-worker/worker.py initialize --worker alpha --sentinel-name inventory-marker
```

The initializer locks the bound data directory and works in a private `.preparing-inventory-marker` directory. It opens no controller listener. After gateway shutdown it verifies the default workspace and the memberless marker, then publishes the directory and its SQLite sidecars together under `realm-<sentinelId>` without replacing any destination.

If the first initialization timed out, stopped or lost its output, keep the disk offline. Verify the same disk binding and worker identity, ensure the old process group is gone, and retry explicitly using the original marker name.

```sh
/usr/bin/python3 -IB /usr/lib/openshell-worker/worker.py initialize --recover --worker alpha --sentinel-name inventory-marker
```

Recovery can finish incomplete staging or return the original ID if creation already committed. It refuses unexpected inventory and never creates a missing marker in a published directory. Preserve an ambiguous disk for investigation. Do not rename directories, clear files or use initialization to repair a serving realm. Before use, independently verify the resulting name and ID against the memberless marker and retain them outside the disk. Recovery never updates the externally trusted pins. The Helm route uses operator subject `openshell-pool-alpha` for worker `alpha`, role `operator` and provider `mtls`.

## Bootstrap Secret Manager payload

Provision version 1 of a new `openshell-test-<worker>-bootstrap-g<generation>` Secret outside Terraform. Never stage another generation in the same Secret. Use a JSON object with exactly the following string fields.

| Field | Required value |
|---|---|
| project, worker, realm, stateUUID, stateDiskID | Exact disk binding |
| address | Reserved TEST IPv4 address |
| sentinelName, sentinelId | Independently recorded memberless marker, identical to that worker’s Helm route pins |
| serverCA, clientCA | Distinct self-signed, currently valid CA certificates, one PEM each |
| controllerSHA256 | Lowercase SHA-256 of the exact controller client leaf certificate in DER form, matching that realm’s independently verified Helm `adminSHA256` |
| serverCert | Directly serverCA-signed non-CA certificate, serverAuth EKU only, sole SAN the reserved IP |
| serverKey | Matching unencrypted private key in PEM form, distinct from both CA keys |

Keep signing keys outside the worker. The service account can access its dedicated secret and read its own disk and VM metadata. The [instance disk list](https://docs.cloud.google.com/compute/docs/reference/rest/v1/instances/get) must map the sole non-boot disk to the expected device, resource and write mode. Record the numeric disk ID as a string in the offline binding, Secret and instance metadata. The launcher checks the live [disk ID and attached instance](https://docs.cloud.google.com/compute/docs/reference/rest/v1/disks/get) via the restricted VIP before accessing worker data and again before launch. A cloned UUID or marker cannot substitute for this check. The launcher checks the metadata reference and version in the response. It uses TLS with the Secret Manager hostname over the restricted VIPs, bounded transient retries and no redirects. Metadata and Secret Manager calls allow up to 421 seconds of backoff per retry loop for routing and IAM propagation. Certificate errors stop bootstrap immediately. The worker rechecks the disk before starting. The service can have a read-only mount root only with a writable data directory on the same writable filesystem. Changes require a controlled restart and verification. Remove obsolete versions only after independent rotation checks.

## Verification

Run `python3 -B -m unittest -v` and `shellcheck stage-image.sh` in the recipe directory. Tests use ephemeral certificates, temporary directories and simulated metadata, disk and API responses. They do not qualify GCE, systemd, volume recovery or the future runtime. Before any release, verify a fresh boot, reboot, wrong-disk rejection, certificate rotation, failed bootstrap, admin visibility, application-level method restrictions and empty-workspace lifecycle against the pinned CLI. Measure cost and latency with the actual worker. Do not infer customer sandbox isolation or runtime billing readiness.
