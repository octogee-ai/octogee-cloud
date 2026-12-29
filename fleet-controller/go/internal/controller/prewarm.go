package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type guestUpdater interface {
	diskVerifier
	PublishGuestImage(context.Context, compute.VmDescription, string, string, string) error
}
type parkedGuest struct {
	root         platformstate.GatewayRoot
	runtime      platformstate.FleetRegistryRecord
	owner        platformstate.PlatformUserRecord
	assignment   platformstate.GatewayAssignment
	bundle       map[string]any
	revision     string
	rebuildRetry map[string]any
	cold         bool
	frozen       bool
	// proven is set for an update in "parking" whose guest still shows the release.
	proven bool
}

var guestID = regexp.MustCompile("^[1-9][0-9]{0,19}$")

const retainedPrewarmVersion = "1"
const guestResumeReportBound = 20 * time.Minute
const guestAgentRestartGrace = 75 * time.Second

var errOperatorPrewarm = errors.New("environment prewarm is ineligible for an operator allocation")
var errSupersededByWake = errors.New("requested placement supersedes background prewarm")
var errSupersededByMove = errors.New("shared drain migration supersedes background prewarm")

// Older controllers could queue an environment update after Product released
// an operator hold on Shared. A paired operator move owns guest updates for
// that allocation. Never turn an in-progress update into an admission failure.
func untouchedEnvironmentPrewarm(op platformstate.OperationRecord) bool {
	return op.Kind == "prewarm-gateway" && op.Status == "pending" && op.Input["mode"] == "guest-release" &&
		op.Input["environmentRollout"] == true && op.Input["operatorMove"] == nil && op.Input["leaseId"] == nil &&
		op.Input["operatorReturn"] == nil && op.StartedAt == nil && op.FirstStartedAt == nil &&
		op.CompletedAt == nil && op.CutoverCommittedAt == nil && op.SupersededBy == nil &&
		op.CancellationRequestedAt == nil && op.SchedulerHandoff == nil && op.RolledBack == nil &&
		len(op.Steps) == 0 && len(op.Output) == 0 && len(op.Progress) == 0
}

var errGuestReportOverdue = fmt.Errorf("retained guest or operation authority changed: resumed guest published no boot recovery within %s", guestResumeReportBound)

// guestOverdue names why a started update is rolled back instead of waiting.
type guestOverdue string

func (e guestOverdue) Error() string        { return string(e) }
func (e guestOverdue) Is(target error) bool { return target == errGuestReportOverdue }

func rolledBackPrewarmRetry(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, s parkedGuest, now int64) (map[string]any, error) {
	boot := helm.CanonicalFingerprint(s.runtime.VMBootRecovery)
	if op.Status == "running" {
		retry := nestedMap(op.Output, "rebuildRetry")
		ownBoot := s.runtime.VMBootRecovery["instanceId"] == s.runtime.VM["instanceId"] && number(s.runtime.VMBootRecovery["observedAt"]) >= *op.StartedAt
		if s.runtime.VM["status"] != "SUSPENDED" || retry["boot"] != boot && !ownBoot {
			return nil, nil
		}
		return retry, nil
	}
	if textField(op.Input, "operatorMove") != "" {
		return nil, nil
	}
	prior, err := adminapi.RolledBackPrewarm(ctx, tx, &s.root, &s.runtime, &s.owner, now)
	if err != nil || prior == nil {
		return nil, err
	}
	return map[string]any{"rollbackId": prior.ID, "disks": nestedMap(prior.Output, "guestDisks"), "boot": boot}, nil
}

func validateCustomerPrewarmLease(l map[string]any, gatewayID, sourceGatewayID string, alloc platformstate.IsolatedGatewayAllocation) string {
	switch l["status"] {
	case "parked":
		matchesAlloc := l["targetGatewayId"] == gatewayID && number(l["generation"]) == int64(alloc.Generation) && l["leaseId"] == alloc.LeaseID
		newerTargetless := l["targetGatewayId"] == nil && l["pendingDemand"] == nil && number(l["generation"]) > int64(alloc.Generation) && textField(l, "leaseId") != "" && !strings.HasPrefix(alloc.LeaseID, "operator-")
		if !matchesAlloc && !newerTargetless {
			return "parked activation lease does not match the allocation"
		}
	case "requested":
		if number(l["generation"]) <= int64(alloc.Generation) || l["targetGatewayId"] != nil || l["sourceGatewayId"] != sourceGatewayID {
			return "requested activation lease does not follow the allocation"
		}
	default:
		return fmt.Sprintf("activation lease status is %v", l["status"])
	}
	return ""
}

