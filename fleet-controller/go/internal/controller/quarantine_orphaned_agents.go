package controller

import (
	"context"
	"errors"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func (d *deploymentReconciler) quarantineOrphanedAgentsRPC(ctx context.Context, req adminapi.QuarantineOrphanedAgentsRequest) (map[string]any, error) {
	if d.surge == nil || d.store == nil {
		return nil, errors.New("gateway transport unavailable")
	}
	root, err := d.store.Gateways.GetRoot(ctx, req.GatewayID)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) != req.OwnerUID || value(root.BuilderSlug) != req.Slug {
		return nil, errors.New("isolated gateway identity changed")
	}
	pod, err := d.isolatedEndpoint(ctx, *root, true, "")
	if err != nil {
		return nil, err
	}
	if pod.UID == "" || pod.UID != req.TargetPodUID {
		return nil, errors.New("isolated VM endpoint changed")
	}
	at := surge.MoveEndpoint{
		GatewayID:   req.GatewayID,
		Pod:         pod,
		MigrationID: req.OperationID,
		Slug:        req.Slug,
	}
	body := map[string]any{
		"ownerUid":     req.OwnerUID,
		"targetPodUid": req.TargetPodUID,
		"operationId":  req.OperationID,
		"dryRun":       req.DryRun,
	}
	return d.surge.RebuildRequest(ctx, at, "quarantine-orphaned-agents", body, 60*time.Second)
}
