package provisioner

import "testing"

func TestMountNamesAnUnnamedCoachOcto(t *testing.T) {
	patch := isolatedMountPatch(t, emptyRoster(), nil)
	coach := asMap(asMap(asMap(patch["agents"])["entries"])["octogee-alice-coach"])
	if coach["name"] != "Octo (alice)" || asMap(coach["identity"])["name"] != "Octo" {
		t.Errorf("coach name = %v, identity = %v, want the platform coach name Octo", coach["name"], coach["identity"])
	}
}
