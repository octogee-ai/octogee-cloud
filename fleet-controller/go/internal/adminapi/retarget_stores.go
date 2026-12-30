package adminapi

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type RetargetStores struct {
	UID, Slug, From, Old, Shard string
	Roster                      []string
	Source, Bound               []platformstate.AgentStoreRecord
}

func schemaNames(rows []platformstate.AgentStoreRecord) []string {
	names := make([]string, len(rows))
	for i, row := range rows {
		names[i] = row.Schema
	}
	slices.Sort(names)
	return slices.Compact(names)
}
func (s *sharedRetarget) readInventory(shard string, stores []platformstate.AgentStoreRecord, agents []string) error {
	invalid := rebuildConflict("Uncommitted Shared store custody changed")
	s.inventory = slices.Clone(stores)
	for i := range s.inventory {
		s.inventory[i].Revision = ""
	}
	source := s.inventory
	a := s.op.RestoreAttempt
	raw, present := a["freshRuntimeStoreReceipt"]
	receipt := rebuildMap(raw)
	bound := false
	// The target reserves stores for the agents it serves. The agent of an
	// archived project stays excluded at the source and unserved.
	var served []string
	if present {
		ok := false
		if served, ok = stringSlice(receipt["roster"]); !ok || !slices.Contains(served, "octogee-"+s.slug+"-coach") || len(slices.Compact(slices.Clone(served))) != len(served) || slices.ContainsFunc(served, func(id string) bool { return !slices.Contains(agents, id) }) {
			return invalid
		}
		if receipt["podUid"] != rebuildMap(a["plannedSharedRestore"])["targetPodUid"] || rollbackNumber(receipt["reservedAt"]) <= 0 || rollbackNumber(receipt["reservedAt"]) < rollbackNumber(a["dispatchedAt"]) {
			return invalid
		}
		for _, key := range []string{"boundAt", "anchors", "auxiliary", "state"} {
			if _, ok := receipt[key]; ok {
				bound = true
			}
		}
		rawSources, ok := receipt["sourceAnchors"].([]any)
		if !ok || len(rawSources) == 0 {
			return invalid
		}
		data, err := json.Marshal(rawSources)
		source = nil
		if err != nil || json.Unmarshal(data, &source) != nil {
			return invalid
		}
	}
	used := map[string]bool{}
	for _, row := range source {
		if ptrStringValue(row.GatewayID) != s.from || row.AssignmentEpoch != nil && (*row.AssignmentEpoch > s.epoch || row.Kind == "agent" && slices.Contains(agents, row.AgentID) && *row.AssignmentEpoch != s.epoch) {
			return invalid
		}
		if !present {
			continue
		}
		if row.Kind != "agent" || !migration.AgentForSlug(row.AgentID, s.slug) || row.Schema == "" || row.StoreID == "" || row.RecordedAt <= 0 || row.Revision != "" || used[row.Schema] || used[row.StoreID] || used[row.AgentID] {
			return invalid
		}
		used[row.Schema], used[row.StoreID], used[row.AgentID] = true, true, true
	}
	if !present {
		return nil
	}
	cleanup := &RetargetStores{UID: s.uid, Slug: s.slug, From: s.from, Old: s.old, Shard: shard, Roster: served, Source: source}
	plan := map[string]any{"oldTargetGatewayId": s.old, "oldTargetPodUid": receipt["podUid"], "reservedAt": receipt["reservedAt"], "agentStoreShardId": shard, "sourceSchemas": schemaNames(source)}
	if bound {
		at := rollbackNumber(receipt["boundAt"])
		anchors, ok := receipt["anchors"].([]any)
		if !ok || len(anchors) != len(served) || at < rollbackNumber(receipt["reservedAt"]) || receipt["state"] != nil {
			return invalid
		}
		if raw, exists := receipt["auxiliary"]; exists {
			if aux, ok := raw.([]any); !ok || len(aux) > 0 {
				return invalid
			}
		}
		epoch := s.epoch + 1
		byAgent := map[string]platformstate.AgentStoreRecord{}
		for _, raw := range anchors {
			a := rebuildMap(raw)
			schema, store, id := asString(a["schema"]), asString(a["storeId"]), asString(a["agentId"])
			if schema == "" || store == "" || !slices.Contains(served, id) || used[schema] || used[store] || byAgent[id].AgentID != "" {
				return invalid
			}
			used[schema], used[store] = true, true
			byAgent[id] = platformstate.AgentStoreRecord{Kind: "agent", Schema: schema, StoreID: store, AgentID: id, GatewayID: &s.old, AssignmentEpoch: &epoch, RecordedAt: at}
		}
		for _, id := range served {
			cleanup.Bound = append(cleanup.Bound, byAgent[id])
		}
		plan["boundAt"], plan["boundTargetSchemas"] = at, schemaNames(cleanup.Bound)
	}
	if !reflect.DeepEqual(s.inventory, source) {
		if !bound || !reflect.DeepEqual(s.inventory, cleanup.Bound) {
			return invalid
		}
		s.resetInventory = true
	}
	s.cleanup, s.cleanupPlan = cleanup, plan
	return nil
}

func (s *sharedRetarget) verifyScope(current *sharedRetarget) error {
	if !reflect.DeepEqual(s.plan, current.plan) || s.op.Revision != current.op.Revision || s.transfer.Revision != current.transfer.Revision || s.prior.Revision != current.prior.Revision || !reflect.DeepEqual(s.inventory, current.inventory) {
		return rebuildConflict("Retarget selection changed after preview")
	}
	return nil
}

func (s *sharedRetarget) restoreInventory(ctx context.Context, tx *platformstate.Store) error {
	if !s.resetInventory {
		return nil
	}
	for _, row := range s.inventory {
		key, err := platformstate.AgentStoreKeyOf(row)
		if err != nil {
			return err
		}
		if err = tx.AgentStores.Delete(ctx, s.uid, key); err != nil {
			return err
		}
	}
	for _, row := range s.cleanup.Source {
		if err := tx.AgentStores.Put(ctx, s.uid, row); err != nil {
			return err
		}
	}
	return nil
}

func (s *sharedRetarget) clean(ctx context.Context, deps *ServerDeps) (map[string]any, error) {
	if s.cleanup == nil {
		return nil, nil
	}
	if deps.CleanupRetargetStores == nil {
		return nil, rebuildRefusal(503, "Retarget requires verified uncommitted store cleanup")
	}
	check := func() error {
		return deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "verify-shared-rebuild-retarget-custody", ReadOnly: true}, func(tx *platformstate.Store) error {
			current, err := readSharedRetarget(ctx, tx, s.op.ID, s.to, deps.Now().UnixMilli())
			if err != nil {
				return err
			}
			return s.verifyScope(current)
		})
	}
	if err := check(); err != nil {
		return nil, err
	}
	out, err := deps.CleanupRetargetStores(ctx, *s.cleanup, check)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, rebuildConflict("Uncommitted cleanup was not verified")
	}
	return maps.Clone(out), nil
}
