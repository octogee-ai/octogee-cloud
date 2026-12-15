package adminapi

import (
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"testing"
)

func TestPostgresOperatorRejectsUnpreparedComputerBeforeEnqueue(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	f.root("shared-one", nil)
	payload := placementRow{"profileImages": placementRow{"isolated": placementRow{"tag": "fixture"}}}
	f.check(f.db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: "shared-one", Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	profile := placementRow{"sizingTier": "m", "isolation": "isolated", "computer": placementRow{"runtime": "gce-vm", "homeSizeGiB": 10, "machineType": "e2-standard-2", "provisioningModel": "STANDARD", "bootDisk": placementRow{"sizeGiB": 80}}}
	f.check(f.db.Config.PatchOrchestrator(ctx, placementRow{"sizingProfiles": placementRow{"hobby": profile}}, ""))
	f.user("u-ops", "ops", "shared-one", placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "operator"}})
	deps := &ServerDeps{Store: f.db}
	_, err := deps.planIsolated(ctx, f.db, "u-ops", "hobby", nil, true)
	f.check(err)
	f.check(f.db.Users.Patch(ctx, "u-ops", placementRow{"home": placementRow{"computer": placementRow{"gatewayId": "previous", "instanceId": "22"}, "homeCheckpoint": placementRow{"instanceId": "22"}}}, nil))
	_, err = deps.planIsolated(ctx, f.db, "u-ops", "hobby", nil, true)
	var refused *HTTPRefusalError
	if !errors.As(err, &refused) || refused.Status != 409 || refused.Body["code"] != "operator-home-unavailable" {
		t.Fatalf("unproven parked VM was not refused: %v", err)
	}
}
