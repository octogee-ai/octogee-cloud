package voice

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

var errQuota = errors.New("voice ticket hourly quota")

func (s *PlatformStateVoiceStore) GetGatewayTicket(ctx context.Context, id string) (*platformstate.GatewayTicket, error) {
	return s.Store.Access.GetGatewayTicket(ctx, id)
}

func (s *PlatformStateVoiceStore) CreateGatewayTicket(ctx context.Context, t platformstate.GatewayTicket) error {
	if t.Grant["purpose"] != talkTicketPurpose {
		return errGrant
	}
	schema := pgx.Identifier{s.Store.Schema()}.Sanitize()
	return pgx.BeginFunc(ctx, s.Store.Pool(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1::text,0))", "voice-ws:"+t.UID); err != nil {
			return err
		}
		now := t.ExpiresAt - voiceTicketTTL.Milliseconds()
		var live, total int
		err := tx.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM `+schema+`.gateway_tickets WHERE uid=$1 AND access_grant->>'purpose'=$2 AND expires_at>$3),
 (SELECT count(*) FROM `+schema+`.gateway_ticket_mint_log WHERE uid=$1 AND purpose=$2 AND minted_at>$4)`, t.UID, talkTicketPurpose, now, now-time.Hour.Milliseconds()).Scan(&live, &total)
		if err != nil {
			return err
		}
		if total >= 120 {
			return errQuota
		}
		if live >= 5 {
			return errLimit
		}
		if _, err = tx.Exec(ctx, `INSERT INTO `+schema+`.gateway_tickets(ticket_id,uid,gateway_id,expires_at,access_grant) VALUES ($1,$2,$3,$4,$5)`, t.TicketID, t.UID, t.GatewayID, t.ExpiresAt, t.Grant); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.gateway_ticket_mint_log(id,uid,purpose,minted_at,expires_at) VALUES ($1,$2,$3,$4,$5)`, t.TicketID, t.UID, talkTicketPurpose, now, now+time.Hour.Milliseconds())
		return err
	})
}

func (s *PlatformStateVoiceStore) UpdateGrant(ctx context.Context, id string, change func(*platformstate.GatewayTicket) error) error {
	table := pgx.Identifier{s.Store.Schema(), "gateway_tickets"}.Sanitize()
	return pgx.BeginFunc(ctx, s.Store.Pool(), func(tx pgx.Tx) error {
		current := platformstate.GatewayTicket{TicketID: id}
		if err := tx.QueryRow(ctx, `SELECT uid,gateway_id,expires_at,access_grant FROM `+table+` WHERE ticket_id=$1 FOR UPDATE`, id).Scan(&current.UID, &current.GatewayID, &current.ExpiresAt, &current.Grant); err != nil {
			return err
		}
		if err := change(&current); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE `+table+` SET access_grant=$2 WHERE ticket_id=$1`, id, current.Grant)
		return err
	})
}
