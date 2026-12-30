package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

type deletionClaim struct {
	job          *platformstate.UserDeletionJob
	owner        *platformstate.PlatformUserRecord
	returnDigest string
}

var errDeletionChanged = errors.New("account deletion authority changed")

func deletionChanged(check string) error {
	return fmt.Errorf("%w (%s)", errDeletionChanged, check)
}

func checkDeletionClaim(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, now int64) (*platformstate.UserDeletionJob, error) {
	claim, err := readDeletionClaim(ctx, tx, op, now)
	if err != nil {
		return nil, err
	}
	return claim.job, nil
}

func readDeletionClaim(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, now int64) (*deletionClaim, error) {
	uid, id := textField(op.Input, "uid"), textField(op.Input, "deletionId")
	current, err := tx.Journal.GetOperation(ctx, op.ID)
	if err != nil {
		return nil, err
	}
	if uid == "" || id == "" || current == nil || current.Revision != op.Revision || current.Kind != op.Kind || current.Status != op.Status || current.CancellationRequestedAt != nil || current.Input["uid"] != uid || current.Input["deletionId"] != id || (current.InputUID != nil && *current.InputUID != uid) {
		return nil, deletionChanged("operation")
	}
	j, err := tx.Jobs.GetDeletion(ctx, id)
	if err != nil {
		return nil, err
	}
	if j == nil || j.Version != 1 || value(j.UID) != uid || j.SuspensionOperationID == nil || j.ErasureOperationID == nil || *j.SuspensionOperationID == *j.ErasureOperationID {
		return nil, deletionChanged("deletion job")
	}
	suspension := current
	switch op.Kind {
	case "suspend-user":
		if *j.SuspensionOperationID != op.ID || j.Status != "suspension_pending" && j.Status != "suspending" {
			return nil, deletionChanged("suspension state")
		}
	case "erase-user":
		if *j.ErasureOperationID != op.ID || j.Status != "hibernating" || j.SuspendedAt == nil || j.EraseAfter > now || j.EraseAfter < j.RequestedAt || j.CleanupContext == nil {
			return nil, deletionChanged("erasure state")
		}
		suspension, err = tx.Journal.GetOperation(ctx, *j.SuspensionOperationID)
		if err != nil {
			return nil, err
		}
		if suspension == nil || suspension.Status != "succeeded" || suspension.Kind != "suspend-user" || suspension.Input["uid"] != uid || suspension.Input["deletionId"] != id {
			return nil, deletionChanged("completed suspension")
		}
	default:
		return nil, deletionChanged("operation kind")
	}
	if j.CleanupContext != nil && (j.CleanupContext["uid"] != uid || j.CleanupContext["slug"] != value(j.Slug) || (j.CleanupContext["currentGatewayId"] != nil && textField(j.CleanupContext, "currentGatewayId") != value(j.CurrentGatewayID))) {
		return nil, deletionChanged("cleanup scope")
	}
	u, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if u == nil || value(u.Slug) != value(j.Slug) || u.Gateway != nil || u.AccountLifecycle == nil {
		return nil, deletionChanged("account")
	}
	l, f := u.AccountLifecycle, u.Fences
	if l.DeletionID != id || l.EraseAfter == nil || *l.EraseAfter != j.EraseAfter || (l.Status != "deletion_scheduled" && !(op.Kind == "erase-user" && l.Status == "erasing")) {
		return nil, deletionChanged("account lifecycle")
	}
	if f.RestoreFence != nil || f.ComputerRecovery != nil || f.RuntimeResetPending() || f.Migration != nil {
		return nil, deletionChanged("account fences")
	}
	// A completed return is evidence of a past handoff, never authority
	// to remove a VM. Pin its exact scope when suspension starts, then
	// require the live receipt AND its journal on every subsequent check.
	claim := &deletionClaim{job: j, owner: u}
	r, pinned := f.PendingNativeSchedulerRetirement, suspension.Output["nativeSchedulerRetirementDigest"]
	if r != nil || pinned != nil {
		first := op.Kind == "suspend-user" && current.Status == "pending" && j.Status == "suspension_pending" && pinned == nil
		// Scheduling admits the owner or an administrator and records one
		// requester on the job and both operations.
		requester := value(j.RequestedBy)
		if requester == "" || value(current.CreatedBy) != requester || value(suspension.CreatedBy) != requester {
			return nil, deletionChanged("requester")
		}
		if r == nil || value(current.InputUID) != uid || value(suspension.InputUID) != uid ||
			j.RequestedAt <= 0 || number(r["completedAt"]) > j.RequestedAt {
			return nil, deletionChanged("scheduler return")
		}
		confirmed, err := adminapi.ConfirmedSchedulerRetirement(ctx, tx, *u)
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(r)
		if err != nil {
			return nil, err
		}
		claim.returnDigest = contentDigest(data)
		if !confirmed || !first && pinned != claim.returnDigest {
			return nil, deletionChanged("scheduler return proof")
		}
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	if len(assignments) > 0 {
		return nil, deletionChanged("gateway assignment")
	}
	return claim, nil
}

func untouchedOperatorMove(op platformstate.OperationRecord) bool {
	return op.Status == "pending" && op.CompletedAt == nil && op.CancelledByDeletionID == nil && unstartedOperatorMove(op)
}

func unstartedOperatorMove(op platformstate.OperationRecord) bool {
	return op.Kind == "migrate-user" && op.Input["source"] == "operator-isolated-gateway" &&
		len(op.Input) == 5 && value(op.InputUID) != "" && op.Input["uid"] == value(op.InputUID) &&
		value(op.GatewayID) != "" && op.Input["toGatewayId"] == value(op.GatewayID) &&
		strings.HasPrefix(textField(op.Input, "fromGatewayId"), "shared-") && textField(op.Input, "userSlug") != "" &&
		hasNoMoveExecution(op)
}

func hasNoMoveExecution(op platformstate.OperationRecord) bool {
	return op.StartedAt == nil && op.FirstStartedAt == nil && op.LastResumedAt == nil &&
		(op.Attempts == nil || *op.Attempts == 0) && (op.ResumeCount == nil || *op.ResumeCount == 0) &&
		len(op.Steps) == 0 && len(op.AttemptHistory) == 0 && len(op.Progress) == 0 && len(op.Output) == 0 &&
		op.CancellationRequestedAt == nil && op.RetryRequestedAt == nil &&
		op.SupersededBy == nil && op.StallPark == nil && op.UserMigrationV2 == nil && op.SourceTransferExecution == nil &&
		op.SchedulerHandoff == nil && op.SchedulerHandoffLost == nil && op.CutoverCommittedAt == nil &&
		op.RestoreAttempt == nil && op.RestoreRuntimeRecovery == nil && op.SourceRuntimeRecovery == nil && !op.MigrationCancellationDeferred()
}

func originalMoveTarget(root *platformstate.GatewayRoot, op platformstate.OperationRecord) bool {
	return root != nil && root.LiveRelease == nil && untouchedOperatorMove(op) && originalOperatorTarget(*root, op)
}

func originalOperatorTarget(root platformstate.GatewayRoot, op platformstate.OperationRecord) bool {
	return root.GatewayID == value(op.GatewayID) &&
		root.CreatedAt == op.CreatedAt && root.CreatedBy == value(op.CreatedBy) && root.GatewayClass == "isolated" &&
		root.LatestRelease == 1 && root.DesiredRelease == 1 &&
		root.RuntimeRestartFence == nil && root.RetirementClaim == nil && value(root.OwnerUID) == value(op.InputUID) &&
		value(root.BuilderSlug) == op.Input["userSlug"] && root.Allocation != nil && root.Allocation.Generation == 1 &&
		root.Allocation.ClaimedByUID == value(op.InputUID) && strings.HasPrefix(root.Allocation.LeaseID, "operator-")
}

// Run inside the suspension transaction, after the deletion, user, fences and
// detached source have been proved and before cancelling any journal entry.
func checkFirstBootCancellation(ctx context.Context, tx *platformstate.Store, j *platformstate.UserDeletionJob) error {
	moves, err := tx.Journal.ListOperationsForUID(ctx, *j.UID, "migrate-user", []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, move := range moves {
		if move.Input["source"] != "operator-isolated-gateway" || move.Input["awaitGuestRelease"] != nil {
			continue
		}
		root, err := tx.Gateways.GetRoot(ctx, value(move.GatewayID))
		if err != nil {
			return err
		}
		if len(moves) != 1 || move.CreatedAt > j.RequestedAt || move.Input["fromGatewayId"] != value(j.CurrentGatewayID) ||
			move.Input["userSlug"] != value(j.Slug) || !originalMoveTarget(root, move) ||
			root.DesiredStatus != "paused" && root.DesiredStatus != "running" {
			return errDeletionChanged
		}
		u, err := tx.Users.Get(ctx, *j.UID)
		if err != nil {
			return err
		}
		if u == nil || u.OpenClaw.ManagedBy != "operator" {
			return errDeletionChanged
		}
		if err := adminapi.RetirementUnoccupied(ctx, tx, root.GatewayID, move.ID); err != nil {
			return err
		}
	}
	return nil
}

func deletionFence(j *platformstate.UserDeletionJob) *platformstate.UserDeletionJobFence {
	return &platformstate.UserDeletionJobFence{Revision: j.Revision, Statuses: []string{j.Status}}
}

func (d *deploymentReconciler) userErasure(ctx context.Context, op platformstate.OperationRecord) error {
	now := d.now().UnixMilli()
	if op.Status == "pending" {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.claim-deletion"}, func(tx *platformstate.Store) error {
			claim, err := readDeletionClaim(ctx, tx, op, now)
			if err != nil {
				return err
			}
			j := claim.job
			patch := map[string]any{"status": "running", "startedAt": now, "firstStartedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear}
			if op.Kind == "suspend-user" {
				if claim.returnDigest != "" && j.Status == "suspension_pending" {
					out := map[string]any{}
					maps.Copy(out, op.Output)
					out["nativeSchedulerRetirementDigest"] = claim.returnDigest
					patch["output"] = out
				}
				if err := checkFirstBootCancellation(ctx, tx, j); err != nil {
					return err
				}
				if err := tx.SuspendPlatformAccess(ctx, *j.UID, j.DeletionID, now); err != nil {
					return err
				}
				if err := tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"status": "suspending", "updatedAt": now}, deletionFence(j)); err != nil {
					return err
				}
			}
			return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
		})
	}
	if op.Status != "running" || op.StartedAt == nil {
		return errDeletionChanged
	}
	j, err := checkDeletionClaim(ctx, d.store, op, now)
	if err != nil {
		return err
	}
	if op.Kind == "suspend-user" {
		return d.suspendAccount(ctx, op, j)
	}
	return d.eraseAccount(ctx, op, j)
}

