package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresHomePreparationProvesTheHomeForOneLease(t *testing.T) {
	p := newLeaseCommandPort(t, true, placementRow{"status": "requested", "targetGatewayId": nil, "activationOperationId": nil})
	p.profile(placementRow{"isolation": "isolated", "sizingTier": "s", "computer": placementRow{"runtime": "gce-vm", "homeSizeGiB": 10}})
	checks, homeErr := 0, error(nil)
	prepare := func(query string, change placementRow) (int, map[string]any) {
		t.Helper()
		server := NewServer(ServerDeps{Store: p.db, InternalServiceKey: "fixture", ReadSizingKey: p.sizing, Now: func() time.Time { return time.UnixMilli(p.now) },
			VerifyHome: func(context.Context, platformstate.PlatformUserRecord, map[string]any) error {
				checks++
				return homeErr
			}})
		defer server.Shutdown(context.Background())
		body := placementRow{"leaseId": "lease-one", "generation": 1, "sourceGatewayId": "shared-blue", "sourceAssignmentEpoch": 4, "sizingKey": "default", "sizingTier": "s"}
		maps.Copy(body, change)
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/api/admin/users/u2/home/prepare"+query, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	record := func() map[string]any {
		t.Helper()
		u, err := p.db.Users.Get(t.Context(), "u2")
		p.check(err)
		return u.Home.HomeMigration
	}
	patch := func(fields placementRow) {
		t.Helper()
		p.check(p.db.Users.Patch(t.Context(), "u2", fields, nil))
	}

	for name, change := range map[string]placementRow{
		"another lease":            {"leaseId": "lease-two"},
		"another generation":       {"generation": 2},
		"another source":           {"sourceGatewayId": "shared-red"},
		"an older assignment":      {"sourceAssignmentEpoch": 3},
		"a size the user lacks":    {"sizingKey": "large"},
		"another tier of the size": {"sizingTier": "m"},
	} {
		if status, body := prepare("", change); status != 409 || record() != nil {
			t.Errorf("%s: %d %v", name, status, body)
		}
	}
	entitled := p.sizing
	p.sizing = func(context.Context, string) (string, error) { return "large", nil }
	if status, body := prepare("", nil); status != 409 || record() != nil {
		t.Fatalf("user moved to another plan: %d %v", status, body)
	}
	p.sizing = entitled
	if status, body := prepare("?dryRun=true", nil); status != 200 || record() != nil {
		t.Fatalf("dry run: %d %v, recorded %v", status, body, record())
	}
	if checks != 0 {
		t.Fatal("inspected the disks for a plan or a refused request")
	}
	homeErr = errors.New("two disks found")
	if status, body := prepare("", nil); status != 409 || record() != nil || checks == 0 {
		t.Fatalf("home that cannot be proven: %d %v", status, body)
	}
	homeErr = nil
	patch(placementRow{"home": placementRow{"homeMigration": placementRow{"phase": "copying"}}})
	if status, body := prepare("", nil); status != 409 || record()["phase"] != "copying" {
		t.Fatalf("home still being copied: %d %v", status, body)
	}

	patch(placementRow{"home": placementRow{"homeMigration": placementRow{"phase": "complete", "target": placementRow{"id": "11"}, "preparedFor": placementRow{"leaseId": "lease-one", "generation": 0, "sizingKey": "default"}}}})
	checks = 0
	if status, body := prepare("", nil); status != 200 || body["state"] != "ready" {
		t.Fatalf("prepare: %d %v", status, body)
	}
	done := record()
	proof := rebuildMap(done["preparedFor"])
	if generation, _ := parseJSONNumberInt64(proof["generation"]); checks != 1 || generation != 1 || proof["leaseId"] != "lease-one" || proof["sizingKey"] != "default" || rebuildMap(done["target"])["id"] != "11" {
		t.Fatalf("checked %d times, recorded %v", checks, done)
	}

	p.check(p.db.Users.SetActivationLease(t.Context(), "u2", platformstate.UserActivationLease{"leaseId": "lease-one", "generation": 1, "status": "provisioning", "sourceGatewayId": "shared-blue", "sourceAssignmentEpoch": 4, "entitlementTier": "default", "sizingTier": "s", "targetGatewayId": leaseTarget}, platformstate.ActivationLeaseFence{Statuses: []string{"requested"}}))
	if status, body := prepare("", nil); status != 200 || checks != 1 {
		t.Fatalf("repeat after the lease moved on: %d %v", status, body)
	}
	if status, body := prepare("", placementRow{"sizingKey": "large"}); status != 409 {
		t.Fatalf("another size after the lease moved on: %d %v", status, body)
	}
}

