package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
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

func TestStateStoreReportKeepsTheFirstValidAnchor(t *testing.T) {
	valid := &runtimerestore.PostgresAnchor{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_0123456789abcdef"}
	reads := &stateAnchorReads{
		results: []*runtimerestore.PostgresAnchor{nil, nil, {StoreID: "not-a-uuid", Schema: "octogee_state_x"}, valid, nil},
		errs:    []error{errors.New("anchor busy"), nil, nil, nil, nil},
	}
	r := &stateStoreReport{ops: reads, file: "/state/openclaw.sqlite"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r.run(ctx, time.Millisecond)
	if got := r.current(); got == nil || *got != *valid {
		t.Fatalf("expected the valid anchor, got %+v", got)
	}
	if reads.calls != 4 {
		t.Fatalf("expected reads to stop once an anchor is known, got %d reads", reads.calls)
	}
}

func TestStateStoreReportStopsWithItsContext(t *testing.T) {
	reads := &stateAnchorReads{results: []*runtimerestore.PostgresAnchor{nil}, errs: []error{nil}}
	r := &stateStoreReport{ops: reads, file: "/state/openclaw.sqlite"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.run(ctx, time.Hour)
	if r.current() != nil {
		t.Fatal("expected no anchor")
	}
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