func (d *deploymentReconciler) suspendAccount(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) error {
	if j.CleanupContext == nil {
		cleanup, err := d.userCleanupContext(ctx, *j)
		if err != nil {
			return err
		}
		if cleanup["uid"] != *j.UID || cleanup["slug"] != value(j.Slug) {
			return errDeletionChanged
		}
		return d.store.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"cleanupContext": cleanup, "updatedAt": d.now().UnixMilli()}, deletionFence(j))
	}
	if err := d.blockUserSignIn(ctx, *j); err != nil {
		return err
	}
	if err := d.revokeUserCredentials(ctx, *j); err != nil {
		return err
	}
	status := "skipped"
	if gateway := value(j.CurrentGatewayID); gateway != "" {
		status = "done"
		if !hasUnmount(op.Steps) && !hasSuspendedWriter(op.Steps, gateway) {
			if _, err := checkDeletionClaim(ctx, d.store, op, d.now().UnixMilli()); err != nil {
				return err
			}
			computer, err := d.closingComputer(ctx, gateway)
			if err != nil {
				return err
			}
			if computer != nil {
				stopped, err := d.stopClosingComputer(ctx, op, *computer)
				if err != nil || !stopped {
					return err
				}
				now := d.now().UnixMilli()
				if computer.live.VM == nil {
					return d.store.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": []any{map[string]any{"name": "unmount-gateway", "status": status}}, "lastProgressAt": now}, opFence(op))
				}
				return d.store.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": []any{map[string]any{"name": loops.SuspendedWriterStep, "status": "done", "gatewayId": gateway, "instanceId": computer.live.VM["instanceId"], "requestedAt": now}}, "lastProgressAt": now}, opFence(op))
			}
			retired, err := d.retiredMount(ctx, gateway)
			if err != nil {
				return err
			}
			sleeping, err := d.isGatewaySleeping(ctx, gateway)
			if err != nil {
				return err
			}
			pod, err := d.closingPod(ctx, gateway, *j.UID)
			if err != nil {
				return err
			}
			if !retired && !sleeping && !pod {
				if err := d.unmountUser(ctx, gateway, op.ID, value(j.Slug)); err != nil {
					return d.confirmReturnedEviction(ctx, op, j, err)
				}
			}
			return d.store.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": []any{map[string]any{"name": "unmount-gateway", "status": status}}, "lastProgressAt": d.now().UnixMilli()}, opFence(op))
		}
	}
	ready, err := d.retireAccountGateways(ctx, op, j)
	if err != nil || !ready {
		return err
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.hibernate"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		live, err := checkDeletionClaim(ctx, tx, op, now)
		if err != nil {
			return err
		}
		if live.Revision != j.Revision {
			return errDeletionChanged
		}
		if err := tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"status": "hibernating", "suspendedAt": now, "updatedAt": now}, deletionFence(j)); err != nil {
			return err
		}
		steps := []any{map[string]any{"name": "unmount-gateway", "status": status}}
		if hasSuspendedWriter(op.Steps, value(j.CurrentGatewayID)) {
			steps = op.Steps
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": now, "steps": steps}, opFence(op))
	})
}

