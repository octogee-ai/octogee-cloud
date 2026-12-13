package platformstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func requireTarget(recorded string, hasRow bool, selected string) error {
	if !hasRow || recorded == "" {
		return fmt.Errorf("platform database has no deployment target; expected %q", selected)
	}
	if recorded != selected {
		return fmt.Errorf("platform database belongs to deployment target %q, not %q", recorded, selected)
	}
	return nil
}

func AssertDeploymentTarget(ctx context.Context, pool *pgxpool.Pool, selected, schema string) error {
	if schema == "" {
		schema = DefaultSchema
	}
	ident := pgx.Identifier{schema}.Sanitize()
	var targetID string
	err := pool.QueryRow(ctx, fmt.Sprintf("SELECT target_id FROM %s.platform_deployment_target", ident)).Scan(&targetID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return requireTarget("", false, selected)
		}
		return err
	}
	return requireTarget(targetID, true, selected)
}

func ClaimDeploymentTarget(ctx context.Context, tx pgx.Tx, selected string) error {
	if _, err := tx.Exec(
		ctx,
		"INSERT INTO platform_deployment_target (target_id) VALUES ($1) ON CONFLICT (singleton) DO NOTHING",
		selected,
	); err != nil {
		return err
	}
	var targetID string
	err := tx.QueryRow(ctx, "SELECT target_id FROM platform_deployment_target").Scan(&targetID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return requireTarget("", false, selected)
		}
		return err
	}
	return requireTarget(targetID, true, selected)
}
