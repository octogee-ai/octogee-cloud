package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestMigrationPreconditionChangeDetection(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	intPtr := func(n int) *int { return &n }
	boolPtr := func(b bool) *bool { return &b }

	baseUser := func() *platformstate.PlatformUserRecord {
		return &platformstate.PlatformUserRecord{
			UID:               "uid-lin",
			Slug:              strPtr("lin"),
			Admitted:          true,
			UpdatedAt:         1000,
			Provisioning:      platformstate.UserProvisioning{Status: "complete"},
			Gateway:           &platformstate.IsolatedGatewayMirror{GatewayID: "lin-s-161d0219"},
			OpenClaw:          platformstate.UserOpenClawState{Status: "complete", ManagedBy: "operator", Mounted: boolPtr(false)},
			Agents:            platformstate.UserAgentRoster{AgentIDs: []string{"octogee-lin-coach", "octogee-lin-proj-old"}},
			AccountLifecycle:  &platformstate.AccountLifecycle{Status: "active"},
			AgentStoreShardID: strPtr("agent_store_01"),
			Home: platformstate.UserHomeState{
				HomeMigration: map[string]any{"phase": "complete"},
			},
			Revision: "rev-1",
		}
	}

	t.Run("harmless user revision bumps do not trigger owner change", func(t *testing.T) {
		before := baseUser()
		current := baseUser()
		current.Revision = "rev-2"
		current.UpdatedAt = 2000
		current.OpenClaw.Mounted = boolPtr(true)
		current.OpenClaw.Toolchain = map[string]any{"ready": true}
		current.OpenClaw.Greeting = map[string]any{"sent": true}
		current.Agents.AgentIDs = []string{"octogee-lin-coach"}
		current.Home.HomeCapacity = map[string]any{"usedBytes": float64(4096)}
		current.DisplayName = strPtr("Lin")
		if migrationOwnerChanged(before, current) {
			t.Fatal("harmless user update reported migration owner changed")
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*platformstate.PlatformUserRecord)
	}{
		{"gateway mirror cleared", func(u *platformstate.PlatformUserRecord) { u.Gateway = nil }},
		{"gateway id changed", func(u *platformstate.PlatformUserRecord) { u.Gateway.GatewayID = "shared-b" }},
		{"slug changed", func(u *platformstate.PlatformUserRecord) { u.Slug = strPtr("lin-other") }},
		{"admitted changed", func(u *platformstate.PlatformUserRecord) { u.Admitted = false }},
		{"provisioning status changed", func(u *platformstate.PlatformUserRecord) { u.Provisioning.Status = "in_progress" }},
		{"openclaw status changed", func(u *platformstate.PlatformUserRecord) { u.OpenClaw.Status = "provisioning" }},
		{"managedBy changed", func(u *platformstate.PlatformUserRecord) { u.OpenClaw.ManagedBy = "cowboy" }},
		{"agent store shard changed", func(u *platformstate.PlatformUserRecord) { u.AgentStoreShardID = strPtr("agent_store_02") }},
		{"account lifecycle changed", func(u *platformstate.PlatformUserRecord) { u.AccountLifecycle.Status = "suspended" }},
		{"restore fence added", func(u *platformstate.PlatformUserRecord) { u.Fences.RestoreFence = map[string]any{"id": "r1"} }},
		{"migration fence added", func(u *platformstate.PlatformUserRecord) { u.Fences.Migration = map[string]any{"operationId": "op-1"} }},
		{"scheduler retirement fence added", func(u *platformstate.PlatformUserRecord) {
			u.Fences.PendingNativeSchedulerRetirement = map[string]any{"returnOperationId": "op-ret"}
		}},
		{"home migration changed", func(u *platformstate.PlatformUserRecord) {
			u.Home.HomeMigration = map[string]any{"phase": "complete", "preparedFor": map[string]any{"operatorMoveId": "op-2"}}
		}},
	} {
		t.Run("user change detected: "+tc.name, func(t *testing.T) {
			before := baseUser()
			current := baseUser()
			current.Revision = "rev-2"
			tc.mutate(current)
			if !migrationOwnerChanged(before, current) {
				t.Fatalf("expected migrationOwnerChanged=true for %s", tc.name)
			}
		})
	}

	baseTarget := func() *platformstate.GatewayRoot {
		return &platformstate.GatewayRoot{
			GatewayID:         "shared-a",
			GatewayClass:      "shared",
			DesiredStatus:     "running",
			DesiredRelease:    3,
			LiveRelease:       intPtr(3),
			AgentStoreShardID: strPtr("agent_store_01"),
			UpdatedAt:         1000,
			UpdatedBy:         "fleet",
			Revision:          "gw-rev-1",
		}
	}

	t.Run("harmless target gateway revision bumps do not trigger endpoint change", func(t *testing.T) {
		before := baseTarget()
		current := baseTarget()
		current.Revision = "gw-rev-2"
		current.UpdatedAt = 2000
		current.UpdatedBy = "provisioner"
		current.LastError = &platformstate.GatewayLastError{Slug: strPtr("other"), Message: "transient", At: 2000}
		current.LastPreStopFlush = map[string]any{"at": float64(2000)}
		if migrationTargetChanged(before, current) {
			t.Fatal("harmless target gateway update reported migration endpoints changed")
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*platformstate.GatewayRoot)
	}{
		{"gateway class changed", func(r *platformstate.GatewayRoot) { r.GatewayClass = "isolated" }},
		{"desired status changed", func(r *platformstate.GatewayRoot) { r.DesiredStatus = "draining" }},
		{"desired release changed", func(r *platformstate.GatewayRoot) { r.DesiredRelease = 4 }},
		{"live release changed", func(r *platformstate.GatewayRoot) { r.LiveRelease = intPtr(2) }},
		{"agent store shard changed", func(r *platformstate.GatewayRoot) { r.AgentStoreShardID = strPtr("agent_store_02") }},
		{"owner uid changed", func(r *platformstate.GatewayRoot) { r.OwnerUID = strPtr("uid-other") }},
		{"builder slug changed", func(r *platformstate.GatewayRoot) { r.BuilderSlug = strPtr("other") }},
		{"runtime restart fence set", func(r *platformstate.GatewayRoot) { r.RuntimeRestartFence = map[string]any{"reason": "roll"} }},
		{"retirement claim set", func(r *platformstate.GatewayRoot) { r.RetirementClaim = map[string]any{"operationId": "ret-1"} }},
		{"allocation changed", func(r *platformstate.GatewayRoot) {
			r.Allocation = &platformstate.IsolatedGatewayAllocation{LeaseID: "operator-2", Generation: 2, ClaimedByUID: "uid-lin"}
		}},
	} {
		t.Run("target change detected: "+tc.name, func(t *testing.T) {
			before := baseTarget()
			current := baseTarget()
			current.Revision = "gw-rev-2"
			tc.mutate(current)
			if !migrationTargetChanged(before, current) {
				t.Fatalf("expected migrationTargetChanged=true for %s", tc.name)
			}
		})
	}
}

func TestPostgresOperatorMigrationConcurrentRevisionRace(t *testing.T) {
	const uid, slug, fromGw, toGw = "uid-lin", "lin", "lin-s-161d0219", "shared-a"

	cases := []struct {
		name           string
		mutate         func(ctx context.Context, db *platformstate.Store) error
		expectTargetRv bool
		wantStatus     int
		wantReason     string
	}{
		{
			name: "harmless user reconcile mount revision bump succeeds",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Users.Patch(ctx, uid, placementRow{
					"openclaw": placementRow{"mounted": true, "toolchain": placementRow{"ready": true}},
				}, nil)
			},
			wantStatus: 202,
		},
		{
			name: "harmless target gateway lastError revision bump succeeds",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Gateways.PatchRoot(ctx, toGw, placementRow{
					"lastError": placementRow{"slug": "another-user", "message": "transient reconcile", "at": int64(9_000_000)},
				}, nil)
			},
			expectTargetRv: true,
			wantStatus:     202,
		},
		{
			name: "concurrent owner gateway change still conflicts",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.move-owner"}, func(tx *platformstate.Store) error {
					if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
						GatewayID: "shared-other", UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 9_000_000, UpdatedAt: 9_000_000,
					}); err != nil {
						return err
					}
					if err := tx.Users.Patch(ctx, uid, placementRow{
						"gateway": placementRow{"gatewayId": "shared-other", "gatewayAssignedAt": int64(9_000_000)},
					}, nil); err != nil {
						return err
					}
					return tx.Gateways.DeleteAssignment(ctx, fromGw, uid, nil)
				})
			},
			wantStatus: 409,
			wantReason: "migration owner changed",
		},
		{
			name: "concurrent openclaw status change still conflicts",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Users.Patch(ctx, uid, placementRow{
					"openclaw": placementRow{"status": "provisioning"},
				}, nil)
			},
			wantStatus: 409,
			wantReason: "migration owner changed",
		},
		{
			name: "concurrent managedBy change still conflicts",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Users.Patch(ctx, uid, placementRow{
					"openclaw": placementRow{"managedBy": "cowboy"},
				}, nil)
			},
			wantStatus: 409,
			wantReason: "migration owner changed",
		},
		{
			name: "concurrent fence addition still conflicts",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Users.SetFence(ctx, uid, "restoreFence", placementRow{"id": "restore-1"}, "absent")
			},
			wantStatus: 409,
			wantReason: "migration owner changed",
		},
		{
			name: "concurrent target desiredStatus change still conflicts",
			mutate: func(ctx context.Context, db *platformstate.Store) error {
				return db.Gateways.PatchRoot(ctx, toGw, placementRow{"desiredStatus": "draining"}, nil)
			},
			expectTargetRv: true,
			wantStatus:     409,
			wantReason:     "migration endpoints changed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newUserPlacementPort(t)
			ctx := t.Context()
			p.placeable(toGw)
			p.root("shared-other", nil)
			p.isolated(fromGw, uid, slug, placementRow{
				"allocation": placementRow{"leaseId": "operator-smoke", "generation": 1, "claimedByUid": uid},
			})
			p.runtime(fromGw, p.ready(slug), nil)
			p.user(uid, slug, fromGw, placementRow{
				"openclaw": placementRow{"status": "complete", "managedBy": "operator", "mounted": false},
			})

			userBefore, err := p.db.Users.Get(ctx, uid)
			p.check(err)
			targetBefore, err := p.db.Gateways.GetRoot(ctx, toGw)
			p.check(err)

			clock := func() time.Time { return time.UnixMilli(p.now) }
			injected := false
			auditor := &MutationAuditor{
				Store: p.db,
				Now: func() time.Time {
					// RecordMutation calls Auditor.Now() after handleMigrateUser's
					// pre-reads and before the admin.migrate-user transaction starts.
					if !injected {
						injected = true
						p.check(tc.mutate(ctx, p.db))
					}
					return clock()
				},
			}
			handler := handleMigrateUser(&ServerDeps{Store: p.db, Now: clock, Auditor: auditor})
			req := httptest.NewRequest("POST", "/users/"+uid+"/migrate", strings.NewReader(`{"to":"`+toGw+`"}`))
			req.SetPathValue("uid", uid)
			w := httptest.NewRecorder()
			handler(w, req.WithContext(WithActor(ctx, ActorInfo{UID: "operator"})))

			if !injected {
				t.Fatal("concurrent mutation hook did not fire")
			}
			if tc.expectTargetRv {
				targetAfter, err := p.db.Gateways.GetRoot(ctx, toGw)
				p.check(err)
				if targetAfter.Revision == targetBefore.Revision {
					t.Fatal("expected target gateway revision to change")
				}
			} else {
				userAfter, err := p.db.Users.Get(ctx, uid)
				p.check(err)
				if userAfter.Revision == userBefore.Revision {
					t.Fatal("expected user revision to change")
				}
			}

			var body map[string]any
			p.check(json.Unmarshal(w.Body.Bytes(), &body))
			if w.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %v", w.Code, tc.wantStatus, body)
			}
			ops := p.operations(uid, "migrate-user")
			if tc.wantStatus == 202 {
				opID := asString(body["operationId"])
				if opID == "" || len(ops) != 1 || ops[0].ID != opID {
					t.Fatalf("expected 1 queued migration, got body=%v ops=%+v", body, ops)
				}
				wantInput := map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": fromGw, "toGatewayId": toGw}
				if !reflect.DeepEqual(ops[0].Input, wantInput) {
					t.Fatalf("operation input %v, want %v", ops[0].Input, wantInput)
				}
				return
			}
			if body["code"] != "precondition-failed" || body["reasonCode"] != "isolated-fence" || body["reason"] != tc.wantReason {
				t.Fatalf("unexpected refusal body: %v", body)
			}
			if len(ops) != 0 {
				t.Fatalf("refused migration queued operations: %+v", ops)
			}
		})
	}
}
