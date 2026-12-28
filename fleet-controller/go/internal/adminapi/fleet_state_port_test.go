package adminapi

import (
	"slices"
	"strings"
	"testing"
)

func TestPostgresFleetStateAnswersOnlyTheRequestedSections(t *testing.T) {
	p := newUserPlacementPort(t)
	p.placeable("shared-fresh")
	p.placeable("shared-old")
	p.check(p.db.FleetRegistry.Patch(t.Context(), "shared-old", placementRow{"kubernetes": placementRow{"status": "ready", "observedAt": p.now - 200_000, "totalPods": 1, "readyPods": 1}}, nil))
	p.root("shared-unseen", nil)

	for _, query := range []string{
		"sections=", "sections=users,bogus", "sections=users,,config", "operationStatus=pending,bogus", "operationStatus=",
		"sections=releases&targetSourceSha=bad", "targetSourceSha=" + strings.Repeat("a", 40),
	} {
		if status, body := p.call("GET", "/fleet/state?"+query, ""); status != 400 || asString(body["error"]) == "" {
			t.Errorf("%s: %d %v", query, status, body)
		}
	}

	status, body := p.call("GET", "/fleet/state?sections=gateways,config,gateways", "")
	if status != 200 || !slices.Equal(body["sections"].([]any), []any{"config", "gateways"}) || body["config"] == nil {
		t.Fatalf("%d %v", status, body)
	}
	for _, section := range fleetSections {
		if _, set := body[section]; set != (section == "config" || section == "gateways") {
			t.Errorf("section %s present: %t", section, set)
		}
	}
	for id, want := range map[string]struct {
		status, observed, age any
	}{
		"shared-fresh":  {"ready", float64(p.now - 1000), float64(1000)},
		"shared-old":    {"unknown", float64(p.now - 200_000), float64(200_000)},
		"shared-unseen": {"unknown", nil, nil},
	} {
		row := placementByID(placementItems(body, "gateways"), "gatewayId", id)
		reading, _ := row["kubernetes"].(map[string]any)
		if reading["status"] != want.status || reading["ageMs"] != want.age || row["kubernetesObservedAt"] != want.observed || (reading["readyPods"] == nil) != (want.status == "unknown") {
			t.Errorf("%s: %v observed %v", id, reading, row["kubernetesObservedAt"])
		}
	}
}
