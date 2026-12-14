package platformstate

import "context"

func (r *SecretsRepo) ProvisioningIdentities(ctx context.Context, uid string) (map[string]string, error) {
	rows, err := SelectRecords(ctx, r.session, "secrets.provisioning-identities", "SELECT secret_id, channel_host_user_id FROM $schema.user_secrets WHERE uid=$1::text AND secret_id IN ('mattermost','coachMattermost')", uid)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		id, _ := rowString(row, "secret_id")
		out[id], _ = rowString(row, "channel_host_user_id")
	}
	return out, nil
}
