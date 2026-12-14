package publicroutes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestFeaturePolicyCallback(t *testing.T) {
	path := t.TempDir() + "/projected"
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/internal/feature-flags" || r.Header.Get("X-Internal-Service-Key") != "" {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		var batch struct {
			Subject FeatureSubject
			Keys    []FeatureFlagKey
		}
		if json.NewDecoder(r.Body).Decode(&batch) != nil || batch.Subject.UID != "alice" || len(batch.Keys) != 1 || batch.Keys[0] != FlagOpenClawDashboard {
			t.Error("invalid batch")
			w.WriteHeader(400)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer first":
			w.Write([]byte(`{"flags":{"release-openclaw-dashboard":true}}`))
		case "Bearer second":
			w.Write([]byte(`{"flags":{"release-openclaw-dashboard":false}}`))
		case "Bearer missing":
			w.Write([]byte(`{"flags":{}}`))
		case "Bearer extra":
			w.Write([]byte(`{"flags":{"release-openclaw-dashboard":true,"extra":false}}`))
		case "Bearer null":
			w.Write([]byte(`{"flags":{"release-openclaw-dashboard":null}}`))
		case "Bearer redirect":
			http.Redirect(w, r, "/wrong", 307)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer service.Close()
	env := map[string]string{"PRODUCT_FEATURE_FLAGS_URL": service.URL + "/internal/feature-flags", "PRODUCT_MODEL_ACCESS_TOKEN_PATH": path}
	fp, err := FeaturePolicyFromEnv(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	subject := FeatureSubject{UID: "alice"}
	for _, tc := range []struct{ token, want string }{{"first", "enabled"}, {"second", "disabled"}, {"missing", "unavailable"}, {"null", "unavailable"}, {"extra", "unavailable"}, {"redirect", "unavailable"}, {"", "unavailable"}} {
		if err := os.WriteFile(path, []byte(tc.token+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := fp.Evaluate(t.Context(), FlagOpenClawDashboard, subject, "snapshot"); got.State != tc.want {
			t.Errorf("%q: %s, want %s", tc.token, got.State, tc.want)
		}
	}
}
