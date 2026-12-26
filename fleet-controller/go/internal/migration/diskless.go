package migration

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errDisklessWriter = errors.New("diskless migration writer changed")

func diskless(r platformstate.GatewayRoot) bool {
	return r.Allocation != nil && r.Allocation.EphemeralHomeGiB != nil
}

// Fleet records node identity asynchronously after the pod claims its home.
// Ownership still requires the exact pod, and exclusion proof remains separate.
var writerProviderID = regexp.MustCompile(`^gce://[a-z][a-z0-9-]+/[a-z][a-z0-9-]+/[a-z][a-z0-9-]+$`)
var writerInstanceID = regexp.MustCompile(`^[1-9][0-9]*$`)

func claimedWriter(r platformstate.GatewayRoot) bool {
	_, excluded := r.EphemeralWriter["exclusion"]
	size := *r.Allocation.EphemeralHomeGiB
	if raw, present := r.EphemeralWriter["node"]; present {
		node, _ := raw.(map[string]any)
		provider, _ := node["providerId"].(string)
		id, _ := node["instanceId"].(string)
		if !writerProviderID.MatchString(provider) || !writerInstanceID.MatchString(id) {
			return false
		}
	}
	uid, _ := r.EphemeralWriter["podUid"].(string)
	name, _ := r.EphemeralWriter["podName"].(string)
	return size >= 1 && size <= 6 && !excluded && strings.TrimSpace(uid) != "" && strings.TrimSpace(name) != ""
}

// CheckDisklessWriter is used for ordinary lease moves only. A lost or
// excluded writer needs durable recovery, never a live rsync from a new pod.
func CheckDisklessWriter(ctx context.Context, tx *platformstate.Store, r platformstate.GatewayRoot) error {
	if !diskless(r) {
		return nil
	}
	if r.GatewayClass != "isolated" || r.DesiredStatus != "running" || !claimedWriter(r) {
		return errDisklessWriter
	}
	rt, err := tx.FleetRegistry.Get(ctx, r.GatewayID)
	if err != nil {
		return err
	}
	if !currentPodTarget(rt) || rt.Release != r.DesiredRelease || rt.VMHome != nil || rt.VMBootRecovery != nil || rt.VMStopOnPark != nil {
		return errDisklessWriter
	}
	return nil
}

// recordedWriter returns the root as it was before its writer was proven gone.
// Only an uncommitted activation may read it, to return the user to the source.
// A live writer is still required for every step towards the target.
func recordedWriter(r *platformstate.GatewayRoot) *platformstate.GatewayRoot {
	if r == nil || !diskless(*r) || r.EphemeralWriter["exclusion"] == nil {
		return r
	}
	root := *r
	root.EphemeralWriter = maps.Clone(r.EphemeralWriter)
	delete(root.EphemeralWriter, "exclusion")
	return &root
}

// DisklessTarget names the pod that holds the only copy of an uncommitted
// activation. The move cannot continue once that pod is gone.
func (s MoveState) DisklessTarget() (surge.SurgePod, bool) {
	if !s.Request.Diskless || s.Request.BuilderLease == "" || s.Operation.Status != "running" || s.Operation.CutoverCommittedAt != nil {
		return surge.SurgePod{}, false
	}
	return surge.SurgePod{UID: retirementText(s.Target.EphemeralWriter, "podUid"), Name: retirementText(s.Target.EphemeralWriter, "podName")}, true
}

func (m *moveSession) lostDisklessTarget() bool {
	_, uncommitted := m.DisklessTarget()
	return m.TargetGone && uncommitted
}

func disklessPin(r platformstate.GatewayRoot) map[string]any {
	return map[string]any{"gatewayId": r.GatewayID, "sizeGiB": float64(*r.Allocation.EphemeralHomeGiB), "writer": r.EphemeralWriter}
}

func matchesDisklessPin(r platformstate.GatewayRoot, pin any) bool {
	if reflect.DeepEqual(pin, disklessPin(r)) {
		return true
	}
	// Only the initial addition of a node binding is allowed. The next step
	// persists it, so changing or removing the node cannot pass a subsequent read.
	if r.EphemeralWriter["node"] == nil {
		return false
	}
	r.EphemeralWriter = maps.Clone(r.EphemeralWriter)
	delete(r.EphemeralWriter, "node")
	return reflect.DeepEqual(pin, disklessPin(r))
}

func validDisklessMove(src, dst platformstate.GatewayRoot, op platformstate.OperationRecord, in HandoffRequest) bool {
	pin, pinned := op.Output["disklessWriter"]
	if !diskless(src) && !diskless(dst) {
		return !pinned && !in.Diskless
	}
	if !in.Diskless || diskless(src) == diskless(dst) || op.Input["source"] != "builder-activation-lease" || op.Input["durableRecovery"] != nil || in.ReturnInstance != "" {
		return false
	}
	r, key, lease, other := dst, "targetPodUid", in.BuilderLease, in.ReturnLease
	if diskless(src) {
		r, key, lease, other = src, "sourcePodUid", in.ReturnLease, in.BuilderLease
	}
	return lease != "" && other == "" && lease == r.Allocation.LeaseID && claimedWriter(r) && (op.Status == "pending" || op.Status == "running" && op.Output[key] == r.EphemeralWriter["podUid"] && matchesDisklessPin(r, pin))
}