func TestPostgresActivationReleasesTheRestoredHomeBackupOnce(t *testing.T) {
	const release = "release-home-backup-archive-one"
	disk := placementRow{"id": "11", "source": "projects/p/zones/z/disks/home"}
	setup := func(t *testing.T, change placementRow) *leaseCommandPort {
		p := newLeaseCommandPort(t, false, nil)
		archive := placementRow{"phase": "restored", "targetGatewayId": leaseTarget, "leaseId": "lease-one", "generation": 1, "restoredDisk": disk, "operationId": "archive-one", "snapshot": placementRow{"id": "246"}}
		maps.Copy(archive, change)
		p.check(p.db.Users.Patch(t.Context(), "u2", placementRow{"home": placementRow{
			"homeDisk": disk, "homeArchive": archive, "homeStorage": placementRow{"disk": placementRow{"id": "11"}},
			"homeMigration": placementRow{"phase": "complete", "target": placementRow{"id": "11"}, "proof": placementRow{"status": "ready"}},
		}}, nil))
		return p
	}
	releaseOf := func(p *leaseCommandPort) *platformstate.OperationRecord {
		op, err := p.db.Journal.GetOperation(p.t.Context(), release)
		p.check(err)
		return op
	}
	t.Run("with the activation", func(t *testing.T) {
		p := setup(t, nil)
		if status, body := p.call("advance", "?dryRun=true", advanceBody); status != 200 || releaseOf(p) != nil {
			t.Fatalf("dry run: %d %v", status, body)
		}
		if status, body := p.call("advance", "", advanceBody); status != 200 {
			t.Fatalf("%d %v", status, body)
		}
		op := releaseOf(p)
		if op == nil || op.Status != "pending" || op.Input["snapshotId"] != "246" || op.Input["ownerUid"] != "u2" {
			t.Fatalf("backup release %+v", op)
		}
		u, err := p.db.Users.Get(t.Context(), "u2")
		p.check(err)
		if at, _ := parseJSONNumberInt64(u.Home.HomeStorage["admittedAt"]); at != p.now {
			t.Fatalf("rollback grace starts at %v", u.Home.HomeStorage["admittedAt"])
		}
	})
	for name, change := range map[string]placementRow{
		"another lease's restore": {"leaseId": "lease-zero"},
		"an older restore":        {"generation": 0},
		"another restored disk":   {"restoredDisk": placementRow{"id": "12", "source": disk["source"]}},
		"a restore in progress":   {"phase": "restoring"},
	} {
		t.Run("not for "+name, func(t *testing.T) {
			p := setup(t, change)
			if status, body := p.call("advance", "", advanceBody); status != 200 || releaseOf(p) != nil {
				t.Fatalf("%d %v, backup release %v", status, body, releaseOf(p))
			}
		})
	}
	t.Run("not without proof of the snapshot", func(t *testing.T) {
		p := setup(t, placementRow{"snapshot": placementRow{}})
		if status, body := p.call("advance", "", advanceBody); status != 409 || p.stored()["status"] != "activating" || p.receipts() != 0 {
			t.Fatalf("%d %v, lease %v", status, body, p.stored()["status"])
		}
	})
}
