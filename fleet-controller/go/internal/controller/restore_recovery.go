package controller

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

// Restore repairs change only the images on the existing pod. Its emptyDir is
// the post-cutover user's only retained copy until restore is acknowledged.
type restoreRepair struct{ sourceRepair }

func newRestoreRepair(d *deploymentReconciler, op platformstate.OperationRecord) *restoreRepair {
	i := nestedMap(op.Input, "restoreRecovery")
	return &restoreRepair{sourceRepair{op: op, d: d, gw: textField(op.Input, "gatewayId"), input: i, images: nestedMap(i, "images"), run: &kube.ExecCommandRunner{Timeout: 30 * time.Second}}}
}

func (r *restoreRepair) verifyRestoreRelease(ctx context.Context, registry adminapi.ReleaseAuthority) error {
	sha := textField(r.input, "sourceSha")
	if r.op.Kind != "restart-gateway" || r.op.Input["sourceRecovery"] != nil || r.op.StartedAt == nil || r.gw == "" || textField(r.input, "operationId") == "" || !hashPattern.MatchString(sha) || sha != r.d.env["BUILD_SHA"] {
		return sourcerecovery.ErrConflict
	}
	resolved, e := registry.ResolveBySourceSHA(ctx, sha)
	if e != nil {
		return e
	}
	if resolved == nil || resolved.SourceSHA != sha {
		return sourcerecovery.ErrConflict
	}
	images, e := adminapi.RecoveryImages(resolved.Payload)
	if e != nil || !sourcerecovery.Same(images, r.images) {
		return sourcerecovery.ErrConflict
	}
	for _, v := range images {
		image, _ := v.(string)
		name, _, ok := strings.Cut(image, "@sha256:")
		if !ok || !strings.HasPrefix(name[strings.LastIndex(name, ":")+1:], sha[:7]) {
			return sourcerecovery.ErrConflict
		}
	}
	return nil
}

func (r *restoreRepair) authorityForRestore(ctx context.Context, tx *platformstate.Store) (*platformstate.GatewayRoot, *platformstate.OperationRecord, error) {
	bad := sourcerecovery.ErrConflict
	op, e := tx.Journal.GetOperation(ctx, r.op.ID)
	if e != nil {
		return nil, nil, e
	}
	if op == nil || op.Status != "running" || op.Revision != r.op.Revision || op.CancellationRequestedAt != nil || op.RestoreRuntimeRecovery != nil || op.StartedAt == nil || *op.StartedAt != *r.op.StartedAt || !sourcerecovery.Same(op.Input, r.op.Input) {
		return nil, nil, bad
	}
	root, e := tx.Gateways.GetRoot(ctx, r.gw)
	if e != nil {
		return nil, nil, e
	}
	if root == nil || root.GatewayClass != "shared" || root.RetirementClaim != nil || root.DesiredStatus != "running" && root.DesiredStatus != "draining" || root.LiveRelease == nil || *root.LiveRelease < 1 || *root.LiveRelease != root.DesiredRelease {
		return nil, nil, bad
	}
	move, e := tx.Journal.GetOperation(ctx, textField(r.input, "operationId"))
	if e != nil {
		return nil, nil, e
	}
	if move == nil || move.Kind != "migrate-user" || move.Status != "pending" && move.Status != "failed" || move.CancellationRequestedAt != nil || move.CutoverCommittedAt == nil || *move.CutoverCommittedAt <= 0 {
		return nil, nil, bad
	}
	receipt, h := move.RestoreAttempt, move.SchedulerHandoff
	uid, slug, from := textField(receipt, "uid"), textField(receipt, "slug"), textField(receipt, "fromGatewayId")
	if uid == "" || slug == "" || from == "" || from == r.gw || receipt["phase"] != "dispatched" || receipt["gatewayId"] != r.gw || receipt["operationId"] != move.ID || strings.TrimSpace(textField(receipt, "attemptId")) == "" || h["uid"] != uid || h["slug"] != slug || h["toGatewayId"] != r.gw || h["fromGatewayId"] != from || move.Input["uid"] != uid || move.Input["toGatewayId"] != r.gw || move.Input["fromGatewayId"] != from {
		return nil, nil, bad
	}
	if attempt := r.input["reauthorize"]; attempt != nil && (move.Status != "pending" || !sourcerecovery.Same(attempt, receipt) || number(receipt["claimStartedAt"]) <= 0 || number(receipt["dispatchedAt"]) <= 0) {
		return nil, nil, bad
	}
	holders, e := tx.Users.ListGatewayFenceHolders(ctx, r.gw)
	if e != nil {
		return nil, nil, e
	}
	if len(holders.SourceTransferSource)+len(holders.SourceTransferTarget) != 0 {
		return nil, nil, bad
	}
	found := false
	for _, user := range holders.Assigned {
		if user.Fences.SourceTransferFence != nil {
			return nil, nil, bad
		}
		if user.UID == uid {
			found = user.OpenClaw.Status == "complete" && sourcerecovery.Same(user.Fences.RestoreFence, receipt)
		} else if user.Fences.RestoreFence != nil {
			return nil, nil, bad
		}
	}
	if !found {
		return nil, nil, bad
	}
	a, e := tx.Gateways.GetAssignment(ctx, r.gw, uid)
	if e != nil {
		return nil, nil, e
	}
	if a == nil || a.Slug != slug || a.State != "serving" || a.Epoch < 1 || int64(a.Epoch) != number(receipt["assignmentEpoch"]) {
		return nil, nil, bad
	}
	active, e := tx.Journal.ListOperationsByStatus(ctx, []string{"running", "pending"})
	if e != nil {
		return nil, nil, e
	}
	for _, other := range active {
		if other.ID == move.ID || other.Kind != "migrate-user" || other.Input["fromGatewayId"] != r.gw && other.Input["toGatewayId"] != r.gw {
			continue
		}
		if !untouchedMigration(other) {
			return nil, nil, bad
		}
	}
	return root, move, nil
}

