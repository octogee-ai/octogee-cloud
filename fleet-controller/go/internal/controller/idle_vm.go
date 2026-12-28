package controller

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

const idleVMTransitionMs int64 = 90_000

var errIdleVMChanged = errors.New("idle VM assignment changed")
var errIdleVMActive = errors.New("VM is no longer idle")
var errIdleVMDeferred = errors.New("VM work pending")
var errIdleVMWakeUnavailable = errors.New("VM wake unavailable")

func (d *deploymentReconciler) idleVMDurationMs() int64 {
	return parsePositiveDurationMs(d.env, "SLEEP_IDLE_MS", time.Duration(loops.DefaultIdleSleepMs)*time.Millisecond).Milliseconds()
}

// The lease writer can commit after the sleep claim with an activity time
// just before it. Apply the same inactivity interval through the GCE fence.
func (d *deploymentReconciler) idleVMLeaseActive(owner *platformstate.PlatformUserRecord, epoch int64) bool {
	last := max(number(owner.ActivationLease["lastActiveAt"]), number(owner.ActivationLease["activeAt"]))
	return last > 0 && epoch-last < d.idleVMDurationMs()
}

// A replacement assignment must never consume the previous guest's replay
// window. Only retire a receipt for a proven identity change, not a transient
// readiness or lease fence. Re-read the owner and registry under one snapshot.
func (d *deploymentReconciler) retireStaleIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	id := root.GatewayID
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.retire-idle-vm"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		live, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || live == nil || live.Revision != rt.Revision {
			return errIdleVMChanged
		}
		s := nestedMap(live.VMHome, "idleSleep")
		reconnect := s == nil
		if reconnect {
			s = nestedMap(live.VMHome, "idleDisconnected")
		}
		a, err := tx.Gateways.GetAssignment(ctx, id, value(current.OwnerUID))
		if err != nil {
			return err
		}
		allocation := current.Allocation
		replaced := s["instanceId"] != live.VM["instanceId"] || s["uid"] != value(current.OwnerUID) || s["slug"] != value(current.BuilderSlug) ||
			allocation == nil || s["leaseId"] != allocation.LeaseID || number(s["generation"]) != int64(allocation.Generation) ||
			a == nil || a.Slug != value(current.BuilderSlug) || number(s["epoch"]) <= 0 || number(s["epoch"]) < a.CreatedAt ||
			number(s["assignmentEpoch"]) != int64(a.Epoch) || number(s["assignedAt"]) != a.CreatedAt
		if s == nil || (!replaced && !reconnect) {
			return errIdleVMChanged
		}
		home := maps.Clone(live.VMHome)
		delete(home, "idleSleep")
		delete(home, "idleActivityAt")
		delete(home, "idleRetryAfter")
		// A new owner epoch on the same guest does not reconnect the old
		// process. Retain the routing fence, but recover using only the new
		// assignment and a fresh replay floor with no old post cursors.
		disconnected := s["instanceId"] == live.VM["instanceId"] && s["stage"] != "requested"
		sameOwner := a != nil && a.State == "serving" && live.HasWakeOwner() && allocation != nil &&
			a.Slug == value(current.BuilderSlug) && a.UID == s["uid"] && a.Slug == s["slug"] && a.UID == value(current.OwnerUID)
		var activated int64
		if disconnected && sameOwner {
			owner, err := tx.Users.Get(ctx, a.UID)
			if err != nil {
				return err
			}
			sameOwner = leaseCurrent(*current, owner) && checkVMStorage(*current, owner) == nil
			if sameOwner && (s["leaseId"] != allocation.LeaseID || number(s["generation"]) != int64(allocation.Generation)) {
				activated = number(owner.ActivationLease["activeAt"])
			}
		}
		if reconnect && (!sameOwner || !disconnected) {
			return errIdleVMDeferred
		}
		if disconnected && !sameOwner {
			// The old receipt must not block activation. Remember only the
			// identity and time boundaries needed to reconnect the same
			// guest when its new lease becomes current, never old cursors.
			home["idleDisconnected"] = map[string]any{
				"instanceId": live.VM["instanceId"], "at": platformstate.ServerNowMarker,
				"uid": s["uid"], "slug": s["slug"], "leaseId": s["leaseId"], "generation": s["generation"],
				"assignedAt": s["assignedAt"], "assignmentEpoch": s["assignmentEpoch"],
				"epoch": max(number(s["epoch"]), number(s["wakeEpoch"])), "eventFromMs": s["eventFromMs"],
			}
		}
		if disconnected && sameOwner {
			// The assignment can predate this reconciliation. Include posts
			// from its creation (or an in-place epoch transition) without
			// carrying over channel cursors from the old owner.
			var from any = platformstate.ServerNowMarker
			if reconnect {
				// Recovery is unconditional. Include posts arriving after
				// retirement even when no further wake signal is recorded.
				from = max(number(s["at"]), a.CreatedAt, activated)
				delete(home, "idleDisconnected")
			}
			// Cutover starts routing at the serving assignment. A later
			// lease activation cannot move that boundary forward.
			if a.CreatedAt > number(s["assignedAt"]) {
				from = a.CreatedAt
			} else if int64(a.Epoch) != number(s["assignmentEpoch"]) && a.UpdatedAt >= number(s["eventFromMs"]) && a.UpdatedAt > 0 {
				from = max(a.CreatedAt, a.UpdatedAt)
			} else if activated > 0 {
				// The lease can turn over without a new assignment. Include
				// posts since activation, bounded by this guest's disconnect.
				from = max(activated, a.CreatedAt, number(s["eventFromMs"]))
			}
			now := d.now().UnixMilli()
			epoch := max(now, number(s["epoch"])+1, number(s["wakeEpoch"])+1, a.CreatedAt)
			home["idleSleep"] = map[string]any{
				"epoch": epoch, "uid": a.UID, "slug": a.Slug, "assignmentEpoch": a.Epoch, "assignedAt": a.CreatedAt,
				"leaseId": allocation.LeaseID, "generation": allocation.Generation, "instanceId": live.VM["instanceId"],
				"prepared": true, "eventFromMs": from, "wakeRequestedAt": platformstate.ServerNowMarker,
			}
		}
		at := number(home["parkRequestedAt"])
		if home["returnOperationId"] == nil && s["prepared"] == true && at > 0 && at >= number(s["epoch"]) &&
			at == number(home["checkpointRequestedAt"]) && (s["checkpointAt"] == nil || number(s["checkpointAt"]) == at) {
			delete(home, "parkRequestedAt")
			delete(home, "checkpointRequestedAt")
			if at == number(home["checkpointAcknowledgedAt"]) && live.VM["status"] == "RUNNING" {
				delete(home, "checkpointAcknowledgedAt")
			}
		}
		return tx.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": home}, &platformstate.FleetRegistryFence{Revision: live.Revision})
	})
}

