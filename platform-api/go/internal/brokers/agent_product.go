package brokers

import (
	"context"
	"errors"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
)

// Use the API service's existing projected identity. Only the product owns
// agents/{uid}; gateway text updates must not fork its profile in PostgreSQL.
func (d *AgentImportDeps) BindProduct(product *HTTPProductModelAccess, chat *hosts.MattermostChatHost) {
	if product == nil {
		return
	}
	d.ModelAccess = product.ReadModelAccess
	callback := *product
	callback.Endpoint = strings.TrimRight(callback.Endpoint, "/") + "/agent-identity"
	invalid := errors.New("invalid product identity acknowledgement")
	d.ReadIdentity = func(ctx context.Context, uid string) (map[string]any, error) {
		out, err := callback.call(ctx, map[string]any{"uid": uid, "action": "read"})
		if err != nil {
			return nil, err
		}
		if !validAgentText(out, true) {
			return nil, invalid
		}
		return out, nil
	}
	save := func(action string) func(context.Context, string, map[string]any) error {
		return func(ctx context.Context, uid string, data map[string]any) error {
			out, err := callback.call(ctx, map[string]any{"uid": uid, "action": action, "identity": data})
			if err != nil {
				return err
			}
			if out["ok"] != true {
				return invalid
			}
			name := stringValue(data["name"])
			if action == "sync" && name != "" && d.DB != nil {
				bound, err := d.DB.Workspaces.GetAgentIdentity(ctx, uid)
				if err != nil {
					return err
				}
				if id := stringValue(bound["mattermostUserId"]); id != "" {
					if chat == nil {
						return errors.New("agent chat unavailable")
					}
					return chat.RenameBot(ctx, id, name)
				}
			}
			return nil
		}
	}
	d.SyncIdentity = save("sync")
	d.ReplaceIdentity = save("replace")
}
