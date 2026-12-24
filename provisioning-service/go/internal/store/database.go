package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
)

const ChangesChannel = "provisioning_service_changes"

type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type Database struct {
	Pool       *pgxpool.Pool
	PoolConfig *pgxpool.Config
	Settings   config.DatabaseSettings
	Schema     string
	Log        *logger.Logger
}

func OpenDatabase(ctx context.Context, settings config.DatabaseSettings, schema string, log *logger.Logger) (*Database, error) {
	poolCfg, err := settings.BuildPgxPoolConfig("provisioning-service")
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	return &Database{
		Pool:       pool,
		PoolConfig: poolCfg,
		Settings:   settings,
		Schema:     schema,
		Log:        log,
	}, nil
}

func (d *Database) Table(name string) string {
	return pgx.Identifier{d.Schema, name}.Sanitize()
}

func (d *Database) Close() {
	if d.Pool != nil {
		d.Pool.Close()
	}
}

func (d *Database) transaction(ctx context.Context, iso pgx.TxIsoLevel, access pgx.TxAccessMode, work func(tx pgx.Tx) error) error {
	tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   iso,
		AccessMode: access,
	})
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type BumpVersionFunc func(uid string) (int64, error)

func (d *Database) Write(ctx context.Context, work func(tx pgx.Tx, bumpVersion BumpVersionFunc) error) error {
	return d.transaction(ctx, pgx.ReadCommitted, pgx.ReadWrite, func(tx pgx.Tx) error {
		var ignored int64
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT value FROM %s WHERE id = 1 FOR UPDATE`, d.Table("counter"))).Scan(&ignored); err != nil {
			return err
		}
		notified := make(map[string]struct{})
		bump := func(uid string) (int64, error) {
			var version int64
			if err := tx.QueryRow(ctx, fmt.Sprintf(`UPDATE %s SET value = value + 1 WHERE id = 1 RETURNING value`, d.Table("counter"))).Scan(&version); err != nil {
				return 0, err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (version, uid) VALUES ($1, $2)`, d.Table("version_log")), version, uid); err != nil {
				return 0, err
			}
			if _, already := notified[uid]; !already {
				if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, ChangesChannel, uid); err != nil {
					return 0, err
				}
				notified[uid] = struct{}{}
			}
			return version, nil
		}
		return work(tx, bump)
	})
}

func (d *Database) Read(ctx context.Context, work func(tx pgx.Tx) error) error {
	return d.transaction(ctx, pgx.RepeatableRead, pgx.ReadOnly, work)
}

