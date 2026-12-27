package provisioner

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSignedSourceReadiness(t *testing.T) {
	pub, key := testEd25519Pair(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &MigrationHTTPState{GatewayID: "src", PublicKey: pub, OpenClawDir: root}
	handler := NewHTTPHandler(ServerOptions{Migration: m, GatewayID: m.GatewayID})
	call := func(path, scope string, payload map[string]any, want int, fragment string) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		path = "/" + path + "/src"
		req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
		req.Header.Set("X-Fleet-Controller-Signature", SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(scope+"/mig-op", "src"), RawBody: string(raw)}, time.Now().UnixMilli()))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want || !strings.Contains(rec.Body.String(), fragment) || strings.Contains(rec.Body.String(), "fixture-token") {
			t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body)
		}
	}
	const ready = "source-activation-ready"
	const held = "held-native-source-reconcile"
	payload := map[string]any{"migrationId": "mig-op", "slug": "alice"}
	call(ready, held, payload, 401, "")
	call(ready, ready, payload, 200, `"exportable":false`)
	if err := os.Mkdir(filepath.Join(root, "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	for file, contents := range map[string]string{
		"applied-fingerprints.json": `{"alice":"ff11223344556677"}`,
		"openclaw.json":             `{"agents":{"entries":{"octogee-alice-coach":{}}},"channels":{"mattermost":{"accounts":{"alice-coach":{}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`,
	} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	call(ready, ready, payload, 200, `"exportable":false`)
	if err := os.WriteFile(filepath.Join(root, "secrets", "mattermost-accounts.json"), []byte(`{"alice-coach":"fixture-token"}`), 0600); err != nil {
		t.Fatal(err)
	}
	call(ready, ready, payload, 200, `"exportable":true`)
	// Isolated boot selects system_config. A valid stale Shared config must
	// neither authorize a missing projection nor mask its failure.
	live := filepath.Join(root, "system_config", "openclaw.json")
	m.Lifecycle = &LifecycleService{Isolated: true, OpenClawConfig: live}
	call(ready, ready, payload, 200, `"exportable":false`)
	if err := os.Mkdir(filepath.Dir(live), 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(root, "openclaw.json")
	if err := os.Rename(old, live); err != nil {
		t.Fatal(err)
	}
	call(ready, ready, payload, 200, `"exportable":true`)
	if err := os.Rename(live, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, live); err != nil {
		t.Fatal(err)
	}
	call(ready, ready, payload, 200, `"exportable":false`)
	call(held, ready, payload, 401, "")
	payload["binding"] = map[string]any{"gatewayId": "src", "slug": "alice", "operationId": "op"}
	payload["nonce"] = strings.Repeat("f", 64)
	for _, delta := range []int64{-1000, 100000} {
		payload["expiresAt"] = time.Now().UnixMilli() + delta
		call(held, held, payload, 400, "invalid_held_source_binding")
	}
	payload["expiresAt"] = time.Now().UnixMilli() + 50000
	call(held, held, payload, 409, "held_source_maintenance_unavailable")
	payload["binding"].(map[string]any)["slug"] = "other"
	call(held, held, payload, 400, "invalid_held_source_binding")
}
