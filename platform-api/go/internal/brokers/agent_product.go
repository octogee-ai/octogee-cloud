package brokers

import (
	"context"
	"errors"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
)

// identityEndpoint is where the product keeps the text of an agent's identity.
func (p *HTTPProductModelAccess) identityEndpoint() *HTTPProductModelAccess {
	callback := *p
	callback.Endpoint = strings.TrimRight(p.Endpoint, "/") + "/agent-identity"
	return &callback
}

func (p *HTTPProductModelAccess) saveIdentity(ctx context.Context, uid, action string, identity map[string]any) error {
	out, err := p.identityEndpoint().call(ctx, map[string]any{"uid": uid, "action": action, "identity": identity})
	if err == nil && out["ok"] != true {
		err = errInvalidIdentityAck
	}
	return err
}

var errInvalidIdentityAck = errors.New("invalid product identity acknowledgement")

// Use the API service's existing projected identity. Only the product owns
// agents/{uid}; gateway text updates must not fork its profile in PostgreSQL.
func (d *AgentImportDeps) BindProduct(product *HTTPProductModelAccess, chat *hosts.MattermostChatHost) {
	if product == nil {
		return
	}
	d.ModelAccess = product.ReadModelAccess
	d.ReadIdentity = func(ctx context.Context, uid string) (map[string]any, error) {
		out, err := product.identityEndpoint().call(ctx, map[string]any{"uid": uid, "action": "read"})
		if err != nil {
			return nil, err
		}
		if !validAgentText(out, true) {
			return nil, errInvalidIdentityAck
		}
		return out, nil
	}
	save := func(action string) func(context.Context, string, map[string]any) error {
		return func(ctx context.Context, uid string, data map[string]any) error {
			if err := product.saveIdentity(ctx, uid, action, data); err != nil {
				return err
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
