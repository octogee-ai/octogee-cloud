package fleetbroker

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestGatewayPodAcceptsWarmSlotPod(t *testing.T) {
	cases := []struct {
		name string
		b    middleware.BoundTenant
		want bool
	}{
		{
			name: "deployment pod matches gateway prefix",
			b:    middleware.BoundTenant{GatewayID: "alice-s-1234", PodName: "octogee-gateway-alice-s-1234-abc12-xyz9", PodUID: "uid-1"},
			want: true,
		},
		{
			name: "claimed warm standby pod with pod UID",
			b:    middleware.BoundTenant{GatewayID: "alice-s-1234", PodName: "octogee-warm-5aa436a3c1", PodUID: "uid-warm-1"},
			want: true,
		},
		{
			name: "warm pod without pod UID is rejected",
			b:    middleware.BoundTenant{GatewayID: "alice-s-1234", PodName: "octogee-warm-5aa436a3c1", PodUID: ""},
			want: false,
		},
		{
			name: "unrelated pod name is rejected",
			b:    middleware.BoundTenant{GatewayID: "alice-s-1234", PodName: "octogee-gateway-bob-s-9999-abc12-xyz9", PodUID: "uid-2"},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := gatewayPod(tc.b); got != tc.want {
				t.Fatalf("gatewayPod(%+v) = %v, want %v", tc.b, got, tc.want)
			}
		})
	}
}
