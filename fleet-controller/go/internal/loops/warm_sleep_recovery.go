package loops

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

// Inspection by itself never proves that PostWake was sent. Preserve
// a known pre-resume phase through both empty and interrupted takeovers.
func warmInspectionOwner(row platformstate.GatewaySleepState) string {
	if row.TransitionOwner != nil && (*row.TransitionOwner == platformstate.WarmRestoring || *row.TransitionOwner == platformstate.WarmDiscarding) {
		return *row.TransitionOwner
	}
	return platformstate.WarmResuming
}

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
	hasHome := row.SnapshotRef != nil && strings.TrimSpace(*row.SnapshotRef) != ""
	st, err := sleepdriver.InspectGatewayWorkload(rowCtx, r.kubeClient, r.namespace, id, r.edgePort)
	if claim := st.InterruptedWarmClaim; err == nil && claim != nil && row.SleepState == platformstate.SleepStateWaking && hasHome {
		// A crash after reservation can leave a Kubernetes-Ready standby.
		// Fence the stalled waker and guard against concurrent promotion.
		now := r.now().UnixMilli()
		if _, err := r.store.ClaimExpiredWaking(rowCtx, id, row.SleepEpoch, warmInspectionOwner(row), now, now+r.prepLeaseMs); err != nil {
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
		if err != nil {
			r.warn("cannot verify uploaded warm home", id, err)
			return nil
		}
		if ref == "" {
			// Allow a late PUT. After the upload window, surface a durable
			// error and move this row out of the hot expired-transition queue.
			reported := row.LastSleepError != nil && strings.HasPrefix(*row.LastSleepError, "warm home missing")
			if row.TransitionDeadlineAt != nil && (reported || now-*row.TransitionDeadlineAt >= driver.WarmHomeUploadWindow().Milliseconds()) {
				return r.store.RecoverWarmPreparation(rowCtx, row, now, now+r.prepLeaseMs, "", "")
			}
			return nil
		}
		if err := driver.CleanupStoppedWarmSlot(rowCtx, r.namespace, id, root.EphemeralWriter); err != nil {
			r.warn("retrying interrupted warm slot cleanup", id, err)
			return nil
		}
		if err := r.store.CommitRecoveredWarmHome(rowCtx, row, ref); err != nil {
			return err
		}
		res.ReapedPrep++
		return nil
	}

	running := root.DesiredStatus == "running" && root.RetirementClaim == nil
	discardUnready := false
	if !st.IsFullyStopped() {
		// A controller may have exited before retiring the first Deployment.
		// Recheck the owner chain under the same lock used to resume a slot.
		if preparing && running && root.EphemeralWriter == nil && st.DeploymentExists && st.DeploymentUID != "" && st.ActivePods == 1 && st.ActivePod != nil && r.supervisor != nil {
			if err := r.resumeWarmPreparation(rowCtx, row, *st.ActivePod, st.DeploymentUID); err != nil {
				return err
			}
			res.ReapedPrep++
			return nil
		}
		// A replacement slot may have appeared during inspection. Only the
		// current pre-bound writer can receive PostWake or be retired.
		if st.ActivePods != 1 || st.ActivePod == nil || st.ActivePod.Terminating ||
			st.ActivePod.UID == "" || root.EphemeralWriter["podUid"] != st.ActivePod.UID ||
			root.EphemeralWriter["podName"] != st.ActivePod.Name {
			return nil
		}
		// Even a waking writer may already have replayed or changed its
		// home. A pause always requires a new archive of the live writer.
		if !running {
			if root.DesiredStatus != "paused" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || st.ActivePod.Origin == "" || r.supervisor == nil {
				return nil
			}
			return r.refreezePausedWarmPod(rowCtx, row, *st.ActivePod, now)
		}
		if preparing {
			if r.supervisor == nil {
				return nil
			}
			if !readyForWake(st) {
				return nil
			}
			if err := r.resumeWarmPreparation(rowCtx, row, *st.ReadyPod, ""); err != nil {
				r.warn("retaining warm preparation for recovery", id, err)
				return nil
			}
			res.ReapedPrep++
			return nil
		}
		if !readyForWake(st) {
			// Give a promoted slot one additional lease to finish starting.
			// The Pod resourceVersion prevents deletion if it turned Ready.
			if warmInspectionOwner(row) == platformstate.WarmResuming {
				r.warn("retaining unready writer that may have resumed", id, nil)
				return nil
			}
			if !hasHome || st.DeploymentExists || st.ActivePod.ResourceVersion == "" ||
				row.TransitionDeadlineAt == nil || now-*row.TransitionDeadlineAt < r.prepLeaseMs {
				return nil
			}
			discardUnready = true
		}
	}

	// Never destroy the only home or manufacture a sleeping row that
	// cannot pass wake admission, even for a legacy reference-less wake.
	if !hasHome && (!running || st.IsFullyStopped()) {
		r.warn("cannot roll back warm wake without an archive", id, nil)
		return nil
	}
	if discardUnready {
		verifier, ok := r.driver.(interface {
			HasWarmHome(context.Context, string, string) (bool, error)
		})
		if !ok {
			return errors.New("warm home verification unavailable")
		}
		if exists, err := verifier.HasWarmHome(rowCtx, id, *row.SnapshotRef); err != nil || !exists {
			r.warn("retaining warm writer without verified archive", id, err)
			return nil
		}
	}
	now = r.now().UnixMilli()
	owner := platformstate.WarmResuming
	// No PostWake is sent on an empty observation. Keep eligibility for
	// cleanup if a late promotion appears on the post-claim inspection.
	if st.IsFullyStopped() {
		owner = warmInspectionOwner(row)
	}
	if discardUnready {
		owner = platformstate.WarmDiscarding
	}
	epoch, err := r.store.ClaimExpiredWaking(rowCtx, id, row.SleepEpoch, owner, now, now+r.prepLeaseMs)
	if err != nil {
		return err
	}
	var release int64
	if row.SnapshotRelease != nil {
		release = *row.SnapshotRelease
	}
	mode := sleepdriver.WarmWakeMode(row.WakeMode, release, int64(root.DesiredRelease))
	if st.IsFullyStopped() {
		// A stalled waker may have promoted its slot between LIST and
		// takeover. Only a fresh, unambiguous empty workload authorizes abort.
		current, err := sleepdriver.InspectGatewayWorkload(rowCtx, r.kubeClient, r.namespace, id, r.edgePort)
		if err != nil || current.AmbiguousRollout || !current.IsFullyStopped() {
			r.warn("cannot confirm stopped warm workload after takeover", id, err)
			return nil
		}
		if err := r.store.AbortWake(rowCtx, id, epoch, now, mode, "warm wake expired without an active pod"); err != nil {
			return err
		}
		res.ReapedWake++
		return nil
	}
	if discardUnready {
		pod := st.ActivePod
		return r.store.GuardWarmDiscard(rowCtx, id, epoch, pod.Name, pod.UID, *row.SnapshotRef, func(ctx context.Context) error {
			return r.deleteWarmSlot(ctx, pod.Name, pod.UID, pod.ResourceVersion)
		})
	}

	pod := st.ReadyPod
	outcome, err := r.completeReadyPodWake(ctx, rowCtx, row, epoch, mode, pod.Name, pod.UID, pod.Origin, budget)
	if outcome == readyPodWakePostFailed {
		r.warn("retaining warm wake for another PostWake attempt", id, err)
		return nil
	}
	if outcome == readyPodWakeCommitted {
		res.ReapedWake++
	}
	return err
}

