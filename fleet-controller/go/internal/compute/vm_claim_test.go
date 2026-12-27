package compute

import (
	"context"
	"errors"
	"testing"
)

func TestSweepExcludesConcurrentLifecycleWrites(t *testing.T) {
	c := NewGCEVmClient(&ComputeHTTPClient{ProjectID: "fixture"})
	busy := errors.New("sweeper holds claim")
	c.Claim = func(_ context.Context, project, zone, name string, _ func(context.Context) error) error {
		if project != "fixture" || zone != "west" || name != "vm" {
			t.Fatalf("wrong claim for %s/%s/%s", project, zone, name)
		}
		return busy
	}
	ctx := t.Context()
	_, err := c.Create(ctx, VmCreateOpts{Zone: "west", Name: "vm", MachineType: "test"})
	for op, got := range map[string]error{"create": err, "start": c.Start(ctx, "west", "vm"), "resume": c.Resume(ctx, "west", "vm"), "delete": c.Delete(ctx, "west", "vm")} {
		if !errors.Is(got, busy) {
			t.Errorf("%s ignored lifecycle claim: %v", op, got)
		}
	}
}
