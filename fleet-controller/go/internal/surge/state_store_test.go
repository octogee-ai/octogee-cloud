package surge

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadPodStateStore(t *testing.T) {
	const valid = `{"status":"ready","podUid":"pod-1","stateStore":{"storeId":"11111111-2222-3333-4444-555555555555","schema":"octogee_state_0123"}}`
	for name, tc := range map[string]struct {
		code int
		body string
		ok   bool
	}{
		"trailing data":  {http.StatusOK, valid + "!", false},
		"two objects":    {http.StatusOK, valid + valid, false},
		"maximum":        {http.StatusOK, valid + strings.Repeat(" ", (64<<10)-len(valid)), true},
		"oversized":      {http.StatusOK, valid + strings.Repeat(" ", (64<<10)-len(valid)+1), false},
		"reported":       {http.StatusOK, valid, true},
		"other pod":      {http.StatusOK, `{"status":"ready","podUid":"pod-2","stateStore":{"storeId":"11111111-2222-3333-4444-555555555555","schema":"octogee_state_0123"}}`, false},
		"not ready":      {http.StatusOK, `{"status":"starting","podUid":"pod-1","stateStore":{"storeId":"11111111-2222-3333-4444-555555555555","schema":"octogee_state_0123"}}`, false},
		"not reported":   {http.StatusOK, `{"status":"ready","podUid":"pod-1"}`, false},
		"bad store id":   {http.StatusOK, `{"status":"ready","podUid":"pod-1","stateStore":{"storeId":"state","schema":"octogee_state_0123"}}`, false},
		"bad schema":     {http.StatusOK, `{"status":"ready","podUid":"pod-1","stateStore":{"storeId":"11111111-2222-3333-4444-555555555555","schema":"Robert'); DROP"}}`, false},
		"unhealthy":      {http.StatusServiceUnavailable, valid, false},
		"malformed body": {http.StatusOK, `{`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/health" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
			c := &SurgeRuntimeClient{Port: port}
			got, err := c.ReadPodStateStore(t.Context(), SurgePod{UID: "pod-1", PodIP: host, Ready: true, GatewayContainerRunning: true})
			if tc.ok != (err == nil) || tc.ok && got.Schema != "octogee_state_0123" {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}
