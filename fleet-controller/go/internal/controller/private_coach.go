package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errPrivateCoachPending = errors.New("gateway compatibility pending: status 503: private project agent workspace unconfirmed")

var errPrivateCoachLegacyTarget = fmt.Errorf("%w: target lacks workspace capability", errPrivateCoachPending)

func (d *deploymentReconciler) privateCoachCompatibility(ctx context.Context, state migration.MoveState, src, dst surge.SurgePod) error {
	return checkPrivateCoach(ctx, d.surge, state, src, dst, func() (bool, error) {
		req := state.Request
		var eligible bool
		err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.private-coach"}, func(tx *platformstate.Store) error {
			snapshot, err := usersnapshot.Load(ctx, tx, req.UID, req.To)
			if err != nil {
				return err
			}
			eligible, err = privateCoachEligible(req, snapshot)
			return err
		})
		return eligible, err
	})
}

func privateCoachEligible(req migration.HandoffRequest, snapshot map[string]any) (bool, error) {
	if snapshot["uid"] != req.UID || snapshot["slug"] != req.Slug || snapshot["gatewayId"] != req.From {
		return false, errPrivateCoachPending
	}
	agents, ok := snapshot["projectAgents"].([]map[string]any)
	if !ok && snapshot["projectAgents"] != nil {
		return false, errPrivateCoachPending
	}
	for _, a := range agents {
		if a["githubBacked"] == true && a["enabled"] == true && a["status"] != "error" && textField(a, "token") != "" {
			return true, nil
		}
	}
	return false, nil
}

func checkPrivateCoach(ctx context.Context, client *surge.SurgeRuntimeClient, state migration.MoveState, src, dst surge.SurgePod, canAdopt func() (bool, error)) error {
	if state.Operation.CutoverCommittedAt != nil || state.Operation.SchedulerHandoff["forwardRecovery"] != nil || state.Assignment.State == "quiescing" {
		return nil
	}
	req := state.Request
	source, err := client.ReadPrivateCoach(ctx, src, req.From, req.Slug)
	if err != nil {
		return errPrivateCoachPending
	}
	if source == nil {
		return nil
	}
	if !*source {
		eligible, err := canAdopt()
		if err != nil {
			return errPrivateCoachPending
		}
		if !eligible {
			return nil
		}
	}
	// Either boolean proves the target understands private workspaces. An older
	// supervisor omits the field entirely.
	target, err := client.ReadPrivateCoach(ctx, dst, req.To, req.Slug)
	if err != nil {
		return errPrivateCoachPending
	}
	if target == nil {
		return errPrivateCoachLegacyTarget
	}
	return nil
}