// Scheduling a deletion removes the assignment, so a drain can retire the
// Shared gateway before suspension asks it to unmount the user.
func (d *deploymentReconciler) retiredMount(ctx context.Context, id string) (bool, error) {
	if !convergence.IsSharedPoolSlotID(id) {
		// The retirement of the owner's own gateway is confirmed before the
		// suspension finishes.
		root, err := d.store.Gateways.GetRoot(ctx, id)
		return root != nil && root.GatewayClass == "isolated" && root.DesiredStatus == "retired", err
	}
	return (&storeErasure{d: d}).retiredShared(ctx, id)
}

func hasUnmount(steps []any) bool {
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		if step["name"] == "unmount-gateway" && step["status"] == "done" {
			return true
		}
	}
	return false
}

func (d *deploymentReconciler) retireAccountGateways(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) (bool, error) {
	uid := *j.UID
	roots, err := d.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid})
	if err != nil {
		return false, err
	}
	owner, err := d.store.Users.Get(ctx, uid)
	if err != nil {
		return false, err
	}
	if owner == nil {
		return false, errDeletionChanged
	}
	home := textField(owner.Home.Computer, "gatewayId")
	if a := owner.Home.HomeArchive; a != nil {
		switch a["phase"] {
		case "archived":
			if home != "" {
				return false, errDeletionChanged
			}
			home = textField(a, "gatewayId")
		case "restored":
			if home != "" && home != a["targetGatewayId"] {
				return false, errDeletionChanged
			}
		default:
			return false, errDeletionChanged
		}
	}
	proofs := j.RetiredGatewayProofs
	if proofs == nil {
		proofs = map[string]map[string]any{}
	}
	for _, root := range roots {
		id := root.GatewayID
		if op.Kind == "suspend-user" {
			computer, err := d.closingComputer(ctx, id)
			if err != nil {
				return false, err
			}
			if computer != nil {
				if stopped, err := d.stopClosingComputer(ctx, op, *computer); err != nil || !stopped {
					return false, err
				}
			}
		}
		ready, err := d.retireOwnedGateway(ctx, op, uid, id)
		if err != nil || !ready {
			return false, err
		}
		prior, err := d.store.Journal.GetOperation(ctx, textField(root.RetirementClaim, "operationId"))
		if err != nil {
			return false, err
		}
		if prior == nil || !matchesRetirement(&root, *prior) || prior.CompletedAt == nil || prior.Status != "succeeded" {
			return false, errDeletionChanged
		}
		runtime := "cluster"
		switch {
		case home == id:
			runtime = "gce-vm"
		case nestedMap(prior.Output, "replacedComputer") != nil:
			runtime = replacedVM
		}
		if proof := proofs[id]; proof != nil {
			if proof["operationId"] != prior.ID || number(proof["version"]) != int64(*root.RetirementVersion) || proof["runtime"] != runtime || number(proof["completedAt"]) != *prior.CompletedAt {
				return false, errDeletionChanged
			}
			continue
		}
		proofs[id] = map[string]any{"gatewayId": id, "operationId": prior.ID, "version": *root.RetirementVersion, "completedAt": *prior.CompletedAt, "runtime": runtime}
		return false, d.store.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"retiredGatewayProofs": proofs, "updatedAt": d.now().UnixMilli()}, deletionFence(j))
	}
	if home != "" && proofs[home] == nil {
		proof, err := d.sweptBuilderProof(ctx, uid, value(j.Slug), home)
		if err != nil {
			return false, err
		}
		proofs[home] = proof
		return false, d.store.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"retiredGatewayProofs": proofs, "updatedAt": d.now().UnixMilli()}, deletionFence(j))
	}
	if home == "" {
		_, err := d.homeWithoutComputer(ctx, owner, proofs)
		return err == nil, err
	}
	if proofs[home]["runtime"] != "gce-vm" {
		return false, errDeletionChanged
	}
	return true, nil
}

