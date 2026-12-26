# Independent workspace cleanup verification

The [one-shot verifier](../desktop/image/openshell-worker/qualification/cleanup_verifier.py) is for a dedicated TEST maintenance host and the empty-workspace driver only. It can release real capacity. Do not run during the deployment hold. No controller or worker can invoke this tool or obtain its verifier identity. The verifier does not run on a Shared gateway.

## Prerequisites

1. Drain the whole worker and fence further assignments, including queued calls and old controllers. Reconcile each removal and every earlier generation. Finish forwarding committed observations. Resolve disputed evidence independently. Keep the realm out of service and stop if any external workload, artifact, backup, mount or side volume is unaccounted for.
2. Stop the worker, withdraw all dispatch routes and independently verify no writers remain. Attach its exact original state disk exclusively to a clean, dedicated maintenance host. Verify project, zone, disk ID, UUID, device and attachment independently of files on disk. Follow the [binding requirements](openshell-worker-image.md#prepare-the-state-volume-offline) without formatting or rebinding. Never use a copy. This path assumes a trusted Linux kernel, one trusted operator and an exclusive maintenance fence through completion. Local locks alone cannot establish remote quiescence.
3. Use the reviewed controller revision and independent verifier mTLS identity. The maintenance host must already have private, authenticated access to the fixed TEST pool DNS name. The default worker firewall does not supply this route. Do not relax it. If the maintenance route or disk isolation is unavailable, leave the affected capacity reserved.
4. On the clean host install the reviewed worker source tree and pinned Python environment including generated protobuf modules. Never import modules from the inspected disk. Reserve UID and GID 59243 solely for the verifier on this separate host with no worker processes. Provide a private read-only volatile `/run/openshell-verifier` containing the pinned pool CA `ca.crt`, verifier `tls.crt` and `tls.key`, and a trusted `binding.json` from the independent maintenance record. Set `disk` to the exact five-field disk identity object (project, worker, realm, stateUUID and stateDiskID as strings), `sentinelName` and `sentinelId` to the independent marker pins, and `serverSHA256` to the pool server leaf DER SHA-256 in lowercase hex. Never mount these credentials on a worker.

## One placement at a time

Before first submission, independently reconcile the removal and record the exact placement ID, placement epoch, removal generation and unmodified `removedAt` string from the authenticated inspection in the operator journal. An omitted `removalGeneration` means zero. Use decimal integers. Run with the private interpreter and a bounded supervisor deadline. Keep those four inputs unchanged across retries, including after a timeout or lost response. Never refresh them automatically. A changed removal requires a new independent reconciliation and journal entry. Retain the returned receipt ID.

```sh
timeout 90s /opt/maintenance/bin/python3 -IB desktop/image/openshell-worker/qualification/cleanup_verifier.py "$PLACEMENT_ID" "$EPOCH" "$REMOVAL_GENERATION" "$REMOVED_AT"
```

The verifier locks both data and realm directories through submission. It checks the binding, marker, SQLite integrity, logical inventory and directory contents twice across authenticated inspections. Only the two permanent memberless workspaces may remain. Provider removal alone is insufficient. The controller checks the same epoch, workspace, removal generation, timestamp and later usage before accepting a receipt. A lost response can be reconciled against the same ID. On failure keep the fence, inspect the original disk and controller status, and resolve any new removal generation before retrying. Never edit inventory to make a check pass.

This verifies logical removal in an evacuated workspace-only realm. It does not attest physical media sanitization, erasure of backups, hosted isolation, or cleanup of a compute backend. The real disk, credential separation, attachment fence and private verifier route need independent live qualification before use.
