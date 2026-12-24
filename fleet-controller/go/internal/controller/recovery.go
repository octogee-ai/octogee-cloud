package controller

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"maps"
	"time"
)

type sourceRepair struct {
	d                                   *deploymentReconciler
	op                                  platformstate.OperationRecord
	gw                                  string
	ns                                  string
	input, images, payload, pair, fence recoveryMap
	authority                           sourcerecovery.Authority
	pod                                 kube.ObjectMeta
	run                                 kube.CommandRunner
}

func (d *deploymentReconciler) recoverSharedSource(ctx context.Context, op platformstate.OperationRecord) error {
	in := nestedMap(op.Input, "sourceRecovery")
	r := sourceRepair{d: d, op: op, gw: textField(op.Input, "gatewayId"), input: in, images: nestedMap(in, "images"), payload: nestedMap(in, "payload"), pair: nestedMap(in, "pairedRelease"), run: &kube.ExecCommandRunner{Timeout: 30 * time.Second}}
	if d.registry == nil || d.k8s == nil || r.gw == "" || op.StartedAt == nil || op.Input["restoreRecovery"] != nil {
		return sourcerecovery.ErrConflict
	}
	if err := r.verifyRegistry(ctx, d.registry); err != nil {
		return err
	}
	return r.advance(ctx)
}

func (r *sourceRepair) verifyRegistry(ctx context.Context, registry adminapi.ReleaseAuthority) error {
	images, e := adminapi.RecoveryImages(r.payload)
	if e != nil || !sourcerecovery.Same(images, r.images) {
		return sourcerecovery.ErrConflict
	}
	if snap := nestedMap(r.input, "supersede"); snap != nil {
		var healthyBuild string
		if r.d != nil && r.d.store != nil {
			rt, e := r.d.store.FleetRegistry.Get(ctx, r.gw)
			if e != nil {
				return e
			}
			if rt != nil {
				healthyBuild, _ = rt.OpenClawHealthyBuild.(string)
			}
		}
		if e := adminapi.VerifyPriorRelease(ctx, registry, snap, textField(r.payload, "openclawSourceSha"), healthyBuild); e != nil {
			return e
		}
	}
	for _, input := range []recoveryMap{r.input, r.pair} {
		if input == nil {
			continue
		}
		sha := textField(input, "sourceSha")
		if !hashPattern.MatchString(sha) {
			return sourcerecovery.ErrConflict
		}
		resolved, e := registry.ResolveBySourceSHA(ctx, sha)
		if e != nil {
			return e
		}
		if resolved == nil || resolved.SourceSHA != sha || !sourcerecovery.Same(input["payload"], resolved.Payload) || !hashPattern.MatchString(resolved.OpenClawSourceSHA) || resolved.OpenClawSourceSHA != r.payload["openclawSourceSha"] {
			return sourcerecovery.ErrConflict
		}
	}
	return nil
}

// claimed returns the operation and its gateway while this worker still holds
// the claim that it started with.
func (r *sourceRepair) claimed(ctx context.Context, tx *platformstate.Store) (*platformstate.OperationRecord, *platformstate.GatewayRoot, error) {
	cur, e := tx.Journal.GetOperation(ctx, r.op.ID)
	if e != nil {
		return nil, nil, e
	}
	if cur == nil || cur.Status != "running" || cur.Kind != "restart-gateway" || cur.StartedAt == nil || *cur.StartedAt != *r.op.StartedAt || cur.CompletedAt != nil || cur.CancellationRequestedAt != nil || cur.Revision != r.op.Revision || !sourcerecovery.Same(cur.Input, r.op.Input) {
		return nil, nil, sourcerecovery.ErrConflict
	}
	root, e := tx.Gateways.GetRoot(ctx, r.gw)
	if e != nil {
		return nil, nil, e
	}
	if root == nil || root.RetirementClaim != nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" && root.DesiredStatus != "draining" {
		return nil, nil, sourcerecovery.ErrConflict
	}
	return cur, root, nil
}

