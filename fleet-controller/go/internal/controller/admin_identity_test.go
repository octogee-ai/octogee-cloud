package controller

import (
	"context"
	"errors"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func fixtureAdminIdentity() adminapi.IdentityProviderFunc {
	return adminapi.IdentityProviderFunc{
		Fn: func(_ context.Context, token string) (adminapi.VerifiedIdentity, error) {
			if token == "fixture" {
				return adminapi.VerifiedIdentity{
					OwnerID:      "operator",
					Email:        "operator@example.com",
					Operator:     true,
					OperatorOnly: true,
				}, nil
			}
			return adminapi.VerifiedIdentity{}, errors.New("unauthorized")
		},
	}
}