// Neither a retained instance nor its owner metadata proves that this guest
// still owns the conversation. Only replay into the exact serving assignment.
func sameIdleVM(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, a *platformstate.GatewayAssignment) bool {
	s := nestedMap(rt.VMHome, "idleSleep")
	return rt.HasWakeOwner() && a != nil && a.State == "serving" && a.UID == value(root.OwnerUID) && a.Slug == value(root.BuilderSlug) && s["uid"] == a.UID && s["slug"] == a.Slug &&
		number(s["assignmentEpoch"]) == int64(a.Epoch) && number(s["assignedAt"]) == a.CreatedAt && number(s["epoch"]) >= a.CreatedAt && number(s["epoch"]) > 0 &&
		root.Allocation != nil && s["leaseId"] == root.Allocation.LeaseID && number(s["generation"]) == int64(root.Allocation.Generation) && s["instanceId"] == rt.VM["instanceId"]
}

// Serialize changes with activity, checkpoint and owner updates. Never issue
// a supervisor RPC inside a transaction that may retry. Passing nil verifies
// the live receipt immediately before contacting the guest.
func (d *deploymentReconciler) withIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, update func(map[string]any, *platformstate.GatewayAssignment)) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.idle-vm", ReadOnly: update == nil}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		live, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		owner, err := tx.Users.Get(ctx, value(root.OwnerUID))
		if err != nil {
			return err
		}
		assigned, err := tx.Gateways.GetAssignment(ctx, root.GatewayID, value(root.OwnerUID))
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || live == nil || !live.HasWakeOwner() ||
			live.VM["instanceId"] != rt.VM["instanceId"] || live.VM["startedAt"] != rt.VM["startedAt"] ||
			live.VM["status"] != rt.VM["status"] || live.VM["internalIp"] != rt.VM["internalIp"] ||
			!leaseCurrent(root, owner) || checkVMStorage(root, owner) != nil ||
			assigned == nil || assigned.State != "serving" || assigned.Slug != value(root.BuilderSlug) {
			return errIdleVMChanged
		}
		var activityFrom int64
		if rt.VMHome["idleSleep"] == nil {
			// Activity can race the schedule lookup. Recheck the deadline
			// before creating the receipt even if another writer also bumped
			// the registry revision.
			now := d.now().UnixMilli()
			if number(rt.VMHome["idleActivityAt"]) > 0 {
				at, err := tx.FleetRegistry.ServerNowMillis(ctx)
				if err != nil {
					return err
				}
				idle := d.idleVMDurationMs()
				// A post signed just before this transaction may reach the
				// recorder later. Accept current-lease activity within the idle
				// interval, without replaying that whole interval on every wake.
				activityFrom = max(at-idle+1, assigned.CreatedAt, assigned.UpdatedAt, number(owner.ActivationLease["activeAt"]))
				if now < number(live.VMHome["idleRetryAfter"]) || at-number(live.VMHome["idleActivityAt"]) < idle ||
					now-max(number(owner.ActivationLease["lastActiveAt"]), number(owner.ActivationLease["activeAt"])) < idle {
					return errIdleVMActive
				}
			}
			if live.Revision != rt.Revision || owner.ActivationLease["returnRequestedAt"] != nil || owner.ActivationLease["returnOperationId"] != nil {
				return errIdleVMChanged
			}
		} else {
			expected, actual := nestedMap(rt.VMHome, "idleSleep"), nestedMap(live.VMHome, "idleSleep")
			if !sameIdleVM(root, live, assigned) || actual["epoch"] != expected["epoch"] || actual["wakeEpoch"] != expected["wakeEpoch"] ||
				actual["stage"] != expected["stage"] || actual["prepared"] != expected["prepared"] ||
				live.VMHome["parkRequestedAt"] != rt.VMHome["parkRequestedAt"] || live.VMHome["checkpointRequestedAt"] != rt.VMHome["checkpointRequestedAt"] ||
				live.VMHome["returnOperationId"] != nil || live.VMStopOnPark != nil {
				return errIdleVMChanged
			}
			if update == nil && expected["stage"] == "preparing" && expected["wakeRequestedAt"] == nil && actual["wakeRequestedAt"] != nil {
				return errIdleVMActive
			}
		}
		if update == nil {
			if live.VMHome["parkRequestedAt"] != nil || live.VMHome["checkpointRequestedAt"] != nil || live.VMHome["returnOperationId"] != nil || live.VMStopOnPark != nil {
				return errIdleVMChanged
			}
			return nil
		}
		next := map[string]any{}
		maps.Copy(next, live.VMHome)
		update(next, assigned)
		// Work may arrive between claiming an idle cycle and beginning
		// preparation, including while a controller is restarting.
		before, after := nestedMap(rt.VMHome, "idleSleep"), nestedMap(next, "idleSleep")
		if before == nil && after != nil && activityFrom > 0 {
			after["activityFromMs"] = activityFrom
		}
		if before == nil || before["stage"] == "requested" && after["stage"] == "preparing" {
			if after != nil && number(after["epoch"]) < assigned.CreatedAt {
				return errIdleVMDeferred
			}
			ops, err := tx.Journal.ListOperationsForUID(ctx, owner.UID, "", []string{"pending", "running"})
			if err != nil {
				return err
			}
			if len(ops) > 0 {
				return errIdleVMDeferred
			}
		}
		return tx.FleetRegistry.Patch(ctx, root.GatewayID, map[string]any{"vmHome": next}, &platformstate.FleetRegistryFence{Revision: live.Revision})
	})
}

