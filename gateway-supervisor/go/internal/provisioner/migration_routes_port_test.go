package provisioner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var migrationRoutes = []string{
	"restore", "held-native-source-reconcile", "resume-restore", "durable-rebuild-preflight", "target-import-hold",
	"migration-progress", "resume", "resume-fresh-target", "scheduler", "scheduler-ready", "schedules", "quiesce",
	"flush", "verify", "export-paths", "source-activation-ready", "prepare-import",
	"activate-import", "prepare-rsync-import", "push-rsync-state", "finish-rsync-import", "abort-rsync-import",
	"hold-surge-openclaw", "resume-surge-openclaw", "unreserve-surge-openclaw", "complete-surge-handoff", "unmount",
}

const migrationRouteProbeBody = `{"migrationId":"mig-route-table","slug":"alice","targetPodUid":"pod-1","receivingPodUid":"pod-1"}`

var migrationRouteScopes = map[string]func(migrationID, gatewayID string) string{
	"held-native-source-reconcile": HeldNativeSourceReconcileJobID,
	"source-activation-ready":      SourceActivationReadinessJobID,
	"resume-fresh-target": func(id, gw string) string {
		return GatewayScopedJobID("resume-fresh-target/"+id, gw)
	},
	"durable-rebuild-preflight": func(id, gw string) string {
		return GatewayScopedJobID("durable-rebuild-preflight/"+id, gw)
	},
}

func migrationRouteCaller(t *testing.T) func(route, pathGateway string, scope func(string, string) string) (int, map[string]any) {
	t.Helper()
	pub, key := testEd25519Pair(t)
	lookup := func(k string) string {
		if k == "POD_UID" {
			return "pod-1"
		}
		return ""
	}
	handler := NewHTTPHandler(ServerOptions{GatewayID: "gw-a", PublicKey: pub, LookupEnv: lookup, Migration: &MigrationHTTPState{PublicKey: pub, GatewayID: "gw-a", LookupEnv: lookup}})
	call := func(route, pathGateway string, scope func(string, string) string) (int, map[string]any) {
		t.Helper()
		path := "/" + route + "/" + pathGateway
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(migrationRouteProbeBody))
		req.Header.Set("content-type", "application/json")
		if scope != nil {
			req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: http.MethodPost, Path: path, JobID: scope("mig-route-table", "gw-a"), RawBody: migrationRouteProbeBody}, time.Now().UnixMilli()))
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	return call
}

func TestMigrationRoutesAnswerAnUnsignedRequestBeforeReadingThePathGateway(t *testing.T) {
	call := migrationRouteCaller(t)
	for _, route := range migrationRoutes {
		if status, body := call(route, "gw-other", nil); status != http.StatusUnauthorized || body["error"] != "invalid signature" || len(body) != 1 {
			t.Errorf("%s: %d %v", route, status, body)
		}
	}
}

func TestMigrationRoutesRefuseARequestSignedForThisGatewayButAddressedToAnother(t *testing.T) {
	call := migrationRouteCaller(t)
	for _, route := range migrationRoutes {
		scope := migrationRouteScopes[route]
		if scope == nil {
			scope = GatewayScopedJobID
		}
		if status, body := call(route, "gw-other", scope); status != http.StatusBadRequest || body["error"] != "gatewayId does not address this gateway" || len(body) != 1 {
			t.Errorf("%s: %d %v", route, status, body)
		}
	}
}

func TestSeparatelyScopedMigrationRoutesRefuseTheOrdinaryMigrationScope(t *testing.T) {
	call := migrationRouteCaller(t)
	for route := range migrationRouteScopes {
		if status, body := call(route, "gw-a", GatewayScopedJobID); status != http.StatusUnauthorized || body["error"] != "invalid signature" || len(body) != 1 {
			t.Errorf("%s: %d %v", route, status, body)
		}
	}
}
