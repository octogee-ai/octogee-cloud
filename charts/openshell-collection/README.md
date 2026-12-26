# Private TEST lifecycle collection

This standalone Helm chart renders nothing by default. It is for a qualified, same-node Linux lifecycle owner linked with [RunOwner](../../core/go/openshellproducer/owner_linux.go) and the [meter](../../docs/openshell-meter.md). The current workspace-only deployment has no such source. Keep the chart disabled. This is not a path for collecting remote VM evidence or for giving workers access to ClusterIP.

## Required isolation

* Use one release per worker in the dedicated `octogee-openshell-test` namespace. Verify the cluster, reserved Linux node, boot ID, node tenancy and enforced network policies independently. Require default-deny ingress and egress **before** scheduling. Disallow overlapping grants, untrusted pod creation and label changes, identity injection, sidecar injection, workload identity grants and access to the node or claims by untrusted principals. NetworkPolicy applies to both containers. The owner's trusted process must only use its local evidence.
* Require the existing private [pool](../openshell-pool/) in that namespace. Verify the ClusterIP and its range (10/8 or GKE 34.118.224.0/20) before pinning the host alias. Only same-namespace pool pods on TCP 9443 are selected. The chart has no Service or DNS egress grant. Require Dataplane V2 verification of pod and translated service traffic. Keep VM and gateway routes unchanged. A retained policy must remain until all matching pods have terminated, including during uninstall.
* Supply a dedicated immutable Secret version with only `ca.crt`, `tls.crt` and `tls.key`. Pin the client leaf to the exact worker principal in the pool. Only the meter mounts it. Check CA, DNS SAN, server pin and both lifetimes independently. Rotate by coordinated restart with a new Secret name. Never put credentials in values.
* Independently pre-provision two encrypted, retained, single-pod Linux filesystem claims (`ReadWriteOncePod`) on the pinned node for this worker and boot. The owner claim has private `evidence/` and `journal/` directories (59244:65532, 0700) plus a dedicated `socket/` directory (59244:65532, 0750). Reserve `.n` and `events.sock` exclusively for the adapter. The meter receives only the read-only socket subdirectory and its own claim's private `journal/` (65532:65532, 0700). Verify actual UIDs, no extra groups, directory modes, mount identity, Unix socket support, locking and sync. No fsGroup ownership rewrite is assumed.
* Verify both image digests under `us-central1-docker.pkg.dev/<projectId>/octogee/` and independently review their provenance. The required external `openshell-owner` image must read the single config argument as a strict LifecycleConfig, own its private authoritative log under `/state/evidence`, and call [RunOwner with trusted callbacks and independent placement history](../../docs/openshell-meter.md#trusted-lifecycle-integration). The same-boot recovery command cannot witness new activity and must never be used as this image. The [openshell-meter](../../core/go/cmd/openshell-meter/Dockerfile) image already consumes its config argument. Neither image may execute customer work. Both identities must remain separate from gateways, workers and tenants.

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

## Readiness and withdrawal

A single meter exec probe gates the pod. The owner publishes the socket after validating the journal against the boot log. The meter holds a lock on its dedicated read-only tmpfs directory only after authenticating the owner and acknowledging a valid frame or empty keepalive. The kernel releases the lock at process exit. Disconnection releases it on detection. This measures local intake only. Check the pool receipts and journal depth separately. Require ten seconds of readiness before accepting replacement availability. Keep the previous reviewed chart, values, claims and credentials available for a coordinated Helm rollback. The prior ReplicaSet alone cannot restore a pruned immutable ConfigMap.

NetworkPolicy applies to both containers. The policy name and selector include a release hash so a new release for the same worker does not match a retained grant. Treat the label as a selector only, never as authentication. Kubernetes grants are additive.

1. Under exclusive operator control, suspend GitOps and other writers, stop admissions and reconcile all evidence. Record the exact policy name, UID, resource version, selector and worker before disabling or uninstalling. Revoke the meter credential at the controller after drain. Keep namespace default-deny active.
2. Wait for every matching pod to disappear, including terminating pods and orphaned ReplicaSets. Verify both the worker label and release-specific network selector. Check Helm and the actual Deployments to prove the worker has not been enabled again under any release. If any matching pods, active controllers or competing writers remain, stop and investigate.
3. Re-read the retained policy, compare its identity, owner and entire selector, then remove only that orphan using Kubernetes DELETE preconditions for its UID and resource version. Recheck absence and default denial before releasing exclusive control. Preserve the evidence volumes. Do not reuse the release name or enable a replacement until this cleanup and independent qualification are complete.