func (d *deploymentReconciler) finishIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	return d.withIdleVM(ctx, root, rt, func(home map[string]any, _ *platformstate.GatewayAssignment) {
		now := d.now().UnixMilli()
		if nestedMap(home, "idleSleep")["returnRequestedAt"] != nil {
			// A return can cancel a checkpoint without changing VM start
			// time. Give placement a retry window without faking user activity.
			home["idleRetryAfter"] = now + int64(5*time.Minute/time.Millisecond)
		} else {
			// A busy or recovering guest gets a retry delay, not an invented
			// activity timestamp. Only user activity advances idleActivityAt.
			home["idleRetryAfter"] = now + d.idleVMDurationMs()
		}
		delete(home, "idleSleep")
	})
}

// A missing schedule ledger defers an optional sleep and wakes a sleeping
// guest. In either case the regular VM observation path remains available.
func (d *deploymentReconciler) idleVMSchedule(ctx context.Context, id, uid string, saved int64) (*int64, bool) {
	store := &loops.PlatformSleepReaperStore{Store: d.store}
	next, err := sleepdriver.ReadSchedule(ctx, store, id, uid)
	// Retain the earliest checkpoint deadline, even if the ledger changes.
	if saved > 0 && (next == nil || saved < *next) {
		next = &saved
	}
	if err == nil && next != nil {
		// VM resume needs a lead time. Sample the same database clock
		// after the lookup, independent of the controller's epoch clock.
		var at int64
		at, err = store.DatabaseTime(ctx)
		if err == nil {
			return next, *next <= at+idleVMTransitionMs
		}
	}
	if err != nil && d.logger != nil {
		d.logger.Warn("could not check VM schedule before sleep", servicelogger.Fields{"gatewayId": id, "error": err.Error()})
	}
	return nil, err != nil
}

