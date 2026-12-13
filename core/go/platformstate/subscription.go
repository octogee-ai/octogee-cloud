package platformstate

import (
	"context"
	"errors"
	"time"
)

var ErrSubscriptionBusy = errors.New("another subscription change is in progress")

// WithSubscriptionOwner serializes credential mutations with the Node service
// during rolling upgrades. The lock spans remote secret writes and must never
// cause the caller's external effects to be retried as a DB transaction.
func (s *Store) WithSubscriptionOwner(ctx context.Context, uid string, wait bool, work func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		release := func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = tx.Rollback(cleanup)
		}
		var acquired bool
		err = tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))", "subscription:"+uid).Scan(&acquired)
		if err == nil && acquired {
			defer release()
			return work()
		}
		release()
		if err != nil {
			return err
		}
		if !wait || time.Now().After(deadline) {
			return ErrSubscriptionBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (r *UsersRepo) GetSubscriptionFlow(ctx context.Context, flowID string) (map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "users.subscriptionFlows.get", `SELECT flow_id AS "flowId",uid,gateway_id AS "gatewayId",agent_id AS "agentId",provider,model_credential_provider AS "modelCredentialProvider",created_at AS "createdAt",expire_at AS "expireAt",consumed_at AS "consumedAt",capture_claim_id AS "captureClaimId",capture_claimed_at AS "captureClaimedAt", model_pinned_at AS "modelPinnedAt",revision::text AS revision FROM $schema.subscription_flows WHERE flow_id=$1`, flowID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

type SubscriptionLink struct {
	UID, Provider, ModelCredentialProvider, Status, GatewayID, FlowID, Reason string
	UpdatedAt                                                                 int64
}

func (r *UsersRepo) PutSubscriptionLink(ctx context.Context, l SubscriptionLink) error {
	_, err := r.session.Exec(ctx, "users.subscriptionLinks.put", RecordKey{Aggregate: "subscription-link", Key: l.UID}, `
INSERT INTO $schema.user_subscription_links(uid,provider,model_credential_provider,status,gateway_id,flow_id,reason,updated_at)
VALUES($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,''),NULLIF($7,''),$8)
ON CONFLICT (uid,provider) DO UPDATE SET model_credential_provider=excluded.model_credential_provider,status=excluded.status,gateway_id=excluded.gateway_id,flow_id=excluded.flow_id,reason=excluded.reason,updated_at=excluded.updated_at`, l.UID, l.Provider, l.ModelCredentialProvider, l.Status, l.GatewayID, l.FlowID, l.Reason, l.UpdatedAt)
	return err
}

func (r *UsersRepo) DeleteSubscriptionFlows(ctx context.Context, uid, provider string) error {
	_, err := r.session.Exec(ctx, "users.subscriptionFlows.deleteForProvider", RecordKey{Aggregate: "subscription-flow", Key: uid}, `DELETE FROM $schema.subscription_flows WHERE uid=$1 AND provider=$2`, uid, provider)
	return err
}

func (r *UsersRepo) ClaimSubscriptionFlow(ctx context.Context, id, revision, claim string, now int64) error {
	tag, err := r.session.Exec(ctx, "users.subscriptionFlows.claim", RecordKey{Aggregate: "subscription-flow", Key: id}, `
UPDATE $schema.subscription_flows SET capture_claim_id=$3,capture_claimed_at=$4
WHERE flow_id=$1 AND revision::text=$2 AND consumed_at IS NULL AND capture_claim_id IS NULL`, id, revision, claim, now)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrSubscriptionBusy
	}
	return err
}
func (r *UsersRepo) ConsumeSubscriptionFlow(ctx context.Context, id, claim string, now int64) error {
	tag, err := r.session.Exec(ctx, "users.subscriptionFlows.consume", RecordKey{Aggregate: "subscription-flow", Key: id}, `
UPDATE $schema.subscription_flows SET consumed_at=$3,capture_claim_id=NULL,capture_claimed_at=NULL
WHERE flow_id=$1 AND consumed_at IS NULL AND capture_claim_id=$2`, id, claim, now)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrSubscriptionBusy
	}
	return err
}
func (r *UsersRepo) MarkSubscriptionPinned(ctx context.Context, id string, now int64) error {
	tag, err := r.session.Exec(ctx, "users.subscriptionFlows.markPinned", RecordKey{Aggregate: "subscription-flow", Key: id}, `
UPDATE $schema.subscription_flows SET model_pinned_at=$2 WHERE flow_id=$1 AND consumed_at IS NOT NULL`, id, now)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrSubscriptionBusy
	}
	return err
}

func (r *UsersRepo) PinSubscriptionModel(ctx context.Context, uid string, agents []string, model string, onlyMissing bool, now int64) error {
	if model == "" || len(agents) == 0 {
		return nil
	}
	_, err := r.session.Exec(ctx, "users.agentModels.pin", RecordKey{Aggregate: "agent-model", Key: uid}, `
INSERT INTO $schema.user_agent_models(uid,agent_id,primary_model,fallback_models,updated_at)
SELECT DISTINCT $1::text,agent_id,$3::text,'[]'::jsonb,$4::bigint FROM unnest($2::text[]) AS ids(agent_id)
ON CONFLICT (uid,agent_id) DO UPDATE SET primary_model=excluded.primary_model,fallback_models=excluded.fallback_models,updated_at=excluded.updated_at WHERE NOT $5::boolean`, uid, agents, model, now, onlyMissing)
	return err
}

func (r *UsersRepo) RetargetSubscriptionModels(ctx context.Context, uid, from, to string, now int64) error {
	key := RecordKey{Aggregate: "agent-model", Key: uid}
	if to == "" {
		_, err := r.session.Exec(ctx, "users.agentModels.unpin", key, `DELETE FROM $schema.user_agent_models WHERE uid=$1 AND primary_model=$2`, uid, from)
		return err
	}
	_, err := r.session.Exec(ctx, "users.agentModels.retarget", key, `UPDATE $schema.user_agent_models SET primary_model=$3,fallback_models='[]',updated_at=$4 WHERE uid=$1 AND primary_model=$2`, uid, from, to, now)
	return err
}
