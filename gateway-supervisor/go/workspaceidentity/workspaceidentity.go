package workspaceidentity

import "github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"

func Ready(lookup func(string) string) bool {
	return identity.WorkspaceIdentityReady(lookup)
}