// Enrolment is per gateway. The root stays running throughout an idle cycle.
// A paused root has separate operator custody and never auto-starts on chat.
func (d *deploymentReconciler) reconcileIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription, rollout bool) (bool, error) {
	id := root.GatewayID
	enabled := slices.Contains(strings.Split(d.env["SLEEP_VM_GATEWAYS"], ","), id)
	s := nestedMap(rt.VMHome, "idleSleep")
	// Fresh connectivity alone does not prove that missed work was
	// replayed. Resume this same guest even if enrollment was removed.
	pending := nestedMap(rt.VMHome, "idleDisconnected")
	if s == nil && pending != nil && pending["instanceId"] == rt.VM["instanceId"] && pending["uid"] == value(root.OwnerUID) &&
		pending["slug"] == value(root.BuilderSlug) && rt.HasWakeOwner() && root.GatewayClass == "isolated" && root.DesiredStatus == "running" &&
		root.Allocation != nil && root.Allocation.Kind == "disposable-builder" && root.EphemeralWriter == nil &&
		rt.VMHome["returnOperationId"] == nil && rt.VMHome["durableRebuildRetiredHome"] == nil && rt.VMHome["durableRebuildCandidate"] == nil {
		err := d.retireStaleIdleVM(ctx, root, rt)
		if !errors.Is(err, errIdleVMDeferred) {
			return true, err
		}
	}
	if !enabled && s == nil {
		if rt.VMHome["idleActivityAt"] != nil {
			home := maps.Clone(rt.VMHome)
			delete(home, "idleActivityAt")
			delete(home, "idleRetryAfter")
			return true, d.store.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": home}, &platformstate.FleetRegistryFence{Revision: rt.Revision})
		}
		return false, nil
	}
	if s != nil {
		assigned, err := d.store.Gateways.GetAssignment(ctx, id, value(root.OwnerUID))
		if err != nil {
			return true, err
		}
		if !sameIdleVM(root, rt, assigned) {
			return true, d.retireStaleIdleVM(ctx, root, rt)
		}
	}
	if root.GatewayClass != "isolated" || root.DesiredStatus != "running" ||
		root.Allocation == nil || root.Allocation.Kind != "disposable-builder" || root.EphemeralWriter != nil ||
		root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || rt.Release != root.DesiredRelease ||
		rt.VMHome["returnOperationId"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil || rt.VMHome["durableRebuildCandidate"] != nil {
		return false, nil
	}
	now := d.now().UnixMilli()
	if s == nil {
		if rt.IdleCoachPending() || !rt.HasWakeOwner() || !eligibleVM(root, rt, vm) || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.Heartbeat["status"] != "ready" {
			return false, nil
		}
		if d.vmSleep == nil {
			return true, errors.New("VM sleep supervisor unavailable")
		}
		last := number(rt.VMHome["idleActivityAt"])
		idle := d.idleVMDurationMs()
		if now < number(rt.VMHome["idleRetryAfter"]) || last != 0 && now-number(rt.VM["startedAt"]) < idle {
			return false, nil
		}
		// Enrollment and Mattermost activity share the PostgreSQL clock.
		if last != 0 {
			at, err := d.store.FleetRegistry.ServerNowMillis(ctx)
			if err != nil {
				return true, err
			}
			if at-last < idle {
				return false, nil
			}
		}
		owner, err := d.store.Users.Get(ctx, value(root.OwnerUID))
		if err != nil {
			return true, err
		}
		if !leaseCurrent(root, owner) || owner.ActivationLease["returnRequestedAt"] != nil || checkVMStorage(root, owner) != nil {
			return false, nil
		}
		if !net.ParseIP(vm.InternalIP).IsPrivate() || !d.vmSleep.SupportsIdleSleep(ctx, id, "http://"+vm.InternalIP) {
			return false, nil
		}
		if last == 0 {
			err := d.withIdleVM(ctx, root, rt, func(h map[string]any, _ *platformstate.GatewayAssignment) {
				delete(h, "idleDisconnected")
				h["idleActivityAt"] = platformstate.ServerNowMarker
			})
			if errors.Is(err, errIdleVMDeferred) {
				return false, nil
			}
			return true, err
		}
		if now-max(number(owner.ActivationLease["lastActiveAt"]), number(owner.ActivationLease["activeAt"])) < idle {
			return false, nil
		}
		next, due := d.idleVMSchedule(ctx, id, owner.UID, 0)
		if due {
			return false, nil
		}
		// Persist the replay floor before disconnecting. An inbound post can
		// now set wakeRequestedAt even during the supervisor round trip.
		err = d.withIdleVM(ctx, root, rt, func(h map[string]any, a *platformstate.GatewayAssignment) {
			delete(h, "idleRetryAfter")
			h["idleSleep"] = map[string]any{
				// Ingress timestamps are on the PostgreSQL clock. The
				// controller epoch only sequences lifecycle operations.
				"stage": "requested", "eventFromMs": platformstate.ServerNowMarker,
				"epoch": now, "uid": a.UID, "slug": a.Slug, "assignmentEpoch": a.Epoch, "assignedAt": a.CreatedAt,
				"leaseId": root.Allocation.LeaseID, "generation": root.Allocation.Generation, "instanceId": vm.ID, "nextWakeAt": next,
			}
		})
		if errors.Is(err, errIdleVMDeferred) {
			return false, nil
		}
		if errors.Is(err, errIdleVMActive) {
			return true, nil
		}
		if err != nil {
			return true, err
		}
		rt, err = d.store.FleetRegistry.Get(ctx, id)
		if err != nil {
			return true, err
		}
		if rt == nil {
			return true, errIdleVMChanged
		}
		s = nestedMap(rt.VMHome, "idleSleep")
	}
	owner, err := d.store.Users.Get(ctx, value(root.OwnerUID))
	if err != nil {
		return true, err
	}
	if s == nil || d.vmSleep == nil || !leaseCurrent(root, owner) || checkVMStorage(root, owner) != nil {
		return true, errIdleVMChanged
	}
	// Schedule resolution and the claim transaction may have consumed
	// part of the time reserved for wake-up since enrollment.
	now = d.now().UnixMilli()
	epoch := number(s["epoch"])
	next := number(s["nextWakeAt"])
	wake := rollout || !enabled || s["wakeRequestedAt"] != nil ||
		owner.ActivationLease["returnRequestedAt"] != nil || d.idleVMLeaseActive(owner, epoch)
	// The initial deadline is a conservative bound. Owner tickets can
	// also appear or move earlier while preparing, parked or suspended.
	if !wake {
		_, wake = d.idleVMSchedule(ctx, id, owner.UID, next)
		now = d.now().UnixMilli()
	}
	// Only the pass claiming preparation can safely interpret a busy
	// response. A persisted preparing receipt may already be disconnected.
	claimPrepare := s["stage"] == "requested"
	if claimPrepare {
		if wake || now-epoch >= idleVMTransitionMs {
			return true, d.finishIdleVM(ctx, root, rt)
		}
		// Commit the start before the RPC. A crash after this point is an
		// uncertain preparation and needs resume even if the response was lost.
		var cancelled bool
		err := d.withIdleVM(ctx, root, rt, func(home map[string]any, _ *platformstate.GatewayAssignment) {
			intent := nestedMap(home, "idleSleep")
			cancelled = intent["wakeRequestedAt"] != nil
			if !cancelled {
				intent["stage"] = "preparing"
			}
		})
		if errors.Is(err, errIdleVMDeferred) {
			return true, d.finishIdleVM(ctx, root, rt)
		}
		if err != nil {
			return true, err
		}
		if cancelled {
			return true, d.finishIdleVM(ctx, root, rt)
		}
		// Subsequent checks must observe the same phase that we claimed.
		s["stage"] = "preparing"
	}
	if rt.VMHome["parkRequestedAt"] != nil {
		if vm.Status == "RUNNING" && s["wakeRequestedAt"] == nil && (wake || now-epoch > idleVMTransitionMs) {
			return true, d.withIdleVM(ctx, root, rt, func(home map[string]any, _ *platformstate.GatewayAssignment) {
				intent := nestedMap(home, "idleSleep")
				if intent["wakeRequestedAt"] == nil {
					intent["wakeRequestedAt"] = now
				}
				if owner.ActivationLease["returnRequestedAt"] != nil && intent["returnRequestedAt"] == nil {
					intent["returnRequestedAt"] = now
				}
			})
		}
		return true, d.parkAssignedVM(ctx, root, rt, vm)
	}
	if number(rt.VMInstance["replicas"]) == 0 {
		// The normal resume path verifies the pinned release, checkpoint,
		// active lease and same serving assignment before touching GCE.
		return !wake && vm.Status == "SUSPENDED", nil
	}
	if vm.Status != "RUNNING" {
		return false, nil
	}
	if !currentOwnerVMIdentity(root, rt, vm) || !net.ParseIP(vm.InternalIP).IsPrivate() {
		return true, errIdleVMChanged
	}
	if err := d.withIdleVM(ctx, root, rt, nil); err != nil {
		if claimPrepare && errors.Is(err, errIdleVMActive) {
			return true, d.finishIdleVM(ctx, root, rt)
		}
		return true, err
	}
	target := sleepdriver.GatewaySleepTarget{GatewayID: id, SleepEpoch: max(epoch, number(s["wakeEpoch"])), PreviousOrigin: "http://" + vm.InternalIP}
	if claimPrepare {
		return true, d.prepareIdleVM(ctx, root, rt, target)
	}
	if state := nestedMap(rt.Heartbeat, "openclawProcess")["state"]; state == "held" || state == "hydrated" {
		// A stale process heartbeat can hold us here even before the first
		// post-wake RPC. Bound that wait independently of the cron window.
		if began := number(s["wakeAttemptAt"]); began == 0 {
			if err := d.withIdleVM(ctx, root, rt, func(home map[string]any, _ *platformstate.GatewayAssignment) {
				intent := nestedMap(home, "idleSleep")
				if intent["wakeAttemptAt"] == nil {
					intent["wakeAttemptAt"] = now
				}
				if intent["wakeRequestedAt"] == nil {
					intent["wakeRequestedAt"] = now
				}
			}); err != nil {
				return true, err
			}
		} else if rollout && now-began >= idleVMTransitionMs {
			return true, errIdleVMWakeUnavailable
		}
		return true, d.resumeOwnedVM(ctx, root, rt, vm)
	}
	return true, d.postWakeIdleVM(ctx, root, rt, target)
}

// Lock and revalidate ownership for exactly one lifecycle call. The
// registry stays writable for wake requests during the bounded call.
func (d *deploymentReconciler) callIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, run func(context.Context, map[string]any, *platformstate.PlatformUserRecord) error) error {
	id := root.GatewayID
	s := nestedMap(rt.VMHome, "idleSleep")
	rpcCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	uid := value(root.OwnerUID)
	return d.store.WithIdleVMOwner(rpcCtx, id, uid, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(rpcCtx, id)
		if err != nil {
			return err
		}
		owner, err := tx.Users.Get(rpcCtx, uid)
		if err != nil {
			return err
		}
		assigned, err := tx.Gateways.GetAssignment(rpcCtx, id, uid)
		if err != nil {
			return err
		}
		live, err := tx.FleetRegistry.Get(rpcCtx, id)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || live == nil || !leaseCurrent(root, owner) || checkVMStorage(root, owner) != nil ||
			!sameIdleVM(root, live, assigned) || live.VM["startedAt"] != rt.VM["startedAt"] || live.VM["internalIp"] != rt.VM["internalIp"] ||
			live.VM["instanceId"] != rt.VM["instanceId"] || live.VM["status"] != "RUNNING" || live.VMHome["checkpointRequestedAt"] != nil || live.VMHome["returnOperationId"] != nil || live.VMStopOnPark != nil {
			return errIdleVMChanged
		}
		actual := nestedMap(live.VMHome, "idleSleep")
		if actual["epoch"] != s["epoch"] || actual["wakeEpoch"] != s["wakeEpoch"] || actual["stage"] != s["stage"] || actual["prepared"] != s["prepared"] {
			return errIdleVMChanged
		}
		return run(rpcCtx, actual, owner)
	})
}

