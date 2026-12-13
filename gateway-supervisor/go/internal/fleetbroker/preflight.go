package fleetbroker

import (
	"context"
	"encoding/json"
	"errors"
)

type ConfigPreflightAuthority struct {
	ConfigRevision string         `json:"configRevision"`
	AgentIDs       []string       `json:"agentIds"`
	Desired        map[string]any `json:"desired"`
}

func (c *Client) ConfigPreflight(ctx context.Context, kind string, input map[string]any) (ConfigPreflightAuthority, error) {
	var authority ConfigPreflightAuthority
	switch kind {
	case "isolatedConfigPreflight", "plannedSharedConfigPreflight", "disklessConfigPreflight":
	default:
		return authority, errors.New("unknown config preflight")
	}
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return authority, err
	}
	body, err := c.postJSON(ctx, "/internal/fleet/user-snapshot", map[string]any{"gatewayId": c.gatewayID, "revisionId": c.revisionID, kind: input}, headers, true)
	if err != nil {
		return authority, err
	}
	if err = json.Unmarshal(body, &authority); err != nil {
		return authority, err
	}
	return authority, nil
}
