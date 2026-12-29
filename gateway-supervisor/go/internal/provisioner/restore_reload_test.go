package provisioner

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
)

type interruptedMoveRPC struct {
	*identityRPC
	stale    bool
	applies  int
	onRead   func()
	applyErr error
}

func (r *interruptedMoveRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	result, err := r.identityRPC.ConfigGet(ctx)
	if r.stale {
		result.AppliedConfigHash = "previous"
		if r.onRead != nil {
			r.onRead()
		}
	}
	return result, err
}

func (r *interruptedMoveRPC) ConfigApply(_ context.Context, cfg any, hash string) (ConfigPatchResult, error) {
	r.applies++
	if hash != "h1" || !reflect.DeepEqual(cfg, r.cfg) {
		return ConfigPatchResult{}, errors.New("expected the saved roster and its base hash")
	}
	if r.applyErr != nil {
		return ConfigPatchResult{}, r.applyErr
	}
	r.stale = false
	return ConfigPatchResult{OK: true}, nil
}

func interruptedSharedMove(t *testing.T) (*authoredMove, *interruptedMoveRPC) {
	t.Helper()
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	rpc := &interruptedMoveRPC{identityRPC: m.rpc}
	m.RPC = rpc
	rpc.failOn = alphaCoach
	if err := m.register(t); err == nil {
		t.Fatal("registration unexpectedly completed")
	}
	rpc.failOn = ""
	rpc.stale = true
	return m, rpc
}

func TestSharedMoveResumesWithOnlyTheAgentSaved(t *testing.T) {
	m, rpc := interruptedSharedMove(t)
	synctest.Test(t, func(t *testing.T) {
		if err := m.register(t); err != nil {
			t.Fatalf("retry before account publication: %v", err)
		}
	})
	if rpc.applies != 1 {
		t.Fatalf("saved revisions applied = %d, want 1", rpc.applies)
	}
	m.wantAuthored(t)
}

func TestSharedMoveResumesAfterAgentSavedBeforeReload(t *testing.T) {
	m, rpc := interruptedSharedMove(t)
	account := map[string]any{"enabled": false}
	accounts := map[string]any{
		"alice-coach":      account,
		"alice-proj-alpha": map[string]any{"enabled": false},
		"alice-proj-beta":  map[string]any{"enabled": false},
		"resident-coach":   map[string]any{"enabled": true},
	}
	rpc.cfg["channels"] = map[string]any{"mattermost": map[string]any{"accounts": accounts}}

	// Neither an unrelated agent nor an expired restore grant can authorize a write.
	synctest.Test(t, func(t *testing.T) {
		fenceErr := errors.New("lost restore authority")
		valid := true
		rpc.onRead = func() { valid = false }
		err := m.applyRuntimeMountConfigPatch(t.Context(), m.snap, func() error {
			if !valid {
				return fenceErr
			}
			return nil
		})
		if !errors.Is(err, fenceErr) || rpc.applies != 0 {
			t.Errorf("lost grant: %v, %d applies", err, rpc.applies)
		}
		rpc.onRead = nil
		coach := asMap(asMap(asMap(rpc.cfg["agents"])["entries"])[freshCoach])
		workspace := coach["workspace"]
		coach["workspace"] = m.workspaces[alphaCoach]
		if err := m.register(t); err == nil || rpc.applies != 0 {
			t.Errorf("wrong workspace: %v, %d applies", err, rpc.applies)
		}
		coach["workspace"] = workspace
		account["enabled"] = true
		if err := m.register(t); err == nil || rpc.applies != 0 {
			t.Errorf("enabled target: %v, %d applies", err, rpc.applies)
		}
		account["enabled"] = false
		conflict := errors.New("config changed")
		rpc.applyErr = conflict
		if err := m.register(t); !errors.Is(err, conflict) || rpc.applies != 1 {
			t.Errorf("write conflict: %v, %d applies", err, rpc.applies)
		}
		rpc.applyErr = nil
		if err := m.register(t); err != nil {
			t.Fatalf("retry could not activate the saved agent: %v", err)
		}
	})
	if err := m.register(t); err != nil {
		t.Fatal(err)
	}
	if rpc.applies != 2 {
		t.Fatalf("got %d applies, want one refused and one successful", rpc.applies)
	}
	m.wantAuthored(t)
}