func readParkedGuest(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, now int64) (parkedGuest, error) {
	var s parkedGuest
	id, uid := textField(op.Input, "gatewayId"), textField(op.Input, "uid")
	refuse := func(check string) error { return errors.New("retained guest or operation authority changed: " + check) }
	current, err := tx.Journal.GetOperation(ctx, op.ID)
	if err != nil {
		return s, err
	}
	payload := nestedMap(op.Input, "payload")
	switch {
	case current == nil || current.Revision != op.Revision:
		return s, refuse("operation revision changed")
	case id == "" || uid == "" || value(op.InputUID) != uid || value(op.GatewayID) != id:
		return s, refuse("operation identity is incomplete")
	case op.CancellationRequestedAt != nil || op.SupersededBy != nil:
		return s, refuse("operation was cancelled or superseded")
	case op.Kind != "prewarm-gateway" || op.Input["mode"] != "guest-release" || !adminapi.SameGuestImages(payload, payload):
		return s, refuse("operation is not a guest release prewarm")
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return s, err
	}
	owner, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return s, err
	}
	switch {
	case !adminapi.ParkedCandidate(root, owner, uid):
		return s, refuse("gateway is not the owner's parked computer")
	case root.LiveRelease == nil || root.BuilderSlug == nil || value(owner.Slug) != *root.BuilderSlug:
		return s, refuse("gateway release or slug does not match the owner")
	case root.Allocation.Generation < 1 || int64(root.Allocation.Generation) != number(op.Input["generation"]):
		return s, refuse("allocation generation changed")
	case root.Allocation.EphemeralHomeGiB != nil:
		return s, refuse("allocation has an ephemeral home")
	case owner.Gateway == nil || !owner.Admitted || owner.AccountLifecycle != nil && owner.AccountLifecycle.Status != "active":
		return s, refuse("owner is not an admitted active user on a gateway")
	case owner.Home.HomeDisk == nil || len(owner.Home.HomeErasure) > 0:
		return s, refuse("owner home disk is missing or being erased")
	}
	f := owner.Fences
	if f.Migration != nil || f.ComputerRecovery != nil || f.RuntimeResetPending() || f.RestoreFence != nil {
		return s, refuse("owner holds a migration, recovery, reset, restore or source transfer fence")
	}
	if untouchedEnvironmentPrewarm(op) && strings.HasPrefix(root.Allocation.LeaseID, "operator-") &&
		root.DesiredStatus == "paused" && root.DesiredRelease == *root.LiveRelease {
		return s, errOperatorPrewarm
	}
	if op.Input["environmentRollout"] == true {
		selected, err := adminapi.HasDurableSelection(ctx, tx, uid)
		if err != nil {
			return s, err
		}
		if selected {
			return s, errors.New("durable release selection takes precedence")
		}
	}
	l := owner.ActivationLease
	operator := textField(op.Input, "operatorMove")
	if operator != "" {
		switch {
		case checkVMStorage(*root, owner) != nil:
			return s, refuse("operator move storage check failed")
		case !strings.HasPrefix(root.Allocation.LeaseID, "operator-") || op.Input["leaseId"] != root.Allocation.LeaseID || owner.OpenClaw.ManagedBy != "operator":
			return s, refuse("operator move lease changed")
		case owner.Fences.PendingNativeSchedulerRetirement != nil:
			return s, refuse("owner has a pending native scheduler retirement")
		case len(l) > 0 && (l["status"] != "parked" || l["pendingDemand"] != nil):
			return s, refuse("operator move activation lease is not parked")
		case op.Input["fromGatewayId"] != owner.Gateway.GatewayID:
			return s, refuse("operator move source changed")
		}
	} else if reason := validateCustomerPrewarmLease(l, id, owner.Gateway.GatewayID, *root.Allocation); reason != "" {
		return s, refuse(reason)
	}
	source, err := tx.Gateways.GetRoot(ctx, owner.Gateway.GatewayID)
	if err != nil {
		return s, err
	}
	switch {
	case source == nil || source.GatewayClass != "shared":
		return s, refuse("owner source is not a shared gateway")
	case source.RetirementClaim != nil || source.RuntimeRestartFence != nil:
		return s, refuse("owner source is retiring or restarting")
	case source.LiveRelease == nil || source.DesiredRelease != *source.LiveRelease:
		return s, refuse("owner source release is rolling")
	}
	// Draining removes the source from placement. Its serving owner cannot
	// migrate until an existing background prewarm has parked the same VM.
	// Keep the original source ID, epoch and no-conflicting-work checks below.
	// If an untouched pending background prewarm sits ahead of a queued
	// migration off the draining source, supersede it so the drain move can run.
	if source.DesiredStatus == "draining" && adminapi.UntouchedBackgroundPrewarm(op, id) {
		moves, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
		if err != nil {
			return s, err
		}
		for _, other := range moves {
			if other.CancellationRequestedAt == nil && other.Input["fromGatewayId"] == source.GatewayID {
				return s, errSupersededByMove
			}
		}
	}
	finishingRollout := source.DesiredStatus == "draining" && op.Status == "running" && op.Input["environmentRollout"] == true && op.Input["operatorMove"] == nil
	if source.DesiredStatus != "running" && !finishingRollout {
		return s, refuse("owner source is " + source.DesiredStatus)
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return s, err
	}
	if len(assignments) != 1 || assignments[0].GatewayID != source.GatewayID || assignments[0].State != "serving" || assignments[0].Slug != *root.BuilderSlug {
		return s, refuse("owner is not served by exactly its source assignment")
	}
	s.assignment = assignments[0]
	occupants, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return s, err
	}
	if len(occupants) != 0 {
		return s, errors.New("parked gateway has assignments")
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
	if err != nil {
		return s, err
	}
	if operator != "" && len(ops) != 2 {
		return s, refuse("operator move does not hold exactly its migration")
	}
	for _, other := range ops {
		if operator != "" && other.ID == operator && other.Kind == "migrate-user" && other.Status == "pending" && other.CancellationRequestedAt == nil &&
			other.Input["awaitGuestRelease"] == op.ID && other.Input["uid"] == uid && other.Input["source"] == "operator-isolated-gateway" && other.Input["toGatewayId"] == id &&
			other.Input["fromGatewayId"] == source.GatewayID && number(op.Input["sourceAssignmentEpoch"]) == int64(s.assignment.Epoch) {
			continue
		}
		if other.ID != op.ID {
			return s, errors.New("another operation holds the guest")
		}
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return s, err
	}
	switch {
	case rt == nil || value(rt.Runtime) != "gce-vm":
		return s, refuse("gateway runtime is not a computer")
	case operator != "" && rt.VM["instanceId"] != op.Input["instanceId"] || !guestID.MatchString(textField(rt.VM, "instanceId")):
		return s, refuse("computer instance changed")
	case !adminapi.CurrentBuilderHome(root, rt, owner):
		return s, refuse("computer home ownership changed")
	case rt.VMStopOnPark != nil:
		return s, refuse("computer is marked to stop on park")
	case rt.VMInstance["ownerUid"] != uid || rt.VMInstance["builderSlug"] != *root.BuilderSlug:
		return s, refuse("computer owner changed")
	case rt.Release != *root.LiveRelease:
		return s, refuse("computer release differs from the live release")
	}
	s.bundle, s.revision, err = tx.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return s, err
	}
	if s.bundle == nil || s.revision == "" || s.bundle["homeRestoreCheckpoint"] != nil || s.bundle["gatewayId"] != id || nestedMap(s.bundle, "builderIdentity")["ownerUid"] != uid {
		return s, refuse("computer runtime bundle does not belong to the owner")
	}
	s.root, s.runtime, s.owner = *root, *rt, *owner
	rollingBack := op.Output["prewarmState"] == "rolling-back"
	cold := op.Output["stoppedReturn"] != nil || op.Status == "pending" && rt.VM["status"] == "TERMINATED"
	if cold {
		r := owner.Fences.PendingNativeSchedulerRetirement
		if operator != "" || owner.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
			r == nil || r["sourceGatewayId"] != id || r["instanceId"] != rt.VM["instanceId"] || r["zone"] != rt.VM["zone"] ||
			r["instanceName"] != rt.VM["instanceName"] || r["homeDiskId"] != owner.Home.HomeDisk["id"] || r["homeDiskSource"] != owner.Home.HomeDisk["source"] ||
			checkVMStorage(*root, owner) != nil || rt.VMHome["returnOperationId"] != nil || rt.VMHome["parkRequestedAt"] != nil ||
			rt.VMHome["checkpointRequestedAt"] != nil {
			return s, refuse("stopped computer custody changed")
		}
		if op.Status == "pending" {
			valid, e := adminapi.FrozenReturn(ctx, tx, root, rt, owner, now)
			if e != nil {
				return s, e
			}
			s.frozen = valid
			if !valid {
				prior, e := adminapi.RolledBackPrewarm(ctx, tx, root, rt, owner, now)
				if e != nil {
					return s, e
				}
				if prior == nil {
					return s, refuse("stopped computer lacks a return receipt")
				}
			}
		} else {
			valid, e := adminapi.ConfirmedSchedulerRetirement(ctx, tx, *owner)
			if e != nil {
				return s, e
			}
			if !valid || helm.CanonicalFingerprint(r) != op.Output["stoppedReturn"] ||
				rt.VM["status"] == "TERMINATED" && !rollingBack && (rt.VM["stopReason"] != "idle" || number(rt.VMInstance["replicas"]) != 0 ||
					helm.CanonicalFingerprint(rt.VMBootRecovery) != op.Output["priorBootSample"] ||
					helm.CanonicalFingerprint(rt.VMImages) != op.Output["priorImages"]) {
				return s, refuse("stopped return evidence changed")
			}
		}
		s.cold = true
	}
	overdue := (resumedByOperation(op, rt, now) && !awaitingResumedGuestReport(op, rt, now)) ||
		guestAgentPublishOverdue(op, rt, payload, now)
	initFailure := ""
	if op.Status == "running" && op.StartedAt != nil && op.Output["prewarmState"] == "booting" && number(rt.VM["startedAt"]) >= *op.StartedAt {
		initFailure = vmhealth.RepeatedInitFailure(rt, s.bundle, now)
	}
	overdue = overdue || initFailure != ""
	verifiedHeld := op.Status == "running" && op.StartedAt != nil && op.Output["prewarmState"] == "parking" &&
		number(op.Output["guestVerifiedAt"]) >= *op.StartedAt && vmhealth.UnavailableBootSample(rt, now)
	parking := op.Status == "running" && op.Output["prewarmState"] == "parking"
	s.proven = parking && (!vmhealth.BootRecoveryBlocked(rt) || verifiedHeld) && adminapi.GuestInstalled(*root, rt, payload, now) &&
		number(rt.VMImages["observedAt"]) >= number(op.Output["guestVerifiedAt"])
	if vmhealth.BootRecoveryBlocked(rt) && !(cold && rt.VM["status"] == "TERMINATED") && !rollingBack && !overdue && !awaitingResumedGuestReport(op, rt, now) && !verifiedHeld && !parking {
		if op.Status != "pending" && op.Output["prewarmState"] != "booting" {
			return s, refuse("boot recovery is blocked")
		}
		returnID := ""
		if operator != "" {
			returnID = textField(op.Input, "operatorReturn")
		}
		valid, e := adminapi.FrozenPrewarmReturn(ctx, tx, root, rt, owner, now, returnID)
		if e != nil {
			return s, e
		}
		if !valid {
			s.rebuildRetry, e = rolledBackPrewarmRetry(ctx, tx, op, s, now)
			if e != nil {
				return s, e
			}
			if s.rebuildRetry == nil {
				return s, refuse("boot recovery is blocked and the guest is not a frozen return")
			}
		}
		s.frozen = valid
	}
	if op.Output["rebuildRetry"] != nil && op.Output["prewarmState"] == "booting" && rt.VM["status"] == "SUSPENDED" && s.rebuildRetry == nil {
		return s, refuse("rollback evidence changed before resume")
	}
	if op.Status == "pending" {
		switch {
		case root.DesiredStatus != "paused" || root.DesiredRelease != *root.LiveRelease:
			return s, refuse("parked computer is not paused at its live release")
		case rt.VM["status"] != "SUSPENDED" && !cold:
			return s, refuse("parked computer is not suspended")
		case op.StartedAt != nil || op.Output != nil:
			return s, refuse("pending operation already started")
		}
		if s.owner.ActivationLease["status"] == "requested" && adminapi.UntouchedBackgroundPrewarm(op, id) {
			liveRel, err := tx.Gateways.GetRelease(ctx, id, *root.LiveRelease)
			if err != nil {
				return s, err
			}
			if liveRel != nil && adminapi.SameGuestImages(liveRel.Payload, payload) && (s.frozen || !vmhealth.BootRecoveryBlocked(rt) && adminapi.GuestInstalled(*root, rt, liveRel.Payload, now)) {
				return s, errSupersededByWake
			}
		}
	} else {
		o := op.Output
		switch {
		case op.Status != "running" || op.StartedAt == nil || o["retainedVersion"] != retainedPrewarmVersion:
			return s, refuse("operation is not a running retained prewarm")
		case o["previousInstanceId"] != rt.VM["instanceId"]:
			return s, refuse("computer instance changed since the prewarm started")
		case o["sourceGatewayId"] != source.GatewayID || number(o["sourceAssignmentEpoch"]) != int64(s.assignment.Epoch):
			return s, refuse("owner source assignment changed since the prewarm started")
		case root.UpdatedBy != op.ID:
			return s, refuse("gateway was changed by another operation")
		case rollingBack && number(o["previousRelease"]) != int64(root.DesiredRelease):
			return s, refuse("gateway desired release is no longer the rollback release")
		case !rollingBack && number(o["release"]) != int64(root.DesiredRelease):
			return s, refuse("gateway desired release is no longer this prewarm's")
		}
		rel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
		if err != nil {
			return s, err
		}
		bundleHash := o["bundleHash"]
		if rollingBack {
			bundleHash = o["rollbackBundleHash"]
		}
		switch {
		case rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) || !rollingBack && rel.PayloadHash != helm.CanonicalFingerprint(payload):
			return s, refuse("desired release payload differs from the prewarm payload")
		case bundleHash != helm.CanonicalFingerprint(s.bundle):
			return s, refuse("computer runtime bundle changed since the prewarm started")
		}
		switch o["prewarmState"] {
		case "booting":
			if root.DesiredStatus != "running" || int64(*root.LiveRelease) != number(o["previousRelease"]) {
				return s, refuse("booting computer is not running its previous release")
			}
		case "parking":
			if root.DesiredStatus != "paused" || root.DesiredRelease != *root.LiveRelease || number(o["guestVerifiedAt"]) < *op.StartedAt {
				return s, refuse("parking computer is not paused at its verified release")
			}
		case "rolling-back":
			if root.DesiredStatus != "paused" || root.DesiredRelease != *root.LiveRelease {
				return s, refuse("rolling back computer is not paused at its previous release")
			}
		default:
			return s, refuse(fmt.Sprintf("prewarm state is %v", o["prewarmState"]))
		}
	}
	if initFailure != "" {
		return s, guestOverdue("resumed guest cannot start: " + initFailure)
	}
	// A suspended guest sends no report. One that was suspended before it
	// proved the release would hold this update, and its computer, for good.
	if parking && !s.proven && rt.VM["status"] == "SUSPENDED" && now-number(op.Output["guestVerifiedAt"]) >= guestResumeReportBound.Milliseconds() {
		return s, guestOverdue(fmt.Sprintf("suspended guest did not prove its release within %s", guestResumeReportBound))
	}
	if overdue {
		return s, errGuestReportOverdue
	}
	return s, nil
}

