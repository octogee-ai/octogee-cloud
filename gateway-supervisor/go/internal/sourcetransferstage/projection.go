package sourcetransferstage

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

type SharedProjection struct {
	Slug           string
	Agents         []map[string]any
	Accounts       map[string]any
	Bindings       []map[string]any
	Private        map[string]bool
	SecretsChanged bool
}

// Materialize preserves the original migration witness for retries. Return
// only file references to the config writer. No transferred bot token belongs
// in a config patch or receipt.
func (a *SharedActivation) Materialize(ctx context.Context, root, gatewayID string) (*SharedProjection, error) {
	if a.workspace.Root != root || a.workspace.Custody.GatewayID != gatewayID {
		return nil, errIdentity
	}
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	paths, err := a.workspace.paths()
	if err != nil {
		return nil, err
	}
	var copied map[string]any
	raw, err := json.Marshal(a.manifest)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &copied); err != nil {
		return nil, err
	}
	out := &SharedProjection{Slug: a.workspace.Slug, Private: map[string]bool{}, Accounts: map[string]any{}}
	tokens := map[string]string{}
	projects, _ := copied["projectAgents"].([]any)
	for _, item := range append([]any{copied}, projects...) {
		section, _ := item.(map[string]any)
		id, _ := section["agentId"].(string)
		account, _ := section["accountId"].(string)
		agent, _ := section["agent"].(map[string]any)
		mm, _ := section["mattermostAccount"].(map[string]any)
		token, _ := mm["botToken"].(string)
		if paths[id] == "" || token == "" || agent == nil {
			return nil, errIdentity
		}
		ref, err := mmsecrets.SecretRef(account)
		if err != nil {
			return nil, err
		}
		tokens[account] = token
		mm["botToken"] = ref.AsMap()
		out.Accounts[account] = mm
		if a.workspace.Private[id] {
			out.Private[id] = true
		}
		agent["workspace"] = paths[id]
		if _, ok := agent["agentDir"]; ok {
			agent["agentDir"] = filepath.Join(root, "agents", id, "agent")
		}
		out.Agents = append(out.Agents, agent)
		bindings, _ := section["bindings"].([]any)
		for _, raw := range bindings {
			b, ok := raw.(map[string]any)
			if !ok {
				return nil, errIdentity
			}
			out.Bindings = append(out.Bindings, b)
		}
	}
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	out.SecretsChanged, err = mmsecrets.UpdateMattermostAccountSecrets(ctx, root, mmsecrets.SecretChange{Set: tokens, RemovePrefixes: []string{out.Slug + "-proj-"}})
	if err != nil {
		return nil, err
	}
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
