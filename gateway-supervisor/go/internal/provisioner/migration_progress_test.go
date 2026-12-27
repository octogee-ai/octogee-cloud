package provisioner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMigrationProgressRefusesControlCharactersBeforeLogging(t *testing.T) {
	pub, key := testEd25519Pair(t)
	for _, field := range []string{"phase", "source"} {
		t.Run(field, func(t *testing.T) {
			var logged []string
			m := &MigrationHTTPState{PublicKey: pub, GatewayID: "gw-a", Log: func(line string) { logged = append(logged, line) }}
			body := map[string]any{"migrationId": "mig-1", "slug": "chris", "source": "gw-old", "phase": "copy", "status": "done"}
			body[field] = "copy\nMigration forged slug=dana status=done"
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/migration-progress/gw-a", strings.NewReader(string(raw)))
			req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: http.MethodPost, Path: "/migration-progress/gw-a", JobID: "mig-1@gw-a", RawBody: string(raw)}, time.Now().UnixMilli()))
			rec := httptest.NewRecorder()
			m.HandleMigrationProgress(rec, req, "gw-a")
			if rec.Code != http.StatusBadRequest || len(logged) != 0 {
				t.Fatalf("%d %s %q", rec.Code, rec.Body, logged)
			}
		})
	}
}