func resumedByOperation(op platformstate.OperationRecord, rt *platformstate.FleetRegistryRecord, now int64) bool {
	sample := rt.VMBootRecovery
	started := number(rt.VM["startedAt"])
	if op.Status != "running" || op.StartedAt == nil || op.Output["prewarmState"] != "booting" || rt.VM["status"] != "RUNNING" ||
		sample["instanceId"] != rt.VM["instanceId"] || op.Output["previousInstanceId"] != rt.VM["instanceId"] || started < *op.StartedAt || started > now {
		return false
	}
	stale := number(sample["observedAt"]) < started
	if sample["ready"] == false {
		if !stale {
			return number(sample["observedAt"]) <= now
		}
		var previous any
		if op.Output["stoppedReturn"] != nil {
			previous = op.Output["priorBootSample"]
		} else if retry := nestedMap(op.Output, "rebuildRetry"); retry != nil {
			previous = retry["boot"]
		} else {
			previous = op.Output["priorBootSample"]
			if previous == nil {
				ack := number(rt.VMHome["checkpointAcknowledgedAt"])
				return sample["bundleVersion"] == "unavailable" && ack > 0 && number(sample["observedAt"]) >= ack &&
					number(sample["freeBytes"]) >= 2<<30 && number(sample["retainedPoints"]) == 1
			}
		}
		return previous != nil && previous == helm.CanonicalFingerprint(sample)
	}
	return sample["ready"] == true && stale
}