func (r *sourceRepair) fail(ctx context.Context, tx *platformstate.Store, reason string) error {
	now := r.d.now().UnixMilli()
	return tx.Journal.PatchOperation(ctx, r.op.ID, recoveryMap{"status": "failed", "completedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear, "error": reason}, opFence(r.op))
}

// endOutdated fails a recovery that changed nothing and whose captured
// authority can no longer match. Every retry would refuse it, and it would
// hold the gateway for ever. Any workload patch needs a dispatched fence, and
// the fence clears only with a receipt or with the end of the operation.
func (r *sourceRepair) endOutdated(ctx context.Context, w recoveryWorkload) (bool, error) {
	if w.dep.Spec["paused"] == true {
		return false, nil
	}
	ended := false
	e := r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-source.outdated"}, func(tx *platformstate.Store) error {
		ended = false
		cur, root, e := r.claimed(ctx, tx)
		if e != nil {
			return e
		}
		if cur.SourceRuntimeRecovery != nil || root.RuntimeRestartFence != nil {
			return nil
		}
		reason, e := sourcerecovery.Outdated(ctx, tx, root, r.input)
		if e != nil || reason == "" {
			return e
		}
		ended = true
		return r.fail(ctx, tx, reason)
	})
	return ended && e == nil, e
}

func (r *sourceRepair) check(ctx context.Context) error { return r.transaction(ctx, nil) }

type repairAction func(tx *platformstate.Store, root *platformstate.GatewayRoot) error

func (r *sourceRepair) transaction(ctx context.Context, action repairAction) error {
	return r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-source.recovery", ReadOnly: action == nil}, func(tx *platformstate.Store) error {
		cur, root, e := r.claimed(ctx, tx)
		if e != nil {
			return e
		}
		if receipt := cur.SourceRuntimeRecovery; receipt != nil {
			if root.RuntimeRestartFence != nil || receipt["gatewayId"] != r.gw || receipt["sourceSha"] != r.input["sourceSha"] || number(nestedMap(receipt, "release")["release"]) != int64(root.DesiredRelease) || !sourcerecovery.Same(receipt["images"], r.images) || receipt["completedAt"] == nil {
				return sourcerecovery.ErrConflict
			}
		} else {
			owner := r.op.ID
			predecessor := nestedMap(r.input, "supersede")
			if predecessor != nil && root.RuntimeRestartFence["attemptId"] != r.op.ID {
				owner = textField(predecessor, "operationId")
				if owner == "" || root.RuntimeRestartFence == nil {
					return sourcerecovery.ErrConflict
				}
			}
			a, e := sourcerecovery.CaptureFor(ctx, tx, root, r.op.ID, owner)
			if e != nil {
				return e
			}
			if !a.Matches(r.input) {
				return sourcerecovery.ErrConflict
			}
			f := root.RuntimeRestartFence
			if owner != r.op.ID {
				old, e := tx.Journal.GetOperation(ctx, owner)
				if e != nil {
					return e
				}
				captured, e := a.Predecessor(old, f, helm.CanonicalFingerprint)
				if e != nil || !sourcerecovery.Same(captured, predecessor) {
					return sourcerecovery.ErrConflict
				}
			} else if f != nil {
				t := nestedMap(f, "target")
				if f["phase"] != "dispatched" || nestedMap(f, "doctor")["requestId"] != cur.ID || t["podUid"] != r.pod.UID || t["podName"] != r.pod.Name || t["sourceSha"] != r.input["sourceSha"] || !a.MatchesTarget(t) || !sourcerecovery.Same(t["images"], r.images) {
					return sourcerecovery.ErrConflict
				}
				if r.fence != nil && !sourcerecovery.Same(f, r.fence) {
					return sourcerecovery.ErrConflict
				}
			} else if r.fence != nil {
				return sourcerecovery.ErrConflict
			}
			if (f == nil || owner != r.op.ID) && (r.pair != nil || r.input["sourceSha"] != r.d.env["BUILD_SHA"]) {
				payload := r.payload
				if r.pair != nil {
					payload = nestedMap(r.pair, "payload")
				}
				if e = adminapi.CheckSourcePair(ctx, tx, root, payload, r.d.now().UnixMilli()); e != nil {
					return e
				}
			}
			r.authority = a
			r.fence = f
		}
		if action != nil {
			return action(tx, root)
		}
		return nil
	})
}

var errUnregisteredAgent = errors.New("source recovery found an unregistered agent directory before restart; reconcile the roster before retrying")

