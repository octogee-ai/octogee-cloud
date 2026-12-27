package main

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

var errRuntime = errors.New("trusted TEST runtime unavailable")

// There is deliberately no job transport or operation selector. A new audit
// requires a new operator-approved immutable pod configuration and session.
type trustedRuntime struct {
	WorkerID   string      `json:"workerId,case:strict"`
	BootID     string      `json:"bootId,case:strict"`
	Assignment *assignment `json:"assignment,omitempty,case:strict"`
}

type assignment struct {
	TenantID    string `json:"tenantId,case:strict"`
	BuilderID   string `json:"builderId,case:strict"`
	PlacementID string `json:"placementId,case:strict"`
	WorkspaceID string `json:"workspaceId,case:strict"`
	Epoch       uint64 `json:"epoch,case:strict"`
	WorkloadID  string `json:"workloadId,case:strict"`
	SessionID   string `json:"sessionId,case:strict"`
}

func (c config) validRuntime() bool {
	r := c.TrustedRuntime
	if !c.ObserveAllocations || c.Listen != podListen || c.Environment != "test" || len(c.Routes) != 1 ||
		!pool.ValidWorkerID(c.Routes[r.WorkerID].Realm) ||
		!regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`).MatchString(r.WorkerID) ||
		!regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(r.BootID) {
		return false
	}
	q := r.Assignment
	workers := 0
	reporter := false
	for _, p := range c.Clients {
		if p.Role == "worker" && p.WorkerID == r.WorkerID {
			workers++
		}
		if p.Role == "reporter" && q != nil && p.TenantID == q.TenantID {
			reporter = true
		}
	}
	if workers != 1 || q == nil {
		return workers == 1
	}
	visible := regexp.MustCompile(`^[!-~]{1,256}$`)
	return reporter && q.Epoch > 0 && q.Epoch < 1<<53 && pool.ValidWorkerID(q.TenantID) && pool.ValidWorkerID(q.BuilderID) &&
		regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`).MatchString(q.PlacementID) &&
		visible.MatchString(q.WorkspaceID) && visible.MatchString(q.WorkloadID) && visible.MatchString(q.SessionID)
}

type meterProbe func(context.Context) bool

// Reserve a session before calling Submit. Do not put the operation inside
// the transaction: losing a commit reply must never repeat work on restart.
// Keep even ambiguous claims across boot and credential rotations.
func (r trustedRuntime) auditOnce(ctx context.Context, db *pgxpool.Pool, ready meterProbe, audit func(context.Context) error) error {
	// A session is unique across placements. The full binding below rejects
	// changes to its placement or any other part of the original assignment.
	key := sha256.Sum256([]byte(r.Assignment.SessionID))
	body, err := json.Marshal(r)
	if err != nil {
		return errRuntime
	}
	binding := sha256.Sum256(body)
	claim, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := db.Exec(claim, `CREATE TABLE IF NOT EXISTS openshell_test.runtime_claims(
  id bytea PRIMARY KEY, binding bytea NOT NULL, completed boolean NOT NULL DEFAULT false)`); err != nil {
		return errRuntime
	}
	if ready == nil || !ready(claim) {
		return errRuntime
	}
	tag, err := db.Exec(claim, `INSERT INTO openshell_test.runtime_claims(id,binding)
 VALUES($1,$2) ON CONFLICT(id) DO NOTHING`, key[:], binding[:])
	if err != nil {
		return errRuntime
	}
	if tag.RowsAffected() == 0 {
		var complete bool
		if db.QueryRow(claim, `SELECT completed FROM openshell_test.runtime_claims WHERE id=$1 AND binding=$2`, key[:], binding[:]).Scan(&complete) != nil || !complete {
			return errRuntime
		}
		return nil
	}
	cancel()
	if ctx.Err() != nil {
		return errRuntime
	}
	job, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if !ready(job) || audit(job) != nil {
		return errRuntime
	}
	// Submit already checked the lease and returned a confirmed result.
	// Allow a short write during graceful drain, but retain the independent
	// ownership context and the DB connection generation fence.
	finish, done := context.WithTimeout(ownership(ctx), 5*time.Second)
	defer done()
	tag, err = db.Exec(finish, `UPDATE openshell_test.runtime_claims SET completed=true WHERE id=$1 AND binding=$2 AND NOT completed`, key[:], binding[:])
	if err != nil || tag.RowsAffected() != 1 {
		return errRuntime
	}
	return nil
}