func awaitingResumedGuestReport(op platformstate.OperationRecord, rt *platformstate.FleetRegistryRecord, now int64) bool {
	return resumedByOperation(op, rt, now) && now-number(rt.VM["startedAt"]) < guestResumeReportBound.Milliseconds()
}
func (d *deploymentReconciler) guestAuthority(ctx context.Context, op platformstate.OperationRecord, expect *parkedGuest, apply func(*platformstate.Store, parkedGuest) error) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.prewarm", ReadOnly: apply == nil}, func(tx *platformstate.Store) error {
		s, err := readParkedGuest(ctx, tx, op, d.now().UnixMilli())
		if err != nil {
			return err
		}
		if expect.root.GatewayID == "" {
			*expect = s
			return nil
		}
		if !reflect.DeepEqual(s.runtime.VMHome["durableRebuildCandidate"], expect.runtime.VMHome["durableRebuildCandidate"]) || s.root.Revision != expect.root.Revision || s.assignment.Revision != expect.assignment.Revision || s.revision != expect.revision || !reflect.DeepEqual(s.owner.Home.HomeDisk, expect.owner.Home.HomeDisk) || s.runtime.VM["instanceId"] != expect.runtime.VM["instanceId"] {
			return errors.New("guest identity changed during observation")
		}
		if apply == nil {
			return nil
		}
		return apply(tx, s)
	})
}
func (d *deploymentReconciler) startGuest(ctx context.Context, s parkedGuest, op platformstate.OperationRecord, disks map[string]any) error {
	root := s.root
	id := root.GatewayID
	payload := nestedMap(op.Input, "payload")
	before, err := d.store.Gateways.GetRelease(ctx, id, *root.LiveRelease)
	if err != nil {
		return err
	}
	if before == nil || before.PayloadHash != helm.CanonicalFingerprint(before.Payload) {
		return errors.New("missing parked release")
	}
	root.DesiredStatus = "running"
	hash := helm.CanonicalFingerprint(payload)
	if before.PayloadHash != hash {
		root.DesiredRelease = root.LatestRelease + 1
	}
	rel := &platformstate.GatewayRelease{GatewayID: id, Release: root.DesiredRelease, Payload: payload, PayloadHash: hash}
	opts, _, err := d.vmReleaseOptions(ctx, root, &s.runtime, rel)
	if err != nil {
		return err
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	bundle, err := d.renderVMRelease(ctx, root, &s.runtime, &s.owner, opts, bridge, s.bundle)
	if err != nil {
		return err
	}
	if err = verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
		return err
	}
	now := d.now().UnixMilli()
	return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
		if op.Input["operatorMove"] == nil && live.owner.ActivationLease["status"] != s.owner.ActivationLease["status"] || live.runtime.VM["status"] != s.runtime.VM["status"] || live.cold != s.cold || live.owner.Revision != s.owner.Revision {
			return errors.New("guest demand changed")
		}
		if !reflect.DeepEqual(live.rebuildRetry, s.rebuildRetry) || live.rebuildRetry != nil && !reflect.DeepEqual(live.rebuildRetry["disks"], disks) {
			return errors.New("rollback retry disks or evidence changed")
		}
		if before.PayloadHash != hash {
			note := "Parked computer prewarm"
			_, err := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: root.LatestRelease, CreatedAt: now, CreatedBy: op.ID, SourceRelease: root.LiveRelease, Note: &note, Payload: payload, PayloadHash: hash, Activate: true, UpdatedBy: op.ID})
			if err != nil {
				return err
			}
		}
		expectedLatest := root.LatestRelease
		if before.PayloadHash != hash {
			expectedLatest = root.DesiredRelease
		}
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running", "updatedBy": op.ID, "updatedAt": now}, &platformstate.GatewayRootFence{LatestRelease: &expectedLatest, DesiredStatuses: []string{"paused"}}); err != nil {
			return err
		}
		if err := tx.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
			return err
		}
		instance := maps.Clone(live.runtime.VMInstance)
		maps.Copy(instance, deploymentInstance(opts, root))
		// A frozen return remains suspended until recordVM confirms resume.
		if live.cold || vmhealth.BootRecoveryBlocked(&live.runtime) {
			instance["replicas"] = 0
		}
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
			return err
		}
		out := map[string]any{"retainedVersion": retainedPrewarmVersion, "bundleHash": helm.CanonicalFingerprint(bundle), "prewarmState": "booting", "previousInstanceId": live.runtime.VM["instanceId"], "release": root.DesiredRelease, "previousRelease": *root.LiveRelease, "sourceGatewayId": s.assignment.GatewayID, "sourceAssignmentEpoch": s.assignment.Epoch, "guestDisks": disks}
		if live.cold || (live.rebuildRetry == nil && vmhealth.BootRecoveryBlocked(&live.runtime)) {
			out["priorBootSample"] = helm.CanonicalFingerprint(live.runtime.VMBootRecovery)
		}
		if live.cold {
			out["stoppedReturn"] = helm.CanonicalFingerprint(live.owner.Fences.PendingNativeSchedulerRetirement)
			out["priorImages"] = helm.CanonicalFingerprint(live.runtime.VMImages)
		} else if live.rebuildRetry != nil {
			out["rebuildRetry"] = live.rebuildRetry
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "running", "startedAt": now, "firstStartedAt": now, "lastProgressAt": now, "output": out}, opFence(op))
	})
}
func guestAgentPublishOverdue(op platformstate.OperationRecord, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	if op.Status != "running" || op.StartedAt == nil || op.Output["prewarmState"] != "booting" || rt == nil || rt.VM["status"] != "RUNNING" {
		return false
	}
	publishedAt := number(op.Output["guestImagePublishedAt"])
	if publishedAt <= 0 {
		return false
	}
	desired, _ := adminapi.GuestImageRefs(payload)
	if desired == "" || guestAgentPublished(rt.VMImages, desired, publishedAt, now) {
		return false
	}
	return now-publishedAt >= guestResumeReportBound.Milliseconds()
}

