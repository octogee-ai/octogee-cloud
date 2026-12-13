package convergence

import (
	"slices"
	"sort"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type GatewayReconcileOpKind string

const (
	OpUpsert      GatewayReconcileOpKind = "upsert"
	OpDelete      GatewayReconcileOpKind = "delete"
	OpScalePaused GatewayReconcileOpKind = "scale-paused"
)

type ReconcilePlan struct {
	Desired         map[string]helm.HelmInstance
	Upserts         []string
	Deletes         []string
	ImageRolls      []string
	ReplicasUpdates []string
	IdleScaleDowns  []string
}

func BuildReconcilePlan(
	desired map[string]helm.HelmInstance,
	current map[string]helm.HelmInstance,
	idleGatewayIDs map[string]bool,
) ReconcilePlan {
	diff := DiffInstancesMap(desired, current)
	plan := ReconcilePlan{
		Desired: desired,
		Upserts: diff.Upserts,
		Deletes: diff.Deletes,
	}
	for _, id := range diff.Upserts {
		d := desired[id]
		if c, exists := current[id]; exists {
			if IsImageRoll(d, c) {
				plan.ImageRolls = append(plan.ImageRolls, id)
			} else if IsReplicasOnlyUpdate(d, c) {
				plan.ReplicasUpdates = append(plan.ReplicasUpdates, id)
			}
		}
		if idleGatewayIDs[id] && d.Replicas != nil && *d.Replicas == 0 {
			plan.IdleScaleDowns = append(plan.IdleScaleDowns, id)
		}
	}
	sort.Strings(plan.ImageRolls)
	sort.Strings(plan.ReplicasUpdates)
	sort.Strings(plan.IdleScaleDowns)
	return plan
}

func ActiveAssignedUsersByGateway(
	assignments map[string][]platformstate.GatewayAssignment,
) map[string][]string {
	out := make(map[string][]string, len(assignments))
	for gwID, list := range assignments {
		var uids []string
		for _, a := range list {
			if a.State == "serving" || a.State == "quiescing" {
				uids = append(uids, a.UID)
			}
		}
		slices.Sort(uids)
		out[gwID] = uids
	}
	return out
}
