package builderidentity

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

func claimReader(lookup func(string) string) func() *identity.UserIdentity {
	id := strings.TrimSpace(lookup("GATEWAY_ID"))
	if !identity.IsValidGatewayID(id) || (lookup("FLEET_BROKER_URL") == "" && lookup("OCTOGEE_API_URL") == "") {
		return func() *identity.UserIdentity { return nil }
	}
	client := fleetbroker.NewClient(id, "", fleetbroker.ClientOptions{
		LookupEnv:  lookup,
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	return func() *identity.UserIdentity {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		current, err := client.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{})
		if err != nil || current == nil || current.State != "claimed" {
			return nil
		}
		return current
	}
}

func ClaimedSlug(lookup func(string) string) func() string {
	read := claimReader(lookup)
	return func() string {
		if claim := read(); claim != nil {
			return claim.BuilderSlug
		}
		return ""
	}
}

func ClaimedOwnerUID(lookup func(string) string) func() string {
	read := claimReader(lookup)
	var mu sync.Mutex
	var ownerUID string
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		if ownerUID == "" {
			if claim := read(); claim != nil {
				ownerUID = claim.OwnerUID
			}
		}
		return ownerUID
	}
}
