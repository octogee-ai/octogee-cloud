package controller

import (
	"context"
	"errors"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// Resolve the current pod or guest for every request. Import cleanup must use
// the exact transfer attempt, after its issuing controller has relinquished it.
func (d *deploymentReconciler) strandedSourceRPC(ctx context.Context, id, migration, slug, action string, body map[string]any) (map[string]any, error) {
	if d.k8s == nil || d.surge == nil {
		return nil, errors.New("gateway transport unavailable")
	}
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	if root == nil || root.DesiredStatus == "retired" {
		return nil, errors.New("gateway unavailable")
	}
	var pod surge.SurgePod
	switch root.GatewayClass {
	case "shared":
		pod, err = d.movePod(ctx, id)
	case "isolated":
		if value(root.BuilderSlug) != slug {
			return nil, errors.New("gateway owner changed")
		}
		pod, err = d.isolatedMovePod(ctx, *root, true)
	default:
		return nil, errors.New("unsupported gateway class")
	}
	if err != nil {
		return nil, err
	}
	switch action {
	case "schedules", "resume", "export-paths", "unmount":
	case "abort-rsync-import":
		mode, _ := body["mode"].(string)
		taskID := platformstate.MigrationTransferTaskID(migration, mode)
		task, err := d.store.MigrationTasks.Get(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if task != nil {
			if task.TargetGatewayID != id || task.Slug != slug || task.MigrationID != migration || task.Mode != mode || task.AttemptID == "" {
				return nil, errors.New("transfer cleanup identity changed")
			}
			if task.Status == "running" {
				gone, err := d.priorControllerGone(ctx, *task)
				if err != nil || !gone {
					return nil, errors.New("transfer owner may still be running")
				}
			}
			current, err := d.store.MigrationTasks.Get(ctx, taskID)
			if err != nil || current == nil || current.Revision != task.Revision {
				return nil, errors.New("transfer claim changed")
			}
			body["transferAttemptId"] = task.AttemptID
		}
	default:
		return nil, errors.New("invalid stranded recovery action")
	}
	at := surge.MoveEndpoint{GatewayID: id, Pod: pod, MigrationID: migration, Slug: slug}
	return d.surge.RebuildRequest(ctx, at, action, body, 330*time.Second)
}
