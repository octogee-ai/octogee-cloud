# OpenShell qualification records

This is a review checklist for operators. Keep TEST builds and deployments paused until explicitly authorized. Keep Shared execution, process tools and billing disabled. The [worker candidate](openshell-worker-image.md) requires separate release approval. Neither an offline check nor a matching set of hashes grants that approval.

## Collect one record per run

Retain original, access-controlled artifacts outside Git. Use a new private directory per run. Do not mix retries, revisions, projects, workers or boot identities. Record the operator, independent reviewer, time range, change approval, workflow URLs, observed project and zone, exact image IDs and digests, effective policy hash and rollback owner in the operations journal. Obtain deployed revisions from the target. Keep credentials, raw private configuration, commands and user content out of the packet. Use only disposable identities. Reject ambiguous inputs, duplicate JSON keys, untrusted exports or files changing during review.

The [offline indexer](../scripts/ops/index-openshell-evidence.mjs) reads three regular JSON files from a trusted local directory, each at most 4 MiB. Use Node 24, UTF-8, UTC timestamps ending in Z and plain decimal integers for counts, ordinals and milliseconds. Keep inputs immutable through review. The indexer checks file identity and change times again before output. For either run, include these keys in `observed.json`.

| Field | Source |
| --- | --- |
| environment | Exact string `test` after checking project and cluster |
| productSha, cloudSha | Full lowercase Git revisions of the deployed product and platform |
| gatewayId | Actual disposable gateway ID |

Run one command from the Cloud checkout after collecting evidence. Each prints only the run kind, review requirement, SHA-256 of each original file and, for an empty workspace, allocation milliseconds. Keep the index and files together. Exit 1 means stop and reconcile the source artifacts. Never edit an input to force a match.

```sh
node scripts/ops/index-openshell-evidence.mjs builder "$BUILDER_DIR"
node scripts/ops/index-openshell-evidence.mjs shared-empty "$SHARED_DIR"
```

A matching index establishes internal consistency only. An independent reviewer must compare each hash to its original authenticated source and link the evidence to the approved change. The index cannot authenticate who produced a file, prove isolation or replace a Helm qualification receipt.

## Disposable Builder

1. Review [fresh acceptance](openshell.md#builder-supervisor-transport) including stop/start, image identity, actual sandbox cleanup, metadata firewall and resource limits. Verify enrollment and the deployed agent policy on the selected gateway. Check that an unselected gateway stays unchanged.
2. Record `sandboxImage` with digest and `qualifiedDesktopImage` in `observed.json`. Pass that exact file to the [canary tool](openshell.md#sandbox-image-pipeline-and-canary-qualification-cli) as the observed target. Preserve its live `receipt.json` byte for byte. Review each PT-1 through PT-9 result and all four layers. Record a successful normal agent task and recovery after restart.
3. Withdraw the canary. Record the broker's matching disabled bundle, retain the inventory and collect `withdrawal.json` after the receipt. Include `gatewayId`, UTC `timestamp`, `qualificationReceiptSha256` of the exact receipt bytes, sanitized `openclawConfig` containing the relevant plugin, agent and tool settings, and an integer count in `activeSandboxContainers` or an inventory array in `sliceContainers`. A numeric inventory is invalid. Verify both tool denials, plugin removal and zero residue. A missing observation keeps the run open.

## Empty Shared workspace

Use a single disposable owner with exactly one confirmed placement in the report window. Keep its worker separate from the gateway. Follow the [provisioning gates](openshell-test-infrastructure.md#provisioning-gates), [fleet lifecycle](openshell-fleet.md) and [maintenance procedure](openshell-maintenance-verifier.md).

1. From the operator's independent placement and verifier records add `tenantId`, `builderId`, `placementId`, `workerId`, `realm`, `workspaceId`, `workspaceName`, `epoch`, `removalGeneration` and `receiptId` to `observed.json`. An omitted removal generation means zero. Use exact JSON integers within JavaScript's safe range.
2. Save the authenticated post-verification `/v1/inspect` response in `inspection.json`. Check the independently fenced disk, realm marker, complete inventory, receipt and owner history. The verifier establishes logical absence on the inspected backend. Physical erasure requires separate evidence.
3. Save a tenant-scoped `/v1/report` response covering the entire placement in `report.json`. Round a fractional removal time up when choosing the query end in milliseconds. Allocation must equal removal minus confirmation after truncating each boundary to Unix milliseconds. Require a positive interval, no pending facts or sessions, and zero running, session and Builder milliseconds. Separately reconcile post-receipt events, denied actions and any missing source data. A zero usage report alone cannot establish that no commands ran.

## Separate release decisions

| Claim under review | Additional evidence required |
| --- | --- |
| Hosted Builder sandbox | Accepted image and reviewed live policy, receipt, withdrawal and unaffected control gateway |
| Shared workspace lifecycle | Separate runs for renewal, expiry, controller restart, failed placement, move, sleep/wake, drain, retirement and account erasure. Confirm fencing until independent cleanup and capacity recovery on replay |
| Shared capacity | Measure CPU, memory, tasks, slots, disk and inodes under load. Record actual enforcement, noisy-neighbor effects, peak usage, latency, retry behavior and cleanup reserve |
| Hosted tenant separation | Independent review of identities, assignment, storage and network boundaries on the actual backend. An empty workspace run supports no command-execution claim |
| Per-Builder duration | A separately qualified trusted source, independent time evidence and comparison of start, pause, resume, overlap, restart, gap, duplicate and correction cases. Sum the union of active intervals per Builder in milliseconds before converting to seconds |

Record missing or disputed evidence as unresolved. Retain prior revisions and rerun affected runs after an image, policy, topology or identity change. No result in this procedure enables billing, Shared execution or production rollout.
