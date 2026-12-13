package platformstate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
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

type ChannelIdentitiesRepo struct {
	session Session
}

func (r *ChannelIdentitiesRepo) Find(ctx context.Context, provider, installation, externalUserID string) (*ChannelIdentity, error) {
	rows, err := SelectRecords(
		ctx, r.session, "channelIdentities.find",
		`SELECT * FROM $schema.channel_identities
		 WHERE channel_provider = $1::text AND channel_installation = $2::text AND external_user_id = $3::text`,
		provider, installation, externalUserID,
	)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeChannelIdentity(rows[0]), nil
}

func (r *ChannelIdentitiesRepo) ListForOwner(ctx context.Context, ownerID string) ([]ChannelIdentity, error) {
	rows, err := SelectRecords(
		ctx, r.session, "channelIdentities.listForOwner",
		`SELECT * FROM $schema.channel_identities WHERE owner_id = $1::text
		 ORDER BY channel_provider, channel_installation, external_user_id`,
		ownerID,
	)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelIdentity, 0, len(rows))
	for _, row := range rows {
		out = append(out, *decodeChannelIdentity(row))
	}
	return out, nil
}

func (r *ChannelIdentitiesRepo) Link(ctx context.Context, identity ChannelIdentity) error {
	key := RecordKey{Aggregate: "channel-identity", Key: fmt.Sprintf("%s/%s/%s", identity.Provider, identity.Installation, identity.ExternalUserID)}
	return LinkChannelIdentity(ctx, r.session, "channelIdentities.link", key, identity, "channel-identity", "externalUserId")
}

func (r *ChannelIdentitiesRepo) Unlink(ctx context.Context, provider, installation, externalUserID string) error {
	key := RecordKey{Aggregate: "channel-identity", Key: fmt.Sprintf("%s/%s/%s", provider, installation, externalUserID)}
	_, err := r.session.Exec(
		ctx, "channelIdentities.unlink", key,
		`DELETE FROM $schema.channel_identities
		 WHERE channel_provider = $1::text AND channel_installation = $2::text AND external_user_id = $3::text`,
		provider, installation, externalUserID,
	)
	return err
}

func decodeChannelIdentity(row map[string]any) *ChannelIdentity {
	p, _ := rowString(row, "channel_provider")
	inst, _ := rowString(row, "channel_installation")
	ext, _ := rowString(row, "external_user_id")
	okind, _ := rowString(row, "owner_kind")
	oid, _ := rowString(row, "owner_id")
	return &ChannelIdentity{
		Provider:       p,
		Installation:   inst,
		ExternalUserID: ext,
		OwnerKind:      okind,
		OwnerID:        oid,
		Revision:       revisionOfRow(row),
	}
}

var _ = pgx.ErrNoRows
