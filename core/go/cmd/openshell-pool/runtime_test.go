package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const auditConfig = `{"environment":"test","listen":"${POD_IP}:9443","observeAllocations":true,
"routes":{"node":{"Realm":"test-node"}},
"clients":[{"role":"reporter","tenantId":"t","sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},{"role":"worker","workerId":"node","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
"trustedRuntime":{"workerId":"node","bootId":"01234567-89ab-4def-8123-0123456789ab",
"assignment":{"builderId":"b","tenantId":"t","workspaceId":"w","placementId":"p","epoch":1,"sessionId":"s","workloadId":"audit"}}}`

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
	opts, _ := ownershipFixture(t)
	ctx := t.Context()
	start := func() (*pgxpool.Pool, func()) {
		cfg := opts.Copy()
		_, release, err := ownController(ctx, ctx, cfg)
		requireOK(t, err)
		db, err := pgxpool.NewWithConfig(ctx, cfg)
		requireOK(t, err)
		return db, func() { db.Close(); release() }
	}
	onBoot := func(q assignment) trustedRuntime {
		return trustedRuntime{WorkerID: "node", BootID: "01234567-89ab-4def-8123-0123456789ab", Assignment: &q}
	}
	old, stop := start()
	completed := assignment{TenantID: "tenant", BuilderID: "builder", PlacementID: "placement", WorkspaceID: "ws", Epoch: 1, WorkloadID: "audit", SessionID: "first"}
	uncertain := completed
	uncertain.SessionID = "second"
	func() {
		defer stop()
		calls := 0
		requireOK(t, onBoot(completed).auditOnce(ctx, old, func(context.Context) error { calls++; return nil }))
		if err := onBoot(uncertain).auditOnce(ctx, old, func(context.Context) error { calls++; return errors.New("lost response") }); err == nil || calls != 2 {
			t.Fatal("expected one success and one attempted dispatch", calls, err)
		}
	}()
	current, stop := start()
	defer stop()
	never := func(context.Context) error { t.Fatal("duplicate dispatch on restart"); return nil }
	requireOK(t, onBoot(completed).auditOnce(ctx, current, never))
	if err := onBoot(uncertain).auditOnce(ctx, current, never); err == nil {
		t.Fatal("ambiguous work reported complete")
	}
	rebound := completed
	rebound.BuilderID = "other"
	if err := onBoot(rebound).auditOnce(ctx, current, never); err == nil {
		t.Fatal("completed work attributed to another builder")
	}
	moved := onBoot(completed)
	moved.BootID = "11234567-89ab-4def-8123-0123456789ab"
	if err := moved.auditOnce(ctx, current, never); err == nil {
		t.Fatal("claimed completion on another boot")
	}
	fresh := completed
	fresh.SessionID = "new"
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := onBoot(fresh).auditOnce(canceled, current, never); err == nil {
		t.Fatal("canceled dispatch claimed success")
	}
	called := false
	requireOK(t, onBoot(fresh).auditOnce(ctx, current, func(context.Context) error { called = true; return nil }))
	if !called {
		t.Fatal("canceled call consumed the claim")
	}
}