// A paused writer still owns the only live home. Re-quiesce it under a
// fresh lease before retrying Freeze. PostWake may already have reached
// the supervisor, which rejects another PrepareSleep at the same epoch.
func (r *SleepReaper) refreezePausedWarmPod(ctx context.Context, row platformstate.GatewaySleepState, pod sleepdriver.GatewayPodInfo, now int64) error {
	if err := r.store.RecoverWarmPreparation(ctx, row, now, now+r.prepLeaseMs, pod.Name, pod.UID); err != nil {
		return err
	}
	id := row.GatewayID
	target := sleepdriver.GatewaySleepTarget{GatewayID: id, Namespace: r.namespace, PodName: pod.Name, PodUID: pod.UID, PreviousOrigin: pod.Origin, SleepEpoch: row.SleepEpoch + 1, LastSeenPosts: row.LastSeenPosts}
	prep, err := r.supervisor.PrepareSleep(ctx, target, sleepdriver.PrepareSleepRequest{GatewayID: id, Epoch: target.SleepEpoch, IdleSinceMs: row.LastActivityAt, Force: true})
	if err != nil || !prep.Ready || prep.Epoch != target.SleepEpoch {
		r.warn("cannot prepare paused warm pod for archive", id, err)
		return nil
	}
	driver, ok := r.driver.(*sleepdriver.WarmPoolGCSDriver)
	if !ok {
		return errors.New("guarded warm freeze unavailable")
	}
	guard := func(stop func(context.Context) error) error {
		return r.store.GuardWarmFreeze(ctx, id, row.SleepEpoch+1, pod.Name, pod.UID, "paused", stop)
	}
	if err := guard(nil); err != nil {
		r.warn("paused warm preparation changed before upload", id, err)
		return nil
	}
	// Each claimed attempt owns its own PUT. Recovery reads only that
	// epoch after confirming the Pod has exited.
	if _, err := driver.FreezeWithGuard(ctx, target, guard); err != nil {
		r.warn("retaining paused warm preparation after archive failure", id, err)
	}
	return nil
}