func (r *sourceRepair) advance(ctx context.Context) error {
	if receipt := r.op.SourceRuntimeRecovery; receipt != nil {
		return r.resume(ctx, receipt)
	}
	w, e := r.workload(ctx)
	if e != nil {
		return e
	}
	if released, e := r.releaseUntouchedReplacedPod(ctx, w); released || e != nil {
		return e
	}
	if ended, e := r.endOutdated(ctx, w); ended || e != nil {
		return e
	}
	r.pod = w.pod.Metadata
	if e = r.check(ctx); e != nil {
		return e
	}
	if r.fence != nil && r.fence["attemptId"] != r.op.ID {
		return r.replaceFailed(ctx, w)
	}
	if r.fence == nil {
		if w.dep.Spec["paused"] == true {
			return sourcerecovery.ErrConflict
		}
		original, _, e := recoveryContainers(w.pod, false)
		if e != nil {
			return e
		}
		_, discoveryErr := r.probe(ctx, false)
		if discoveryErr != nil && !errors.Is(discoveryErr, errUnregisteredAgent) {
			return discoveryErr
		}
		current, e := r.workload(ctx)
		if e != nil {
			return e
		}
		if current.pod.Metadata.UID != r.pod.UID || !sourcerecovery.Same(current.identity(), w.identity()) || current.dep.Spec["paused"] == true {
			return sourcerecovery.ErrConflict
		}
		target := recoveryMap{"podUid": r.pod.UID, "podName": r.pod.Name, "sourceSha": r.input["sourceSha"], "images": r.images, "originalImages": original, "agents": r.authority.Agents, "schedulerStateRecovery": true, "postgresAgentStores": r.authority.Stores, "workload": w.identity()}
		return r.transaction(ctx, func(tx *platformstate.Store, root *platformstate.GatewayRoot) error {
			if root.RuntimeRestartFence != nil {
				return sourcerecovery.ErrConflict
			}
			// Ownership, operation revision and workload were rechecked after
			// discovery. Never release a restart fence or touch a foreign store.
			if discoveryErr != nil {
				return r.fail(ctx, tx, discoveryErr.Error())
			}
			f := recoveryMap{"gatewayId": r.gw, "kind": "source-recovery", "phase": "dispatched", "startedAt": r.d.now().UnixMilli(), "attemptId": r.op.ID, "auditId": r.op.ID, "doctor": recoveryMap{"requestId": r.op.ID}, "target": target}
			return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, nil, f)
		})
	}
	target := nestedMap(r.fence, "target")
	if !sourcerecovery.Same(w.identity(), target["workload"]) {
		return sourcerecovery.ErrConflict
	}
	pinned, e := r.pin(ctx, w, nestedMap(target, "originalImages"))
	if e != nil || !pinned {
		return e
	}
	installed := nestedMap(r.fence, "installedImage")
	doctor := nestedMap(r.fence, "doctor")
	if installed == nil {
		gatewayImageID, e := installedRecoveryPodImages(r.gw, w.pod, r.images)
		if e != nil {
			if waitingForRecoveryImages(r.gw, w.pod, nestedMap(target, "originalImages"), r.images) {
				return nil
			}
			return e
		}
		next := maps.Clone(r.fence)
		next["installedImage"] = recoveryMap{"podUid": r.pod.UID, "gatewayImageId": gatewayImageID, "verifiedAt": r.d.now().UnixMilli()}
		return r.transaction(ctx, func(tx *platformstate.Store, _ *platformstate.GatewayRoot) error {
			return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, r.fence, next)
		})
	}
	gatewayImageID, e := installedRecoveryPodImages(r.gw, w.pod, r.images)
	if e != nil {
		return e
	}
	if installed["podUid"] != r.pod.UID || installed["gatewayImageId"] != gatewayImageID {
		return sourcerecovery.ErrConflict
	}
	if doctor["startedAt"] == nil {
		return nil
	}
	if !podConditionReady(w.pod) || doctor["completedAt"] == nil {
		return r.failIfNotReady(ctx, doctor)
	}
	observed, e := observeSurgePods(r.gw, []kube.K8sObject{w.pod})
	if e != nil {
		return e
	}
	if installed["gatewayImageId"] != observed[0].ObservedGatewayImage {
		return sourcerecovery.ErrConflict
	}
	if !observed[0].Ready || doctor["completedAt"] == nil {
		return nil
	}
	_, _, e = r.authority.Doctor(r.fence, r.input, sourcerecovery.Boot{Gateway: r.gw, Pod: r.pod.Name, UID: r.pod.UID, Release: textField(doctor, "releaseKey"), Action: "healthy"})
	if e != nil {
		return e
	}
	proof, e := r.probe(ctx, true)
	if e != nil {
		return e
	}
	current, e := r.workload(ctx)
	if e != nil {
		return e
	}
	pods, e := observeSurgePods(r.gw, []kube.K8sObject{current.pod})
	if e != nil || !sourcerecovery.Same(current.identity(), w.identity()) || current.dep.Spec["paused"] != true || !sourcerecovery.Same(pods, observed) {
		return sourcerecovery.ErrConflict
	}
	return r.finish(ctx, w, proof)
}

