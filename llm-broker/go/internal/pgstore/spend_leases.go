package pgstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

const spendLeaseEpsilon = 1e-12

// SpendLeaseDB combines single-statement query execution with transaction
// support for advisory-locked spend lease reservations.
type SpendLeaseDB interface {
	DBQuerier
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// SpendLeaseSchemaSQL returns the PostgreSQL DDL required by
// PostgresSpendLeaseStore inside the given schema.
func SpendLeaseSchemaSQL(schema string) string {
	if schema == "" {
		schema = DefaultPlatformStateSchema
	}
	id := pgx.Identifier{schema}.Sanitize()
	return fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s.model_broker_spend_leases (
  lease_id      text PRIMARY KEY CHECK (lease_id <> ''),
  lease_key     text NOT NULL CHECK (lease_key <> ''),
  amount_usd    double precision NOT NULL CHECK (amount_usd > 0),
  expires_at_ms bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS model_broker_spend_leases_key_exp_idx
  ON %s.model_broker_spend_leases (lease_key, expires_at_ms);

CREATE TABLE IF NOT EXISTS %s.model_broker_metering_holds (
  owner_id      text PRIMARY KEY CHECK (owner_id <> ''),
  expires_at_ms bigint NOT NULL
);`,
		id, id, id,
	)
}

// PostgresSpendLeaseStore backs distributed spend reservations and metering
// holds with PostgreSQL rows serialized per key via pg_advisory_xact_lock.
type PostgresSpendLeaseStore struct {
	db     SpendLeaseDB
	schema string
	leases string
	holds  string
	now    func() int64
}

func NewPostgresSpendLeaseStore(db SpendLeaseDB, schema string, now func() int64) *PostgresSpendLeaseStore {
	if schema == "" {
		schema = DefaultPlatformStateSchema
	}
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	id := pgx.Identifier{schema}.Sanitize()
	return &PostgresSpendLeaseStore{
		db:     db,
		schema: schema,
		leases: id + ".model_broker_spend_leases",
		holds:  id + ".model_broker_metering_holds",
		now:    now,
	}
}

func pgLeaseTTLMillis(ttl time.Duration) int64 {
	ms := ttl.Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}

func newPGSpendLeaseID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *PostgresSpendLeaseStore) Ready(ctx context.Context) error {
	_, err := s.db.Exec(ctx, fmt.Sprintf("SELECT 1 FROM %s, %s LIMIT 0", s.leases, s.holds))
	return err
}

type SpendLimit func(UsageLedger) (float64, error)

func (s *PostgresSpendLeaseStore) Reserve(ctx context.Context, key string, amountUsd float64, limit SpendLimit, ttl time.Duration) (string, bool, error) {
	if key == "" {
		return "", false, errors.New("spend lease key must not be empty")
	}
	if limit == nil {
		return "", false, errors.New("spend lease limit callback must not be nil")
	}
	if math.IsNaN(amountUsd) || math.IsInf(amountUsd, 0) || amountUsd < 0 {
		return "", false, errors.New("spend lease amount must be a finite non-negative number")
	}
	if ttl <= 0 {
		return "", false, errors.New("spend lease ttl must be positive")
	}
	if amountUsd == 0 {
		return "", true, nil
	}

	leaseID, err := newPGSpendLeaseID()
	if err != nil {
		return "", false, err
	}

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); err != nil {
		return "", false, err
	}
	nowMs := s.now()
	if _, err := tx.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE lease_key = $1 AND expires_at_ms <= $2", s.leases), key, nowMs); err != nil {
		return "", false, err
	}
	var active float64
	activeSQL := fmt.Sprintf(
		"SELECT COALESCE(SUM(amount_usd), 0) FROM (SELECT amount_usd FROM %s WHERE lease_key = $1 AND expires_at_ms > $2 FOR UPDATE) AS active_leases",
		s.leases,
	)
	if err := tx.QueryRow(ctx, activeSQL, key, nowMs).Scan(&active); err != nil {
		return "", false, err
	}
	limitUsd, err := limit(NewRowLockedPostgresUsageLedger(tx, s.schema))
	if err != nil {
		return "", false, err
	}
	if math.IsNaN(limitUsd) || math.IsInf(limitUsd, 0) || limitUsd < 0 {
		return "", false, errors.New("spend lease limit must be a finite non-negative number")
	}
	maxAllowed := limitUsd + spendLeaseEpsilon
	if limitUsd <= 0 || active+amountUsd > maxAllowed {
		return "", false, nil
	}
	expiresAtMs := nowMs + pgLeaseTTLMillis(ttl)
	insertSQL := fmt.Sprintf(
		`INSERT INTO %s (lease_id, lease_key, amount_usd, expires_at_ms)
		 SELECT $1, $2, $3, $4
		  WHERE (SELECT COALESCE(SUM(amount_usd), 0) FROM %s WHERE lease_key = $2 AND expires_at_ms > $5) + $3 <= $6`,
		s.leases,
		s.leases,
	)
	tag, err := tx.Exec(ctx, insertSQL, leaseID, key, amountUsd, expiresAtMs, nowMs, maxAllowed)
	if err != nil {
		return "", false, err
	}
	if tag.String() != "" && tag.RowsAffected() == 0 {
		return "", false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return leaseID, true, nil
}

func (s *PostgresSpendLeaseStore) ReservedUsd(ctx context.Context, key string) (float64, error) {
	if key == "" {
		return 0, errors.New("spend lease key must not be empty")
	}
	var active float64
	sql := fmt.Sprintf("SELECT COALESCE(SUM(amount_usd), 0) FROM %s WHERE lease_key = $1 AND expires_at_ms > $2", s.leases)
	if err := s.db.QueryRow(ctx, sql, key, s.now()).Scan(&active); err != nil {
		return 0, err
	}
	if math.IsNaN(active) || math.IsInf(active, 0) || active < 0 {
		return 0, errors.New("invalid active spend lease total")
	}
	return active, nil
}

func (s *PostgresSpendLeaseStore) Release(ctx context.Context, leaseID string) error {
	if leaseID == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE lease_id = $1", s.leases), leaseID)
	return err
}

func (s *PostgresSpendLeaseStore) SetMeteringHold(ctx context.Context, ownerID string, ttl time.Duration) error {
	if ownerID == "" {
		return errors.New("metering hold owner id must not be empty")
	}
	if ttl <= 0 {
		_, err := s.db.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE owner_id = $1", s.holds), ownerID)
		return err
	}
	expiresAtMs := s.now() + pgLeaseTTLMillis(ttl)
	sql := fmt.Sprintf(
		`INSERT INTO %s (owner_id, expires_at_ms)
		 VALUES ($1, $2)
		 ON CONFLICT (owner_id) DO UPDATE SET
		   expires_at_ms = GREATEST(%s.expires_at_ms, EXCLUDED.expires_at_ms)`,
		s.holds, s.holds,
	)
	_, err := s.db.Exec(ctx, sql, ownerID, expiresAtMs)
	return err
}

func (s *PostgresSpendLeaseStore) HasMeteringHold(ctx context.Context, ownerID string) (bool, error) {
	if ownerID == "" {
		return false, nil
	}
	var held bool
	sql := fmt.Sprintf(
		`SELECT EXISTS (SELECT 1 FROM %s WHERE owner_id = $1 AND expires_at_ms > $2)`,
		s.holds,
	)
	err := s.db.QueryRow(ctx, sql, ownerID, s.now()).Scan(&held)
	return held, err
}
