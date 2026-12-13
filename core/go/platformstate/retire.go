package platformstate

import (
	"context"
	"errors"
)

func (r *AccessRepo) RetireGatewaySecrets(ctx context.Context, id string, at int64) error {
	if id == "" || at <= 0 {
		return errors.New("invalid gateway retirement scope")
	}
	p, err := r.GetModelBrokerGatewayToken(ctx, id)
	if err != nil {
		return err
	}
	if p != nil {
		if p.GatewayID != id || p.SecretName != "gateway-model-key-"+id {
			return errors.New("gateway model token scope changed")
		}
		token, err := r.GetModelBrokerToken(ctx, p.TokenHash)
		if err != nil {
			return err
		}
		if token != nil {
			if token.GatewayID != id || token.SecretName != p.SecretName || token.Provider != p.Provider {
				return errors.New("gateway model token changed")
			}
			if !token.Revoked {
				if err := r.RevokeModelBrokerToken(ctx, p.TokenHash, at); err != nil {
					return err
				}
			}
		}
		if err := r.DeleteModelBrokerGatewayToken(ctx, id); err != nil {
			return err
		}
	}
	_, err = r.session.Exec(ctx, "access.retireGatewaySecrets", RecordKey{Aggregate: "gateway", Key: id}, `DELETE FROM $schema.runtime_secrets WHERE name IN ($1,$2)`, "gateway-model-key-"+id, "gateway-auth-token-"+id)
	return err
}