// Placement deletes a Builder root once its retirement succeeds, while the
// owner keeps the parked computer. The retirement journal then remains the
// only evidence that the gateway of that computer stopped.
func (d *deploymentReconciler) sweptBuilderProof(ctx context.Context, uid, slug, id string) (map[string]any, error) {
	var proof map[string]any
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.swept-builder-proof", ReadOnly: true}, func(tx *platformstate.Store) error {
		proof = nil
		root, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		if root != nil || rt != nil {
			return deletionChanged("retired Builder still registered")
		}
		retired, err := tx.Journal.ListLegacyBuilderRetirements(ctx, uid)
		if err != nil {
			return err
		}
		for _, op := range retired {
			if textField(op.Input, "gatewayId") != id {
				continue
			}
			version := number(op.Input["retirementClaimVersion"])
			if proof != nil || slug == "" || value(op.GatewayID) != id || op.Input["uid"] != uid || op.Input["userSlug"] != slug || version <= 0 ||
				op.CreatedAt <= 0 || op.CompletedAt == nil || *op.CompletedAt < op.CreatedAt || op.SupersededBy != nil || op.RolledBack != nil && *op.RolledBack {
				return deletionChanged("retired Builder proof")
			}
			proof = map[string]any{"gatewayId": id, "operationId": op.ID, "version": version, "completedAt": *op.CompletedAt, "runtime": "gce-vm"}
		}
		if proof == nil {
			return deletionChanged("retired Builder proof")
		}
		return adminapi.RetirementUnoccupied(ctx, tx, id, textField(proof, "operationId"))
	})
	return proof, err
}