func untouchedMigration(o platformstate.OperationRecord) bool {
	from, to := textField(o.Input, "fromGatewayId"), textField(o.Input, "toGatewayId")
	return o.Status == "pending" && o.CreatedAt > 0 && textField(o.Input, "uid") != "" && from != "" && to != "" && from != to && o.StartedAt == nil && o.CompletedAt == nil && o.FirstStartedAt == nil && o.LastProgressAt == nil && o.LastResumedAt == nil && o.NextAttemptAt == nil && o.Error == nil && o.RolledBack == nil && o.Output == nil && o.UserMigrationV2 == nil && o.SourceTransferExecution == nil && o.SchedulerHandoff == nil && o.SchedulerHandoffReleased == nil && o.SchedulerHandoffReleasedAt == nil && o.SchedulerHandoffLost == nil && o.CutoverCommittedAt == nil && o.RestoreAttempt == nil && o.CancellationRequestedAt == nil && len(o.Steps)+len(o.AttemptHistory) == 0 && (o.Attempts == nil || *o.Attempts == 0) && (o.ResumeCount == nil || *o.ResumeCount == 0)
}

func restorePod(p kube.K8sObject, gw string, images recoveryMap) (recoveryMap, bool, error) {
	bad := sourcerecovery.ErrConflict
	m := p.Metadata
	if m.Name == "" || m.UID == "" || m.ResourceVersion == "" || m.DeletionTimestamp != "" || m.Labels["gateway-instance"] != gw || p.Status["phase"] != "Running" {
		return nil, false, bad
	}
	volumes, _ := p.Spec["volumes"].([]any)
	data := false
	for _, item := range volumes {
		vol, _ := item.(recoveryMap)
		if vol["name"] == "data" && nestedMap(vol, "emptyDir") != nil {
			data = true
		}
	}
	current, rows, e := recoveryContainers(p, false)
	if !data || e != nil || len(rows) != 2 {
		return nil, false, bad
	}
	ready := podConditionReady(p)
	statuses, _ := p.Status["containerStatuses"].([]any)
	for _, row := range rows {
		c, _ := row.(recoveryMap)
		mounts, _ := c["volumeMounts"].([]any)
		mounted := false
		for _, raw := range mounts {
			mount, _ := raw.(recoveryMap)
			if mount["name"] == "data" && mount["mountPath"] == "/home/node" && textField(mount, "subPath") == "" && textField(mount, "subPathExpr") == "" {
				mounted = true
			}
		}
		if !mounted {
			return nil, false, bad
		}
		name := textField(c, "name")
		_, digest, ok := strings.Cut(textField(images, name), "@sha256:")
		if !ok || len(digest) != 64 {
			return nil, false, bad
		}
		proven := false
		for _, v := range statuses {
			s, _ := v.(recoveryMap)
			if s["name"] == name && s["ready"] == true && strings.HasSuffix(textField(s, "imageID"), "@sha256:"+digest) {
				proven = true
			}
		}
		ready = ready && proven && current[name] == images[name]
	}
	return current, ready, nil
}

