package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type stateAnchorReads struct {
	runtimerestore.AnchorOps
	results []*runtimerestore.PostgresAnchor
	errs    []error
	calls   int
}

func (s *stateAnchorReads) ReadPostgresAgentAnchor(context.Context, string) (*runtimerestore.PostgresAnchor, error) {
	i := min(s.calls, len(s.results)-1)
	s.calls++
	return s.results[i], s.errs[i]
}

func TestStateStoreReportTracksReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := &runtimerestore.PostgresAnchor{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_0123456789abcdef"}
		second := &runtimerestore.PostgresAnchor{StoreID: "aaaaaaaa-2222-3333-4444-555555555555", Schema: "octogee_state_fedcba9876543210"}
		busy := errors.New("anchor busy")
		reads := &stateAnchorReads{
			results: []*runtimerestore.PostgresAnchor{nil, first, second, {StoreID: "bad"}, second, nil, nil, nil, first},
			errs:    []error{nil, nil, nil, nil, nil, busy, busy, nil, nil},
		}
		warnings := 0
		r := &stateStoreReport{ops: reads, file: "/state/openclaw.sqlite", log: func(string) { warnings++ }}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.run(ctx, 30*time.Second)
		for i, want := range []*runtimerestore.PostgresAnchor{nil, first, second, nil, second, nil, nil, nil, first} {
			if i != 0 {
				time.Sleep(30 * time.Second)
			}
			synctest.Wait()
			if got := r.current(); got != want {
				t.Fatalf("sample %d: got %+v, want %+v", i, got, want)
			}
		}
		if warnings != 1 {
			t.Fatalf("got %d warnings, want one for consecutive failures", warnings)
		}
		cancel()
		synctest.Wait()
		if reads.calls != len(reads.results) {
			t.Fatalf("got %d reads", reads.calls)
		}
	})
}

func TestHealthReportsTheLocalStateStore(t *testing.T) {
	anchor := &runtimerestore.PostgresAnchor{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_0123456789abcdef"}
	for _, tc := range []struct {
		name  string
		store func() *runtimerestore.PostgresAnchor
		want  *runtimerestore.PostgresAnchor
	}{
		{name: "known", store: func() *runtimerestore.PostgresAnchor { return anchor }, want: anchor},
		{name: "unknown", store: func() *runtimerestore.PostgresAnchor { return nil }},
		{name: "not reported", store: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHTTPHandler(ServerOptions{GatewayID: "shared-a", LookupEnv: func(string) string { return "" }, StateStore: tc.store})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
			var body struct {
				StateStore *runtimerestore.PostgresAnchor `json:"stateStore"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
				t.Fatalf("unexpected /health response %d: %s", rec.Code, rec.Body.String())
			}
			if (body.StateStore == nil) != (tc.want == nil) || tc.want != nil && *body.StateStore != *tc.want {
				t.Fatalf("expected stateStore %+v, got %s", tc.want, rec.Body.String())
			}
		})
	}
}
