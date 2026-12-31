package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func fixtureSuffix() string {
	return strings.ToLower(rand.Text()[:12])
}

func openWakeTestStore(t *testing.T) (*platformstate.Store, func()) {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := platformstate.NewPool(ctx, settings, "go-wake-test")
	if err != nil {
		t.Fatal(err)
	}
	schema := "go_wake_" + fixtureSuffix()
	if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "wake-fixture"}); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	cleanup := func() {
		_, _ = pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		pool.Close()
	}
	return db, cleanup
}

func seedWakeGateway(t *testing.T, db *platformstate.Store, id, class string, liveRelease any, status string) {
	t.Helper()
	ctx := t.Context()
	root := map[string]any{
		"gatewayId":           id,
		"createdAt":           100,
		"createdBy":           "fixture",
		"updatedAt":           100,
		"updatedBy":           "fixture",
		"latestRelease":       1,
		"desiredRelease":      1,
		"desiredStatus":       status,
		"configSchemaVersion": 1,
		"gatewayClass":        class,
		"imageProfile":        "standard",
	}
	if class == "isolated" {
		root["imageProfile"] = "isolated"
	}
	if liveRelease != nil {
		root["liveRelease"] = liveRelease
	}
	if err := db.Gateways.CreateRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	payload := guestArtifact()
	if err := db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID:   id,
		Release:     1,
		CreatedAt:   100,
		CreatedBy:   "fixture",
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}); err != nil {
		t.Fatal(err)
	}
}

// The clock is fixed, so a backed-off operation never comes due: only a gateway notification clears its backoff.
const wakeDeadline = 10 * time.Second

