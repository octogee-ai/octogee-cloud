package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

const auditConfig = `{"environment":"test","listen":"${POD_IP}:9443","observeAllocations":true,
"routes":{"node":{"Realm":"test-node"}},
"clients":[{"role":"reporter","tenantId":"t","sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},{"role":"worker","workerId":"node","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
"trustedRuntime":{"workerId":"node","bootId":"01234567-89ab-4def-8123-0123456789ab",
"assignment":{"builderId":"b","tenantId":"t","workspaceId":"w","placementId":"p","epoch":1,"sessionId":"s","workloadId":"audit"}}}`

func TestLegacyWorkspaceConfigCase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	legacy := `{"Environment":"test","Listen":"${POD_IP}:9443","Routes":{"node":{"realm":"test-node"}},"Clients":[{"Role":"worker","workerID":"node","SHA256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`
	requireOK(t, os.WriteFile(path, []byte(legacy), 0600))
	cfg, err := readConfig(path)
	requireOK(t, err)
	if cfg.Routes["node"].Realm != "test-node" || cfg.TrustedRuntime != nil {
		t.Fatal("workspace-only route changed")
	}
	for _, raw := range []string{
		strings.Replace(legacy, `"Environment"`, `"environment":"prod","Environment"`, 1),
		strings.Replace(legacy, `"realm"`, `"Realm":"other","realm"`, 1),
		strings.Replace(legacy, `"workerID"`, `"worker_id"`, 1),
		strings.Replace(auditConfig, `"trustedRuntime"`, `"TrustedRuntime"`, 1),
		strings.Replace(auditConfig, `"assignment"`, `"Assignment"`, 1),
	} {
		requireOK(t, os.WriteFile(path, []byte(raw), 0600))
		if _, err := readConfig(path); err == nil {
			t.Fatal("accepted ambiguous or unsupported field name", raw)
		}
	}
}

func TestTrustedRuntimeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	check := func(raw string) error {
		t.Helper()
		requireOK(t, os.WriteFile(path, []byte(raw), 0600))
		_, err := readConfig(path)
		return err
	}
	requireOK(t, check(auditConfig))
	requireOK(t, check(strings.Split(auditConfig, ",\n\"assignment\"")[0]+"}}"))
	for _, v := range []struct{ from, to string }{
		{"test\"", "prod\""},
		{`"tenantId":"t"`, `"tenantId":"other"`},
		{"${POD_IP}", "127.0.0.1"},
		{"true", "false"},
		{"test-node", ""},
		{"01234567", "another"},
		{`"workerId":"node"`, `"workerId":"peer"`},
		{`"worker","workerId":"node"`, `"controller"`},
		{`"epoch":1`, `"epoch":0`},
		{`"sessionId":"s"`, `"sessionId":""`},
		{`"assignment":{`, `"assignment":{"command":"unexpected",`},
		{`"workspaceId":"w"`, `"workspaceId":"a b"`},
		{`"builderId":"b"`, `"builderId":"b","builderId":"other"`},
	} {
		if err := check(strings.Replace(auditConfig, v.from, v.to, 1)); err == nil {
			t.Errorf("accepted unsafe change %q", v.to)
		}
	}
}

