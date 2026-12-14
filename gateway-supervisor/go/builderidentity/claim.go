package builderidentity

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

func ClaimedSlug(lookup func(string) string) func() string {
	id := strings.TrimSpace(lookup("GATEWAY_ID"))
	if !identity.IsValidGatewayID(id) || (lookup("FLEET_BROKER_URL") == "" && lookup("OCTOGEE_API_URL") == "") {
		return func() string { return "" }
	}
	client := fleetbroker.NewClient(id, "", fleetbroker.ClientOptions{
		LookupEnv:  lookup,
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	return func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		current, err := client.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{})
		if err != nil || current == nil || current.State != "claimed" {
			return ""
		}
		return current.BuilderSlug
	}
}
