package migration

import (
	"context"
	"errors"
	"fmt"
	"sort"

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

func BuildPostgresAgentStoreTargets(records []platformstate.AgentStoreRecord, shardID string) ([]PostgresAgentStoreTarget, error) {
	out := make([]PostgresAgentStoreTarget, 0, len(records))
	for _, rec := range records {
		key, err := platformstate.AgentStoreKeyOf(rec)
		if err != nil {
			return nil, err
		}
		gwID := ""
		if rec.GatewayID != nil {
			gwID = *rec.GatewayID
		}
		out = append(out, PostgresAgentStoreTarget{
			Key:       key,
			Kind:      rec.Kind,
			StoreID:   rec.StoreID,
			AgentID:   rec.AgentID,
			Family:    rec.Family,
			Schema:    rec.Schema,
			GatewayID: gwID,
			ShardID:   shardID,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Key < out[j].Key
	})
	return out, nil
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