// A running writer can resume a failed freeze at its current epoch.
// ResumePreparation locks stop intent and the transition, and rolls back on any callback error.
func (r *SleepReaper) resumeWarmPreparation(ctx context.Context, row platformstate.GatewaySleepState, pod sleepdriver.GatewayPodInfo, deploymentUID string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return r.store.ResumePreparation(ctx, row.GatewayID, row.SleepEpoch, "recovered expired warm preparation", pod.Origin, func(root *platformstate.GatewayRoot, live *platformstate.GatewaySleepState, through int64) error {
		if root == nil || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
			(deploymentUID == "" && (root.EphemeralWriter["podUid"] != pod.UID || root.EphemeralWriter["podName"] != pod.Name)) ||
			live == nil || live.SleepDriver != platformstate.SleepDriverWarmPoolGCS || live.TransitionDeadlineAt == nil || *live.TransitionDeadlineAt > through {
			return errors.New("warm preparation or writer changed before resume")
		}
		target := sleepdriver.GatewaySleepTarget{GatewayID: row.GatewayID, Namespace: r.namespace, PodName: pod.Name, PodUID: pod.UID, SleepEpoch: row.SleepEpoch, WakeMode: platformstate.WakeModeSnapshot, LastSeenPosts: live.LastSeenPosts}
		if deploymentUID != "" {
			d, ok := r.driver.(*sleepdriver.WarmPoolGCSDriver)
			pin, pinned := platformstate.PreparedDeployment(live.TransitionOwner)
			if !ok || !pinned || pin.DeploymentUID != deploymentUID || !pin.Owns(root) ||
				(pin.PodUID != pod.UID && (root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease)) {
				return errors.New("deployment changed before preparation resume")
			}
			// A paused original may be unready. A replacement must already be
			// ready on the same persistent home. Replay only, never freeze it.
			target.Preparation, target.PreviousOrigin = pin, pod.Origin
			if err := d.VerifySleepDeployment(ctx, target); err != nil {
				return err
			}
		}
		resp, err := r.supervisor.PostWake(ctx, pod.Origin, target, sleepdriver.PostWakeRequest{
			GatewayID: row.GatewayID, Epoch: row.SleepEpoch, WakeMode: target.WakeMode,
			SleptAtMs: live.ReplayFrom(), WokeAtMs: max(through, live.ReplayFrom()), LastSeenPostByChannel: live.LastSeenPosts,
		})
		if err != nil {
			return err
		}
		if !resp.Ready || resp.Epoch != row.SleepEpoch || resp.PodUID != pod.UID {
			return errors.New("supervisor did not confirm warm preparation resume")
		}
		if origin, ok := r.confirmPodBeforeCommit(ctx, row.GatewayID, pod.UID, pod.Origin); !ok || origin != pod.Origin {
			return errors.New("warm pod changed during preparation resume")
		}
		return nil
	})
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
