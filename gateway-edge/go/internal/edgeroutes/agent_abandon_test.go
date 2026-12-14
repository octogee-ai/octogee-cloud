package edgeroutes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAbandonAfterDurableAck(t *testing.T) {
	for _, tc := range []struct {
		mode, sequence string
		wantErr        bool
	}{
		{"complete", "GET,POST", true}, {"success", "GET,POST,DELETE,DELETE", false}, {"cleanup", "GET,POST,DELETE", true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var calls []string
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method)
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case "GET":
					fmt.Fprint(w, `{"id":"test","uid":"u1","slug":"alice","status":"failed"}`)
				case "POST":
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["status"] != "abandoned" || body["id"] != "test" || !strings.HasSuffix(r.URL.Path, "/records/test/abandon") {
						t.Error("bad acknowledgement request", body)
					}
					if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(body["updatedAt"])); err != nil {
						t.Error(err)
					}
					if tc.mode == "complete" {
						w.WriteHeader(409)
						fmt.Fprint(w, `{"error":"invalid_import_state"}`)
						return
					}
					fmt.Fprint(w, `{"id":"test","uid":"u1","slug":"alice","status":"abandoned","receipt":true}`)
				case "DELETE":
					if tc.mode == "cleanup" {
						w.WriteHeader(503)
						return
					}
					w.WriteHeader(204)
				}
			}))
			defer h.Close()
			path := filepath.Join(t.TempDir(), "projected")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			root, _ := importTestWorkspace(t)
			rt := &defaultAgentImportRuntime{getenv: func(string) string { return root }, store: &httpAgentImportStore{httpClient: h.Client(), baseURL: h.URL, tokenPath: path}}
			raw, err := rt.Abandon(t.Context(), "test", "u1")
			receipt, _ := toMap(raw)
			if (err != nil) != tc.wantErr || strings.Join(calls, ",") != tc.sequence || !tc.wantErr && receipt["receipt"] != true {
				t.Fatal(raw, err, calls)
			}
		})
	}
}
