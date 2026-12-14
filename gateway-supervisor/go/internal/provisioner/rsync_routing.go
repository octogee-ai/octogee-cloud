package provisioner

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

// A channel may stay connected to its old account-level binding while a
// config patch settles. Keep the original start time through retries.
type routingStart struct {
	Before    float64
	Restarted bool
}

func (d *sharedDelivery) captureRouting(ctx context.Context, changed []string) error {
	pending := slices.DeleteFunc(slices.Clone(changed), func(id string) bool { _, found := d.tx.Routing[id]; return found })
	if len(pending) == 0 {
		return nil
	}
	status, err := d.m.RPC.ChannelsStatus(ctx)
	if err != nil {
		return err
	}
	if d.tx.Routing == nil {
		d.tx.Routing = map[string]routingStart{}
	}
	for _, id := range pending {
		if !ownedAccount(id, d.scope.slug) {
			return errRefuseStage
		}
		last := mattermostAccount(status, id)["lastStartAt"]
		value, ok := jsonNumberFloat(last)
		if last != nil && (!ok || value < 0) {
			return errUnconfirmed
		}
		d.tx.Routing[id] = routingStart{Before: value}
	}
	if err := d.current(ctx); err != nil {
		return err
	}
	return d.tx.mark("patching")
}

func (d *sharedDelivery) confirmRouting(ctx context.Context, status any, projection *sourcetransferstage.SharedProjection) (any, error) {
	fresh := func(id string, pending routingStart) bool {
		after, ok := jsonNumberFloat(mattermostAccount(status, id)["lastStartAt"])
		return ok && after > pending.Before
	}
	// Plan against one observation so that a delayed restart cannot
	// prevent the other accounts from receiving their changes.
	var restart []string
	for _, id := range slices.Sorted(maps.Keys(d.tx.Routing)) {
		pending := d.tx.Routing[id]
		if !ownedAccount(id, d.scope.slug) || projection.Accounts[id] == nil || asMap(projection.Accounts[id])["enabled"] == false || pending.Before < 0 {
			return nil, errRefuseStage
		}
		if !pending.Restarted && !fresh(id, pending) {
			restart = append(restart, id)
		}
	}
	for _, id := range restart {
		pending := d.tx.Routing[id]
		if err := d.current(ctx); err != nil {
			return nil, err
		}
		// An ambiguous stop can still interrupt the account, so always
		// request a start before reporting the failure.
		stopErr := d.m.RPC.ChannelsStop(ctx, "mattermost", id)
		_, startErr := d.m.RPC.ChannelsStart(ctx, "mattermost", id)
		if err := errors.Join(stopErr, startErr); err != nil {
			return nil, err
		}
		pending.Restarted = true
		d.tx.Routing[id] = pending
		if err := d.tx.mark(d.tx.Phase); err != nil {
			return nil, err
		}
	}
	if len(restart) != 0 {
		var err error
		status, err = d.m.RPC.ChannelsStatus(ctx)
		if err != nil {
			return nil, err
		}
	}
	for id, pending := range d.tx.Routing {
		if !fresh(id, pending) {
			return nil, errUnconfirmed
		}
	}
	return status, nil
}
