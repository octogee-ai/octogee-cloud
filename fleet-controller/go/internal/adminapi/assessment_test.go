package adminapi

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPrewarmBackoffWindows(t *testing.T) {
	payload := map[string]any{
		"imageRepository":   "reg/gw",
		"imageTag":          "2844aa8-oc2026.12.14@sha256:" + strings.Repeat("a", 64),
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": "2844aa8@sha256:" + strings.Repeat("b", 64)},
		"openclawSourceSha": "5fff6050c8995bc660ae88bf6d75570cf2f41a1d",
	}
	root := platformstate.GatewayRoot{
		Allocation: &platformstate.IsolatedGatewayAllocation{Generation: 2},
		UpdatedAt:  1000,
	}
	owner := platformstate.PlatformUserRecord{UID: "u1", UpdatedAt: 1000}
	next := releaseDecision{State: "pending", Action: "prewarm", Reason: "ready"}
	completed := int64(10_000)
	baseOp := func(status string, out map[string]any) platformstate.OperationRecord {
		return platformstate.OperationRecord{
			Kind:        "prewarm-gateway",
			Status:      status,
			CreatedAt:   9_000,
			CompletedAt: &completed,
			Input:       map[string]any{"generation": float64(2), "uid": "u1", "payload": payload, "environmentRollout": true},
			Output:      out,
		}
	}
	snap := func(now int64) *fleetSnapshot {
		return &fleetSnapshot{now: now, target: &ResolvedGatewayRelease{Payload: payload}}
	}

	if got := snap(completed+29_999).prewarmBackoff(root, owner, baseOp("failed", nil), next); got.State != "failed" {
		t.Fatalf("failed prewarm within 30s should back off, got %+v", got)
	}
	if got := snap(completed+30_000).prewarmBackoff(root, owner, baseOp("failed", nil), next); got != next {
		t.Fatalf("failed prewarm at 30s should retry, got %+v", got)
	}
	ineligible := baseOp("succeeded", map[string]any{"prewarmState": "ineligible"})
	if got := snap(completed+59_999).prewarmBackoff(root, owner, ineligible, next); got.State != "blocked" {
		t.Fatalf("ineligible prewarm within 60s should block, got %+v", got)
	}
	if got := snap(completed+60_000).prewarmBackoff(root, owner, ineligible, next); got != next {
		t.Fatalf("ineligible prewarm at 60s should retry, got %+v", got)
	}
}
