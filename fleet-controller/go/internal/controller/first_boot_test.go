package controller

import (
	"maps"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestFirstBootRecoveryBlocked(t *testing.T) {
	kind := "gce-vm"
	sample := map[string]any{
		"instanceId":     "42",
		"bundleVersion":  "unavailable",
		"ready":          false,
		"observedAt":     float64(100),
		"currentPointId": "boot-" + strings.Repeat("a", 32),
		"retainedPoints": float64(1),
		"freeBytes":      float64(49 << 30),
	}
	candidate := &platformstate.FleetRegistryRecord{
		GatewayID:  "ceckert-m-d1654314",
		Runtime:    &kind,
		Lifecycle:  "provisioning",
		VM:         map[string]any{"instanceId": "42", "startedAt": 80, "status": "RUNNING"},
		VMInstance: map[string]any{"ownerUid": "u-1", "builderSlug": "ceckert", "replicas": 1},
		VMHome: map[string]any{
			"durableRebuildCandidate": map[string]any{
				"phase":           "preparing",
				"uid":             "u-1",
				"sourceGatewayId": "src-1",
				"instanceId":      "42",
			},
		},
		VMBootRecovery: maps.Clone(sample),
	}
	if firstBootRecoveryBlocked(candidate) {
		t.Fatal("held durable rebuild candidate with unavailable sample was blocked")
	}

	ordinary := &platformstate.FleetRegistryRecord{
		GatewayID:      "ceckert-m-ordinary",
		Runtime:        &kind,
		Lifecycle:      "provisioning",
		VM:             map[string]any{"instanceId": "42", "startedAt": 80, "status": "RUNNING"},
		VMInstance:     map[string]any{"ownerUid": "u-1", "builderSlug": "ceckert", "replicas": 1},
		VMBootRecovery: maps.Clone(sample),
	}
	if !firstBootRecoveryBlocked(ordinary) {
		t.Fatal("ordinary first boot accepted unavailable boot recovery sample")
	}
}