func waitForCondition(t *testing.T, timeout time.Duration, check func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestPostgresGatewayEventWake(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	baseNow := time.Now().Truncate(time.Millisecond)
	nowMs := baseNow.UnixMilli()
	futureBackoff := nowMs + int64(8*time.Minute/time.Millisecond)

	seedWakeGateway(t, db, "gw-iso", "isolated", nil, "running")
	seedWakeGateway(t, db, "gw-other", "isolated", nil, "running")
	seedWakeGateway(t, db, "shared-hb1", "shared", 1, "running")
	seedWakeGateway(t, db, "gw-vm", "isolated", 1, "paused")

	d := deploymentReconciler{store: db, now: func() time.Time { return baseNow }}
	replicas := 1
	if root, err := db.Gateways.GetRoot(ctx, "shared-hb1"); err != nil {
		t.Fatal(err)
	} else {
		if err := d.recordDeployment(ctx, *root, helm.UpsertInstanceOpts{GatewayID: "shared-hb1", ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}, false); err != nil {
			t.Fatal(err)
		}
		if err := db.FleetRegistry.RecordHeartbeat(ctx, "shared-hb1", map[string]any{"status": "starting", "version": "build", "lastHeartbeatAt": nowMs}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.FleetRegistry.Create(ctx, map[string]any{
		"gatewayId":  "gw-vm",
		"release":    1,
		"lifecycle":  "serving",
		"createdAt":  100,
		"runtime":    "gce-vm",
		"helm":       map[string]any{},
		"heartbeat":  map[string]any{"status": "starting", "lastHeartbeatAt": nowMs},
		"lastError":  map[string]any{},
		"vm":         map[string]any{"status": "RUNNING", "instanceId": "123", "instanceName": "gw-vm", "zone": "us-central1-a"},
		"vmInstance": map[string]any{"replicas": 1},
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := Start(ctx, Options{
		Store:            db,
		Env:              map[string]string{"LEADER_ELECTION_ENABLED": "false"},
		DisableListening: true,
		Now:              func() time.Time { return baseNow },
		Log:              func(string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = rt.Shutdown(shutCtx)
	}()

	// Give the LISTEN watcher a brief moment to establish its initial snapshot.
	time.Sleep(150 * time.Millisecond)

	getOp := func(id string) platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		if err != nil || op == nil {
			t.Fatalf("get op %s: %v", id, err)
		}
		return *op
	}

	t.Run("liveRelease flip wakes pending, running, and prewarm ops on that gateway only", func(t *testing.T) {
		type rec = map[string]any
		ops := []rec{
			{
				"id": "op-pending-iso", "kind": "migrate-user", "status": "pending",
				"createdAt": nowMs - 1000, "createdBy": "fixture", "gatewayId": "gw-iso",
				"nextAttemptAt": futureBackoff, "steps": []any{},
				"input": rec{"uid": "u-1", "source": "operator-isolated-gateway", "fromGatewayId": "shared-hb1", "toGatewayId": "gw-iso"},
			},
			{
				"id": "op-running-iso", "kind": "migrate-user", "status": "running",
				"createdAt": nowMs - 1000, "startedAt": nowMs - 900, "firstStartedAt": nowMs - 900, "createdBy": "fixture", "gatewayId": "gw-iso",
				"nextAttemptAt": futureBackoff, "steps": []any{},
				"input":  rec{"uid": "u-2", "source": "operator-isolated-gateway", "fromGatewayId": "shared-hb1", "toGatewayId": "gw-iso"},
				"output": rec{"sharedMoveVersion": "1"},
			},
			{
				"id": "op-prewarm-iso", "kind": "prewarm-gateway", "status": "running",
				"createdAt": nowMs - 1000, "startedAt": nowMs - 900, "firstStartedAt": nowMs - 900, "createdBy": "fixture", "gatewayId": "gw-iso",
				"nextAttemptAt": futureBackoff, "steps": []any{},
				"input":  rec{"uid": "u-3", "gatewayId": "gw-iso", "mode": "guest-release", "sourceSha": "fixture"},
				"output": rec{"retainedVersion": "1", "prewarmState": "parking"},
			},
			{
				"id": "op-parked-iso", "kind": "migrate-user", "status": "pending",
				"createdAt": nowMs - 1000, "createdBy": "fixture", "gatewayId": "gw-iso",
				"nextAttemptAt": futureBackoff, "steps": []any{},
				"stallPark": rec{"reason": "repeated-failure", "parkedAt": nowMs - 500},
				"input":     rec{"uid": "u-4", "source": "operator-isolated-gateway", "fromGatewayId": "shared-hb1", "toGatewayId": "gw-iso"},
			},
			{
				"id": "op-other-gw", "kind": "migrate-user", "status": "pending",
				"createdAt": nowMs - 1000, "createdBy": "fixture", "gatewayId": "gw-other",
				"nextAttemptAt": futureBackoff, "steps": []any{},
				"input": rec{"uid": "u-5", "source": "operator-isolated-gateway", "fromGatewayId": "shared-hb1", "toGatewayId": "gw-other"},
			},
		}
		for _, o := range ops {
			if err := db.Journal.CreateOperation(ctx, o); err != nil {
				t.Fatal(err)
			}
			id := o["id"].(string)
			defer func() { _ = db.Journal.DeleteOperation(ctx, id) }()
		}
		before := map[string]string{}
		for _, o := range ops {
			id := o["id"].(string)
			before[id] = getOp(id).Revision
		}

		// Flip liveRelease = desiredRelease directly in Postgres (triggers LISTEN/NOTIFY).
		if err := db.Gateways.PatchRoot(ctx, "gw-iso", map[string]any{"liveRelease": 1}, nil); err != nil {
			t.Fatal(err)
		}

		waitForCondition(t, wakeDeadline, func() bool {
			for _, id := range []string{"op-pending-iso", "op-running-iso", "op-prewarm-iso"} {
				op := getOp(id)
				if op.Revision == before[id] {
					return false
				}
				if op.NextAttemptAt != nil && *op.NextAttemptAt >= futureBackoff {
					return false
				}
			}
			return true
		}, "expected pending/running migrate-user and prewarm-gateway ops on gw-iso to wake immediately on liveRelease flip")

		// Parked op and unrelated gateway op must NOT be woken.
		for _, untouched := range []string{"op-parked-iso", "op-other-gw"} {
			op := getOp(untouched)
			if op.Revision != before[untouched] || op.NextAttemptAt == nil || *op.NextAttemptAt != futureBackoff {
				t.Fatalf("expected %s to remain untouched (rev=%s next=%v), got rev=%s next=%v",
					untouched, before[untouched], futureBackoff, op.Revision, op.NextAttemptAt)
			}
		}
	})

	t.Run("heartbeat ready transition wakes waiting op, routine timestamp bump does not", func(t *testing.T) {
		type rec = map[string]any
		const wakeID = "op-hb-wake"
		if err := db.Journal.CreateOperation(ctx, rec{
			"id": wakeID, "kind": "migrate-user", "status": "pending",
			"createdAt": nowMs - 1000, "createdBy": "fixture", "gatewayId": "shared-hb1",
			"nextAttemptAt": futureBackoff, "steps": []any{},
			"input": rec{"uid": "u-hb1", "fromGatewayId": "shared-hb1", "toGatewayId": "gw-other"},
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Journal.DeleteOperation(ctx, wakeID) }()
		beforeWake := getOp(wakeID).Revision

		// Flip heartbeat status starting -> ready.
		if err := db.FleetRegistry.RecordHeartbeat(ctx, "shared-hb1", map[string]any{"status": "ready", "version": "build", "lastHeartbeatAt": nowMs + 1000}); err != nil {
			t.Fatal(err)
		}

		waitForCondition(t, wakeDeadline, func() bool {
			op := getOp(wakeID)
			return op.Revision != beforeWake && (op.NextAttemptAt == nil || *op.NextAttemptAt < futureBackoff)
		}, "expected migrate-user referencing shared-hb1 as fromGatewayId to wake immediately on heartbeat ready flip")

		// Now verify a routine lastHeartbeatAt-only bump does NOT wake a backed-off op.
		const steadyID = "op-hb-steady"
		if err := db.Journal.CreateOperation(ctx, rec{
			"id": steadyID, "kind": "migrate-user", "status": "pending",
			"createdAt": nowMs - 1000, "createdBy": "fixture", "gatewayId": "shared-hb1",
			"nextAttemptAt": futureBackoff, "steps": []any{},
			"input": rec{"uid": "u-hb2", "fromGatewayId": "shared-hb1", "toGatewayId": "gw-other"},
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Journal.DeleteOperation(ctx, steadyID) }()
		beforeSteady := getOp(steadyID).Revision

		if err := db.FleetRegistry.RecordHeartbeat(ctx, "shared-hb1", map[string]any{"status": "ready", "version": "build", "lastHeartbeatAt": nowMs + 5000}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		steady := getOp(steadyID)
		if steady.Revision != beforeSteady || steady.NextAttemptAt == nil || *steady.NextAttemptAt != futureBackoff {
			t.Fatalf("routine heartbeat timestamp bump spuriously woke backed-off op: rev %s->%s next=%v", beforeSteady, steady.Revision, steady.NextAttemptAt)
		}
	})

	t.Run("vm status transition wakes waiting prewarm-gateway", func(t *testing.T) {
		type rec = map[string]any
		const vmOpID = "op-vm-wake"
		if err := db.Journal.CreateOperation(ctx, rec{
			"id": vmOpID, "kind": "prewarm-gateway", "status": "running",
			"createdAt": nowMs - 1000, "startedAt": nowMs - 900, "firstStartedAt": nowMs - 900, "createdBy": "fixture", "gatewayId": "gw-vm",
			"nextAttemptAt": futureBackoff, "steps": []any{},
			"input":  rec{"uid": "u-vm", "gatewayId": "gw-vm", "mode": "guest-release", "sourceSha": "fixture"},
			"output": rec{"retainedVersion": "1", "prewarmState": "parking"},
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Journal.DeleteOperation(ctx, vmOpID) }()
		before := getOp(vmOpID).Revision

		if err := db.FleetRegistry.Patch(ctx, "gw-vm", map[string]any{"vm": map[string]any{"status": "SUSPENDED", "instanceId": "123", "instanceName": "gw-vm", "zone": "us-central1-a"}}, nil); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, wakeDeadline, func() bool {
			op := getOp(vmOpID)
			return op.Revision != before && (op.NextAttemptAt == nil || *op.NextAttemptAt < futureBackoff)
		}, "expected prewarm-gateway to wake immediately when vm.status transitioned to SUSPENDED")
	})
}

func TestPostgresDependencyWaitBackoffAndStallPark(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()

	ctx := t.Context()
	now := int64(10_000)
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }}
	metrics := adminapi.NewMetricsRegistry()

	seedWakeGateway(t, db, "gw-dep-target", "isolated", 1, "running")
	seedWakeGateway(t, db, "shared-dep1", "shared", 1, "running")

	// 1. isolatedEndpoint with no fleet_registry row -> "isolated migration target not deployed"
	targetRoot, err := db.Gateways.GetRoot(ctx, "gw-dep-target")
	if err != nil {
		t.Fatal(err)
	}
	_, notDeployedErr := d.isolatedEndpoint(ctx, *targetRoot, false, "")
	if notDeployedErr == nil || !strings.Contains(notDeployedErr.Error(), "not deployed") {
		t.Fatalf("expected isolated migration target not deployed, got %v", notDeployedErr)
	}

	// 2. isolatedEndpoint with stale fleet_registry row -> "isolated migration guest not current"
	if err := db.FleetRegistry.Create(ctx, map[string]any{
		"gatewayId":  "gw-dep-target",
		"release":    0,
		"lifecycle":  "provisioning",
		"createdAt":  100,
		"runtime":    "gce-vm",
		"helm":       map[string]any{},
		"heartbeat":  map[string]any{"status": "starting"},
		"lastError":  map[string]any{},
		"vm":         map[string]any{"status": "RUNNING", "instanceId": "123", "internalIp": "10.0.0.9"},
		"vmInstance": map[string]any{"replicas": 1},
	}); err != nil {
		t.Fatal(err)
	}
	_, guestNotCurrentErr := d.isolatedEndpoint(ctx, *targetRoot, false, "")
	if guestNotCurrentErr == nil || !strings.Contains(guestNotCurrentErr.Error(), "not current") {
		t.Fatalf("expected isolated migration guest not current, got %v", guestNotCurrentErr)
	}

	// 3. checkMoveEndpoint with starting heartbeat -> "shared migration endpoint not settled"
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	d.surge = &surge.SurgeRuntimeClient{
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey})),
		Now:        d.now,
		Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch req.URL.Path {
			case "/health":
				_ = json.NewEncoder(rec).Encode(map[string]any{"status": "booting", "podUid": "p1"})
			case "/surge-ready":
				_ = json.NewEncoder(rec).Encode(map[string]any{"handoffReleased": false, "openclawUp": true})
			default:
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"status":      "booting",
					"gatewayId":   "shared-dep1",
					"podUid":      "p1",
					"version":     "build",
					"customers":   []string{},
					"migratingIn": []string{},
					"startedAt":   now,
				})
			}
			return rec.Result(), nil
		}),
	}
	unsettledErr := d.checkMoveEndpoint(ctx, "shared-dep1", surge.SurgePod{UID: "p1", PodIP: "10.1.0.5", GatewayContainerRunning: true, Image: "reg/octogee-gateway:build"}, nil, nil)
	if unsettledErr == nil || !strings.Contains(unsettledErr.Error(), "not settled") {
		t.Fatalf("expected shared migration endpoint not settled, got %v", unsettledErr)
	}

	// Helper to assert 4 consecutive attempts keep 5s quickReadinessDelayMs.
	assertQuickBackoff := func(t *testing.T, id string, opSeed map[string]any, cause error) {
		t.Helper()
		if err := db.Journal.CreateOperation(ctx, opSeed); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Journal.DeleteOperation(ctx, id) }()
		for i := 1; i <= 4; i++ {
			op, err := db.Journal.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			retrying, err := d.recordFailure(ctx, *op, now, cause)
			if err != nil || !retrying {
				t.Fatalf("attempt %d: retrying=%v err=%v", i, retrying, err)
			}
			after, err := db.Journal.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if after.NextAttemptAt == nil || *after.NextAttemptAt-now != quickReadinessDelayMs {
				got := int64(-1)
				if after.NextAttemptAt != nil {
					got = *after.NextAttemptAt - now
				}
				t.Fatalf("%s attempt %d (%v): got backoff %dms, want %dms", id, i, cause, got, quickReadinessDelayMs)
			}
			now = *after.NextAttemptAt
		}
	}

	// Helper to assert exponential 30s -> 120s -> 480s backoff.
	assertExpBackoff := func(t *testing.T, id string, opSeed map[string]any, cause error) {
		t.Helper()
		if err := db.Journal.CreateOperation(ctx, opSeed); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Journal.DeleteOperation(ctx, id) }()
		wants := []int64{30_000, 120_000, 480_000}
		for i, want := range wants {
			op, err := db.Journal.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.recordFailure(ctx, *op, now, cause); err != nil {
				t.Fatal(err)
			}
			after, err := db.Journal.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if after.NextAttemptAt == nil || *after.NextAttemptAt-now != want {
				got := int64(-1)
				if after.NextAttemptAt != nil {
					got = *after.NextAttemptAt - now
				}
				t.Fatalf("%s attempt %d (%v): got backoff %dms, want %dms", id, i+1, cause, got, want)
			}
			now = *after.NextAttemptAt
		}
	}

	type rec = map[string]any
	t.Run("isolatedEndpoint errors stay on 5s poll for pending and running migrate-user", func(t *testing.T) {
		assertQuickBackoff(t, "mig-pending-not-deployed", rec{
			"id": "mig-pending-not-deployed", "kind": "migrate-user", "status": "pending",
			"createdAt": now, "createdBy": "fixture", "steps": []any{},
			"input": rec{"source": "operator-isolated-gateway", "fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
		}, notDeployedErr)
		assertQuickBackoff(t, "mig-running-not-current", rec{
			"id": "mig-running-not-current", "kind": "migrate-user", "status": "running",
			"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
			"input":  rec{"source": "operator-isolated-gateway", "fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
			"output": rec{"sharedMoveVersion": "1"},
		}, guestNotCurrentErr)
	})

	t.Run("checkMoveEndpoint unsettled stays on 5s poll for pending and running migrate-user", func(t *testing.T) {
		assertQuickBackoff(t, "mig-pending-unsettled", rec{
			"id": "mig-pending-unsettled", "kind": "migrate-user", "status": "pending",
			"createdAt": now, "createdBy": "fixture", "steps": []any{},
			"input": rec{"fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
		}, unsettledErr)
		assertQuickBackoff(t, "mig-running-unsettled", rec{
			"id": "mig-running-unsettled", "kind": "migrate-user", "status": "running",
			"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
			"input":  rec{"fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
			"output": rec{"sharedMoveVersion": "1"},
		}, unsettledErr)
	})

	t.Run("unexpected and untyped errors keep 30s -> 2m -> 8m exponential backoff", func(t *testing.T) {
		assertExpBackoff(t, "mig-unexpected", rec{
			"id": "mig-unexpected", "kind": "migrate-user", "status": "pending",
			"createdAt": now, "createdBy": "fixture", "steps": []any{},
			"input": rec{"fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
		}, errors.New("prior transfer cannot be reclaimed"))
		assertExpBackoff(t, "mig-untyped-string", rec{
			"id": "mig-untyped-string", "kind": "migrate-user", "status": "pending",
			"createdAt": now, "createdBy": "fixture", "steps": []any{},
			"input": rec{"fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
		}, errors.New(guestNotCurrentErr.Error()))
	})

	t.Run("permanent dependency wait still stall-parks after stallInterval", func(t *testing.T) {
		const id = "mig-stuck-dep"
		if err := db.Journal.CreateOperation(ctx, rec{
			"id": id, "kind": "migrate-user", "status": "pending",
			"createdAt": now, "createdBy": "fixture", "steps": []any{},
			"input": rec{"source": "operator-isolated-gateway", "fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Journal.DeleteOperation(ctx, id) }()

		var onset int64
		for i := 0; i < 25; i++ {
			now += quickReadinessDelayMs
			op, err := db.Journal.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.recordFailure(ctx, *op, now, guestNotCurrentErr); err != nil {
				t.Fatal(err)
			}
			after, err := db.Journal.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if i == 2 {
				onset = now
			}
			if after.NextAttemptAt == nil || *after.NextAttemptAt != now+quickReadinessDelayMs {
				t.Fatalf("attempt %d did not keep 5s poll", i)
			}
			if i >= 2 && repeatedFailures(*after).stalled != onset {
				t.Fatalf("attempt %d lost stall onset: got %d want %d", i, repeatedFailures(*after).stalled, onset)
			}
		}
		now = onset + stallInterval
		if err := d.observeStalls(ctx, metrics); err != nil {
			t.Fatal(err)
		}
		parked, err := db.Journal.GetOperation(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if parked.StallPark == nil || number(parked.StallPark["stalledSince"]) != onset {
			t.Fatalf("permanent dependency wait never parked at onset %d: %+v", onset, parked.StallPark)
		}
	})

	t.Run("prewarm power waits, erasure worker leases, and remaining move waits stay on 5s poll", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			opSeed rec
			cause  error
		}{
			{
				name: "prewarm-pending-parked-guest",
				opSeed: rec{
					"id": "pw-parked", "kind": "prewarm-gateway", "status": "pending",
					"createdAt": now, "createdBy": "fixture", "steps": []any{},
					"input": rec{"gatewayId": "gw-dep-target", "mode": "guest-release", "sourceSha": "fixture"},
				},
				cause: errWaitingForParkedGuest,
			},
			{
				name: "prewarm-rollback-cold-stop",
				opSeed: rec{
					"id": "pw-cold", "kind": "prewarm-gateway", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
					"input":  rec{"gatewayId": "gw-dep-target", "mode": "guest-release", "sourceSha": "fixture"},
					"output": rec{"retainedVersion": "1", "prewarmState": "rolling-back"},
				},
				cause: errWaitingForColdPrewarmStop,
			},
			{
				name: "prewarm-parking-unverified",
				opSeed: rec{
					"id": "pw-unverified", "kind": "prewarm-gateway", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
					"input":  rec{"gatewayId": "gw-dep-target", "mode": "guest-release", "sourceSha": "fixture"},
					"output": rec{"retainedVersion": "1", "prewarmState": "parking"},
				},
				cause: errSuspendedGuestReleaseUnverified,
			},
			{
				name: "erase-user-artifact-leases",
				opSeed: rec{
					"id": "erase-leases", "kind": "erase-user", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
					"input": rec{"uid": "u-erase", "deletionId": "del-1"},
				},
				cause: errArtifactWorkersDraining,
			},
			{
				name: "suspend-user-artifact-leases",
				opSeed: rec{
					"id": "suspend-leases", "kind": "suspend-user", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
					"input": rec{"uid": "u-suspend", "deletionId": "del-2"},
				},
				cause: errArtifactWorkersDraining,
			},
			{
				name: "move-activation-authority",
				opSeed: rec{
					"id": "move-auth", "kind": "migrate-user", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
					"input":  rec{"fromGatewayId": "shared-dep1", "toGatewayId": "gw-dep-target"},
					"output": rec{"sharedMoveVersion": "1"},
				},
				cause: errIsolatedActivationAuthority,
			},
			{
				name: "move-old-destination-pod",
				opSeed: rec{
					"id": "move-old-pod", "kind": "migrate-user", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "createdBy": "fixture", "steps": []any{},
					"input":  rec{"fromGatewayId": "shared-dep1", "toGatewayId": "shared-dep2"},
					"output": rec{"sharedMoveVersion": "1"},
				},
				cause: errOldDestinationPodPresent,
			},
			{
				name: "move-waiting-vm-stop",
				opSeed: rec{
					"id": "move-vm-stop", "kind": "migrate-user", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "cutoverCommittedAt": now, "createdBy": "fixture", "steps": []any{},
					"input":  rec{"fromGatewayId": "gw-dep-target", "toGatewayId": "shared-dep1"},
					"output": rec{"sharedMoveVersion": "1"},
				},
				cause: errWaitingForVMStop,
			},
			{
				name: "move-waiting-vm-suspend",
				opSeed: rec{
					"id": "move-vm-suspend", "kind": "migrate-user", "status": "running",
					"createdAt": now, "startedAt": now, "firstStartedAt": now, "cutoverCommittedAt": now, "createdBy": "fixture", "steps": []any{},
					"input":  rec{"fromGatewayId": "gw-dep-target", "toGatewayId": "shared-dep1"},
					"output": rec{"sharedMoveVersion": "1"},
				},
				cause: errWaitingForVMSuspension,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertQuickBackoff(t, tc.opSeed["id"].(string), tc.opSeed, tc.cause)
			})
		}
	})

	t.Run("in-process recordVM wakes only on meaningful VM state transitions", func(t *testing.T) {
		seedWakeGateway(t, db, "gw-vm-inproc", "isolated", 1, "paused")
		if err := db.FleetRegistry.Create(ctx, map[string]any{
			"gatewayId":  "gw-vm-inproc",
			"release":    1,
			"lifecycle":  "serving",
			"createdAt":  100,
			"runtime":    "gce-vm",
			"helm":       map[string]any{},
			"heartbeat":  map[string]any{"status": "ready"},
			"lastError":  map[string]any{},
			"vm":         map[string]any{"status": "RUNNING", "instanceId": "456", "instanceName": "gw-vm-inproc", "zone": "us-central1-a", "internalIp": "10.0.0.2"},
			"vmInstance": map[string]any{"replicas": 1},
		}); err != nil {
			t.Fatal(err)
		}
		root, err := db.Gateways.GetRoot(ctx, "gw-vm-inproc")
		if err != nil {
			t.Fatal(err)
		}
		wakes := 0
		inproc := deploymentReconciler{
			store:          db,
			now:            func() time.Time { return time.UnixMilli(now) },
			wakeOperations: func() { wakes++ },
		}
		// Unchanged RUNNING observe -> no wake.
		if err := inproc.recordVM(ctx, *root, &compute.VmDescription{ID: "456", Name: "gw-vm-inproc", Zone: "us-central1-a", InternalIP: "10.0.0.2", Status: "RUNNING"}, "observe"); err != nil {
			t.Fatal(err)
		}
		if wakes != 0 {
			t.Fatalf("expected 0 wakes for unchanged VM observe, got %d", wakes)
		}
		// RUNNING -> SUSPENDED -> wakes immediately.
		if err := inproc.recordVM(ctx, *root, &compute.VmDescription{ID: "456", Name: "gw-vm-inproc", Zone: "us-central1-a", InternalIP: "10.0.0.2", Status: "SUSPENDED"}, "observe"); err != nil {
			t.Fatal(err)
		}
		if wakes != 1 {
			t.Fatalf("expected 1 wake for VM status transition, got %d", wakes)
		}
	})
}