func (d *deploymentReconciler) beginErasure(ctx context.Context, op platformstate.OperationRecord) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.begin-erasure"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		j, err := checkDeletionClaim(ctx, tx, op, now)
		if err != nil {
			return err
		}
		u, err := tx.Users.Get(ctx, *j.UID)
		if err != nil {
			return err
		}
		if u == nil || u.AccountLifecycle == nil {
			return errDeletionChanged
		}
		var created, class any
		account, err := tx.UserAccounts.Get(ctx, *j.UID)
		if err != nil {
			return err
		}
		if account != nil {
			created = time.UnixMilli(account.CreatedAt).UTC().Format("2006-01")
		}
		if id := value(j.CurrentGatewayID); id != "" {
			root, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			if root != nil && (root.GatewayClass == "shared" || root.GatewayClass == "isolated") {
				class = root.GatewayClass
			}
		}
		l := u.AccountLifecycle
		if l.Status != "erasing" {
			if l.SuspendedAt == nil {
				return errDeletionChanged
			}
			if err := tx.Users.Patch(ctx, *j.UID, map[string]any{"accountLifecycle": map[string]any{"status": "erasing", "deletionId": j.DeletionID, "suspendedAt": *l.SuspendedAt, "eraseAfter": j.EraseAfter}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
				return err
			}
		}
		if j.ArchiveID != nil {
			return nil
		}
		env := "unknown"
		if project := d.env["GOOGLE_CLOUD_PROJECT"]; strings.HasSuffix(project, "-test") {
			env = "test"
		} else if project != "" {
			env = "prod"
		}
		archive, err := tx.Jobs.CreateArchive(ctx, now, map[string]any{"schemaVersion": 1, "accountCreatedMonth": created, "deletionRequestedMonth": time.UnixMilli(j.RequestedAt).UTC().Format("2006-01"), "gatewayClass": class, "environment": env, "totals": map[string]any{"costUsd": 0, "totalTokens": 0, "requestCount": 0}, "models": []any{}})
		if err != nil {
			return err
		}
		return tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"archiveId": archive, "updatedAt": now}, deletionFence(j))
	})
}

