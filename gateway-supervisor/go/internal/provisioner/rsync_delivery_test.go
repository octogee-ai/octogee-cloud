package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type deliveryOps struct{ runtimerestore.AnchorOps }

func (o deliveryOps) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	id := "octogee-alice-coach"
	if a.Schema == "alice_tide" {
		id = "octogee-alice-proj-tide-coach"
	}
	if a.Schema == "alice_harbor" {
		id = "octogee-alice-proj-harbor-coach"
	}
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": a.StoreID, "role": "agent", "agent_id": id, "schema_version": "16", "version": float64(16)}}, nil
	}
	return []map[string]any{{"agent_id": id}}, nil
}

type deliveryRPC struct {
	started      int
	delayRestart bool
	stopBlocked  bool
	stops        int
	tide         bool
	GatewayRPCClient
	root                        string
	cfg                         any
	detached, restored, patches int
	ready                       bool
}

func (r *deliveryRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	if r.cfg == nil {
		r.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
	}
	return ConfigGetResult{Hash: "hash", Config: r.cfg, AppliedConfigHash: "r", ConfigRevisionHash: "r"}, nil
}

func (r *deliveryRPC) AgentsRestoreMany(ctx context.Context, specs []GatewayRetainedAgentSpec) ([]map[string]any, error) {
	type match struct{ dir, schema string }
	expected := map[string]match{"octogee-alice-coach": {"customers/alice", "alice_coach"}}
	if r.tide {
		expected["octogee-alice-proj-tide-coach"] = match{"customers/alice/projects/tide", "alice_tide"}
	}
	if len(specs) != len(expected) {
		return nil, errRefuseStage
	}
	entries := map[string]any{}
	var restored []map[string]any
	for _, spec := range specs {
		want, ok := expected[spec.AgentID]
		if !ok || spec.Workspace != filepath.Join(r.root, want.dir) || spec.Schema != want.schema {
			return nil, errRefuseStage
		}
		delete(expected, spec.AgentID)
		if err := os.WriteFile(filepath.Join(spec.Workspace, "IDENTITY.md"), []byte("default"), 0600); err != nil {
			return nil, err
		}
		entries[spec.AgentID] = map[string]any{"workspace": spec.Workspace}
		restored = append(restored, map[string]any{"agentId": spec.AgentID})
	}
	r.cfg = map[string]any{"agents": map[string]any{"entries": entries}}
	r.restored++
	return restored, nil
}

func (r *deliveryRPC) AgentsDetach(ctx context.Context, id string) error {
	if id != "octogee-alice-coach" {
		return errRefuseStage
	}
	r.detached++
	r.cfg = nil
	return nil
}
func (r *deliveryRPC) ConfigPatch(_ context.Context, patch any, base string, paths []string) (ConfigPatchResult, error) {
	if base != "hash" || len(paths) == 0 {
		return ConfigPatchResult{}, errRefuseStage
	}
	r.patches++
	r.cfg = patch
	return ConfigPatchResult{OK: true, Config: patch, Hash: "new"}, nil
}
func (r *deliveryRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}
func (r *deliveryRPC) ChannelsStatus(context.Context) (any, error) {
	start := r.started
	if r.delayRestart {
		start = 0
	}
	channels := []any{map[string]any{"lastStartAt": float64(start), "accountId": "alice-coach", "running": r.ready, "connected": r.ready}}
	if r.tide {
		channels = append(channels, map[string]any{"lastStartAt": float64(start), "accountId": "alice-proj-tide", "running": r.ready, "connected": r.ready})
	}
	return map[string]any{"channelAccounts": map[string]any{"mattermost": channels}}, nil
}
func (r *deliveryRPC) ChannelsStart(_ context.Context, channel, account string) (bool, error) {
	if channel != "mattermost" || account != "alice-coach" && !(r.tide && account == "alice-proj-tide") {
		return false, errRefuseStage
	}
	r.started++
	return true, nil
}

func (r *deliveryRPC) AgentsDetachMany(ctx context.Context, ids []string) error {
	if !r.tide || !slices.Equal(ids, []string{"octogee-alice-coach", "octogee-alice-proj-tide-coach"}) {
		return errRefuseStage
	}
	r.detached++
	r.cfg = nil
	return nil
}

func (r *deliveryRPC) ChannelsStop(ctx context.Context, channel, id string) error {
	if r.stopBlocked || channel != "mattermost" || !ownedAccount(id, "alice") {
		return errRefuseStage
	}
	r.stops++
	return nil
}
