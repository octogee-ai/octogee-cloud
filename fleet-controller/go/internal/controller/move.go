package controller

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"net"
	"regexp"
	"slices"
	"strings"
)

var healthyBuildRE = regexp.MustCompile("^[0-9a-f]{40}$")

func (d *deploymentReconciler) migrationWorker(ctx context.Context) (migration.TransferWorker, error) {
	w := migration.TransferWorker{DB: d.store, Client: d.surge, Now: d.now, Recover: d.recoverTransfer, PrepareStores: d.prepareStores}
	w.Pod = platformstate.MigrationTransferLeasePod{Name: d.env["POD_NAME"], UID: d.env["POD_UID"]}
	if d.k8s == nil || w.Client == nil || w.Client.PrivateKey == "" || w.Pod.Name == "" || w.Pod.UID == "" {
		return w, errors.New("controller identity unavailable")
	}
	obj, ok, err := d.k8s.GetResource(ctx, "v1", "Pod", d.namespace, w.Pod.Name)
	if err != nil {
		return w, err
	}
	meta, _ := obj["metadata"].(map[string]any)
	status, _ := obj["status"].(map[string]any)
	if !ok || meta["name"] != w.Pod.Name || meta["uid"] != w.Pod.UID || meta["deletionTimestamp"] != nil || status["phase"] != "Running" {
		return w, errors.New("controller pod changed")
	}
	statuses, _ := status["containerStatuses"].([]any)
	for _, v := range statuses {
		c, _ := v.(map[string]any)
		state, _ := c["state"].(map[string]any)
		n, ok := c["restartCount"].(float64)
		if c["name"] == "glm-controller" && state["running"] != nil && ok && n >= 0 && n == float64(int(n)) {
			w.RestartCount = int(n)
			return w, nil
		}
	}
	return w, errors.New("controller incarnation unavailable")
}
func (d *deploymentReconciler) movePod(ctx context.Context, id string) (surge.SurgePod, error) {
	list, err := d.k8s.ListResources(ctx, "v1", "Pod", d.namespace, "app=octogee-gateway,gateway-id="+id)
	if err != nil {
		return surge.SurgePod{}, err
	}
	pods, err := observeSurgePods(id, list.Items)
	if err != nil {
		return surge.SurgePod{}, err
	}
	if len(pods) != 1 || !pods[0].Ready || pods[0].GatewayContainerID == "" || pods[0].EdgeContainerID == "" || !net.ParseIP(pods[0].PodIP).IsPrivate() {
		return surge.SurgePod{}, errors.New("waiting for a unique ready gateway pod")
	}
	return pods[0], nil
}
func (d *deploymentReconciler) moveBuild(ctx context.Context, root platformstate.GatewayRoot, pod surge.SurgePod) (string, error) {
	rel, err := d.store.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil {
		return "", err
	}
	rt, err := d.store.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return "", err
	}
	if rel == nil || rt == nil || rt.Release != root.DesiredRelease || value(rt.Runtime) == "gce-vm" || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return "", errors.New("shared release changed")
	}
	build, _ := rt.OpenClawHealthyBuild.(string)
	image := func(m map[string]any) string {
		return surge.ImmutableImage(textField(m, "imageRepository") + ":" + textField(m, "imageTag"))
	}
	edge, _ := rel.Payload["gatewayEdgeImage"].(map[string]any)
	if !healthyBuildRE.MatchString(build) || rel.Payload["openclawSourceSha"] != build || image(rel.Payload) == "" || image(edge) == "" || image(rel.Payload) != surge.ImmutableImage(pod.ObservedGatewayImage) || image(edge) != surge.ImmutableImage(pod.ObservedEdgeImage) {
		return "", errors.New("installed shared release not verified")
	}
	return build, nil
}
func (d *deploymentReconciler) checkMoveRoster(ctx context.Context, id string, pod surge.SurgePod) error {
	rows, err := d.store.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return err
	}
	h, err := d.surge.ReadPodHealth(ctx, pod, id)
	if err != nil {
		return err
	}
	tag, _, _ := strings.Cut(pod.Image, "@")
	tag = tag[strings.LastIndex(tag, ":")+1:]
	if h.Status != "ready" || !h.HandoffReleased || len(h.MigratingIn) > 0 || h.Version != tag && !strings.HasSuffix(pod.Image, ":"+h.Version) || !(&sharedSession{rows: rows}).exactRoster(h.MountedCustomers) || slices.ContainsFunc(rows, func(a platformstate.GatewayAssignment) bool { return a.State != "serving" }) {
		return errors.New("shared migration roster not settled")
	}
	return nil
}
func (d *deploymentReconciler) sharedMove(ctx context.Context, op platformstate.OperationRecord) error {
	var initial migration.MoveState
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.prepare-shared"}, func(tx *platformstate.Store) error {
		var e error
		initial, e = migration.ReadMove(ctx, tx, op)
		return e
	})
	if err != nil {
		return err
	}
	w, err := d.migrationWorker(ctx)
	if err != nil {
		return err
	}
	from, to := initial.Request.From, initial.Request.To
	src, err := d.movePod(ctx, from)
	if err != nil {
		return err
	}
	dst, err := d.movePod(ctx, to)
	if err != nil {
		return err
	}
	if src.UID == dst.UID || src.PodIP == dst.PodIP || src.GatewayContainerID == dst.GatewayContainerID {
		return errors.New("shared endpoints overlap")
	}
	measured := false
	check := func(ctx context.Context, s migration.MoveState) error {
		var family string
		different := surge.ImmutableImage(src.ObservedGatewayImage) != surge.ImmutableImage(dst.ObservedGatewayImage)
		var sha string
		for _, pair := range []struct {
			root platformstate.GatewayRoot
			pod  surge.SurgePod
		}{{s.Source, src}, {s.Target, dst}} {
			if _, err := d.freshPods(ctx, pair.root.GatewayID, []surge.SurgePod{pair.pod}); err != nil {
				return err
			}
			build, err := d.moveBuild(ctx, pair.root, pair.pod)
			if err != nil {
				return err
			}
			if sha != "" && sha != build {
				return errors.New("paired OpenClaw builds differ")
			}
			sha = build
			if !measured {
				rel, err := d.store.Gateways.GetRelease(ctx, pair.root.GatewayID, pair.root.DesiredRelease)
				if err != nil {
					return err
				}
				if rel == nil {
					return errors.New("missing live gateway release")
				}
				profiles := nestedMap(rel.Payload, "profileImages")
				isolated := nestedMap(profiles, "isolated")
				if isolated == nil {
					isolated = nestedMap(profiles, "builder")
				}
				liveFamily := "none"
				if profiles != nil {
					_, digest, _ := strings.Cut(textField(isolated, "imageTag"), "@")
					if !digestPattern.MatchString(digest) {
						return errors.New("unverified builder image family")
					}
					liveFamily = digest
				}
				if family != "" && family != liveFamily {
					different = true
				}
				family = liveFamily
			}

		}
		if different && !measured {
			if err := d.measureSharedPair(ctx, s, src, dst); err != nil {
				return err
			}
		}
		measured = true
		return nil
	}
	if op.Status == "pending" {
		if err := check(ctx, initial); err != nil {
			return err
		}
		if err := d.checkMoveRoster(ctx, from, src); err != nil {
			return err
		}
		if err := d.checkMoveRoster(ctx, to, dst); err != nil {
			return err
		}
	}
	sm := migration.SharedMove{Worker: w, Source: src, Target: dst, CheckPair: check, Preflight: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) error {
		_, err := d.runStoreHandoff(ctx, in, verify, true)
		return err
	}}
	return sm.Run(ctx, op)
}