func (d *deploymentReconciler) eraseAccount(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) error {
	// Reject contradictory captures before retiring gateways or erasing stores.
	// The external purge and final verification recheck the live snapshot.
	if cleaner, err := d.openShellCleaner(); err != nil {
		return err
	} else if cleaner != nil {
		c, err := readCleanup(*j)
		if err != nil {
			return err
		}
		if _, err := cleanupAgentIDs(c); err != nil {
			return err
		}
	}
	if _, err := d.checkFleetErasure(ctx, j); err != nil {
		return err
	}
	ready, err := d.retireAccountGateways(ctx, op, j)
	if err != nil || !ready {
		return err
	}
	if err := d.beginErasure(ctx, op); err != nil {
		return err
	}
	check := func() error {
		live, err := checkDeletionClaim(ctx, d.store, op, d.now().UnixMilli())
		if err != nil {
			return err
		}
		if value(live.ArchiveID) == "" {
			return errDeletionChanged
		}
		j = live
		ok, err := d.store.ArtifactWorkersDrained(ctx, *j.UID)
		if err != nil {
			return err
		}
		if !ok {
			return errArtifactWorkersDraining
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	for id, proof := range j.RetiredGatewayProofs {
		if proof["runtime"] == replacedVM {
			if done, err := d.eraseRetiredVM(ctx, op, *j.UID, id); err != nil || !done {
				return err
			}
		}
	}
	for id, proof := range j.RetiredGatewayProofs {
		switch proof["runtime"] {
		case "gce-vm":
			done, err := d.eraseRetiredVM(ctx, op, *j.UID, id)
			if err != nil || !done {
				return err
			}
		case "cluster":
			if err := d.cleanupSleepSnapshot(ctx, id); err != nil {
				return err
			}
		case replacedVM:
		default:
			return errDeletionChanged
		}
	}
	if err := d.eraseHomeWithoutComputer(ctx, op); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := d.eraseAgentStores(ctx, op, *j); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	fresh, err := d.userCleanupContext(ctx, *j)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(j.CleanupContext, fresh) {
		return d.store.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"cleanupContext": fresh, "updatedAt": d.now().UnixMilli()}, deletionFence(j))
	}
	if err := d.eraseUserExternal(ctx, *j); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return d.completeErasure(ctx, op, j)
}

// completeErasure logs the chat accounts in doubt before it stores the receipt,
// because no retry checks this account again after that. A retry before it can
// log them twice, so only the receipt counts them.
func (d *deploymentReconciler) completeErasure(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) error {
	doubt, err := d.verifyUserExternal(ctx, *j)
	if err != nil {
		return err
	}
	for id, name := range doubt {
		slog.ErrorContext(ctx, "erasure left a chat account that is not proven to belong to the erased account", "deletionId", j.DeletionID, "username", name, "chatUserId", id)
	}
	if err := d.finishErasure(ctx, op, j); err != nil {
		return err
	}
	for range doubt {
		d.metrics.RecordErasureAgentInDoubt()
	}
	return nil
}

