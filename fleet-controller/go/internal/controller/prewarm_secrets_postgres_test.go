package controller

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestPostgresParkedBuilderUpdateWithControlPlaneSecret(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		forbidden bool
	}{
		{"available", false},
		{"forbidden", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			f.d.gatewayNamespace = "fixture-gateways"
			secret := "/secrets/gateway-auth-token-" + f.id
			gateway := "/api/v1/namespaces/" + f.d.gatewayNamespace + secret
			control := "/api/v1/namespaces/" + f.d.namespace + secret
			var reads []string
			chart := &vmChartTransport{}
			f.d.k8s = kube.NewClient(f.d.namespace, &nsRoutingTransport{handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
				switch req.Path {
				case gateway:
					reads = append(reads, req.Path)
					return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
				case control:
					reads = append(reads, req.Path)
					if tc.forbidden {
						return &kube.HTTPResponse{Status: http.StatusForbidden, Body: []byte(`{"reason":"Forbidden","message":"private diagnostic"}`)}, nil
					}
				}
				return chart.Request(t.Context(), req)
			}})

			id := f.enqueue(2)
			if tc.forbidden {
				err := f.d.operationTick(t.Context())
				var apiErr *kube.APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || apiErr.Path != control {
					t.Fatalf("expected a forbidden control-plane read, got %v", err)
				}
				op := f.op(id)
				if op.Status != "failed" || op.CompletedAt == nil || op.NextAttemptAt != nil ||
					!strings.Contains(value(op.Error), "forbidden") || strings.Contains(value(op.Error), "private diagnostic") {
					t.Fatalf("expected a terminal, sanitized failure, got %s: %s", op.Status, value(op.Error))
				}
				if len(f.guest.events) != 0 || f.guest.state.Status != "SUSPENDED" {
					t.Fatalf("update disturbed the parked VM: %v", f.guest.events)
				}
			} else {
				f.finish(id, 2)
			}
			if len(reads) < 2 || !slices.Equal(reads[:2], []string{gateway, control}) {
				t.Fatalf("runtime secret lookups: %v", reads)
			}
		})
	}
}
