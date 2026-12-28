package migration

import (
	"context"
	"errors"
	"fmt"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type PostgresAgentStoreTarget struct {
	Key       string `json:"key"`
	Kind      string `json:"kind"`
	StoreID   string `json:"storeId"`
	AgentID   string `json:"agentId,omitempty"`
	Family    string `json:"family,omitempty"`
	Schema    string `json:"schema"`
	GatewayID string `json:"gatewayId,omitempty"`
	ShardID   string `json:"shardId,omitempty"`
}

func RebindAgentStoreGateway(
	ctx context.Context,
	store *platformstate.Store,
	uid string,
	targetGatewayID string,
	generation int,
	epoch int,
	nowMs int64,
) (int, error) {
	if store == nil || uid == "" || targetGatewayID == "" {
		return 0, errors.New("RebindAgentStoreGateway requires store, uid, and targetGatewayID")
	}
	rebound := 0
	err := store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.agent-stores.rebind"}, func(tx *platformstate.Store) error {
		records, err := tx.AgentStores.List(ctx, uid)
		if err != nil {
			return err
		}
		for _, rec := range records {
			updated := rec
			gw := targetGatewayID
			gen := generation
			ep := epoch
			updated.GatewayID = &gw
			updated.Generation = &gen
			updated.AssignmentEpoch = &ep
			updated.RecordedAt = nowMs
			if err := tx.AgentStores.Put(ctx, uid, updated); err != nil {
				return fmt.Errorf("rebind agent store %s: %w", rec.StoreID, err)
			}
			rebound++
		}
		return nil
	})
	return rebound, err
}