func guestAgentPublished(vmImages map[string]any, desired string, publishedAt, now int64) bool {
	observed := number(vmImages["observedAt"])
	if observed <= 0 || observed > now {
		return false
	}
	if agent := nestedMap(vmImages, "agent"); len(agent) > 0 {
		if agent["running"] != true || (publishedAt > 0 && observed <= publishedAt) || surge.ImmutableImage(textField(agent, "imageReference")) != desired {
			return false
		}
		_, digest, ok := strings.Cut(desired, "@")
		if !ok || digest == "" {
			return false
		}
		digests, _ := agent["digests"].([]any)
		if len(digests) > 16 {
			return false
		}
		for _, item := range digests {
			if d, ok := item.(string); ok && strings.HasSuffix(d, "@"+digest) {
				return true
			}
		}
		return false
	}
	if publishedAt <= 0 {
		return false
	}
	grace := publishedAt + guestAgentRestartGrace.Milliseconds()
	return now >= grace && observed >= grace
}

func (d *deploymentReconciler) verifyGuest(ctx context.Context, s parkedGuest, op platformstate.OperationRecord, vm *compute.VmDescription, updater guestUpdater) error {
	id := s.root.GatewayID
	payload := nestedMap(op.Input, "payload")
	now := d.now().UnixMilli()
	rel := platformstate.GatewayRelease{Payload: payload}
	held := heldGuest(s.root, &s.runtime, &rel, s.bundle, now, "")
	ready := func(live parkedGuest) bool {
		sample := live.runtime.VMBootRecovery
		at := number(sample["observedAt"])
		since := max(*op.StartedAt, number(live.runtime.VM["startedAt"]))
		heldUnavailable := held && vmhealth.UnavailableBootSample(&live.runtime, now) && sample["instanceId"] == vm.ID && at >= since
		if op.Output["rebuildRetry"] != nil || live.cold {
			if (sample["ready"] != true && !heldUnavailable) || sample["instanceId"] != vm.ID || at < since || at > now ||
				number(live.runtime.Heartbeat["lastHeartbeatAt"]) < since || number(live.runtime.VMImages["observedAt"]) < since ||
				(vmhealth.BootRecoveryBlocked(&live.runtime) && !heldUnavailable) {
				return false
			}
		}
		if (!eligibleVM(live.root, &live.runtime, vm) && !(heldUnavailable && live.runtime.Lifecycle == "serving" && currentOwnerVMIdentity(live.root, &live.runtime, vm))) ||
			number(live.runtime.VMImages["observedAt"]) < *op.StartedAt {
			return false
		}
		if held {
			return heldGuest(live.root, &live.runtime, &rel, live.bundle, now, "")
		}
		return guestReady(live.root, &live.runtime, &rel, live.bundle, now)
	}
	if !ready(s) {
		return nil
	}
	if !net.ParseIP(vm.InternalIP).IsPrivate() {
		return errors.New("invalid guest endpoint")
	}
	if held {
		if d.surge == nil {
			return errors.New("operator prelaunch client unavailable")
		}
		img := isolatedReleaseImage(payload)
		pod := surge.SurgePod{UID: compute.GatewayVMPodName(id, vm.ID), PodIP: vm.InternalIP, GatewayContainerRunning: true, Image: textField(img, "imageRepository") + ":" + textField(img, "imageTag")}
		h, err := d.surge.ReadPodHealth(ctx, pod, id)
		if err != nil {
			return err
		}
		if !validPrelaunch(s.root, pod, h, "") {
			return errors.New("held guest does not match the operator reservation")
		}
	} else {
		client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if d.surge != nil {
			client.Transport = d.surge.Transport
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+net.JoinHostPort(vm.InternalIP, valueOr(d.env["FLEET_CONTROLLER_PORT"], "3003"))+"/surge-ready", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil
		}
	}
	desired, _ := adminapi.GuestImageRefs(payload)
	if surge.ImmutableImage(vm.Metadata["gateway-image"]) != desired {
		if op.Output["guestImagePublishedAt"] == nil {
			if err := d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
				if !ready(live) {
					return errors.New("guest proof changed")
				}
				output := maps.Clone(op.Output)
				output["guestImagePublishedAt"] = now
				return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"output": output}, opFence(op))
			}); err != nil {
				return err
			}
		} else if err := d.guestAuthority(ctx, op, &s, nil); err != nil {
			return err
		}
		if err := updater.PublishGuestImage(ctx, *vm, id, s.owner.UID, desired); err != nil {
			return err
		}
		publishedAt := d.now().UnixMilli()
		updated, err := d.store.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if updated == nil {
			return errors.New("prewarm operation missing after publishing guest image")
		}
		return d.guestAuthority(ctx, *updated, &s, func(tx *platformstate.Store, live parkedGuest) error {
			output := maps.Clone(updated.Output)
			output["guestImagePublishedAt"] = publishedAt
			return tx.Journal.PatchOperation(ctx, updated.ID, map[string]any{"lastProgressAt": publishedAt, "output": output}, opFence(*updated))
		})
	}
	publishedAt := number(op.Output["guestImagePublishedAt"])
	if publishedAt <= 0 && len(nestedMap(s.runtime.VMImages, "agent")) == 0 {
		return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
			if !ready(live) {
				return errors.New("guest proof changed")
			}
			output := maps.Clone(op.Output)
			output["guestImagePublishedAt"] = now
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"output": output}, opFence(op))
		})
	}
	if !guestAgentPublished(s.runtime.VMImages, desired, publishedAt, now) {
		if publishedAt <= 0 && op.StartedAt != nil && now-*op.StartedAt >= guestResumeReportBound.Milliseconds() {
			return errGuestReportOverdue
		}
		return nil
	}
	return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
		if !ready(live) || !guestAgentPublished(live.runtime.VMImages, desired, publishedAt, now) {
			return errors.New("guest proof changed")
		}
		output := maps.Clone(op.Output)
		if textField(op.Input, "operatorMove") != "" {
			output["prewarmState"] = "activation-ready"
			output["instanceId"] = vm.ID
			output["guestVerifiedAt"] = live.runtime.VMImages["observedAt"]
			maps.Copy(output, nestedMap(op.Output, "guestDisks"))
			if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": live.root.DesiredRelease, "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: live.root.Revision}); err != nil {
				return err
			}
			if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": live.root.DesiredRelease}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
				return err
			}
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "output": output}, opFence(op))
		}
		output["prewarmState"] = "parking"
		output["guestVerifiedAt"] = live.runtime.VMImages["observedAt"]
		instance := maps.Clone(live.runtime.VMInstance)
		instance["replicas"] = 0
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": live.root.DesiredRelease, "desiredStatus": "paused", "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: live.root.Revision}); err != nil {
			return err
		}
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": live.root.DesiredRelease, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
			return err
		}
		step := map[string]any{"name": "verify-prewarmed-computer", "status": "done", "completedAt": now, "detail": fmt.Sprintf("instance=%s bootImage=%s", vm.ID, textField(nestedMap(op.Output, "guestDisks"), "bootImageId"))}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"lastProgressAt": now, "output": output, "steps": append(op.Steps, step)}, opFence(op))
	})
}
func (d *deploymentReconciler) rollBackGuest(ctx context.Context, op platformstate.OperationRecord) error {
	var reason string
	overdue := func(apply func(*platformstate.Store, parkedGuest) error) (parkedGuest, error) {
		var s parkedGuest
		err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.prewarm-rollback", ReadOnly: apply == nil}, func(tx *platformstate.Store) error {
			live, err := readParkedGuest(ctx, tx, op, d.now().UnixMilli())
			if !errors.Is(err, errGuestReportOverdue) {
				if err == nil {
					return errors.New("resumed guest is no longer overdue")
				}
				return err
			}
			s, reason = live, err.Error()
			if apply == nil {
				return nil
			}
			return apply(tx, live)
		})
		return s, err
	}
	s, err := overdue(nil)
	if err != nil {
		return err
	}
	root := s.root
	id := root.GatewayID
	previous := int(number(op.Output["previousRelease"]))
	before, err := d.store.Gateways.GetRelease(ctx, id, previous)
	if err != nil {
		return err
	}
	if before == nil || before.PayloadHash != helm.CanonicalFingerprint(before.Payload) {
		return errors.New("missing parked release")
	}
	root.DesiredRelease, root.LiveRelease, root.DesiredStatus = previous, &previous, "paused"
	opts, _, err := d.vmReleaseOptions(ctx, root, &s.runtime, before)
	if err != nil {
		return err
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	bundle, err := d.renderVMRelease(ctx, root, &s.runtime, &s.owner, opts, bridge, s.bundle)
	if err != nil {
		return err
	}
	if err = verifyPinnedBundle(root, bundle, before, bridge); err != nil {
		return err
	}
	now := d.now().UnixMilli()
	_, err = overdue(func(tx *platformstate.Store, live parkedGuest) error {
		if live.root.Revision != s.root.Revision || live.runtime.Revision != s.runtime.Revision || live.revision != s.revision {
			return errors.New("guest identity changed during rollback")
		}
		// An update that was already verified made its release live. Take that back too.
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": previous, "liveRelease": previous, "desiredStatus": "paused", "updatedBy": op.ID, "updatedAt": now}, &platformstate.GatewayRootFence{Revision: live.root.Revision}); err != nil {
			return err
		}
		if err := tx.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
			return err
		}
		instance := maps.Clone(live.runtime.VMInstance)
		maps.Copy(instance, deploymentInstance(opts, root))
		instance["replicas"] = 0
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": previous, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
			return err
		}
		out := maps.Clone(op.Output)
		out["prewarmState"], out["rollbackBundleHash"], out["rollbackReason"] = "rolling-back", helm.CanonicalFingerprint(bundle), reason
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"lastProgressAt": now, "output": out}, opFence(op))
	})
	return err
}
func (d *deploymentReconciler) supersedePendingPrewarm(ctx context.Context, op platformstate.OperationRecord, reason error) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.supersede-prewarm"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		if _, e := readParkedGuest(ctx, tx, op, now); !errors.Is(e, reason) {
			if e != nil {
				return e
			}
			return errors.New("prewarm supersede condition changed")
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{
			"status": "failed", "error": reason.Error(), "completedAt": now, "lastProgressAt": now,
			"output": map[string]any{"prewarmState": "superseded"}, "nextAttemptAt": platformstate.Clear,
		}, opFence(op))
	})
}