func (m *moveSession) disklessPod() (platformstate.GatewayRoot, surge.SurgePod) {
	if m.Request.ReturnLease != "" {
		return m.MoveState.Source, m.SharedMove.Source
	}
	return m.MoveState.Target, m.SharedMove.Target
}

func verifiedDisklessCutover(op platformstate.OperationRecord) bool {
	n := len(op.Steps)
	if n < 4 {
		return false
	}
	for i, name := range []string{flushStep, finalStep, verifyDisklessStep, cutoverDisklessStep} {
		st, _ := op.Steps[n-4+i].(map[string]any)
		status := "done"
		if i == 3 {
			status = "running"
		}
		if st["name"] != name || st["status"] != status {
			return false
		}
	}
	return true
}

// CheckExcludedActivation matches the pre-exclusion identity and the original
// delivery receipt. It is only for a terminal failure, never for a live move.
func CheckExcludedActivation(ctx context.Context, tx *platformstate.Store, r platformstate.GatewayRoot, op platformstate.OperationRecord, in HandoffRequest) error {
	if r.EphemeralWriter["exclusion"] == nil || r.GatewayID != in.To || in.BuilderLease == "" || op.CutoverCommittedAt == nil {
		return errDisklessWriter
	}
	r.EphemeralWriter = maps.Clone(r.EphemeralWriter)
	delete(r.EphemeralWriter, "exclusion")
	if !validDisklessMove(platformstate.GatewayRoot{}, r, op, in) {
		return errDisklessWriter
	}
	m := moveSession{MoveState: MoveState{Operation: op, Request: in}}
	if !reflect.DeepEqual(m.handoff(), op.SchedulerHandoff) {
		return errDisklessWriter
	}
	return VerifyBuilderDelivery(ctx, tx, op, in, retirementText(r.EphemeralWriter, "podUid"))
}

func verifyDisklessReturnRollback(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, op *platformstate.OperationRecord, uid, slug string) error {
	if op == nil || !diskless(root) || !claimedWriter(root) || !matchesDisklessPin(root, op.Output["disklessWriter"]) ||
		op.Output["sourcePodUid"] != root.EphemeralWriter["podUid"] || op.Output["returnInstance"] != nil ||
		op.CancelledByDeletionID != nil || op.RestoreRuntimeRecovery != nil || op.SourceRecoveryRequestedAt != nil ||
		op.SourceRecoveryRequestedBy != nil || len(op.NativeReturnSourceRecoveryReceipts) != 0 ||
		op.Attempts != nil && *op.Attempts != 0 || op.SourceRecoverySupersededBy != nil || op.StallPark != nil || op.ForceDrainRequest != nil || op.LastResumedAt != nil ||
		len(op.AttemptHistory) != 0 || len(op.Steps) != 6 || op.FirstStartedAt == nil || op.StartedAt == nil || *op.StartedAt != *op.FirstStartedAt {
		return errDisklessWriter
	}
	in := HandoffRequest{OperationID: op.ID, MigrationID: "mig-" + op.ID, UID: uid, Slug: slug,
		From: root.GatewayID, To: retirementText(op.Input, "toGatewayId"), ClaimStartedAt: *op.StartedAt}
	if !releasedRollback(op, in, "builder-activation-lease") || !earlyRollbackSteps(op) {
		return errors.New("diskless return rollback not proven")
	}
	return verifyRollbackTransfers(ctx, tx, op, in)
}

// VerifyDisklessReturnRollback proves the exact pre-flush rollback for which
// the operator may retry. The source must still be the writer that resumed.
func VerifyDisklessReturnRollback(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, op *platformstate.OperationRecord, uid, slug string) error {
	return verifyDisklessReturnRollback(ctx, tx, root, op, uid, slug)
}

// VerifyExcludedDisklessReturnRollback proves that a failed live return rolled
// back cleanly on the exact writer pod that was later excluded, authorizing
// durable recovery to archive its receipts and reuse the canonical return ID.
func VerifyExcludedDisklessReturnRollback(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, op *platformstate.OperationRecord, uid, slug string) error {
	if root.EphemeralWriter["exclusion"] == nil {
		return errDisklessWriter
	}
	root.EphemeralWriter = maps.Clone(root.EphemeralWriter)
	delete(root.EphemeralWriter, "exclusion")
	return verifyDisklessReturnRollback(ctx, tx, root, op, uid, slug)
}
