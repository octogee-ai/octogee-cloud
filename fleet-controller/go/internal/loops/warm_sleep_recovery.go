package loops

import (
	"context"
	"errors"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

// Warm homes survive process restarts. Never use the Deployment reaper's
// empty-ref cold boot or scale-to-zero compensation on a claimed slot.
func (r *SleepReaper) reapWarmTransition(ctx context.Context, row platformstate.GatewaySleepState, res *ExpiredTransitionResult) error {
	id := row.GatewayID
	if r.tryLockGateway != nil {
		unlock := r.tryLockGateway(id)
		if unlock == nil {
			return nil
		}
		defer unlock()
	}
	if r.kubeClient == nil || r.driver == nil || r.driver.Name() != sleepdriver.WarmPoolGCSDriverName {
		r.warn("warm recovery needs Kubernetes and the warm home driver", id, nil)
		return nil
	}
	budget := r.recoveryBudget()
	rowCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	st, err := sleepdriver.InspectGatewayWorkload(rowCtx, r.kubeClient, r.namespace, id, r.edgePort)
	if claim := st.InterruptedWarmClaim; err == nil && claim != nil && row.SleepState == platformstate.SleepStateWaking && row.SnapshotRef != nil && *row.SnapshotRef != "" {
		// A crash after reservation can leave a Kubernetes-Ready standby.
		// Fence the stalled waker and guard against concurrent promotion.
		now := r.now().UnixMilli()
		if _, err := r.store.ClaimExpiredWaking(rowCtx, id, row.SleepEpoch, r.ownerIdentity, now, now+r.prepLeaseMs); err != nil {
			return err
		}
		return r.deleteWarmSlot(rowCtx, claim.Name, claim.UID, claim.ResourceVersion)
	}
	if err != nil || st.AmbiguousRollout {
		r.warn("cannot verify warm workload", id, err)
		return nil
	}
	root, err := r.store.GetGatewayRoot(rowCtx, id)
	if err != nil || root == nil {
		return err
	}
	preparing := row.SleepState == platformstate.SleepStateSleepingPrep
	now := r.now().UnixMilli()
	if preparing && st.IsFullyStopped() {
		// The controller may have exited between PUT, Pod deletion and
		// CommitSleeping. Keep the original epoch until its archive exists.
		// Queue normal wake admission to resolve the owner and release afresh.
		driver, ok := r.driver.(*sleepdriver.WarmPoolGCSDriver)
		if !ok {
			return errors.New("warm home lookup unavailable")
		}
		ref, err := driver.UploadedHome(rowCtx, id, row.SleepEpoch)
		if err != nil || ref == "" {
			r.warn("waiting for uploaded warm home", id, err)
			return nil
		}
		release := int64(root.DesiredRelease)
		if root.LiveRelease != nil {
			release = int64(*root.LiveRelease)
		}
		var due *int64
		if root.DesiredStatus == "running" && root.RetirementClaim == nil {
			due = new(int64(1))
		}
		if err := r.store.CommitSleeping(rowCtx, id, row.SleepEpoch, ref, "", release, due, row.LastSeenPosts, now); err != nil {
			return err
		}
		res.ReapedPrep++
		return nil
	}

	running := root.DesiredStatus == "running" && root.RetirementClaim == nil
	if !st.IsFullyStopped() {
		// A replacement slot may have appeared during inspection. Only the
		// current pre-bound writer can receive PostWake or be retired.
		if st.ActivePods != 1 || st.ActivePod == nil || st.ActivePod.Terminating ||
			st.ActivePod.UID == "" || root.EphemeralWriter["podUid"] != st.ActivePod.UID ||
			root.EphemeralWriter["podName"] != st.ActivePod.Name {
			return nil
		}
		if running && !readyForWake(st) {
			return nil
		}
		if !running && preparing {
			return r.store.AbortSleepPrep(rowCtx, id, row.SleepEpoch, now, "stopped during warm sleep preparation")
		}
	}

	claim := r.store.ClaimExpiredWaking
	if preparing {
		claim = r.store.ClaimExpiredSleepPrep
	}
	epoch, err := claim(rowCtx, id, row.SleepEpoch, r.ownerIdentity, now, now+r.prepLeaseMs)
	if err != nil {
		return err
	}
	mode := platformstate.WakeModeSnapshot
	if row.WakeMode == platformstate.WakeModeColdUpgrade {
		mode = row.WakeMode
	}
	if st.IsFullyStopped() {
		if err := r.store.AbortWake(rowCtx, id, epoch, now, mode, "warm wake expired without an active pod"); err != nil {
			return err
		}
		res.ReapedWake++
		return nil
	}
	if !running {
		// Recheck stop intent under the claimed lease. Commit sleeping only
		// after a subsequent inspection observes that the Pod has exited.
		if running, err := r.isGatewayDesiredRunning(rowCtx, id); err != nil || running || st.DeploymentExists {
			return err
		}
		return r.deleteWarmSlot(rowCtx, st.ActivePod.Name, st.ActivePod.UID, "")
	}

	pod := st.ReadyPod
	outcome, err := r.completeReadyPodWake(ctx, rowCtx, id, epoch, mode, row.ReplayFrom(), row.LastSeenPosts, pod.Name, pod.UID, pod.Origin, budget)
	if outcome == readyPodWakePostFailed {
		r.warn("retaining warm wake for another PostWake attempt", id, err)
		return nil
	}
	if outcome == readyPodWakeCommitted {
		if preparing {
			res.ReapedPrep++
		} else {
			res.ReapedWake++
		}
	}
	return err
}

func (r *SleepReaper) deleteWarmSlot(ctx context.Context, name, uid, version string) error {
	pre := map[string]any{"uid": uid}
	if version != "" {
		pre["resourceVersion"] = version
	}
	path, err := kube.ResourcePath("v1", "Pod", r.namespace, name)
	if err != nil {
		return err
	}
	_, err = r.kubeClient.DeleteWithOptions(ctx, path, nil, map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": pre,
	})
	if kube.IsNotFoundError(err) || kube.IsConflictError(err) {
		return nil
	}
	return err
}
