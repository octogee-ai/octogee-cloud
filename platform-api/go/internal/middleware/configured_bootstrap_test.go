package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const configuredGatewayPod = "octogee-gateway-walter-5bc5949d46-p946t"

var configuredBootstrapCases = []struct {
	name              string
	pod               string
	uid               string
	change            func(*platformstate.GatewayRoot)
	plain, credential bool
}{
	{name: "running isolated gateway", pod: configuredGatewayPod, uid: "uid-alice", plain: true, credential: true},
	{name: "no pod name", pod: "", uid: "uid-alice"},
	{name: "bare deployment name", pod: "octogee-gateway-walter", uid: "uid-alice"},
	{name: "empty pod suffix", pod: "octogee-gateway-walter-", uid: "uid-alice"},
	{name: "uppercase pod suffix", pod: "octogee-gateway-walter-UPPER", uid: "uid-alice"},
	{name: "pod suffix ending in a dash", pod: "octogee-gateway-walter-5bc5949d46-", uid: "uid-alice"},
	{name: "another gateway's pod", pod: "octogee-gateway-other-5bc5949d46-p946t", uid: "uid-alice"},
	{name: "paused", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) { r.DesiredStatus = "paused" }},
	{name: "draining", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) { r.DesiredStatus = "draining" }},
	{name: "retired", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) { r.DesiredStatus = "retired" }},
	{name: "retire after set", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) {
		at := int64(2)
		r.RetireAfter = &at
	}},
	{name: "retirement claim set", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) {
		r.RetirementClaim = map[string]any{"operationId": "retire-1", "version": 1}
	}},
	{name: "shared gateway", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) { r.GatewayClass = "shared" }},
	{name: "another user's slug", pod: configuredGatewayPod, uid: "uid-alice", change: func(r *platformstate.GatewayRoot) {
		slug := "victim"
		r.BuilderSlug = &slug
	}},
	{name: "another owner", pod: configuredGatewayPod, uid: "uid-victim", plain: true},
	{name: "no owner", pod: configuredGatewayPod, uid: "", plain: true, change: func(r *platformstate.GatewayRoot) { r.OwnerUID = nil }},
}

func configuredGatewayRoot(change func(*platformstate.GatewayRoot)) *platformstate.GatewayRoot {
	owner, slug := "uid-alice", "alice"
	root := &platformstate.GatewayRoot{GatewayID: "walter", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: &owner, BuilderSlug: &slug}
	if change != nil {
		change(root)
	}
	return root
}

func TestConfiguredBootstrapGates(t *testing.T) {
	for _, tc := range configuredBootstrapCases {
		t.Run(tc.name, func(t *testing.T) {
			root := configuredGatewayRoot(tc.change)
			if got := ConfiguredBootstrapAllowed(root, "walter", tc.pod, "alice"); got != tc.plain {
				t.Errorf("ConfiguredBootstrapAllowed = %v, want %v", got, tc.plain)
			}
			if got := ConfiguredCredentialBootstrapAllowed(root, "walter", tc.pod, "alice", tc.uid); got != tc.credential {
				t.Errorf("ConfiguredCredentialBootstrapAllowed = %v, want %v", got, tc.credential)
			}
		})
	}
	if ConfiguredBootstrapAllowed(nil, "walter", configuredGatewayPod, "alice") || ConfiguredCredentialBootstrapAllowed(nil, "walter", configuredGatewayPod, "alice", "uid-alice") {
		t.Error("a missing gateway root was allowed")
	}
	if ConfiguredBootstrapAllowed(configuredGatewayRoot(nil), "other", "octogee-gateway-other-5bc5949d46-p946t", "alice") {
		t.Error("another gateway's root was allowed")
	}
}

func TestTenantEnforcementAdmitsConfiguredSlugThroughBootstrapGate(t *testing.T) {
	for _, tc := range configuredBootstrapCases {
		t.Run(tc.name, func(t *testing.T) {
			store := &mockTenantStore{roots: map[string]*platformstate.GatewayRoot{"walter": configuredGatewayRoot(tc.change)}}
			admitted := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
			})
			h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{Store: store}, admitted)
			req := httptest.NewRequest(http.MethodPost, "/internal/gitea/http-token", strings.NewReader(`{"slug":"alice"}`))
			req.Header.Set("Content-Type", "application/json")
			bound := BoundTenant{Kind: "gateway", GatewayID: "walter", PodName: tc.pod, PodUID: "pod-uid-1"}
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req.WithContext(WithBoundTenant(req.Context(), bound)))
			want := http.StatusForbidden
			if tc.plain {
				want = http.StatusOK
			}
			if res.Code != want {
				t.Errorf("status = %d, want %d: %s", res.Code, want, res.Body.String())
			}
		})
	}
}

func TestConfiguredBootstrapWarmPodBinding(t *testing.T) {
	const warmPod = "octogee-warm-slot42"
	const warmUID = "warm-uid-42"

	cases := []struct {
		name     string
		podName  string
		podUID   string
		writer   map[string]any
		expected bool
	}{
		{
			name:     "claimed warm pod matching name and uid",
			podName:  warmPod,
			podUID:   warmUID,
			writer:   map[string]any{"podName": warmPod, "podUid": warmUID},
			expected: true,
		},
		{
			name:     "claimed warm pod matching name with empty caller uid rejected",
			podName:  warmPod,
			podUID:   "",
			writer:   map[string]any{"podName": warmPod, "podUid": warmUID},
			expected: false,
		},
		{
			name:     "claimed warm pod with empty recorded writer uid rejected",
			podName:  warmPod,
			podUID:   warmUID,
			writer:   map[string]any{"podName": warmPod},
			expected: false,
		},
		{
			name:     "claimed warm pod uid mismatch rejected",
			podName:  warmPod,
			podUID:   "warm-uid-other",
			writer:   map[string]any{"podName": warmPod, "podUid": warmUID},
			expected: false,
		},
		{
			name:     "excluded warm pod rejected",
			podName:  warmPod,
			podUID:   warmUID,
			writer:   map[string]any{"podName": warmPod, "podUid": warmUID, "exclusion": map[string]any{"method": "terminal-pod"}},
			expected: false,
		},
		{
			name:     "unbound warm pod name rejected",
			podName:  "octogee-warm-unclaimed",
			podUID:   warmUID,
			writer:   map[string]any{"podName": warmPod, "podUid": warmUID},
			expected: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := configuredGatewayRoot(func(r *platformstate.GatewayRoot) {
				r.EphemeralWriter = tc.writer
			})
			store := &mockTenantStore{roots: map[string]*platformstate.GatewayRoot{"walter": root}}
			admitted := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
			})
			h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{Store: store}, admitted)
			req := httptest.NewRequest(http.MethodPost, "/internal/gitea/http-token", strings.NewReader(`{"slug":"alice"}`))
			req.Header.Set("Content-Type", "application/json")
			bound := BoundTenant{Kind: "gateway", GatewayID: "walter", PodName: tc.podName, PodUID: tc.podUID}
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req.WithContext(WithBoundTenant(req.Context(), bound)))
			want := http.StatusForbidden
			if tc.expected {
				want = http.StatusOK
			}
			if res.Code != want {
				t.Errorf("status = %d, want %d: %s", res.Code, want, res.Body.String())
			}
		})
	}
}
