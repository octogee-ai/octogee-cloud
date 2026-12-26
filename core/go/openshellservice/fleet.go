package openshellservice

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

// The fleet pin can manage only marked placements. Pool configuration,
// worker inventory and cleanup attestations have separate authorities.
func fleetCommand(c pool.Command) bool {
	if !pool.ValidWorkerID(c.TenantID) || !pool.ValidWorkerID(c.BuilderID) || !pool.ValidWorkerID(c.AgentID) {
		return false
	}
	switch c.Op {
	case "claim":
		return c.FleetClaim == "" && c.FleetBinding == ""
	case "reserve":
		return pool.ValidWorkerID(c.FleetBinding) && c.FleetClaim != ""
	case "renew", "release":
		return pool.ValidWorkerID(c.FleetBinding) && c.FleetClaim == "" && c.GatewayID != ""
	}
	return false
}

func fleetDigest(c pool.Command, token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(c.TenantID+"\x00"+c.BuilderID+"\x00"+c.AgentID+"\x00"+token)))
}

// Claim BEFORE reading the fleet snapshot. Rotating this token serializes
// with reservation commit, even if a previous leader lost its response.
// Read the placement in a separate statement after acquiring the row lock.
func (s *Service) fleetClaim(ctx context.Context, c pool.Command) (pool.Result, error) {
	if !fleetCommand(c) {
		return pool.Result{}, pool.ErrInvalid
	}
	name := pool.WorkspaceName(c.AgentID)
	result := pool.Result{FleetClaim: newToken()}
	err := s.lifecycleTx(ctx, func(tx *lifecycleTransaction) error {
		// Serialize first enrollment with legacy reservations, including
		// those that have not yet inserted a placement row.
		if _, err := tx.Exec(ctx, "SELECT FROM openshell_test.control WHERE singleton FOR UPDATE"); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO openshell_test.fleet_claims(workspace,owner,token) VALUES($1,$2,$3)
         ON CONFLICT(workspace) DO UPDATE SET token=excluded.token
         WHERE fleet_claims.owner=excluded.owner RETURNING scope::text`, name, fleetDigest(c, ""), fleetDigest(c, result.FleetClaim)).Scan(&result.FleetScope); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return pool.ErrConflict
			}
			return err
		}
		var p pool.Placement
		err := tx.QueryRow(ctx, `SELECT body FROM openshell_test.placements WHERE body->>'workspaceName'=$1
         ORDER BY (body->>'epoch')::numeric DESC LIMIT 1`, name).Scan(&p)
		if errors.Is(err, pgx.ErrNoRows) {
			result.FleetVacant = true
			return nil
		}
		if err != nil {
			return err
		}
		if p.AgentID != c.AgentID || p.BuilderID != c.BuilderID || p.TenantID != c.TenantID || p.FleetBinding == "" {
			return pool.ErrConflict
		}
		result.Placement = &p
		return nil
	})
	if err != nil {
		return pool.Result{}, err
	}
	return result, nil
}

func consumeFleetClaim(ctx context.Context, tx pgx.Tx, c pool.Command) error {
	if c.FleetBinding == "" && c.FleetClaim == "" {
		var enrolled bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM openshell_test.fleet_claims WHERE workspace=$1)", pool.WorkspaceName(c.AgentID)).Scan(&enrolled); err != nil {
			return err
		}
		if enrolled {
			return pool.ErrConflict
		}
		return nil
	}
	if !fleetCommand(c) {
		return pool.ErrInvalid
	}
	tag, err := tx.Exec(ctx, `UPDATE openshell_test.fleet_claims SET token=NULL WHERE workspace=$1 AND token=$2`, pool.WorkspaceName(c.AgentID), fleetDigest(c, c.FleetClaim))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pool.ErrStale
	}
	return nil
}
