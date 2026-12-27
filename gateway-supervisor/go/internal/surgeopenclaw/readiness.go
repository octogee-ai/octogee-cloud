package surgeopenclaw

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

type ReadinessGate struct {
	mu             sync.RWMutex
	openclawDir    string
	expectedPodUID string
	markerPath     string
}

func NewReadinessGate(openclawDir string, expectedPodUID string) *ReadinessGate {
	return &ReadinessGate{
		openclawDir:    openclawDir,
		expectedPodUID: expectedPodUID,
		markerPath:     filepath.Join(openclawDir, SurgeReadinessMarker),
	}
}

func (r *ReadinessGate) Hold() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := os.Remove(r.markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func markerMatchesPod(raw any, expectedPodUID string) bool {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return false
	}
	targetPodUID, ok := m["targetPodUid"].(string)
	if !ok || targetPodUID == "" {
		return false
	}
	return expectedPodUID == "" || targetPodUID == expectedPodUID
}

func (r *ReadinessGate) Released() (bool, error) {
	r.mu.RLock()
	expected := r.expectedPodUID
	markerPath := r.markerPath
	r.mu.RUnlock()
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return false, nil
	}
	return markerMatchesPod(decoded, expected), nil
}

func (r *ReadinessGate) Release(targetPodUID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writeMarkerLocked(targetPodUID)
}

func (r *ReadinessGate) writeMarkerLocked(targetPodUID string) error {
	if err := os.MkdirAll(r.openclawDir, 0o755); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{"targetPodUid": targetPodUID})
	if err != nil {
		return err
	}
	return atomicfile.WriteFileStrictAtomically(r.markerPath, payload, 0o600)
}

// RebindPodUID updates the expected Pod UID after a Pod Snapshot wake. If the
// readiness marker was already released on disk, it is atomically rewritten to
// the new Pod UID; if readiness was held (no marker), it remains held.
func (r *ReadinessGate) RebindPodUID(newPodUID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	prevExpected := r.expectedPodUID
	r.expectedPodUID = newPodUID
	raw, err := os.ReadFile(r.markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	if !markerMatchesPod(decoded, prevExpected) && !markerMatchesPod(decoded, newPodUID) {
		return nil
	}
	return r.writeMarkerLocked(newPodUID)
}
