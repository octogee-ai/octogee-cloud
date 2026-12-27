package surgeopenclaw

import (
	"testing"
)

func TestGateAndReadinessRebindPodUIDAfterSnapshotRestore(t *testing.T) {
	dir := t.TempDir()

	// Initialize gate and readiness marker for old pod UID.
	gate := NewGate(dir, nil)
	if _, err := gate.Ensure("old-pod-uid", true); err != nil {
		t.Fatalf("ensure gate: %v", err)
	}
	if _, err := gate.MarkRunning("old-pod-uid", ""); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	readiness := NewReadinessGate(dir, "old-pod-uid")
	if err := readiness.Release("old-pod-uid"); err != nil {
		t.Fatalf("release readiness: %v", err)
	}
	if rel, err := readiness.Released(); err != nil || !rel {
		t.Fatalf("expected released before restore, rel=%v err=%v", rel, err)
	}

	// Rebind both to restored pod UID.
	rebound, err := gate.RebindPodUID("new-pod-uid")
	if err != nil {
		t.Fatalf("rebind gate: %v", err)
	}
	if rebound == nil || rebound.PodUID != "new-pod-uid" || rebound.Mode != "permitted" || rebound.Phase != "running" {
		t.Fatalf("unexpected rebound gate state: %+v", rebound)
	}
	if err := readiness.RebindPodUID("new-pod-uid"); err != nil {
		t.Fatalf("rebind readiness: %v", err)
	}
	if rel, err := readiness.Released(); err != nil || !rel {
		t.Fatalf("expected readiness still released under new-pod-uid, rel=%v err=%v", rel, err)
	}

	// Verify rebinding a held readiness gate keeps it held.
	heldDir := t.TempDir()
	heldReadiness := NewReadinessGate(heldDir, "old-pod-uid")
	if err := heldReadiness.RebindPodUID("new-pod-uid"); err != nil {
		t.Fatalf("rebind held readiness: %v", err)
	}
	if rel, err := heldReadiness.Released(); err != nil || rel {
		t.Fatalf("expected held readiness to remain held, rel=%v err=%v", rel, err)
	}
}
