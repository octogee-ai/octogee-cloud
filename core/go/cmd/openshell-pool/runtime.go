package main

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

var errRuntime = errors.New("trusted TEST runtime unavailable")

// There is deliberately no job transport or operation selector. A new audit
// requires a new operator-approved immutable pod configuration and session.
type trustedRuntime usage.TrustedRuntime

func (c config) validRuntime() bool {
	r := c.TrustedRuntime
	if !c.ObserveAllocations || c.Listen != podListen || c.Environment != "test" || len(c.Routes) != 1 ||
		!pool.ValidWorkerID(c.Routes[r.WorkerID].Realm) || !usage.TrustedRuntime(*r).Valid() {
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
	return workers == 1 && (q == nil || reporter)
}

type meterProbe func(context.Context) bool

// Reserve a session before dispatch. Do not put the operation inside
// the transaction: losing a commit reply must never repeat work on restart.
// Keep even ambiguous claims across boot and credential rotations.
func (r trustedRuntime) auditOnce(ctx context.Context, db *pgxpool.Pool, ready meterProbe, audit func(context.Context) (usage.AuditReceipt, error)) error {
	// A session is unique across placements. The full binding below rejects
	// changes to its placement or any other part of the original assignment.
	key := sha256.Sum256([]byte(r.Assignment.SessionID))
	binding, err := usage.TrustedRuntime(r).Binding()
	if err != nil {
		return errRuntime
	}
	matches := func(receipt usage.AuditReceipt) bool {
		return receipt.Valid() && receipt.WorkerID == r.WorkerID && receipt.BootID == r.BootID &&
			receipt.TrustedAssignment == *r.Assignment
	}
	claim, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// ALTER TABLE takes an exclusive lock even with IF NOT EXISTS.
	// Consult the catalog first so an ordinary restart can coexist with
	// read-only reports. Keep the initial upgrade in one transaction.
	if _, err := db.Exec(claim, `DO $upgrade$
 BEGIN
   IF to_regclass('openshell_test.runtime_claims') IS NULL THEN
     CREATE TABLE openshell_test.runtime_claims(
       id bytea PRIMARY KEY, binding bytea NOT NULL, completed boolean NOT NULL DEFAULT false, result jsonb);
   ELSIF NOT EXISTS (SELECT FROM pg_catalog.pg_attribute
     WHERE attrelid=to_regclass('openshell_test.runtime_claims') AND attname='result' AND NOT attisdropped) THEN
     ALTER TABLE openshell_test.runtime_claims ADD COLUMN result jsonb;
   END IF;
   IF to_regclass('openshell_test.runtime_claims_owner') IS NULL THEN
     CREATE INDEX runtime_claims_owner ON openshell_test.runtime_claims
       ((result->>'tenantId'), (result->>'builderId')) WHERE completed AND result IS NOT NULL;
   END IF;
 END $upgrade$`); err != nil {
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
		// Legacy completions are still consumed but have no timing evidence.
		// Never fabricate a result or dispatch a claimed session again.
		var raw []byte
		var receipt usage.AuditReceipt
		if db.QueryRow(claim, `SELECT result FROM openshell_test.runtime_claims
 WHERE id=$1 AND binding=$2 AND completed AND result IS NOT NULL`, key[:], binding[:]).Scan(&raw) != nil ||
			json.Unmarshal(raw, &receipt, json.RejectUnknownMembers(true)) != nil || !matches(receipt) {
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
	if !ready(job) {
		return errRuntime
	}
	receipt, err := audit(job)
	if err != nil || !matches(receipt) {
		return errRuntime
	}
	result, err := json.Marshal(receipt)
	if err != nil {
		return errRuntime
	}
	// AuditPlacement already checked the lease and returned a confirmed result.
	// Allow a short write during graceful drain, but retain the independent
	// ownership context and the DB connection generation fence.
	finish, done := context.WithTimeout(ownership(ctx), 5*time.Second)
	defer done()
	tag, err = db.Exec(finish, `UPDATE openshell_test.runtime_claims SET completed=true, result=$3
 WHERE id=$1 AND binding=$2 AND NOT completed AND result IS NULL`, key[:], binding[:], result)
	if err != nil || tag.RowsAffected() != 1 {
		return errRuntime
	}
	return nil
}
