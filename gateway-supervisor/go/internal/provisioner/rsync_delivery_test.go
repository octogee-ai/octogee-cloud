package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type deliveryOps struct{ runtimerestore.AnchorOps }

func (o deliveryOps) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": a.StoreID, "role": "agent", "agent_id": "octogee-alice-coach", "schema_version": "16", "version": float64(16)}}, nil
	}
	return []map[string]any{{"agent_id": "octogee-alice-coach"}}, nil
}

type deliveryRPC struct {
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
	if len(specs) != 1 || specs[0].AgentID != "octogee-alice-coach" || specs[0].Workspace != filepath.Join(r.root, "customers", "alice") || specs[0].Schema != "alice_coach" {
		return nil, errRefuseStage
	}
	spec := specs[0]
	if err := os.WriteFile(filepath.Join(spec.Workspace, "IDENTITY.md"), []byte("default"), 0600); err != nil {
		return nil, err
	}
	r.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{spec.AgentID: map[string]any{"workspace": spec.Workspace}}}}
	r.restored++
	return []map[string]any{{"agentId": spec.AgentID}}, nil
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
	return map[string]any{"channelAccounts": map[string]any{"mattermost": []any{map[string]any{"accountId": "alice-coach", "running": r.ready, "connected": r.ready}}}}, nil
}
func (r *deliveryRPC) ChannelsStart(_ context.Context, channel, account string) (bool, error) {
	if channel != "mattermost" || account != "alice-coach" {
		return false, errRefuseStage
	}
	return true, nil
}