func (d *deploymentReconciler) prepareIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, target sleepdriver.GatewaySleepTarget) error {
	id, epoch := target.GatewayID, target.SleepEpoch
	var resp sleepdriver.PrepareSleepResponse
	err := d.callIdleVM(ctx, root, rt, func(rpcCtx context.Context, actual map[string]any, owner *platformstate.PlatformUserRecord) error {
		if actual["wakeRequestedAt"] != nil || owner.ActivationLease["returnRequestedAt"] != nil || d.idleVMLeaseActive(owner, epoch) {
			return errIdleVMActive
		}
		var err error
		resp, err = d.vmSleep.PrepareSleep(rpcCtx, target, sleepdriver.PrepareSleepRequest{GatewayID: id, Epoch: epoch, IdleSinceMs: number(rt.VMHome["idleActivityAt"])})
		return err
	})
	var busy *sleepdriver.PrepareSleepBusyError
	if errors.Is(err, errIdleVMActive) || errors.As(err, &busy) && busy.Reason == "busy" {
		return d.finishIdleVM(ctx, root, rt)
	}
	if err != nil {
		return err
	}
	if !resp.Ready || !resp.MattermostSuspended || !resp.DatabaseSuspended || resp.Epoch != epoch {
		return errors.New("VM suspension unconfirmed")
	}
	_, due := d.idleVMSchedule(ctx, id, value(root.OwnerUID), number(nestedMap(rt.VMHome, "idleSleep")["nextWakeAt"]))
	return d.withIdleVM(ctx, root, rt, func(h map[string]any, _ *platformstate.GatewayAssignment) {
		intent := nestedMap(h, "idleSleep")
		// A recovery dispatched after prepare returned owns the replay
		// inputs even if the supervisor response was lost.
		if intent["wakeDispatch"] != nil {
			return
		}
		delete(intent, "stage")
		intent["prepared"] = true
		intent["lastSeenPostByChannel"] = resp.LastSeenPostByChannel
		at := d.now().UnixMilli()
		if intent["wakeRequestedAt"] == nil && due {
			intent["wakeRequestedAt"] = at
		}
		if intent["wakeRequestedAt"] == nil {
			intent["checkpointAt"] = at
			h["checkpointRequestedAt"], h["parkRequestedAt"] = at, at
		}
	})
}