var controllerName = regexp.MustCompile("^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$")

func (d *deploymentReconciler) priorControllerGone(ctx context.Context, task platformstate.MigrationTransferTask) (bool, error) {
	old := task.LeasePod
	if old == nil || !controllerName.MatchString(old.Name) || old.UID == "" {
		return false, errors.New("controller lease identity missing")
	}
	obj, ok, err := d.k8s.GetResource(ctx, "v1", "Pod", d.namespace, old.Name)
	if err != nil || !ok {
		return !ok && err == nil, err
	}
	meta, _ := obj["metadata"].(map[string]any)
	if meta["name"] != old.Name || textField(meta, "uid") == "" {
		return false, errors.New("invalid previous controller observation")
	}
	if meta["uid"] != old.UID {
		return true, nil
	}
	status, _ := obj["status"].(map[string]any)
	statuses, _ := status["containerStatuses"].([]any)
	for _, raw := range statuses {
		c, _ := raw.(map[string]any)
		n, ok := c["restartCount"].(float64)
		if c["name"] == "glm-controller" && ok && n >= 0 && n == float64(int(n)) && task.LeaseRestartCount != nil && *task.LeaseRestartCount >= 0 {
			return int(n) > *task.LeaseRestartCount, nil
		}
	}
	return false, nil
}
func (d *deploymentReconciler) recoverTransfer(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod) error {
	if task.Status == "running" {
		gone, err := d.priorControllerGone(ctx, task)
		if err != nil {
			return err
		}
		if !gone {
			return errors.New("previous controller still owns transfer")
		}
	}
	h, err := d.surge.ReadPodHealth(ctx, pod, task.TargetGatewayID)
	if err != nil {
		return err
	}
	if !h.AttemptFencing || h.TerminalTarget != nil {
		return errors.New("transfer attempt fencing unavailable")
	}
	return nil
}
