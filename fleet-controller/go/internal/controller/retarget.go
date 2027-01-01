package controller

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"path/filepath"
	"slices"
	"time"
)

func (d *deploymentReconciler) cleanupRetargetStores(ctx context.Context, q adminapi.RetargetStores, check func() error) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := check(); err != nil {
		return nil, err
	}
	var pair [2]gatewayStore
	for i, id := range []string{q.From, q.Old} {
		root, err := d.store.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, err
		}
		if root == nil || root.GatewayClass != "shared" {
			return nil, errRebuildOwner
		}
		pair[i], err = resolveStore(*root, nil, d.env)
		if err != nil || pair[i].cell != q.Shard {
			return nil, errRebuildOwner
		}
	}
	if pair[0].scope != pair[1].scope || pair[0].admin != pair[1].admin {
		return nil, errRebuildOwner
	}
	catalog, err := migration.LoadCatalog(filepath.Join(d.routinesDir, "agent-store-routines.json"))
	if err != nil {
		return nil, err
	}
	conn, err := connectAgentStore(ctx, pair[0].admin)
	if err != nil {
		return nil, errors.New("store administration unavailable")
	}
	defer conn.Close(ctx)
	scope := migration.UncommittedStores{UID: q.UID, Slug: q.Slug, Source: pair[0].binding(), Target: pair[1].binding(), Roster: q.Roster, Original: q.Source, Bound: q.Bound}
	var result map[string]any
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var e error
		result, e = catalog.CleanupUncommitted(ctx, tx, scope, check)
		return e
	})
	return result, err
}

// sharedTargetHolds asks the target's planned pod whether it still lists the
// tenant as mounted or importing. A pod that was replaced cannot say.
func (d *deploymentReconciler) sharedTargetHolds(ctx context.Context, id, podUID, slug string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pod, err := d.movePod(ctx, id)
	if err != nil {
		return false, err
	}
	if d.surge == nil || pod.UID != podUID {
		return false, errRebuildOwner
	}
	roster, err := d.surge.ErasureRoster(ctx, pod, id)
	if err != nil {
		return false, err
	}
	return slices.Contains(roster.Customers, slug) || slices.Contains(roster.MigratingIn, slug), nil
}
