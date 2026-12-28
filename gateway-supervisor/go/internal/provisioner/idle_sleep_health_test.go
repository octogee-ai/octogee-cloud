package provisioner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIdleSleepCapability(t *testing.T) {
	for _, missing := range []string{"none", "gateway class", "public key", "RPC", "runtime", "builder slug", "isolated lifecycle", "lifecycle"} {
		t.Run(missing, func(t *testing.T) {
			env := map[string]string{"GATEWAY_RUNTIME_KIND": "gce-vm", "GATEWAY_CLASS": "isolated"}
			lookup := func(key string) string { return env[key] }
			rt := NewRuntimeTracker()
			rt.SetStatus("ready")
			opts := ServerOptions{GatewayID: "test", LookupEnv: lookup, PublicKey: "configured", Runtime: rt,
				Lifecycle: NewLifecycleService("test", "isolated", t.TempDir(), true, "alice", nil, &sleepLifecycleFakeRPC{}, rt, lookup, nil)}
			switch missing {
			case "gateway class":
				env["GATEWAY_CLASS"] = "shared"
			case "public key":
				opts.PublicKey = ""
			case "RPC":
				opts.Lifecycle.RPC = nil
			case "runtime":
				env["GATEWAY_RUNTIME_KIND"] = "pod"
			case "builder slug":
				opts.Lifecycle.BuilderSlug = ""
			case "isolated lifecycle":
				opts.Lifecycle.Isolated = false
			case "lifecycle":
				opts.Lifecycle = nil
			}
			r := httptest.NewRecorder()
			NewHTTPHandler(opts).ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/health", nil))
			if r.Code != http.StatusOK {
				t.Fatal("unexpected health status", r.Code)
			}
			var body struct {
				IdleSleepSupported bool `json:"idleSleepSupported"`
			}
			if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil || body.IdleSleepSupported != (missing == "none") {
				t.Fatal("incorrect idle sleep capability", missing, r.Body.String())
			}
		})
	}
}