func (r *restoreRepair) restoreTransition(ctx context.Context, pod kube.K8sObject) ([]recoveryMap, error) {
	current, ready, e := restorePod(pod, r.gw, r.images)
	if e != nil {
		return nil, e
	}
	var patch []recoveryMap
	e = r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "restore-recovery.advance"}, func(tx *platformstate.Store) error {
		root, move, err := r.authorityForRestore(ctx, tx)
		if err != nil {
			return err
		}
		now := r.d.now().UnixMilli()
		prev := root.RuntimeRestartFence
		target := nestedMap(prev, "target")
		bad := sourcerecovery.ErrConflict
		if prev != nil && (prev["kind"] != "restore-recovery" || prev["gatewayId"] != r.gw || target["podUid"] != pod.Metadata.UID || target["podName"] != pod.Metadata.Name || target["restoreOperationId"] != move.ID) {
			return bad
		}
		next := prev
		if prev == nil || prev["attemptId"] != r.op.ID {
			if prev != nil || r.input["supersede"] != nil {
				snap := nestedMap(r.input, "supersede")
				actual, err := adminapi.RestorePredecessor(ctx, tx, root, move.ID, textField(snap, "operationId"), nestedMap(r.input, "reauthorize"))
				if err != nil || !sourcerecovery.Same(actual, snap) {
					return bad
				}
				if _, err := recoveryPatch(pod, false, nestedMap(target, "originalImages"), nestedMap(target, "images")); err != nil {
					return err
				}
			}
			target = recoveryMap{"podUid": pod.Metadata.UID, "podName": pod.Metadata.Name, "restoreOperationId": move.ID, "images": r.images, "originalImages": current}
			next = recoveryMap{"kind": "restore-recovery", "attemptId": r.op.ID, "auditId": r.op.ID, "gatewayId": r.gw, "startedAt": now, "phase": "reserved", "target": target}
		} else if !sourcerecovery.Same(target["images"], r.images) || prev["auditId"] != r.op.ID || prev["phase"] != "reserved" && prev["phase"] != "dispatched" {
			return bad
		}
		patch, err = recoveryPatch(pod, false, nestedMap(target, "originalImages"), r.images)
		if err != nil {
			return err
		}
		if !ready {
			if next["phase"] == "dispatched" {
				return nil
			}
			next = maps.Clone(next)
			next["phase"] = "dispatched"
			return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, prev, next)
		}
		if prev != nil {
			if err := tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, prev, nil); err != nil {
				return err
			}
		}
		proof := recoveryMap{"gatewayId": r.gw, "restoreOperationId": move.ID, "sourceSha": r.input["sourceSha"], "images": r.images, "podUid": pod.Metadata.UID, "completedAt": now}
		if r.input["reauthorize"] != nil {
			original := move.RestoreAttempt
			if now < number(original["claimStartedAt"]) {
				return bad
			}
			proof["previousRestoreAttempt"] = original
			intent := maps.Clone(original)
			intent["claimStartedAt"], intent["dispatchClaimStartedAt"], intent["dispatchedAt"], intent["reauthorizedBy"] = now, now, now, r.op.ID
			if err := tx.Users.SetFence(ctx, textField(intent, "uid"), "restoreFence", intent, original); err != nil {
				return err
			}
			if err := tx.Journal.PatchOperation(ctx, move.ID, recoveryMap{"restoreAttempt": intent}, opFence(*move)); err != nil {
				return err
			}
		}
		return tx.Journal.PatchOperation(ctx, r.op.ID, recoveryMap{"status": "succeeded", "completedAt": now, "restoreRuntimeRecovery": proof}, opFence(r.op))
	})
	return patch, e
}

func (d *deploymentReconciler) recoverSharedRestore(ctx context.Context, op platformstate.OperationRecord) error {
	if d.registry == nil || d.k8s == nil {
		return sourcerecovery.ErrConflict
	}
	r := newRestoreRepair(d, op)
	if err := r.verifyRestoreRelease(ctx, d.registry); err != nil {
		return err
	}
	w, err := r.workload(ctx)
	if err != nil {
		return err
	}
	if released, err := r.releaseReplacedPod(ctx, w.pod); released || err != nil {
		return err
	}
	patch, err := r.restoreTransition(ctx, w.pod)
	if err != nil || len(patch) == 0 {
		return err
	}
	return r.patchObject(ctx, "pod", w.pod, patch)
}

func (r *restoreRepair) releaseReplacedPod(ctx context.Context, pod kube.K8sObject) (bool, error) {
	released := false
	err := r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "restore-recovery.release"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, r.gw)
		if err != nil || root == nil {
			return err
		}
		f := root.RuntimeRestartFence
		target := nestedMap(f, "target")
		if root.GatewayClass != "shared" || f["kind"] != "restore-recovery" || f["attemptId"] != r.op.ID || f["gatewayId"] != r.gw || textField(target, "podUid") == "" || target["podUid"] == pod.Metadata.UID {
			return nil
		}
		if err := tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.gw, f, nil); err != nil {
			return err
		}
		now := r.d.now().UnixMilli()
		released = true
		return tx.Journal.PatchOperation(ctx, r.op.ID, recoveryMap{"status": "failed", "completedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear, "error": errRestorePodReplaced}, opFence(r.op))
	})
	return released, err
}

const errRestorePodReplaced = "restore recovery pod was replaced; its restored home is gone"
