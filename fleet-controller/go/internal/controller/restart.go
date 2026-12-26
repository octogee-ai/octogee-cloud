package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

var errProcessRestart = errors.New("gateway process restart authority changed")

// Restart only the process in a single bound pod. A dispatch survives loss
// of the reply or leadership. Another tick only observes the new boot and
// never unconditionally repeats a possibly delivered request.
type processRestart struct {
	d         *deploymentReconciler
	op        platformstate.OperationRecord
	id, audit string
}

func (r processRestart) pod(ctx context.Context) (kube.ObjectMeta, error) {
	var empty kube.ObjectMeta
	if r.d.k8s == nil {
		return empty, errProcessRestart
	}
	items, ns, e := r.d.gatewayPodsAcrossNamespaces(ctx, r.id)
	if e != nil {
		return empty, e
	}
	if len(items) != 1 {
		return empty, errProcessRestart
	}
	p := items[0]
	m := p.Metadata
	if m.Name == "" || m.UID == "" || m.Namespace != ns || m.Labels["gateway-id"] != r.id || m.DeletionTimestamp != "" || p.Status["phase"] != "Running" {
		return empty, errProcessRestart
	}
	return m, nil
}

func (r processRestart) authority(ctx context.Context, tx *platformstate.Store) (recoveryMap, error) {
	cur, e := tx.Journal.GetOperation(ctx, r.op.ID)
	if e != nil {
		return nil, e
	}
	if cur == nil || cur.Revision != r.op.Revision || cur.Status != "running" || cur.CancellationRequestedAt != nil || cur.SupersededBy != nil || cur.CompletedAt != nil || cur.StartedAt == nil || *cur.StartedAt != *r.op.StartedAt {
		return nil, errProcessRestart
	}
	root, e := tx.Gateways.GetRoot(ctx, r.id)
	if e != nil {
		return nil, e
	}
	rt, e := tx.FleetRegistry.Get(ctx, r.id)
	if e != nil {
		return nil, e
	}
	if root == nil || (root.DesiredStatus != "running" && root.DesiredStatus != "draining") || root.RetirementClaim != nil || root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil || root.LiveRelease == nil || root.DesiredRelease < 1 || *root.LiveRelease != root.DesiredRelease || number(cur.Input["release"]) != int64(root.DesiredRelease) || rt == nil || rt.Lifecycle != "serving" || value(rt.Runtime) != "cluster" || rt.Release != root.DesiredRelease {
		return nil, errProcessRestart
	}
	f := root.RuntimeRestartFence
	if f != nil && (f["gatewayId"] != r.id || f["kind"] != "process" || f["attemptId"] != cur.ID || f["auditId"] != r.audit || number(f["startedAt"]) != *cur.StartedAt || f["phase"] != "dispatched") {
		return nil, errProcessRestart
	}
	if f == nil {
		audit, e := tx.Journal.GetAudit(ctx, r.audit)
		if e != nil {
			return nil, e
		}
		m := nestedMap(audit, "mutation")
		if audit["status"] != "completed" || audit["outcome"] != "completed" || m["kind"] != "restart-gateway" || m["gatewayId"] != r.id {
			return nil, errProcessRestart
		}
		ops, e := tx.Journal.ListOperationsByStatus(ctx, []string{"running"})
		if e != nil {
			return nil, e
		}
		for _, other := range ops {
			if other.Kind == "migrate-user" && slices.Contains(resources(other), "g:"+r.id) {
				return nil, errProcessRestart
			}
		}
	}
	holders, e := tx.Users.ListGatewayFenceHolders(ctx, r.id)
	if e != nil {
		return nil, e
	}
	if len(holders.ComputerRecovery) != 0 {
		return nil, errProcessRestart
	}
	for _, u := range holders.Assigned {
		if u.Fences.RestoreFence != nil || u.Fences.Migration != nil || u.Fences.RuntimeResetPending() {
			return nil, errProcessRestart
		}
	}
	return f, nil
}

func (r processRestart) sendArgs(pod kube.ObjectMeta, before string, sendBy int64) []string {
	ns := valueOr(pod.Namespace, r.d.gatewayNS())
	return []string{"-n", ns, "exec", pod.Name, "-c", "gateway", "-i", "--", "node", "--input-type=commonjs", "-", r.op.ID, "restart", before, strconv.FormatInt(sendBy, 10)}
}

