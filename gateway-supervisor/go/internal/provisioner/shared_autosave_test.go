package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

func TestSharedAutosaveDuringRecovery(t *testing.T) {
	gate := surgeopenclaw.NewReadinessGate(t.TempDir(), "replacement")
	runtime := NewRuntimeTracker()
	var attempts, messages []string
	reads := 0
	assigned := []string{"alice", "bob", "claire", "dave", "erin", "frank", "grace"}
	read := func(context.Context) ([]string, error) { reads++; return assigned, nil }
	save := func(_ context.Context, slug string) error {
		attempts = append(attempts, slug)
		if slug == "alice" {
			return errors.New("synthetic checkpoint failed")
		}
		return nil
	}
	tick := func() {
		t.Helper()
		PersistAssignedSharedUsers(t.Context(), gate, runtime, read, save, func(s string) { messages = append(messages, s) })
	}
	runtime.MarkMounted("alice")
	if err := gate.Release("former-pod"); err != nil {
		t.Fatal(err)
	}
	tick()
	if reads != 0 || len(attempts) != 0 {
		t.Fatal("autosave ran before this pod had handoff authority")
	}
	if err := gate.Release("replacement"); err != nil {
		t.Fatal(err)
	}
	runtime.SetMountedUsers(nil)
	tick()
	if reads != 1 || len(attempts) != 0 {
		t.Fatal("provisioned roster alone started saves before local restore")
	}
	runtime.SetMountedUsers([]string{"alice", "bob", "not-assigned"})
	tick()
	if !slices.Equal(attempts, assigned[:2]) || !strings.Contains(strings.Join(messages, " "), "synthetic checkpoint failed") {
		t.Fatalf("mounted failure must remain visible without stopping peer saves: %q %q", attempts, messages)
	}
	attempts = nil
	runtime.SetMountedUsers(assigned)
	tick()
	if !slices.Equal(attempts, assigned) {
		t.Fatalf("recovered autosave roster = %v", attempts)
	}
	if err := gate.Hold(); err != nil {
		t.Fatal(err)
	}
	tick()
	if reads != 3 || len(attempts) != 7 || !strings.Contains(messages[len(messages)-1], "deferred until handoff") {
		t.Fatal("a subsequent hold failed to suspend background autosaves")
	}
}

func TestSharedAutosaveBrokenHandoff(t *testing.T) {
	dir := t.TempDir()
	gate := surgeopenclaw.NewReadinessGate(dir, "pod")
	if err := os.Mkdir(filepath.Join(dir, surgeopenclaw.SurgeReadinessMarker), 0700); err != nil {
		t.Fatal(err)
	}
	var message string
	PersistAssignedSharedUsers(t.Context(), gate, NewRuntimeTracker(), func(context.Context) ([]string, error) { t.Fatal("read roster before handoff"); return nil, nil }, nil, func(s string) { message = s })
	if !strings.Contains(message, "handoff check failed") {
		t.Fatal("lost handoff read failure")
	}
}

func TestSharedAutosaveRechecksHandoff(t *testing.T) {
	gate := surgeopenclaw.NewReadinessGate(t.TempDir(), "pod")
	if err := gate.Release("pod"); err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntimeTracker()
	runtime.SetMountedUsers([]string{"alice", "bob"})
	n := 0
	save := func(context.Context, string) error {
		n++
		if err := gate.Hold(); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	var message string
	log := func(s string) { message = s }
	PersistAssignedSharedUsers(t.Context(), gate, runtime, func(context.Context) ([]string, error) { return nil, errors.New("roster unavailable") }, save, log)
	if !strings.Contains(message, "roster unavailable") || n != 0 {
		t.Fatal("lost broker failure")
	}
	PersistAssignedSharedUsers(t.Context(), gate, runtime, func(context.Context) ([]string, error) { return []string{"alice", "bob"}, nil }, save, log)
	if n != 1 {
		t.Fatalf("save attempts after handoff changed = %d", n)
	}
}
