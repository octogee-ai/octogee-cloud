package migration

import (
	"maps"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresSharedMoveWaitsOnlyForAPendingRuntimeReset(t *testing.T) {
	f := sharedCutoverDB(t)
	m := f.queuedSharedMove(t)
	marker := map[string]any{"status": "pending", "uid": m.in.UID, "slug": m.in.Slug, "operationId": "recover-disposable-reset-" + m.in.UID, "targetGatewayId": m.in.From, "generation": 1}
	sharedCutoverCheck(t, f.db.Users.SetFence(f.ctx, m.in.UID, "runtimeReset", marker, "absent"))
	if err := f.sharedCutoverReadMove(m); err == nil {
		t.Fatal("move read while the runtime reset is pending")
	}
	acknowledged := maps.Clone(marker)
	acknowledged["status"], acknowledged["acknowledgedAt"] = "acknowledged", platformstate.ServerNowMarker
	sharedCutoverCheck(t, f.db.Users.SetFence(f.ctx, m.in.UID, "runtimeReset", acknowledged, marker))
	if err := f.sharedCutoverReadMove(m); err != nil {
		t.Fatalf("move read after the runtime reset was acknowledged: %v", err)
	}
}