var migrations = []func(table func(string) string) string{
	func(t func(string) string) string {
		return fmt.Sprintf(`
    CREATE TABLE %[1]s (
      id int PRIMARY KEY CHECK (id = 1),
      value bigint NOT NULL,
      pruned_through bigint NOT NULL DEFAULT 0
    );
    INSERT INTO %[1]s (id, value) VALUES (1, 0);
    CREATE TABLE %[2]s (
      version bigint PRIMARY KEY,
      uid text NOT NULL,
      written_at timestamptz NOT NULL DEFAULT now()
    );
    CREATE TABLE %[3]s (
      resource_version bigint PRIMARY KEY,
      uid text NOT NULL,
      deleted_at timestamptz NOT NULL DEFAULT now()
    );
    CREATE TABLE %[4]s (
      uid text PRIMARY KEY,
      generation integer NOT NULL,
      resource_version bigint NOT NULL,
      spec jsonb NOT NULL,
      observed_generation integer NOT NULL DEFAULT 0,
      conditions jsonb NOT NULL,
      outputs jsonb NOT NULL,
      created_at timestamptz NOT NULL DEFAULT now()
    );
    CREATE INDEX provisionings_resource_version ON %[4]s (resource_version);
    CREATE TABLE %[5]s (
      uid text PRIMARY KEY REFERENCES %[4]s (uid) ON DELETE CASCADE,
      state text NOT NULL CHECK (state IN ('queued', 'running', 'retrying', 'parked', 'idle')),
      due_at timestamptz NOT NULL,
      attempts integer NOT NULL DEFAULT 0,
      dirty boolean NOT NULL DEFAULT false,
      lease_holder text,
      lease_token text,
      lease_expires_at timestamptz,
      last_error_reason text,
      last_error_message text,
      last_attempt_at timestamptz,
      last_success_at timestamptz
    );
    CREATE INDEX provisioning_work_due ON %[5]s (due_at) WHERE state <> 'parked';
    CREATE TABLE %[6]s (
      uid text NOT NULL REFERENCES %[4]s (uid) ON DELETE CASCADE,
      gateway_id text NOT NULL,
      generation integer NOT NULL,
      resource_version bigint NOT NULL,
      public_key text NOT NULL,
      registered_public_key text,
      deletion_requested_at timestamptz,
      observed_generation integer NOT NULL DEFAULT 0,
      conditions jsonb NOT NULL,
      PRIMARY KEY (uid, gateway_id)
    );
    CREATE TABLE %[7]s (
      uid text NOT NULL REFERENCES %[4]s (uid) ON DELETE CASCADE,
      name text NOT NULL,
      ciphertext bytea NOT NULL,
      iv bytea NOT NULL,
      tag bytea NOT NULL,
      version integer NOT NULL,
      PRIMARY KEY (uid, name)
    );
    CREATE TABLE %[8]s (
      id bigserial PRIMARY KEY,
      uid text NOT NULL REFERENCES %[4]s (uid) ON DELETE CASCADE,
      generation integer NOT NULL,
      started_at timestamptz NOT NULL,
      finished_at timestamptz NOT NULL,
      result text NOT NULL,
      reason text,
      steps jsonb NOT NULL
    );
    CREATE INDEX attempts_by_user ON %[8]s (uid, id DESC);
    CREATE TABLE %[9]s (
      key text PRIMARY KEY,
      request_hash text NOT NULL,
      status integer NOT NULL,
      body jsonb NOT NULL,
      created_at timestamptz NOT NULL DEFAULT now()
    );`,
			t("counter"),
			t("version_log"),
			t("deletions"),
			t("provisionings"),
			t("provisioning_work"),
			t("git_keys"),
			t("credentials"),
			t("attempts"),
			t("idempotency"),
		)
	},
	func(t func(string) string) string {
		return fmt.Sprintf(`
    ALTER TABLE %s
      ADD COLUMN refusals integer NOT NULL DEFAULT 0,
      ADD COLUMN retry_after timestamptz;`, t("git_keys"))
	},
	func(t func(string) string) string {
		return fmt.Sprintf(`
    DO $$ BEGIN
      IF EXISTS (SELECT 1 FROM %[1]s) THEN
        RAISE EXCEPTION 'schema v3 keys git keys by holder and cannot migrate existing git key rows; release them before upgrading';
      END IF;
    END $$;
    ALTER TABLE %[1]s
      DROP CONSTRAINT git_keys_pkey,
      ADD COLUMN holder text NOT NULL,
      ADD PRIMARY KEY (uid, holder);
    CREATE INDEX git_keys_by_holder ON %[1]s (holder);
    CREATE INDEX git_keys_by_gateway ON %[1]s (gateway_id);
    CREATE INDEX git_keys_pending_release ON %[1]s (uid) WHERE deletion_requested_at IS NOT NULL;
    ALTER TABLE %[2]s ADD COLUMN keys_only boolean NOT NULL DEFAULT false;
    ALTER TABLE %[1]s ADD COLUMN put_sequence integer NOT NULL DEFAULT 0, ADD COLUMN observed_put_sequence integer NOT NULL DEFAULT 0;`,
			t("git_keys"), t("provisioning_work"))
	},
	func(t func(string) string) string {
		return fmt.Sprintf(`
    ALTER TABLE %[1]s ADD COLUMN last_put_at timestamptz NOT NULL DEFAULT '-infinity';
    ALTER TABLE %[1]s ALTER COLUMN last_put_at SET DEFAULT clock_timestamp();`,
			t("git_keys"))
	},
	func(t func(string) string) string {
		return fmt.Sprintf(`
    ALTER TABLE %[1]s ADD COLUMN source_revision bigint NOT NULL DEFAULT 0;
    ALTER TABLE %[1]s ALTER COLUMN source_revision DROP DEFAULT;
    CREATE TABLE %[2]s (
      uid text PRIMARY KEY,
      source_revision bigint NOT NULL
    );`,
			t("provisionings"), t("deleted_sources"))
	},
	func(t func(string) string) string {
		return fmt.Sprintf(`
    ALTER TABLE %[1]s ADD COLUMN IF NOT EXISTS deleted_at timestamptz NOT NULL DEFAULT now();
    CREATE INDEX IF NOT EXISTS deleted_sources_deleted_at ON %[1]s (deleted_at);`,
			t("deleted_sources"))
	},
}

func (d *Database) Migrate(ctx context.Context) (int, int, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, d.Schema+":migrate"); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, pgx.Identifier{d.Schema}.Sanitize())); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (id int PRIMARY KEY CHECK (id = 1), version integer NOT NULL)`, d.Table("schema_version"))); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (id, version) VALUES (1, 0) ON CONFLICT (id) DO NOTHING`, d.Table("schema_version"))); err != nil {
		return 0, 0, err
	}
	var from int
	if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT version FROM %s WHERE id = 1`, d.Table("schema_version"))).Scan(&from); err != nil {
		return 0, 0, err
	}
	if from > len(migrations) {
		return 0, 0, fmt.Errorf("schema version %d is newer than this build knows (%d)", from, len(migrations))
	}
	for version := from; version < len(migrations); version++ {
		if _, err := tx.Exec(ctx, migrations[version](d.Table)); err != nil {
			return 0, 0, err
		}
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET version = $1 WHERE id = 1`, d.Table("schema_version")), len(migrations)); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return from, len(migrations), nil
}
