package adminapi

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresRetrySharedRebuildSupersededFailedLease(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	const (
		uid   = "owner-oscar"
		slug  = "oscar"
		from  = "shared-current"
		to    = "shared-next"
		old   = "shared-old"
		guest = "oscar-s-2613138b"
		actID = "builder-activate-" + guest + "-g2"
		shaA  = "0123456789abcdef0123456789abcdef01234567"
		shaB  = "fedcba9876543210fedcba9876543210fedcba98"
	)

	seedWriter := func(id, podUID, podName, sha string, desiredStatus string, mounted ...string) {
		f.root(id, placementRow{"desiredStatus": desiredStatus})
		payload := placementRow{
			"imageRepository":   "registry.example/gateway",
			"imageTag":          sha[:7],
			"openclawSourceSha": sha,
		}
		f.check(f.db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID:   id,
			Release:     1,
			CreatedAt:   1,
			CreatedBy:   "fixture",
			PayloadHash: helm.CanonicalFingerprint(payload),
			Payload:     payload,
		}))
		if mounted == nil {
			mounted = []string{}
		}
		f.check(f.db.FleetRegistry.Create(ctx, placementRow{
			"gatewayId":            id,
			"runtime":              "cluster",
			"createdAt":            1,
			"release":              1,
			"openclawHealthyBuild": sha,
			"lifecycle":            "serving",
			"helm":                 placementRow{},
			"lastError":            placementRow{},
			"kubernetes": placementRow{
				"status":     "ready",
				"readyPods":  1,
				"totalPods":  1,
				"observedAt": f.now - 1000,
				"pods":       []any{placementRow{"uid": podUID, "name": podName}},
			},
			"heartbeat": placementRow{
				"status":           "ready",
				"lastHeartbeatAt":  f.now - 1000,
				"mountedCustomers": mounted,
				"migratingIn":      []any{},
			},
		}))
	}
	seedWriter(from, "pod-src", from+"-0", shaA, "draining", slug)
	seedWriter(to, "pod-dst", to+"-0", shaB, "running", "neighbor")

	f.user(uid, slug, "", placementRow{
		"openclaw":     placementRow{"status": "complete"},
		"provisioning": placementRow{"status": "complete"},
	})
	epoch := 4
	a := platformstate.GatewayAssignment{
		UID: uid, Slug: slug, GatewayID: from, Epoch: epoch,
		Source: "migrate-user", State: "serving", CreatedAt: 1000, UpdatedAt: 1000,
	}
	parentID := SharedDrainMove(a, to, 0).ID
	a.UpdatedByOperationID = &parentID
	f.check(f.db.Gateways.CreateAssignment(ctx, a))
	f.mirror(uid, from)

	srcPayload := placementRow{"imageRepository": "registry.example/gateway", "imageTag": shaA[:7], "openclawSourceSha": shaA}
	dstPayload := placementRow{"imageRepository": "registry.example/gateway", "imageTag": shaB[:7], "openclawSourceSha": shaB}
	steps := []any{
		placementRow{"name": "resume-source-scheduler", "status": "done", "completedAt": int64(2000)},
		placementRow{"name": "resume-source-ingress", "status": "done", "completedAt": int64(2100)},
	}
	f.operation(parentID, placementRow{
		"kind":        "migrate-user",
		"origin":      "automatic",
		"createdBy":   placementActor,
		"inputUid":    uid,
		"gatewayId":   to,
		"createdAt":   int64(1100),
		"startedAt":   int64(1500),
		"completedAt": int64(2200),
		"attempts":    1,
		"status":      "failed",
		"rolledBack":  true,
		"error":       rollbackComplete,
		"progress":    []any{},
		"steps":       steps,
		"attemptHistory": []any{
			placementRow{
				"attempt":        1,
				"startedAt":      int64(1500),
				"completedAt":    int64(2200),
				"classification": "terminal",
				"error":          rollbackComplete,
				"steps":          steps,
			},
		},
		"sourceRuntimeRecovery": placementRow{"sharedSourceRollback": "complete"},
		"input": placementRow{
			"uid":                  uid,
			"userSlug":             slug,
			"fromGatewayId":        from,
			"toGatewayId":          to,
			"source":               placementSource,
			"durableRebuild":       true,
			"expectedSourceEpoch":  epoch,
			"sourcePodUid":         "pod-src",
			"sourcePodName":        from + "-0",
			"sourceRelease":        placementRow{"release": 1, "payloadHash": helm.CanonicalFingerprint(srcPayload), "openclawSourceSha": shaA},
			"targetRelease":        placementRow{"release": 1, "payloadHash": helm.CanonicalFingerprint(dstPayload), "openclawSourceSha": shaB},
			"plannedSharedRestore": placementRow{"targetPodUid": "pod-dst", "targetPodName": to + "-0"},
		},
	})

	expiry := f.now + (24 * time.Hour).Milliseconds() + 1000
	f.operation(actID, placementRow{
		"expireAt":    expiry,
		"kind":        "migrate-user",
		"status":      "failed",
		"inputUid":    uid,
		"gatewayId":   guest,
		"createdAt":   int64(100),
		"completedAt": int64(200),
		"rolledBack":  true,
		"input": placementRow{
			"uid":           uid,
			"userSlug":      slug,
			"fromGatewayId": old,
			"toGatewayId":   guest,
			"source":        leaseSource,
		},
	})
	baseLease := placementRow{
		"status":                "failed",
		"leaseId":               "old-lease",
		"generation":            2,
		"sourceGatewayId":       old,
		"sourceAssignmentEpoch": 0,
		"targetGatewayId":       guest,
		"activationOperationId": actID,
		"failedAt":              int64(300),
	}
	setLease := func(lease placementRow) {
		t.Helper()
		f.check(f.db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
	}
	setLease(baseLease)

	srv := NewServer(ServerDeps{
		Store:    f.db,
		Now:      func() time.Time { return time.UnixMilli(f.now) },
		Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil),
	})
	defer srv.Shutdown(ctx)

	postRetry := func(t *testing.T, query, idemKey string, want int) placementRow {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/operations/"+parentID+"/retry-shared-rebuild"+query, strings.NewReader(`{"reason":"verified original source restored"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Idempotency-Key", idemKey)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("POST retry-shared-rebuild%s got %d want %d: %s", query, rec.Code, want, rec.Body.String())
		}
		var reply placementRow
		f.check(json.Unmarshal(rec.Body.Bytes(), &reply))
		return reply
	}

	refuse := func(t *testing.T, idemKey string) {
		t.Helper()
		if message := asString(postRetry(t, "", idemKey, 409)["error"]); message != "Shared rollback no longer has its original sole source and empty destination" {
			t.Fatalf("refused for another reason: %s", message)
		}
	}

	// Negative security tests: active/non-idle leases must still return 409.
	for _, status := range []string{"requested", "provisioning", "activating", "active", "returning"} {
		t.Run("reject-lease-"+status, func(t *testing.T) {
			l := maps.Clone(baseLease)
			l["status"] = status
			setLease(l)
			refuse(t, "neg-"+status)
		})
	}

	// Non-superseded failed lease: pendingDemand, activeAt, or reappeared isolated target.
	t.Run("reject-failed-with-pending-demand", func(t *testing.T) {
		l := maps.Clone(baseLease)
		l["pendingDemand"] = placementRow{"requestedAt": f.now}
		setLease(l)
		refuse(t, "neg-pending-demand")
	})
	t.Run("reject-failed-with-current-epoch", func(t *testing.T) {
		l := maps.Clone(baseLease)
		l["sourceAssignmentEpoch"] = epoch
		setLease(l)
		refuse(t, "neg-epoch")
	})
	t.Run("reject-failed-with-isolated-root", func(t *testing.T) {
		setLease(baseLease)
		f.isolated(guest, uid, slug, nil)
		defer func() {
			f.check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "cleanup-isolated"}, func(tx *platformstate.Store) error {
				return tx.Gateways.DeleteRoot(ctx, guest, nil)
			}))
		}()
		refuse(t, "neg-isolated-root")
	})
	t.Run("reject-parked-pending-demand-with-scheduler-retirement", func(t *testing.T) {
		l := maps.Clone(baseLease)
		l["status"] = "parked"
		l["pendingDemand"] = placementRow{"requestedAt": f.now}
		setLease(l)
		fence := placementRow{"uid": uid}
		f.check(f.db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", fence, "absent"))
		defer func() {
			f.check(f.db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", platformstate.Clear, fence))
		}()
		refuse(t, "neg-parked-retirement")
	})
	t.Run("reject-failed-with-non-draining-source", func(t *testing.T) {
		setLease(baseLease)
		f.check(f.db.Gateways.PatchRoot(ctx, from, placementRow{"desiredStatus": "running"}, nil))
		defer func() {
			f.check(f.db.Gateways.PatchRoot(ctx, from, placementRow{"desiredStatus": "draining"}, nil))
		}()
		refuse(t, "neg-non-draining")
	})
	t.Run("reject-failed-with-target-draining", func(t *testing.T) {
		setLease(baseLease)
		f.check(f.db.Gateways.PatchRoot(ctx, to, placementRow{"desiredStatus": "draining"}, nil))
		defer func() {
			f.check(f.db.Gateways.PatchRoot(ctx, to, placementRow{"desiredStatus": "running"}, nil))
		}()
		refuse(t, "neg-target-draining")
	})

	// Restore superseded failed lease on draining source -> running target.
	setLease(baseLease)

	postRetry(t, "?dryRun=true", "retry-oscar", 200)
	active, err := f.db.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
	f.check(err)
	if len(active) != 0 {
		t.Fatal("dry run created an operation")
	}

	childID := asString(postRetry(t, "", "retry-oscar", 202)["retryOperationId"])
	if childID == "" || postRetry(t, "", "retry-oscar", 202)["retryOperationId"] != childID {
		t.Fatal("retry did not create/replay child operation")
	}
	child, err := f.db.Journal.GetOperation(ctx, childID)
	f.check(err)
	if child == nil || child.Status != "pending" || child.Input["sharedRebuildRetryOf"] != parentID {
		t.Fatalf("unexpected child operation: %+v", child)
	}

	f.check(VerifySharedRetry(ctx, f.db, *child, f.now))

	src, err := f.db.Gateways.GetRoot(ctx, from)
	f.check(err)
	dst, err := f.db.Gateways.GetRoot(ctx, to)
	f.check(err)
	u, err := f.db.Users.Get(ctx, uid)
	f.check(err)
	ok, err := migration.ConfirmedFailedDrain(ctx, f.db, *src, *dst, *u, a, *child)
	f.check(err)
	if !ok {
		t.Fatal("ConfirmedFailedDrain rejected the created retry child operation")
	}

	// VerifySharedRetry must evaluate retention against child.CreatedAt (no sliding window).
	later := f.now + 2000
	f.check(f.db.FleetRegistry.Patch(ctx, from, placementRow{
		"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": later - 1000, "pods": []any{placementRow{"uid": "pod-src", "name": from + "-0"}}},
		"heartbeat":  placementRow{"status": "ready", "lastHeartbeatAt": later - 1000, "mountedCustomers": []string{slug}, "migratingIn": []any{}},
	}, nil))
	f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{
		"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": later - 1000, "pods": []any{placementRow{"uid": "pod-dst", "name": to + "-0"}}},
		"heartbeat":  placementRow{"status": "ready", "lastHeartbeatAt": later - 1000, "mountedCustomers": []string{"neighbor"}, "migratingIn": []any{}},
	}, nil))
	f.check(VerifySharedRetry(ctx, f.db, *child, later))

	// After child creation, dropping draining status must cause VerifySharedRetry to reject.
	f.check(f.db.Gateways.PatchRoot(ctx, from, placementRow{"desiredStatus": "running"}, nil))
	if VerifySharedRetry(ctx, f.db, *child, later) == nil {
		t.Fatal("VerifySharedRetry accepted non-draining source with failed lease")
	}
	f.check(f.db.Gateways.PatchRoot(ctx, from, placementRow{"desiredStatus": "draining"}, nil))
	f.isolated(guest, uid, slug, nil)
	if VerifySharedRetry(ctx, f.db, *child, later) == nil {
		t.Fatal("VerifySharedRetry accepted reappeared isolated target with failed lease")
	}
}