func (d *deploymentReconciler) prewarmGuest(ctx context.Context, op platformstate.OperationRecord) error {
	updater, ok := d.vm.(guestUpdater)
	if !ok {
		return errors.New("retained guest provider unavailable")
	}
	var s parkedGuest
	if err := d.guestAuthority(ctx, op, &s, nil); errors.Is(err, errGuestReportOverdue) {
		return d.rollBackGuest(ctx, op)
	} else if errors.Is(err, errSupersededByWake) {
		return d.supersedePendingPrewarm(ctx, op, errSupersededByWake)
	} else if errors.Is(err, errSupersededByMove) {
		return d.supersedePendingPrewarm(ctx, op, errSupersededByMove)
	} else if errors.Is(err, errOperatorPrewarm) {
		// Keep the failed request and retry history. Check the same operation
		// revision under the gateway lock before making just the journal write.
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.refuse-operator-prewarm"}, func(tx *platformstate.Store) error {
			root, e := tx.Gateways.GetRootForUpdate(ctx, value(op.GatewayID))
			if e != nil {
				return e
			}
			if root == nil || root.UpdatedBy == "" {
				return errors.New("missing operator return")
			}
			prior, e := tx.Journal.GetOperation(ctx, root.UpdatedBy)
			if e != nil {
				return e
			}
			if prior == nil || prior.Kind != "migrate-user" || value(prior.Origin) != "operator" || prior.Status != "succeeded" ||
				prior.CompletedAt == nil || *prior.CompletedAt > op.CreatedAt || prior.CutoverCommittedAt == nil ||
				prior.SchedulerHandoffReleased == nil || !*prior.SchedulerHandoffReleased || prior.Input["uid"] != value(op.InputUID) ||
				prior.Input["fromGatewayId"] != root.GatewayID || nestedMap(prior.Output, "nativeSourcePark")["parked"] != "suspended" {
				return errors.New("operator return changed before refusing stale prewarm")
			}
			now := d.now().UnixMilli()
			if _, e := readParkedGuest(ctx, tx, op, now); !errors.Is(e, errOperatorPrewarm) {
				if e != nil {
					return e
				}
				return errors.New("prewarm eligibility changed")
			}
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{
				"status": "failed", "error": errOperatorPrewarm.Error(), "completedAt": now, "lastProgressAt": now,
				"output": map[string]any{"prewarmState": "ineligible", "returnOperationId": prior.ID}, "nextAttemptAt": platformstate.Clear,
			}, opFence(op))
		})
	} else if err != nil {
		return err
	}
	id := s.root.GatewayID
	vm, err := operateVM(ctx, d.vm, s.root, s.runtime, "observe", nil)
	if err != nil {
		return err
	}
	if vm.Status != "RUNNING" && vm.Status != "SUSPENDED" && !(s.cold && vm.Status == "TERMINATED") {
		return nil
	}
	if !d.promotedInstance(&s.runtime, vm) {
		return errors.New("promoted computer identity changed")
	}
	proof, err := updater.VerifiedGuestDisks(ctx, *vm, s.owner.UID, id)
	if err != nil {
		return err
	}
	disks := map[string]any{"bootDiskId": proof.BootDiskID, "bootImageId": proof.BootImageID, "homeDiskId": proof.Home["id"]}
	if !guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID) || !guestID.MatchString(textField(proof.Home, "id")) || proof.Home["id"] != s.owner.Home.HomeDisk["id"] || proof.Home["source"] != s.owner.Home.HomeDisk["source"] {
		return errors.New("retained disk ownership changed")
	}
	if op.Status == "pending" {
		if s.cold {
			if err := d.verifyStoppedDisks(ctx, &s.owner, proof); err != nil {
				return err
			}
		}
		if vm.Status != s.runtime.VM["status"] {
			return errWaitingForParkedGuest
		}
		if err := d.startGuest(ctx, s, op, disks); errors.Is(err, errSupersededByWake) && adminapi.UntouchedBackgroundPrewarm(op, id) {
			return d.supersedePendingPrewarm(ctx, op, errSupersededByWake)
		} else {
			return err
		}
	}
	if !reflect.DeepEqual(disks, op.Output["guestDisks"]) {
		return errors.New("prewarm VM disks changed")
	}
	check := func(ctx context.Context) error { return d.guestAuthority(ctx, op, &s, nil) }
	if op.Output["prewarmState"] == "booting" {
		if vm.Status == "TERMINATED" || vm.Status == "SUSPENDED" {
			if s.runtime.VM["status"] != vm.Status || s.cold != (vm.Status == "TERMINATED") {
				return errors.New("prewarm guest power changed")
			}
			if err := check(ctx); err != nil {
				return err
			}
			if s.cold {
				return d.vm.Start(ctx, vm.Zone, vm.Name)
			}
			if err := d.vm.Resume(ctx, vm.Zone, vm.Name); err != nil {
				return err
			}
			return nil
		}
		if s.runtime.VM["status"] != "RUNNING" || s.runtime.VM["internalIp"] != vm.InternalIP || s.runtime.VM["stopReason"] != nil || number(s.runtime.VMInstance["replicas"]) != 1 {
			if err := check(ctx); err != nil {
				return err
			}
			return d.recordVM(ctx, s.root, vm, "start")
		}
		now := d.now().UnixMilli()
		if awaitingResumedGuestReport(op, &s.runtime, now) && number(s.runtime.VMBootRecovery["observedAt"]) < number(s.runtime.VM["startedAt"]) {
			return nil
		}
		return d.verifyGuest(ctx, s, op, vm, updater)
	}
	if vm.Status == "RUNNING" {
		if err := check(ctx); err != nil {
			return err
		}
		if s.cold && op.Output["prewarmState"] == "rolling-back" {
			return d.vm.Stop(ctx, vm.Zone, vm.Name)
		}
		return d.vm.Suspend(ctx, vm.Zone, vm.Name)
	}
	if s.cold && op.Output["prewarmState"] == "rolling-back" {
		// A stopped computer goes back to stopped. One that was suspended
		// after its update was verified has to be resumed first.
		if vm.Status == "SUSPENDED" {
			if err := check(ctx); err != nil {
				return err
			}
			return d.vm.Resume(ctx, vm.Zone, vm.Name)
		}
		if vm.Status != "TERMINATED" {
			return errWaitingForColdPrewarmStop
		}
	} else if vm.Status != "SUSPENDED" {
		return errWaitingForParkedGuest
	} else if s.runtime.VM["status"] != "SUSPENDED" {
		return d.recordVM(ctx, s.root, vm, "observe")
	}
	if op.Output["prewarmState"] == "rolling-back" {
		return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
			now := d.now().UnixMilli()
			out := maps.Clone(op.Output)
			out["prewarmState"] = "parked"
			out["instanceId"] = vm.ID
			if live.cold {
				state := maps.Clone(live.runtime.VM)
				state["status"], state["stopReason"], state["updatedAt"] = "TERMINATED", "idle", now
				// The registry may not have seen the boot this rollback ended.
				if vm.LastStartTimestamp != "" {
					started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
					if err != nil {
						return err
					}
					state["startedAt"] = float64(started.UnixMilli())
				}
				out["rollbackBootAt"] = state["startedAt"]
				if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"vm": state}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision, HasVMInstID: true, VMInstanceID: &vm.ID}); err != nil {
					return err
				}
			}
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "error": textField(op.Output, "rollbackReason"), "rolledBack": true, "completedAt": now, "lastProgressAt": now, "output": out}, opFence(op))
		})
	}
	return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
		now := d.now().UnixMilli()
		if !live.proven {
			return errSuspendedGuestReleaseUnverified
		}
		out := maps.Clone(op.Output)
		out["prewarmState"] = "parked"
		if live.owner.ActivationLease["status"] == "requested" {
			out["prewarmState"] = "demand-won"
		}
		out["instanceId"] = vm.ID
		maps.Copy(out, disks)
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "output": out}, opFence(op))
	})
}
