package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func settingsServer(db *platformstate.Store) *Server {
	return NewServer(ServerDeps{Store: db, ReleaseEnvironment: "test", Identity: IdentityProviderFunc{Fn: func(ctx context.Context, token string) (VerifiedIdentity, error) {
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
	before, err := db.Config.GetOrchestrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	expect(send(server, "HEAD", idle, `{"disposableGatewayIdleMs":12}`, "readonly"), 200)
	if readAudit, err := db.Journal.GetAudit(ctx, auditDocumentID("readonly:set platform gateway idle return duration")); err != nil || readAudit != nil {
		t.Error("HEAD changed journal", err)
	}
	expect(send(server, "PATCH", autoscale+"?dryRun=true", patch, key), 200)
	if current, err := db.Config.GetOrchestrator(ctx); err != nil || !reflect.DeepEqual(current, before) {
		t.Error("HEAD or preview changed settings", err)
	}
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
	mismatch := send(other, "PATCH", autoscale, `{"enabled":false,"usersPerGateway":12}`, key)
	expect(mismatch, 409)
	if !strings.Contains(mismatch.Body.String(), "idempotency_conflict") {
		t.Error("changed mutation treated as completed replay")
	}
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
	expect(send(other, "PATCH", idle, `{"disposableGatewayIdleMs":0}`, "repair"), 200)
	repair, err := db.Journal.GetAudit(ctx, auditDocumentID("repair:set platform gateway idle return duration"))
	raw, _ := json.Marshal(repair["pre_action_status"])
	if err != nil || !strings.Contains(string(raw), "9007199254740992") {
		t.Fatal("missing original invalid duration", string(raw), err)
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

func TestPostgresFleetSettingsImport(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	s := settingsServer(db)
	defer s.Shutdown(ctx)
	call := func(method, query, body string, want int, codes ...string) fleetImport {
		t.Helper()
		req := httptest.NewRequest(method, "/api/admin/fleet-settings"+query, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer u1")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "preview-key")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, body, rec.Code, want, rec.Body.String())
		}
		for _, code := range codes {
			var result struct{ Code, AuditID, Status string }
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.Code != code || result.AuditID != auditDocumentID("preview-key:import legacy fleet settings") || result.Status != "completed" {
				t.Fatalf("lost import audit: %s", rec.Body.String())
			}
		}
		var got fleetImport
		if method == "GET" {
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}
	read := func() fleetImport { return call("GET", "", "", 200) }
	initial := read()
	if initial.Environment != "test" || initial.Auto != nil || initial.Idle != nil {
		t.Fatal(initial)
	}
	body := func(rev string) string {
		return `{"environment":"test","revision":"` + rev + `","autoscaling":{"enabled":false,"buildersPerGateway":11},"disposableGatewayIdleMs":0}`
	}
	call("PATCH", "", strings.Replace(body(initial.Revision), "test", "prod", 1), 409)
	call("PATCH", "", strings.Replace(body(initial.Revision), `"enabled":false,`, "", 1), 400)
	call("PATCH", "?dryRun=true", body(initial.Revision), 200)
	if !reflect.DeepEqual(initial, read()) {
		t.Fatal("preview mutated state")
	}
	if err := db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{}}, ""); err != nil {
		t.Fatal(err)
	}
	call("PATCH", "", body(initial.Revision), 409)
	saved := read()
	if saved.Auto != nil || saved.Idle != nil {
		t.Fatal("synthesized defaults")
	}
	call("PATCH", "", body(saved.Revision), 200)
	after := read()
	if after.Auto == nil || after.Auto.Enabled == nil || *after.Auto.Enabled || after.Auto.Capacity != 11 || after.Idle == nil || *after.Idle != 0 {
		t.Fatal(after)
	}
	call("PATCH", "", body(saved.Revision), 409, "idempotency_replay")
	call("PATCH", "", body(after.Revision), 409, "idempotency_conflict")
	a, err := db.Journal.GetAudit(ctx, auditDocumentID("preview-key:import legacy fleet settings"))
	if err != nil || a["status"] != "completed" {
		t.Fatal(a, err)
	}
}
