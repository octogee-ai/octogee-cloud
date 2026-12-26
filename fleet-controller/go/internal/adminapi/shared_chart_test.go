package adminapi

import (
	"context"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestSharedReleasePublication(t *testing.T) {
	const id = "shared-a"
	tag := "abcdef0@sha256:" + strings.Repeat("a", 64)
	payload := map[string]any{"imageRepository": "registry/octogee-gateway", "imageTag": tag, "openclawSourceSha": strings.Repeat("b", 40),
		"gatewayEdgeImage": map[string]any{"imageRepository": "registry/gateway-edge", "imageTag": "1234567@sha256:" + strings.Repeat("c", 64)}}
	hash := helm.CanonicalFingerprint(payload)
	release := platformstate.GatewayRelease{GatewayID: id, Release: 1, Payload: payload, PayloadHash: hash}
	for _, tc := range []struct {
		name        string
		replacement bool
		assessment  string
	}{
		{"scaler", true, ""}, {"targeted", true, "pending"},
		{"unknown", false, ""}, {"targeted unknown", false, "blocked"},
		{"stale", false, ""}, {"missing runtime", false, ""}, {"wrong helm tag", false, ""},
		{"fenced", false, ""}, {"scaler rollout", false, ""}, {"partial snapshot", false, ""}, {"rollout", false, "upgrading"}, {"wrong target", false, "pending"},
		{"draining", false, "current"}, {"draining wrong target", false, "deferred"}, {"draining predecessor", false, "deferred"}, {"draining stale", false, "deferred"}, {"draining drifted", true, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", DesiredStatus: "running", LiveRelease: new(1), DesiredRelease: 1, LatestRelease: 1}
			rt := &platformstate.FleetRegistryRecord{GatewayID: id, Release: 1, Lifecycle: "serving",
				Heartbeat:  map[string]any{"status": "ready", "version": "abcdef0", "lastHeartbeatAt": int64(500000)},
				Kubernetes: map[string]any{"status": "ready", "observedAt": int64(500000), "totalPods": 1, "readyPods": 1}, Helm: map[string]any{"imageTag": tag}}
			s := fleetSnapshot{fleetRequest: fleetRequest{now: 500001}, body: map[string]any{}, releases: map[string]map[int]platformstate.GatewayRelease{id: {1: release}}}
			status := SharedInstallationChartDrifted
			work := releaseWork{}
			if tc.assessment != "" {
				s.target = &ResolvedGatewayRelease{Payload: payload, PayloadHash: hash}
			}
			if strings.HasPrefix(tc.name, "draining") {
				root.DesiredStatus = "draining"
				status = SharedInstallationUnknown
			}
			switch tc.name {
			case "unknown", "targeted unknown":
				status = SharedInstallationUnknown
			case "draining drifted":
				status = SharedInstallationDrifted
			case "stale", "draining stale":
				rt.Heartbeat["lastHeartbeatAt"] = int64(1)
			case "missing runtime":
				rt = nil
			case "wrong helm tag":
				rt.Helm["imageTag"] = "other"
			case "fenced":
				root.RuntimeRestartFence = map[string]any{}
			case "scaler rollout":
				s.operations = []platformstate.OperationRecord{{Kind: "rollout", Status: "running", Input: map[string]any{"gatewayId": id}}}
			case "partial snapshot":
				s.sections = []string{"releases", "runtimes"}
			case "rollout":
				work.byGateway = map[string]platformstate.OperationRecord{id: {Kind: "rollout", Status: "running"}}
			case "draining predecessor":
				work.replacing = map[string]bool{id: true}
			case "wrong target", "draining wrong target":
				s.target.PayloadHash = strings.Repeat("d", 64)
			}
			s.roots = []platformstate.GatewayRoot{root}
			s.runtimes = map[string]*platformstate.FleetRegistryRecord{id: rt}
			if s.target != nil {
				s.decisions = map[string]releaseDecision{id: s.assessment(root, work)}
			}
			s.publishReleases(t.Context(), &ServerDeps{PlatformArtifact: payload, InstalledSharedRelease: func(context.Context, platformstate.GatewayRoot, platformstate.GatewayRelease) SharedInstallationStatus {
				return status
			}})
			row := s.body["gatewayReleases"].(map[string]any)[id].(map[string]any)
			// Explicit null makes the policy scaler plan replacement. Omission
			// preserves the existing member while evidence is unavailable.
			if got, present := row["installedPayloadHash"]; present != tc.replacement || got != nil {
				t.Fatalf("installedPayloadHash: present=%t value=%v", present, got)
			}
			if ids := s.body["platformCurrentSharedGatewayIds"].([]string); len(ids) != 1 || ids[0] != id {
				t.Fatalf("changed no-policy fallback: %v", ids)
			}
			if d := s.decisions[id]; d.State != tc.assessment || s.target != nil && d.Action != "none" {
				t.Fatalf("decision %+v", d)
			}
		})
	}
}