func (r *sourceRepair) finish(ctx context.Context, w recoveryWorkload, proof recoveryMap) error {
	return r.transaction(ctx, func(tx *platformstate.Store, root *platformstate.GatewayRoot) error {
		now := r.d.now().UnixMilli()
		note := sourceRepairNote
		release, e := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: r.gw, ExpectedLatestRelease: root.LatestRelease, CreatedAt: now, CreatedBy: r.op.ID, SourceRelease: root.LiveRelease, Note: &note, Payload: r.payload, PayloadHash: helm.CanonicalFingerprint(r.payload), Activate: true, UpdatedBy: r.op.ID})
		if e != nil {
			return e
		}
		id, e := tx.Journal.EnqueueOperation(ctx, recoveryMap{"kind": "rollout", "status": "pending", "origin": "operator", "createdBy": r.op.ID, "createdAt": now, "gatewayId": r.gw, "input": recoveryMap{"gatewayId": r.gw, "targetRelease": release, "imageTag": r.payload["imageTag"], "imageRepository": r.payload["imageRepository"]}, "steps": []any{}})
		if e != nil {
			return e
		}
		receipt := recoveryMap{"gatewayId": r.gw, "sourceSha": r.input["sourceSha"], "images": r.images, "podUid": r.pod.UID, "doctor": r.fence["doctor"], "installedImage": r.fence["installedImage"], "managementHealth": proof, "completedAt": now, "workload": w.identity(), "release": recoveryMap{"release": release, "operationId": id}}
		if e = tx.Journal.PatchOperation(ctx, r.op.ID, recoveryMap{"sourceRuntimeRecovery": receipt, "lastProgressAt": now}, opFence(r.op)); e != nil {
			return e
		}
		return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, r.fence, nil)
	})
}

func (r *sourceRepair) checkResumed(dep kube.K8sObject, receipt recoveryMap) error {
	id := nestedMap(receipt, "workload")
	m := dep.Metadata
	ns := valueOr(r.ns, valueOr(r.pod.Namespace, r.d.gatewayNS()))
	if m.Name != "octogee-gateway-"+r.gw || m.Name != id["deploymentName"] || m.UID == "" || m.UID != id["deploymentUid"] || m.Namespace != ns || m.ResourceVersion == "" || m.DeletionTimestamp != "" || number(dep.Spec["replicas"]) != 1 || dep.Spec["paused"] == true {
		return sourcerecovery.ErrConflict
	}
	_, err := recoveryPatch(dep, true, r.images, r.images)
	return err
}

func (r *sourceRepair) resume(ctx context.Context, receipt recoveryMap) error {
	if e := r.check(ctx); e != nil {
		return e
	}
	// Updating the Deployment template would replace the only writer.
	// The running installation is already pinned on the pod and both
	// controllers. Leave it paused until the draining source is retired.
	if drainingRepairInput(r.input) {
		return r.settleDraining(ctx)
	}
	ns, e := r.namespace(ctx)
	if e != nil {
		return e
	}
	path, e := kube.ResourcePath("apps/v1", "Deployment", ns, "octogee-gateway-"+r.gw)
	if e != nil {
		return e
	}
	var current kube.K8sObject
	ok, e := r.d.k8s.Get(ctx, path, &current)
	if e != nil {
		return e
	}
	if !ok {
		return sourcerecovery.ErrConflict
	}
	if current.Spec["paused"] == true {
		w, e := r.workload(ctx)
		if e != nil {
			return e
		}
		if !sourcerecovery.Same(w.identity(), receipt["workload"]) || w.dep.Spec["paused"] != true || w.pod.Metadata.UID != receipt["podUid"] {
			return sourcerecovery.ErrConflict
		}
		for _, obj := range []kube.K8sObject{w.dep, w.rs} {
			if _, e := recoveryPatch(obj, true, r.images, r.images); e != nil {
				return e
			}
		}
		if e := r.patch(ctx, "deployment", w.dep, []recoveryMap{{"op": "replace", "path": "/spec/paused", "value": false}}); e != nil {
			return e
		}
		current = kube.K8sObject{}
		ok, e = r.d.k8s.Get(ctx, path, &current)
		if e != nil {
			return e
		}
		if !ok {
			return errors.New("source recovery deployment resume not acknowledged")
		}
	}
	// A retry after unpausing may already see a replacement ReplicaSet.
	if e := r.checkResumed(current, receipt); e != nil {
		return e
	}
	return r.transaction(ctx, func(tx *platformstate.Store, _ *platformstate.GatewayRoot) error {
		return tx.Journal.PatchOperation(ctx, r.op.ID, recoveryMap{"status": "succeeded", "completedAt": r.d.now().UnixMilli(), "output": recoveryMap{"gatewayId": r.gw, "release": receipt["release"]}}, opFence(r.op))
	})
}

