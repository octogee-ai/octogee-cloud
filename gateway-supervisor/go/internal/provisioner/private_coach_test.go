package provisioner

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFleetStatePrivateCoach(t *testing.T) {
	pub, key := testEd25519Pair(t)
	root := t.TempDir()
	config := filepath.Join(root, "openclaw.json")
	h := NewHTTPHandler(ServerOptions{GatewayID: "gw", PublicKey: pub, OpenClawDir: root, LookupEnv: func(string) string { return "" }})
	check := func(slug string, signed bool, status int, want any) {
		t.Helper()
		raw := fmt.Sprintf(`{"requestId":"id","gatewayId":"gw","privateProjectCoachSlug":%q}`, slug)
		req := httptest.NewRequest("POST", "/fleet-state/gw", strings.NewReader(raw))
		if signed {
			req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: req.Method, Path: req.URL.Path, JobID: "id", RawBody: raw}, time.Now().UnixMilli()))
		}
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		var state map[string]any
		if json.Unmarshal(out.Body.Bytes(), &state) != nil || out.Code != status || state["privateProjectCoachWorkspace"] != want {
			t.Errorf("slug %q: status %d result %s", slug, out.Code, out.Body)
		}
	}
	check("alice", true, 503, nil)
	check("", true, 200, nil)
	workspace := filepath.Join(root, "customers", "alice", ".system", "project-coaches", "app1")
	for _, agents := range []string{
		`{"entries":{"octogee-alice-proj-app1-coach":{"workspace":%q}}}`,
		`{"list":[{"id":"octogee-alice-proj-app1-coach","workspace":%q}]}`,
	} {
		if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"agents":`+agents+`}`, workspace)), 0600); err != nil {
			t.Fatal(err)
		}
		check("alice", true, 200, true)
		check("bob", true, 200, false)
		check("alice", false, 401, nil)
		if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"agents":`+agents+`}`, filepath.Join(root, "customers", "alice", "projects", "app1"))), 0600); err != nil {
			t.Fatal(err)
		}
		check("alice", true, 200, false)
	}
}
