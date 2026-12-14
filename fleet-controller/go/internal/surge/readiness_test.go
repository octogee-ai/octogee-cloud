package surge

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadinessRequiresScopedRosterAndProof(t *testing.T) {
	priv, _ := testKeyPair(t)
	var calls int
	client := SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch req.URL.Path {
		case "/health":
			w.WriteString(`{"status":"ready"}`)
		case "/surge-ready":
			w.WriteHeader(503)
			w.WriteString(`{"handoffReleased":false,"openclawUp":true}`)
		case "/fleet-state/shared":
			w.WriteString(`{"status":"ready","version":"build","customers":["a"]}`)
		case "/complete-surge-handoff/shared":
			calls++
			w.WriteString(`{"ok":true}`)
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
		}
		return w.Result(), nil
	})}
	pod := SurgePod{UID: "new", Name: "test", PodIP: "10.0.0.1", GatewayContainerRunning: true}
	a := platformstate.GatewayAssignment{UID: "user", GatewayID: "shared", Slug: "a", State: "serving", Epoch: 1}
	for _, tt := range []struct {
		state    string
		expected int
	}{{"quiescing", 0}, {"serving", 1}} {
		a.State = tt.state
		err := client.ReleaseSharedIfSettled(context.Background(), "shared", pod, nil, "build@sha256:abc", func(context.Context) ([]platformstate.GatewayAssignment, int64, error) {
			return []platformstate.GatewayAssignment{a}, 0, nil
		})
		if calls != tt.expected || (err == nil) != (tt.expected == 1) {
			t.Fatalf("unexpected release %d %v", calls, err)
		}
	}
}