func (r processRestart) send(ctx context.Context, pod kube.ObjectMeta, f recoveryMap) error {
	target := nestedMap(f, "target")
	sendBy := number(target["dispatchedAt"]) + time.Minute.Milliseconds()
	before := textField(target, "beforeBootId")
	if r.d.now().UnixMilli() >= sendBy {
		return errProcessRestart
	}
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", r.sendArgs(pod, before, sendBy)...)
	cmd.Stdin = strings.NewReader(managementDriver)
	b, e := cmd.Output()
	var receipt recoveryMap
	if e != nil || json.Unmarshal(b, &receipt) != nil || number(receipt["version"]) != 1 || receipt["attemptId"] != r.op.ID || receipt["beforeBootId"] != before || receipt["requested"] != true {
		return errors.New("gateway restart response unconfirmed; observing bound process")
	}
	return nil
}

func (r processRestart) finish(ctx context.Context, tx *platformstate.Store, status, message string, receipt recoveryMap) error {
	now := r.d.now().UnixMilli()
	step := recoveryMap{"name": "openclaw-restart", "status": "done", "startedAt": *r.op.StartedAt, "completedAt": now}
	patch := recoveryMap{"status": status, "lastProgressAt": now, "completedAt": now, "steps": append(r.op.Steps, step), "waitingOn": platformstate.Clear, "nextAttemptAt": platformstate.Clear}
	if message != "" {
		patch["error"], step["error"], step["status"] = message, message, "failed"
	}
	if receipt != nil {
		patch["output"] = receipt
	}
	return tx.Journal.PatchOperation(ctx, r.op.ID, patch, opFence(r.op))
}

func (d *deploymentReconciler) restartProcess(ctx context.Context, op platformstate.OperationRecord) error {
	r := processRestart{d, op, textField(op.Input, "gatewayId"), textField(op.Input, "auditId")}
	if r.id == "" || value(op.GatewayID) != r.id || r.audit == "" || !bootIdentity.MatchString(r.id) || !bootIdentity.MatchString(op.ID) {
		return r.finish(ctx, d.store, "failed", "restart request lacks a bound gateway and audit; submit a new request", nil)
	}
	var f recoveryMap
	e := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "restart.read", ReadOnly: true}, func(tx *platformstate.Store) error {
		var err error
		f, err = r.authority(ctx, tx)
		return err
	})
	if e != nil {
		return e
	}
	pod, e := r.pod(ctx)
	if e != nil {
		return e
	}
	target := nestedMap(f, "target")
	if f != nil && (target["podName"] != pod.Name || target["podUid"] != pod.UID || !bootIdentity.MatchString(textField(target, "beforeBootId")) || number(target["dispatchedAt"]) < *op.StartedAt) {
		return errProcessRestart
	}
	probe := sourceRepair{d: d, op: op, gw: r.id, ns: pod.Namespace, pod: pod}
	health, e := probe.probe(ctx, true)
	if e != nil {
		return e
	}
	current, e := r.pod(ctx)
	if e != nil {
		return e
	}
	if current.Name != pod.Name || current.UID != pod.UID || current.Namespace != pod.Namespace {
		return errProcessRestart
	}
	boot := health["bootId"]
	now := d.now().UnixMilli()
	if f != nil && target["beforeBootId"] == boot && now-number(target["dispatchedAt"]) < 5*time.Minute.Milliseconds() {
		return nil
	}
	next := recoveryMap{"gatewayId": r.id, "kind": "process", "attemptId": op.ID, "auditId": r.audit, "startedAt": *op.StartedAt, "phase": "dispatched", "target": recoveryMap{"podName": pod.Name, "podUid": pod.UID, "beforeBootId": boot, "dispatchedAt": now}}
	e = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "restart.commit"}, func(tx *platformstate.Store) error {
		live, err := r.authority(ctx, tx)
		if err != nil {
			return err
		}
		if !sourcerecovery.Same(live, f) {
			return errProcessRestart
		}
		if f == nil {
			return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.id, nil, next)
		}
		if err = tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, r.id, f, nil); err != nil {
			return err
		}
		if target["beforeBootId"] == boot {
			return r.finish(ctx, tx, "failed", "restart did not change the healthy boot before the dispatch lifetime ended", nil)
		}
		return r.finish(ctx, tx, "succeeded", "", recoveryMap{"version": 1, "attemptId": op.ID, "beforeBootId": target["beforeBootId"], "afterBootId": boot, "podUid": pod.UID, "ready": true})
	})
	if e != nil || f != nil {
		return e
	}
	current, e = r.pod(ctx)
	if e != nil {
		return e
	}
	if current.Name != pod.Name || current.UID != pod.UID || current.Namespace != pod.Namespace {
		return errProcessRestart
	}
	e = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "restart.dispatch", ReadOnly: true}, func(tx *platformstate.Store) error {
		live, err := r.authority(ctx, tx)
		if err != nil {
			return err
		}
		if !sourcerecovery.Same(live, next) {
			return errProcessRestart
		}
		return nil
	})
	if e != nil {
		return e
	}
	return r.send(ctx, pod, next)
}
