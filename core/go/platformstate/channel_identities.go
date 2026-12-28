package platformstate

import (
	"context"
	"fmt"
)

const (
	ManagedChannelProvider     = "managed"
	ManagedChannelInstallation = "default"
)

type ChannelIdentity struct {
	Provider       string `json:"provider"`
	Installation   string `json:"installation"`
	ExternalUserID string `json:"externalUserId"`
	OwnerKind      string `json:"ownerKind"`
	OwnerID        string `json:"ownerId"`
	Revision       string `json:"revision"`
}

func managedExternalUserIDSQL(ownerKind, ownerColumn string) string {
	return fmt.Sprintf(
		`(SELECT i.external_user_id FROM $schema.channel_identities i WHERE i.owner_kind = '%s' AND i.owner_id = %s AND i.channel_provider = '%s' AND i.channel_installation = '%s')`,
		ownerKind, ownerColumn, ManagedChannelProvider, ManagedChannelInstallation,
	)
}

func managedOwnerIDSQL(ownerKind, externalUserIDSQL string) string {
	return fmt.Sprintf(
		`(SELECT i.owner_id FROM $schema.channel_identities i WHERE i.owner_kind = '%s' AND i.external_user_id = %s AND i.channel_provider = '%s' AND i.channel_installation = '%s')`,
		ownerKind, externalUserIDSQL, ManagedChannelProvider, ManagedChannelInstallation,
	)
}

func LinkChannelIdentity(ctx context.Context, session Session, operation string, record RecordKey, identity ChannelIdentity, dupAgg, dupLookup string) error {
	return session.Atomically(ctx, operation, func(tx Session) error {
		if _, err := tx.Exec(
			ctx,
			operation,
			record,
			`DELETE FROM $schema.channel_identities
			 WHERE owner_kind = $1::text AND owner_id = $2::text AND channel_provider = $3::text
			   AND channel_installation = $4::text AND external_user_id <> $5::text`,
			identity.OwnerKind, identity.OwnerID, identity.Provider, identity.Installation, identity.ExternalUserID,
		); err != nil {
			return err
		}
		tag, err := tx.Exec(
			ctx,
			operation,
			record,
			`INSERT INTO $schema.channel_identities AS held
			   (channel_provider, channel_installation, external_user_id, owner_kind, owner_id)
			 VALUES ($1::text, $2::text, $3::text, $4::text, $5::text)
			 ON CONFLICT (channel_provider, channel_installation, external_user_id) DO UPDATE SET owner_id = EXCLUDED.owner_id
			 WHERE held.owner_kind = EXCLUDED.owner_kind AND held.owner_id = EXCLUDED.owner_id
			 RETURNING held.revision`,
			identity.Provider, identity.Installation, identity.ExternalUserID, identity.OwnerKind, identity.OwnerID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		rowsRaw, err := tx.QueryRaw(
			ctx,
			`SELECT owner_id FROM $schema.channel_identities
			 WHERE channel_provider = $1::text AND channel_installation = $2::text AND external_user_id = $3::text`,
			identity.Provider, identity.Installation, identity.ExternalUserID,
		)
		if err != nil {
			return err
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return err
		}
		holders := make([]string, 0, len(rows))
		for _, r := range rows {
			if id, ok := rowString(r, "owner_id"); ok {
				holders = append(holders, id)
			}
		}
		return &DuplicateRecordError{
			Aggregate: dupAgg,
			Lookup:    dupLookup,
			Value:     identity.ExternalUserID,
			KeysFound: holders,
		}
	})
}

func ClearManagedChannelIdentity(ctx context.Context, session Session, operation string, record RecordKey, ownerKind, ownerID string) error {
	_, err := session.Exec(
		ctx,
		operation,
		record,
		`DELETE FROM $schema.channel_identities
		 WHERE owner_kind = $1::text AND owner_id = $2::text AND channel_provider = $3::text AND channel_installation = $4::text`,
		ownerKind, ownerID, ManagedChannelProvider, ManagedChannelInstallation,
	)
	return err
}
