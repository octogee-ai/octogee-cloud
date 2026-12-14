package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func TestTenantBindingKeepsARetiredComputerBoundUntilItsCheckpointIsAcknowledged(t *testing.T) {
	owner := "uid-a"
	for _, tc := range []struct {
		name   string
		vmHome map[string]any
		final  bool
	}{
		{"checkpoint requested", map[string]any{"checkpointRequestedAt": float64(1000)}, true},
		{"older checkpoint completed", map[string]any{"checkpointRequestedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(900)}}, true},
		{"checkpoint completed but not acknowledged", map[string]any{"checkpointRequestedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(1000)}}, true},
		{"checkpoint acknowledged before it completed", map[string]any{"checkpointRequestedAt": float64(1000), "checkpointAcknowledgedAt": float64(900), "lastCheckpoint": map[string]any{"completedAt": float64(1000)}}, true},
		{"checkpoint completed and acknowledged", map[string]any{"checkpointRequestedAt": float64(1000), "checkpointAcknowledgedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(1000)}}, false},
		{"no checkpoint requested", map[string]any{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &mockTenantStore{
				roots:    map[string]*platformstate.GatewayRoot{"b-x": {GatewayID: "b-x", DesiredStatus: "retired", GatewayClass: "isolated", OwnerUID: &owner, RetirementClaim: map[string]any{"operationId": "op-1", "version": 1}}},
				fleet:    map[string]*platformstate.FleetRegistryRecord{"b-x": {GatewayID: "b-x", VMHome: tc.vmHome}},
				vmLookup: map[string]string{"4242": "b-x"},
			}
			reviewer := func(context.Context, string, ...ReviewOptions) (ExtendedReviewResult, error) {
				return ExtendedReviewResult{
					ReviewResult:    k8sauth.ReviewResult{Authenticated: true, Namespace: "octogee", SAName: "octogee-computer", Audiences: []string{k8sauth.TenantBindingAudience}, PodName: "octogee-gw-b-x", PodUID: "4242"},
					ComputeInstance: &ComputeInstanceIdentity{ProjectID: "octogee", Zone: "us-west1-b", InstanceID: "4242", InstanceName: "octogee-gw-b-x"},
				}, nil
			}
			var bound BoundTenant
			var attached bool
			h := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{Reviewer: reviewer, Store: store, Namespace: "octogee", Metrics: server.NewMetrics()},
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					bound, attached = BoundTenantFromContext(r.Context())
					w.WriteHeader(http.StatusNoContent)
				}))
			req := httptest.NewRequest(http.MethodPost, "/internal/fleet/computer-home/commit", nil)
			req.Header.Set(k8sauth.K8sSATokenHeader, makeWellFormedJWT("https://accounts.google.com"))
			h.ServeHTTP(httptest.NewRecorder(), req)
			if attached != tc.final || attached && (!bound.FinalHomeCheckpoint || bound.GatewayID != "b-x") {
				t.Fatalf("attached %v bound %+v, want final-checkpoint binding %v", attached, bound, tc.final)
			}
		})
	}
}