func removeRetiredRoots(ctx context.Context, tx *platformstate.Store, j *platformstate.UserDeletionJob) error {
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: *j.UID})
	if err != nil {
		return err
	}
	for _, root := range roots {
		id := root.GatewayID
		proof := j.RetiredGatewayProofs[id]
		if root.GatewayClass != "isolated" || value(root.OwnerUID) != *j.UID || proof["gatewayId"] != id || root.RetirementVersion == nil || number(proof["version"]) != int64(*root.RetirementVersion) {
			return errDeletionChanged
		}
		prior, err := tx.Journal.GetOperation(ctx, textField(proof, "operationId"))
		if err != nil {
			return err
		}
		if prior == nil || prior.Kind != "retire-gateway" || prior.Input["gatewayId"] != id || prior.Status != "succeeded" || prior.CompletedAt == nil || number(proof["completedAt"]) != *prior.CompletedAt || !matchesRetirement(&root, *prior) {
			return errDeletionChanged
		}
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		assignments, err := tx.Gateways.ListAssignments(ctx, id, 1)
		if err != nil {
			return err
		}
		if rt != nil || len(assignments) > 0 {
			return errDeletionChanged
		}
	}
	for _, root := range roots {
		id := root.GatewayID
		if err := tx.Gateways.DeleteRootChildren(ctx, id); err != nil {
			return err
		}
		if tx.SleepState != nil {
			if err := tx.SleepState.DeleteRow(ctx, id); err != nil {
				return err
			}
		}
		if err := tx.Gateways.DeleteRoot(ctx, id, &platformstate.GatewayRootFence{Revision: root.Revision, HasRetirementVersion: true, RetirementVersion: root.RetirementVersion, DesiredStatuses: []string{"retired"}}); err != nil {
			return err
		}
	}
	return nil
}

// All identifying records, the two journal entries and the verified receipt
// must change atomically. A partial commit would make a retry lose its owner.
func (d *deploymentReconciler) finishErasure(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) error {
	scope, err := d.checkFleetErasure(ctx, j)
	if err != nil {
		return err
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.finalize-erasure"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		live, err := checkDeletionClaim(ctx, tx, op, now)
		if err != nil {
			return err
		}
		if live.Revision != j.Revision || value(live.ArchiveID) == "" {
			return errDeletionChanged
		}
		ok, err := tx.ArtifactWorkersDrained(ctx, *live.UID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("active artifact lease")
		}
		if err := removeRetiredRoots(ctx, tx, live); err != nil {
			return err
		}
		if scope != "" {
			if err := tx.Users.ChangeFleetEnrollment(ctx, *live.UID, scope, ""); err != nil {
				return err
			}
		}
		if err := tx.EraseUserPlatformData(ctx, *live); err != nil {
			return err
		}
		if err := tx.Journal.DeleteOperation(ctx, *live.SuspensionOperationID); err != nil {
			return err
		}
		fields := map[string]any{"status": "verified", "completedAt": now, "verifiedAt": now, "cloudErasedAt": now, "updatedAt": now, "verificationOwnerDigest": platformstate.VerificationOwnerDigest(live.DeletionID, *live.UID)}
		for _, k := range []string{"uid", "slug", "currentGatewayId", "requestedBy", "suspensionOperationId", "erasureOperationId", "cleanupContext", "productContext", "postgresAgentStoreTargets", "sharedAgentStoreCleanup", "retiredGatewayProofs"} {
			fields[k] = platformstate.Clear
		}
		if err := tx.Jobs.PatchDeletion(ctx, live.DeletionID, fields, deletionFence(live)); err != nil {
			return err
		}
		output := map[string]any{"archiveId": *live.ArchiveID, "verifiedDeletion": map[string]any{"deletionId": live.DeletionID, "archiveId": *live.ArchiveID}}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": now, "createdBy": platformstate.Clear, "input": map[string]any{}, "inputUid": platformstate.Clear, "steps": []any{}, "error": platformstate.Clear, "attemptHistory": platformstate.Clear, "progress": platformstate.Clear, "output": output}, opFence(op))
	})
}