func (d *deploymentReconciler) postWakeIdleVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, target sleepdriver.GatewaySleepTarget) error {
	id, epoch := target.GatewayID, target.SleepEpoch
	// Freeze the replay start and cursors before dispatch. Leave the end
	// unset: the supervisor checkpoints its first accepted timestamp per
	// epoch. A crash before that RPC must not truncate cron recovery.
	var claim int64
	if err := d.withIdleVM(ctx, root, rt, func(home map[string]any, _ *platformstate.GatewayAssignment) {
		intent := nestedMap(home, "idleSleep")
		claim = number(intent["wakeDispatch"]) + 1
		intent["wakeDispatch"] = claim
		if intent["wakeAttemptAt"] == nil {
			intent["wakeAttemptAt"] = d.now().UnixMilli()
		}
		if intent["wakeRequestedAt"] == nil {
			intent["wakeRequestedAt"] = platformstate.ServerNowMarker
		}
	}); err != nil {
		return err
	}
	err := d.callIdleVM(ctx, root, rt, func(rpcCtx context.Context, actual map[string]any, _ *platformstate.PlatformUserRecord) error {
		if number(actual["wakeDispatch"]) != claim {
			return errIdleVMChanged
		}
		seen := map[string]string{}
		for channel, post := range nestedMap(actual, "lastSeenPostByChannel") {
			seen[channel], _ = post.(string)
		}
		sleptAt := number(actual["eventFromMs"])
		if sleptAt == 0 {
			sleptAt = number(actual["epoch"])
		}
		sleptAt = max(sleptAt, number(actual["assignedAt"]))
		resp, err := d.vmSleep.PostWake(rpcCtx, target.PreviousOrigin, target, sleepdriver.PostWakeRequest{
			GatewayID: id, Epoch: epoch, WakeMode: platformstate.WakeModeSnapshot,
			SleptAtMs: sleptAt, LastSeenPostByChannel: seen,
		})
		if err != nil {
			return errors.Join(errIdleVMWakeUnavailable, err)
		}
		if !resp.Ready || !resp.DatabaseResumed || !resp.MattermostResumed || !resp.CronReconciled || resp.Epoch != epoch {
			return errIdleVMWakeUnavailable
		}
		return nil
	})
	if err != nil {
		return err
	}
	return d.finishIdleVM(ctx, root, rt)
}
