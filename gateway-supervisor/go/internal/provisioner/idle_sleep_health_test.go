package provisioner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIdleSleepCapability(t *testing.T) {
	env := map[string]string{"GATEWAY_RUNTIME_KIND": "gce-vm", "GATEWAY_CLASS": "isolated"}
	lookup := func(key string) string { return env[key] }
	rt := NewRuntimeTracker()
	rt.SetStatus("ready")
	opts := ServerOptions{GatewayID: "test", LookupEnv: lookup, PublicKey: "configured", Runtime: rt,
		Lifecycle: NewLifecycleService("test", "isolated", t.TempDir(), true, "alice", nil, &sleepLifecycleFakeRPC{}, rt, lookup, nil)}
	for _, class := range []string{"isolated", "shared"} {
		env["GATEWAY_CLASS"] = class
		r := httptest.NewRecorder()
		NewHTTPHandler(opts).ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/health", nil))
		var body struct {
			IdleSleepSupported bool `json:"idleSleepSupported"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil || body.IdleSleepSupported != (class == "isolated") {
			t.Fatal("incorrect idle sleep capability", class, r.Body.String())
		}
	}
}