func (r *sourceRepair) replaceFailed(ctx context.Context, w recoveryWorkload) error {
	prior := nestedMap(r.input, "supersede")
	oldID := textField(prior, "operationId")
	f := nestedMap(prior, "fence")
	target := nestedMap(f, "target")
	if oldID == "" || oldID == r.op.ID || target["podUid"] != w.pod.Metadata.UID || target["podName"] != w.pod.Metadata.Name || !sourcerecovery.Same(w.identity(), target["workload"]) {
		return sourcerecovery.ErrConflict
	}
	original := nestedMap(target, "images")
	gatewayImageID, e := installedRecoveryPodImages(r.gw, w.pod, original)
	if e != nil {
		return e
	}
	if installed := nestedMap(f, "installedImage"); installed != nil {
		if installed["podUid"] != w.pod.Metadata.UID || installed["gatewayImageId"] != gatewayImageID {
			return sourcerecovery.ErrConflict
		}
	}
	for i, obj := range []kube.K8sObject{w.pod, w.dep, w.rs} {
		if _, e := recoveryPatch(obj, i != 0, original, original); e != nil {
			return e
		}
	}
	return r.transaction(ctx, func(tx *platformstate.Store, root *platformstate.GatewayRoot) error {
		if !sourcerecovery.Same(root.RuntimeRestartFence, f) {
			return sourcerecovery.ErrConflict
		}
		old, e := tx.Journal.GetOperation(ctx, oldID)
		if e != nil {
			return e
		}
		captured, e := r.authority.Predecessor(old, f, helm.CanonicalFingerprint)
		if e != nil || !sourcerecovery.Same(captured, prior) {
			return sourcerecovery.ErrConflict
		}
		now := r.d.now().UnixMilli()
		if e = tx.Journal.PatchOperation(ctx, oldID, recoveryMap{"cancellationRequestedAt": now, "sourceRecoverySupersededBy": r.op.ID}, opFence(*old)); e != nil {
			return e
		}
		nextTarget := maps.Clone(target)
		nextTarget["sourceSha"], nextTarget["images"], nextTarget["originalImages"] = r.input["sourceSha"], r.images, original
		next := recoveryMap{"gatewayId": r.gw, "kind": "source-recovery", "phase": "dispatched", "startedAt": now, "attemptId": r.op.ID, "auditId": r.op.ID, "doctor": recoveryMap{"requestId": r.op.ID}, "target": nextTarget}
		return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, f, next)
	})
}

const (
	errSourcePodReplaced     = "source recovery pod was replaced before its doctor ran; the original images are restored; request a new recovery"
	errSourceRepairNotReady  = "source repair is not ready; outcome remains fenced"
	sourceRepairReadyTimeout = 20 * time.Minute
)

func sourceRepairReadyAnchor(doctor recoveryMap) (started, anchor int64, ok bool) {
	started = number(doctor["startedAt"])
	if started <= 0 {
		return 0, 0, false
	}
	switch len(doctor) {
	case 3:
		if doctor["completedAt"] != nil {
			return 0, 0, false
		}
		return started, started, true
	case 5:
		completed := number(doctor["completedAt"])
		if completed < started {
			return 0, 0, false
		}
		return started, completed, true
	default:
		return 0, 0, false
	}
}

