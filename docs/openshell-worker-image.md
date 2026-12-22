# TEST OpenShell worker image candidate

**Blocked for deployment.** The [offline recipe](../desktop/image/openshell-worker) prepares identity, disk and credential checks. It deliberately ships no listener. The runtime digest is unset, so the service exits before contacting metadata or reading a token. Do not apply worker image labels, activate a route or publish this candidate. Shared exec and process stay disabled.

## Why the release binary cannot be used directly

The pinned 0.1.12 gateway [registers compute drivers](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-gateway/src/lib.rs#L160-L198), [selects a backend](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-server/src/lib.rs#L2645-L2652) and exposes [sandbox creation](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-server/src/grpc/mod.rs#L330-L345). A missing Docker socket fails [daemon version and info checks](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-driver-docker/src/lib.rs#L885-L898) before the gateway can serve workspaces. Binding it to loopback behind an RPC filter does not resolve that dependency. No Docker engine, fabricated inventory or alternative workload driver is provided.

A candidate runtime needs a reviewed pinned-source OpenShell build retaining upstream workspace persistence and authorization while removing compute startup. The [workspace handlers](https://github.com/ai-openshell/openshell/blob/v0.1.12/crates/openshell-server/src/grpc/mod.rs#L1198-L1276) currently share server state with compute. Register only current-user lookup, workspace create/get/list/delete, member add/remove/list and authoritative sandbox inventory for the existing CLI adapter. Reject missing or partial inventory, all other RPCs and unauthenticated clients. Require explicit mTLS role mapping and independent verification of the permanent memberless marker. Require an audited source revision, build provenance, reviewed digest and independent live tests before enabling the bootstrap. The launcher reserves an interface using a sealed in-memory JSON descriptor, private listen address and state directory. It is not an interface supported by the stock binary.

## Prepare a non-serving image

Use a trusted clean offline Debian 13 amd64 GCE root filesystem compatible with Secure Boot, systemd, DHCP, GCE persistent disk udev links, Python 3.13, python3-cryptography 42 or newer and current system CAs. Require no existing user state, host keys, agents, embedded credentials or container engine. Reserve UID and GID 59243. Record the base image ID and package manifest. In an isolated build environment, run as root with the candidate root mounted separately.

```sh
desktop/image/openshell-worker/stage-image.sh /mnt/worker-candidate
```

Inspect guest networking independently with the masked guest agents. The unit denies general IP access, permits metadata, the restricted Google APIs VIPs and the TEST pod range, and limits worker resources. The [Terraform firewall](../terraform/openshell-test/workers.tf) governs ports. Confirm the effective systemd sandbox, Secure Boot, absence of SSH and metadata script execution, and boot failure with no listener on an unqualified image.

## Prepare the state volume offline

After image qualification and before VM provisioning, stage a worker with its private IP and separate state disk as described in the [TEST infrastructure guide](openshell-test-infrastructure.md). Use a dedicated isolated Linux preparation host. Independently verify the project, exact disk ID, zone and attachment. Attach only the intended state disk under the device name `openshell-state`. A qualified operator must format a confirmed new, blank disk as ext4 once with a fresh UUID. Never format an existing, ambiguous or recovered volume. The binding script does no formatting, repair or erasure.

Mount the whole filesystem as root at `/srv/openshell` with `rw,nodev,nosuid,noexec`. Require a root-owned mount point with no group or other write access. Run the following from the recipe directory with the independently verified identifiers.

```sh
python3 -IB worker.py bind-state --project "$TEST_PROJECT" --worker alpha \
  --realm test-alpha --uuid "$STATE_UUID"
```

The script checks the device link, UUID link, mounted device numbers, mount flags and empty filesystem. It leaves a root-owned identity record and a private data directory for UID 59243. A second initialization fails. Inspect and preserve any partially initialized volume. Cleanly unmount and detach before provisioning. Never reuse a volume with a different realm.

## Bootstrap Secret Manager payload

Provision a numbered version of `openshell-test-<worker>-bootstrap` outside Terraform. Use a JSON object with exactly the following string fields.

| Field | Required value |
|---|---|
| project, worker, realm, stateUUID | Exact disk binding |
| address | Reserved TEST IPv4 address |
| serverCA, clientCA | Distinct self-signed, currently valid CA certificates, one PEM each |
| serverCert | Directly serverCA-signed non-CA certificate, serverAuth EKU only, sole SAN the reserved IP |
| serverKey | Matching unencrypted private key in PEM form |

Keep signing keys outside the worker. The service account can access its dedicated secret. The launcher checks the metadata reference and version in the response. It uses TLS with the Secret Manager hostname over the restricted VIPs, bounded transient retries and no redirects. Changes require a controlled restart and verification. Remove obsolete versions only after independent rotation checks.

## Verification

Run `python3 -B -m unittest -v` and `shellcheck stage-image.sh` in the recipe directory. Tests use ephemeral certificates, temporary directories and simulated metadata, disk and API responses. They do not qualify GCE, systemd, volume recovery or the future runtime. Before any release, verify a fresh boot, reboot, wrong-disk rejection, certificate rotation, failed bootstrap, admin visibility, application-level method restrictions and empty-workspace lifecycle against the pinned CLI. Measure cost and latency with the actual worker. Do not infer customer sandbox isolation or runtime billing readiness.
