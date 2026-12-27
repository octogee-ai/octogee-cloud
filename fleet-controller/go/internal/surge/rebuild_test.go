package surge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

func TestCanRebuildShared(t *testing.T) {
	const lastHeartbeat int64 = 1_800_000_000_000
	fresh := SurgePodHealth{
		boundToPod: true, Status: "ready", StartedAt: lastHeartbeat + 1, Version: "same-release",
		PrelaunchState: "none", MountedCustomers: []string{}, MigratingIn: []string{},
	}
	rows := []platformstate.GatewayAssignment{
		{GatewayID: "shared-a", UID: "u1", Slug: "alice", Epoch: 4, State: "serving"},
		{GatewayID: "shared-a", UID: "u2", Slug: "bob", Epoch: 9, State: "serving"},
	}
	if !canRebuildShared(&fresh, lastHeartbeat, rows) {
		t.Fatal("empty replacement after the last serving heartbeat needs release before its assigned users can mount")
	}
	for _, tc := range []struct {
		name   string
		change func(*SurgePodHealth, []platformstate.GatewayAssignment)
	}{
		{"unbound observation", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.boundToPod = false }},
		{"already released", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.HandoffReleased = true }},
		{"still booting", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.Status = "booting" }},
		{"missing start time", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.StartedAt = 0 }},
		{"older process", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.StartedAt = lastHeartbeat - 1 }},
		{"same millisecond", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.StartedAt = lastHeartbeat }},
		{"held prelaunch", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.PrelaunchState = "held" }},
		{"terminal handoff", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) {
			id := "mig-previous"
			h.TerminalTarget = &id
		}},
		{"partly mounted", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.MountedCustomers = []string{"alice"} }},
		{"incoming transfer", func(h *SurgePodHealth, _ []platformstate.GatewayAssignment) { h.MigratingIn = []string{"bob"} }},
		{"quiescing second assignment", func(_ *SurgePodHealth, a []platformstate.GatewayAssignment) { a[1].State = "quiescing" }},
		{"forward recovery on second assignment", func(_ *SurgePodHealth, a []platformstate.GatewayAssignment) {
			a[1].SharedSurgeForwardRecovery = map[string]any{"targetPodUid": "prior-pod"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fresh
			assignments := append([]platformstate.GatewayAssignment(nil), rows...)
			tc.change(&h, assignments)
			if canRebuildShared(&h, lastHeartbeat, assignments) {
				t.Fatal("accepted a replacement without exclusive recovery proof")
			}
		})
	}
	if canRebuildShared(nil, lastHeartbeat, rows) {
		t.Fatal("accepted absent pod health")
	}
	if canRebuildShared(&fresh, 0, rows) {
		t.Fatal("missing recovery cutoff must not authorize forced roster reconstruction")
	}
}

func TestRebuildPreflightTimeoutHeadroom(t *testing.T) {
	priv, pub := testKeyPair(t)
	now := time.Now()
	const wantTimeout = 150 * time.Second
	client := SurgeRuntimeClient{
		PrivateKey: priv,
		Now:        func() time.Time { return now },
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			proof := heartbeat.FleetHTTPRequest{
				Method:  http.MethodPost,
				Path:    "/durable-rebuild-preflight/shared-b",
				JobID:   heartbeat.GatewayScopedJobID("durable-rebuild-preflight/mig-1", "shared-b"),
				RawBody: string(raw),
			}
			if err != nil || req.URL.Path != proof.Path || !heartbeat.VerifyFleetHTTPRequest(pub, proof, req.Header.Get(heartbeat.SignatureHeader), now.UnixMilli()) {
				t.Fatalf("invalid signed preflight request: path=%s err=%v", req.URL.Path, err)
			}
			deadline, ok := req.Context().Deadline()
			if !ok {
				t.Fatal("expected bounded deadline on RebuildPreflight request")
			}
			remaining := time.Until(deadline)
			if remaining > wantTimeout || remaining < wantTimeout-time.Second {
				t.Fatalf("RebuildPreflight timeout = %v; want ~%v (headroom above 90s supervisor validation)", remaining, wantTimeout)
			}
			rec := httptest.NewRecorder()
			rec.WriteString(`{"configRevision":"rev-1","skippedSettings":[]}`)
			return rec.Result(), nil
		}),
	}
	out, err := client.RebuildPreflight(t.Context(), "10.0.0.2", "shared-b", map[string]any{
		"migrationId": "mig-1",
		"gatewayId":   "shared-b",
	})
	if err != nil {
		t.Fatalf("RebuildPreflight failed: %v", err)
	}
	if out["configRevision"] != "rev-1" {
		t.Fatalf("unexpected response: %v", out)
	}
}
