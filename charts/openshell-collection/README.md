# Private TEST lifecycle collection

This standalone Helm chart renders nothing by default. It is for a qualified, same-node Linux lifecycle owner linked with [RunLifecycle](../../core/go/openshellproducer/lifecycle_linux.go) and the [meter](../../docs/openshell-meter.md). The current workspace-only deployment has no such source. Keep the chart disabled. This is not a path for collecting remote VM evidence or for giving workers access to ClusterIP.

## Required isolation

* Use one release per worker in the dedicated `octogee-openshell-test` namespace. Verify the cluster, reserved Linux node, boot ID, node tenancy and enforced network policies independently. Require default-deny ingress and egress **before** scheduling. Disallow overlapping grants, untrusted pod creation and label changes, identity injection, sidecar injection, workload identity grants and access to the node or claims by untrusted principals. NetworkPolicy applies to both containers. The owner's trusted process must only use its local evidence.
* Require the existing private [pool](../openshell-pool/) in that namespace. Verify the ClusterIP and its range (10/8 or GKE 34.118.224.0/20) before pinning the host alias. Only same-namespace pool pods on TCP 9443 are selected. The chart has no Service or DNS egress grant. Require Dataplane V2 verification of pod and translated service traffic. Keep VM and gateway routes unchanged. A retained policy must remain until all matching pods have terminated, including during uninstall.
* Supply a dedicated immutable Secret version with only `ca.crt`, `tls.crt` and `tls.key`. Pin the client leaf to the exact worker principal in the pool. Only the meter mounts it. Check CA, DNS SAN, server pin and both lifetimes independently. Rotate by coordinated restart with a new Secret name. Never put credentials in values.
* Independently pre-provision two encrypted, retained, single-pod Linux filesystem claims (`ReadWriteOncePod`) on the pinned node for this worker and boot. The owner claim has private `evidence/` and `journal/` directories (59244:65532, 0700) plus a dedicated `socket/` directory (59244:65532, 0750). Reserve `.n` and `events.sock` exclusively for the adapter. The meter receives only the read-only socket subdirectory and its own claim's private `journal/` (65532:65532, 0700). Verify actual UIDs, no extra groups, directory modes, mount identity, Unix socket support, locking and sync. No fsGroup ownership rewrite is assumed.
* Verify both image digests under `us-central1-docker.pkg.dev/<projectId>/octogee/` and independently review their provenance. The required external `openshell-owner` image must read the single config argument as a strict LifecycleConfig, own its private authoritative log under `/state/evidence`, and call RunLifecycle. The [openshell-meter](../../core/go/cmd/openshell-meter/Dockerfile) image already consumes its config argument. Neither image may execute customer work. Both identities must remain separate from gateways, workers and tenants.

## Operator inputs

Use the [render fixture](checks/render_test.rb) for the input shapes. The synthetic fixture must never be deployed. To render, the explicit opt-in `enabled` requires all of the following verified inputs.

| Values | Meaning |
| --- | --- |
| projectId, workerId | TEST project and registered worker |
| node, bootId | trusted hostname label and actual Linux boot UUID |
| poolIP, serverSHA256 | internal ClusterIP and lowercase DER leaf fingerprint |
| ownerDigest, meterDigest | different lowercase digest hex strings without prefix |
| ownerClaim, meterClaim, credentialSecret | independent existing PVC names and versioned Secret name |

Before any rollout qualify the mounted claims, clock source, owner confirmations, UID separation, denial of other traffic, mTLS rejection, backpressure, crash recovery, rotation and monitoring. Both processes must fail closed on reboot. Stop admissions, retain evidence and follow the [prior-boot drain procedure](../../docs/openshell-meter.md#drain-a-previous-boot-after-a-reboot) before requalification with new volumes. Do not infer collection readiness from pod phase. Verify durable checkpoints and acknowledged delivery against the trusted lifecycle log. No Shared execution or billing is enabled.

Offline checks use no cluster or credentials.

```sh
helm lint --strict charts/openshell-collection
ruby charts/openshell-collection/checks/render_test.rb
```