func (r *sourceRepair) failIfNotReady(ctx context.Context, doctor recoveryMap) error {
	doctorStarted, anchor, ok := sourceRepairReadyAnchor(doctor)
	if !ok {
		return nil
	}
	now := r.d.now().UnixMilli()
	if now < doctorStarted || now < anchor || now-anchor < sourceRepairReadyTimeout.Milliseconds() {
		return nil
	}
	if _, _, e := r.authority.Doctor(r.fence, r.input, sourcerecovery.Boot{
		Gateway: r.gw,
		Pod:     r.pod.Name,
		UID:     r.pod.UID,
		Release: textField(doctor, "releaseKey"),
		Request: r.op.ID,
		Action:  "doctor-current",
	}); e != nil {
		return e
	}
	return r.transaction(ctx, func(tx *platformstate.Store, _ *platformstate.GatewayRoot) error {
		freshDoctor := nestedMap(r.fence, "doctor")
		freshStarted, freshAnchor, ok := sourceRepairReadyAnchor(freshDoctor)
		if !ok {
			return nil
		}
		now := r.d.now().UnixMilli()
		if now < freshStarted || now < freshAnchor || now-freshAnchor < sourceRepairReadyTimeout.Milliseconds() {
			return nil
		}
		msg := errSourceRepairNotReady
		candidate := r.op
		candidate.Status = "failed"
		candidate.CompletedAt = &now
		candidate.Error = &msg
		if _, e := r.authority.Predecessor(&candidate, r.fence, helm.CanonicalFingerprint); e != nil {
			return e
		}
		return tx.Journal.PatchOperation(ctx, r.op.ID, recoveryMap{
			"status":        "failed",
			"completedAt":   now,
			"error":         errSourceRepairNotReady,
			"nextAttemptAt": platformstate.Clear,
			"waitingOn":     platformstate.Clear,
		}, opFence(r.op))
	})
}

var errSourceDoctorStarted = &readableFact{"source recovery pod was replaced after its doctor started; agent stores may already use the repaired schema, so the original images cannot return and an operator must decide"}

func (r *sourceRepair) replacedPodFence(ctx context.Context, w recoveryWorkload) (recoveryMap, error) {
	var fence recoveryMap
	e := r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-source.replaced", ReadOnly: true}, func(tx *platformstate.Store) error {
		op, e := tx.Journal.GetOperation(ctx, r.op.ID)
		if e != nil || op == nil || op.Revision != r.op.Revision || op.Status != "running" {
			return e
		}
		root, e := tx.Gateways.GetRoot(ctx, r.gw)
		if e != nil || root == nil {
			return e
		}
		f := root.RuntimeRestartFence
		target := nestedMap(f, "target")
		if root.GatewayClass == "shared" && f["kind"] == "source-recovery" && f["attemptId"] == r.op.ID && f["gatewayId"] == r.gw &&
			textField(target, "podUid") != "" && target["podUid"] != w.pod.Metadata.UID && sourcerecovery.Same(target["workload"], w.identity()) {
			fence = f
		}
		return nil
	})
	return fence, e
}

func (r *sourceRepair) releaseUntouchedReplacedPod(ctx context.Context, w recoveryWorkload) (bool, error) {
	f, e := r.replacedPodFence(ctx, w)
	if e != nil || f == nil {
		return false, e
	}
	if len(nestedMap(f, "doctor")) != 1 {
		return true, errSourceDoctorStarted
	}
	original := nestedMap(nestedMap(f, "target"), "originalImages")
	items := []struct {
		kind     string
		obj      kube.K8sObject
		template bool
	}{{"replicaset", w.rs, true}, {"deployment", w.dep, true}, {"pod", w.pod, false}}
	if w.dep.Spec["paused"] == true {
		for _, it := range items {
			changes, e := recoveryPatch(it.obj, it.template, r.images, original)
			if e != nil {
				return true, e
			}
			if len(changes) > 0 {
				return true, r.patchReplaced(ctx, w, f, it.kind, it.obj, changes)
			}
		}
		return true, r.patchReplaced(ctx, w, f, "deployment", w.dep, []recoveryMap{{"op": "replace", "path": "/spec/paused", "value": false}})
	}
	for _, it := range items {
		images, _, e := recoveryContainers(it.obj, it.template)
		if e != nil || !sourcerecovery.Same(images, original) {
			return false, nil
		}
	}
	e = r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-source.release"}, func(tx *platformstate.Store) error {
		if e := tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, f, nil); e != nil {
			return e
		}
		return r.fail(ctx, tx, errSourcePodReplaced)
	})
	return true, e
}

func (r *sourceRepair) patchReplaced(ctx context.Context, w recoveryWorkload, fence recoveryMap, kind string, obj kube.K8sObject, changes []recoveryMap) error {
	current, e := r.replacedPodFence(ctx, w)
	if e != nil {
		return e
	}
	if !sourcerecovery.Same(current, fence) {
		return sourcerecovery.ErrConflict
	}
	return r.patchObject(ctx, kind, obj, changes)
}
