package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func settingsServer(db *platformstate.Store) *Server {
	return NewServer(ServerDeps{Store: db, Identity: IdentityProviderFunc{Fn: func(ctx context.Context, token string) (VerifiedIdentity, error) {
		return VerifiedIdentity{OwnerID: token, OperatorOnly: token != "u1"}, nil
	}}})
}

func TestPostgresFleetSettings(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	server := settingsServer(db)
	defer server.Shutdown(ctx)
	send := func(s *Server, method, path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/admin/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer u1")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	const autoscale = "placement/autoscaling"
	const idle = "platform-runtime-config"
	const patch = `{"enabled":true,"usersPerGateway":6}`
	const key = "autoscaling-once"
	expect := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status %d want %d: %s", rec.Code, want, rec.Body.String())
		}
	}
	defaultIdle := send(server, "GET", idle, "", "")
	if defaultIdle.Code != 200 || !strings.Contains(defaultIdle.Body.String(), `"disposableGatewayIdleMs":900000`) {
		t.Fatal(defaultIdle.Body.String())
	}
	noAuth := httptest.NewRecorder()
	server.Handler().ServeHTTP(noAuth, httptest.NewRequest("PATCH", "/api/admin/"+autoscale, strings.NewReader(patch)))
	expect(noAuth, 401)
	for _, bad := range []string{`{}`, `{"enabled":true,"usersPerGateway":1}`, `{"enabled":"true","usersPerGateway":2}`, patch + "{}"} {
		expect(send(server, "PATCH", autoscale, bad, key), 400)
	}
	expect(send(server, "PATCH", idle, `{"disposableGatewayIdleMs":9007199254740992}`, key), 400)
	expect(send(server, "PATCH", autoscale+"?dryRun=true", patch, key), 200)
	auditID := auditDocumentID(key + ":set shared pool autoscaling")
	if audit, err := db.Journal.GetAudit(ctx, auditID); err != nil || audit != nil {
		t.Fatalf("preview created audit: %v %v", audit, err)
	}
	const n = 8
	responses := make(chan *httptest.ResponseRecorder, n)
	var start sync.WaitGroup
	start.Add(1)
	for range n {
		go func() { start.Wait(); responses <- send(server, "PATCH", autoscale, patch, key) }()
	}
	start.Done()
	writes := 0
	for range n {
		rec := <-responses
		if rec.Code == 200 {
			writes++
			continue
		}
		expect(rec, 409)
		var conflict struct{ AuditID, Status string }
		if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil || conflict.AuditID != auditID || conflict.Status != "completed" {
			t.Fatalf("missing original result: %s", rec.Body.String())
		}
	}
	if writes != 1 {
		t.Fatalf("committed %d requests", writes)
	}
	audit, err := db.Journal.GetAudit(ctx, auditID)
	if err != nil || audit["status"] != "completed" || audit["actor"] != "u1" || audit["what"] != "set shared pool autoscaling" {
		t.Fatalf("audit %+v: %v", audit, err)
	}
	other := settingsServer(db)
	defer other.Shutdown(ctx)
	expect(send(other, "PATCH", autoscale, `{"enabled":false,"usersPerGateway":12}`, key), 409)
	expect(send(other, "PATCH", idle, `{"disposableGatewayIdleMs":5400000}`, "previous"), 200)
	expect(send(other, "PATCH", idle, `{"disposableGatewayIdleMs":0}`, key), 200)
	idleAudit, err := db.Journal.GetAudit(ctx, auditDocumentID(key+":set platform gateway idle return duration"))
	previous, _ := json.Marshal(idleAudit["pre_action_status"])
	if err != nil || idleAudit["outcome"] != "completed" || !strings.Contains(string(previous), "5400000") {
		t.Fatalf("idle audit: %s %v", previous, err)
	}
	expect(send(other, "PATCH", idle, `{"disposableGatewayIdleMs":0}`, key), 409)
	expect(send(other, "GET", idle, "", ""), 200)
	view := send(other, "GET", "placement?includeAutoscaling=true", "", "")
	expect(view, 200)
	if !strings.Contains(view.Body.String(), `"usersPerGateway":6`) {
		t.Fatalf("placement missing saved capacity: %s", view.Body.String())
	}
	cfg, err := db.Config.GetOrchestrator(ctx)
	if err != nil || cfg == nil || cfg.DisposableGatewayIdleMs == nil || *cfg.DisposableGatewayIdleMs != 0 || cfg.SharedGatewayAutoscaling == nil || cfg.SharedGatewayAutoscaling.BuildersPerGateway != 6 || !cfg.SharedGatewayAutoscaling.Enabled || cfg.PlacementUpdatedBy == nil || *cfg.PlacementUpdatedBy != "u1" {
		t.Fatalf("orchestrator %+v %v", cfg, err)
	}
	if err := db.Config.PatchOrchestrator(ctx, map[string]any{"disposableGatewayIdleMs": int64(9007199254740992)}, ""); err != nil {
		t.Fatal(err)
	}
	expect(send(other, "GET", idle, "", ""), 500)
	if err := db.Config.PatchOrchestrator(ctx, map[string]any{"disposableGatewayIdleMs": int64(0)}, ""); err != nil {
		t.Fatal(err)
	}
	cfg, err = db.Config.GetOrchestrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Reject journal completion after the config patch. Neither setting may survive a failed audit.
	if _, err := db.Pool().Exec(ctx, "ALTER TABLE "+db.Schema()+".operation_audits ADD CONSTRAINT reject_settings_test CHECK (status <> 'completed') NOT VALID"); err != nil {
		t.Fatal(err)
	}
	expect(send(other, "PATCH", idle, `{"disposableGatewayIdleMs":12}`, "new"), 500)
	after, err := db.Config.GetOrchestrator(ctx)
	if err != nil || after.Revision != cfg.Revision {
		t.Fatalf("failed audit changed settings: %+v %v", after, err)
	}
}