// Exercise a controller handoff on an isolated database. The only evidence
// of an ambiguous dispatch may be the claim made before invoking the work.
func TestAuditClaimSurvivesControllerHandoff(t *testing.T) {
	opts, admin := ownershipFixture(t)
	ctx := t.Context()
	start := func() (context.Context, *pgxpool.Pool, func()) {
		cfg := opts.Copy()
		owner, release, err := ownController(ctx, ctx, cfg)
		requireOK(t, err)
		db, err := pgxpool.NewWithConfig(ctx, cfg)
		requireOK(t, err)
		t.Cleanup(db.Close)
		return owner, db, sync.OnceFunc(release)
	}
	onBoot := func(q usage.TrustedAssignment) trustedRuntime {
		return trustedRuntime{WorkerID: "node", BootID: "01234567-89ab-4def-8123-0123456789ab", Assignment: &q}
	}
	owner, old, stop := start()
	ready := func(context.Context) bool { return true }
	completed := usage.TrustedAssignment{TenantID: "tenant", BuilderID: "builder", PlacementID: "placement", WorkspaceID: "ws", Epoch: 1, WorkloadID: "audit", SessionID: "first"}
	receipt := func(q usage.TrustedAssignment) usage.AuditReceipt {
		return usage.AuditReceipt{Kind: usage.PlacementAudit, WorkerID: onBoot(q).WorkerID, BootID: onBoot(q).BootID, TrustedAssignment: q, FromMS: 45, ToMS: 50}
	}
	// Upgrade a pre-receipt table. Historical completions cannot be retried
	// or attributed timing evidence after the migration.
	legacy := completed
	legacy.SessionID = "legacy"
	prior, err := usage.TrustedRuntime(onBoot(legacy)).Binding()
	requireOK(t, err)
	_, err = old.Exec(ctx, `CREATE TABLE openshell_test.runtime_claims(id bytea PRIMARY KEY, binding bytea NOT NULL, completed boolean NOT NULL DEFAULT false)`)
	requireOK(t, err)
	_, err = old.Exec(ctx, `INSERT INTO openshell_test.runtime_claims(id,binding,completed) VALUES(sha256('legacy'::bytea),$1,true)`, prior[:])
	requireOK(t, err)
	uncertain := completed
	uncertain.SessionID = "second"
	lost := completed
	lost.SessionID = "lost"
	func() {
		defer stop()
		calls := 0
		// SIGTERM stops dispatch, but retains the ownership session through drain.
		draining, signal := context.WithCancel(owner)
		defer signal()
		if err := onBoot(completed).auditOnce(draining, old, ready, func(context.Context) (usage.AuditReceipt, error) { calls++; signal(); return receipt(completed), nil }); err != nil {
			t.Fatal("lost successful result during graceful drain", err)
		}
		if err := onBoot(uncertain).auditOnce(ctx, old, ready, func(context.Context) (usage.AuditReceipt, error) {
			calls++
			return receipt(uncertain), errors.New("lost response")
		}); err == nil || calls != 2 {
			t.Fatal("expected one success and one attempted dispatch", calls, err)
		}
		if err := onBoot(lost).auditOnce(owner, old, ready, func(context.Context) (usage.AuditReceipt, error) { stop(); return receipt(lost), nil }); err == nil {
			t.Fatal("committed completion after ownership loss")
		}
	}()
	// A read-only report must not stall a controller after the upgrade.
	// Bound database lock waits separately from the dispatch deadline.
	opts.ConnConfig.RuntimeParams["lock_timeout"] = "500ms"
	_, current, stop := start()
	defer stop()
	never := func(context.Context) (usage.AuditReceipt, error) {
		t.Fatal("duplicate dispatch on restart")
		return usage.AuditReceipt{}, nil
	}
	reader, err := admin.Begin(ctx)
	requireOK(t, err)
	defer reader.Rollback(ctx)
	_, err = reader.Exec(ctx, "SELECT result FROM openshell_test.runtime_claims LIMIT 1")
	requireOK(t, err)
	if err = onBoot(completed).auditOnce(ctx, current, ready, never); err != nil {
		t.Fatal("completed claim unavailable during ordinary read", err)
	}
	requireOK(t, reader.Commit(ctx))
	var results, ambiguous int
	requireOK(t, current.QueryRow(ctx, `SELECT count(*) FILTER(WHERE completed AND result IS NOT NULL),
 count(*) FILTER(WHERE NOT completed AND result IS NULL) FROM openshell_test.runtime_claims`).Scan(&results, &ambiguous))
	if results != 1 || ambiguous != 2 {
		t.Fatal("unexpected inventory receipts after handoff", results, ambiguous)
	}
	if err := onBoot(legacy).auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("invented timing evidence for pre-upgrade completion")
	}
	swapped := completed
	swapped.SessionID = "swapped"
	if err := onBoot(swapped).auditOnce(ctx, current, ready, func(context.Context) (usage.AuditReceipt, error) {
		return receipt(completed), nil
	}); err == nil {
		t.Fatal("committed another session's result")
	}
	if err := onBoot(swapped).auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("replayed assignment after unexpected audit response")
	}
	if err := onBoot(lost).auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("unowned outcome reported complete")
	}
	if err := onBoot(uncertain).auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("ambiguous work reported complete")
	}
	for _, q := range []usage.TrustedAssignment{completed, uncertain} {
		q.PlacementID = "another-placement"
		dispatched := false
		err := onBoot(q).auditOnce(ctx, current, ready, func(context.Context) (usage.AuditReceipt, error) {
			dispatched = true
			return receipt(q), nil
		})
		if err == nil || dispatched {
			t.Errorf("rebound session %q to another placement (dispatched=%t, err=%v)", q.SessionID, dispatched, err)
		}
	}
	rebound := completed
	rebound.BuilderID = "other"
	if err := onBoot(rebound).auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("completed work attributed to another builder")
	}
	moved := onBoot(completed)
	moved.BootID = "11234567-89ab-4def-8123-0123456789ab"
	if err := moved.auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("claimed completion on another boot")
	}
	fresh := completed
	fresh.SessionID = "new"
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := onBoot(fresh).auditOnce(canceled, current, ready, never); err == nil {
		t.Fatal("canceled dispatch claimed success")
	}
	missing := func(context.Context) bool { return false }
	if err := onBoot(fresh).auditOnce(ctx, current, missing, never); err == nil {
		t.Fatal("claimed without a live meter")
	}
	interrupted := fresh
	interrupted.SessionID = "disconnected"
	probes := 0
	disconnect := func(context.Context) bool { probes++; return probes == 1 }
	if err := onBoot(interrupted).auditOnce(ctx, current, disconnect, never); err == nil || probes != 2 {
		t.Fatal("submitted after meter loss")
	}
	if err := onBoot(interrupted).auditOnce(ctx, current, ready, never); err == nil {
		t.Fatal("replayed an interrupted claim")
	}
	called := false
	requireOK(t, onBoot(fresh).auditOnce(ctx, current, ready, func(context.Context) (usage.AuditReceipt, error) { called = true; return receipt(fresh), nil }))
	if !called {
		t.Fatal("canceled call consumed the claim")
	}
}
