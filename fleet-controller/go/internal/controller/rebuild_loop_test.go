package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestBoundedPhaseLoopCompletesRebuildAndDisklessInSingleTick(t *testing.T) {
	now := func() time.Time { return time.UnixMilli(1_000_000) }
	for _, tc := range []struct {
		name      string
		maxPhases int
		initial   string
		phases    []string
	}{
		{
			name:      "operator durable rebuild",
			maxPhases: maxRebuildPhases,
			initial:   "",
			phases:    []string{"reserving", "quiescing", "saved", "holding", "restored", "staged", "acknowledged", "activated", "serving", "complete"},
		},
		{
			name:      "automatic shared rebuild",
			maxPhases: maxRebuildPhases,
			initial:   "quiescing",
			phases:    []string{"saved", "prepared", "excluding", "excluded", "holding", "restored", "staged", "acknowledged", "activated", "serving", "complete"},
		},
		{
			name:      "diskless return fresh",
			maxPhases: maxDisklessReturnPhases,
			initial:   "",
			phases:    []string{"claimed", "dispatched", "restored", "staged", "acknowledged", "resumed", "activated", "complete"},
		},
		{
			name:      "diskless return same build",
			maxPhases: maxDisklessReturnPhases,
			initial:   "",
			phases:    []string{"claimed", "dispatched", "restored", "staged", "verified", "activated", "complete"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev := 1
			op := platformstate.OperationRecord{
				ID:       "op-1",
				Status:   "pending",
				Revision: fmt.Sprintf("r%d", rev),
				Output:   map[string]any{},
			}
			if tc.initial != "" {
				op.Status = "running"
				op.Output["phase"] = tc.initial
			}
			stored := op
			var visited []string
			step := func(_ context.Context, cur platformstate.OperationRecord) error {
				idx := len(visited)
				next := tc.phases[idx]
				visited = append(visited, next)
				rev++
				stored = cur
				stored.Revision = fmt.Sprintf("r%d", rev)
				stored.Output = map[string]any{"phase": next}
				if next == "complete" {
					stored.Status = "succeeded"
				} else {
					stored.Status = "running"
				}
				return nil
			}
			reload := func(_ context.Context, id string) (*platformstate.OperationRecord, error) {
				if id != op.ID {
					return nil, errors.New("unexpected id")
				}
				cp := stored
				return &cp, nil
			}
			err := runBoundedPhases(
				t.Context(),
				op,
				now,
				tc.maxPhases,
				step,
				reload,
				errRebuildOwner,
				errors.New("step limit"),
				func(cur platformstate.OperationRecord) bool { return cur.CancellationRequestedAt != nil },
				nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Status != "succeeded" || !slices.Equal(visited, tc.phases) {
				t.Fatalf("status=%s visited=%v want=%v", stored.Status, visited, tc.phases)
			}
		})
	}
}

func TestBoundedPhaseLoopStopsOnWaitErrorCancelParkAndLimit(t *testing.T) {
	now := func() time.Time { return time.UnixMilli(1_000_000) }
	later := int64(1_015_000)
	cancelAt := int64(1_000_000)

	t.Run("stops when nextAttemptAt is in the future", func(t *testing.T) {
		steps := 0
		op := platformstate.OperationRecord{ID: "op", Status: "running", Revision: "r1"}
		stored := op
		err := runBoundedPhases(t.Context(), op, now, maxRebuildPhases, func(context.Context, platformstate.OperationRecord) error {
			steps++
			stored.Revision = fmt.Sprintf("r%d", steps+1)
			stored.NextAttemptAt = &later
			return nil
		}, func(context.Context, string) (*platformstate.OperationRecord, error) {
			cp := stored
			return &cp, nil
		}, errRebuildOwner, errors.New("limit"), func(platformstate.OperationRecord) bool { return false }, nil)
		if err != nil || steps != 1 {
			t.Fatalf("err=%v steps=%d", err, steps)
		}
	})

	t.Run("stops on cancellation and stall park", func(t *testing.T) {
		for _, mode := range []string{"cancel", "park", "no-progress"} {
			steps := 0
			op := platformstate.OperationRecord{ID: "op", Status: "running", Revision: "r1"}
			stored := op
			err := runBoundedPhases(t.Context(), op, now, maxRebuildPhases, func(context.Context, platformstate.OperationRecord) error {
				steps++
				switch mode {
				case "cancel":
					stored.Revision = "r2"
					stored.CancellationRequestedAt = &cancelAt
				case "park":
					stored.Revision = "r2"
					stored.StallPark = map[string]any{"reason": "repeated-failure"}
				case "no-progress":
				}
				return nil
			}, func(context.Context, string) (*platformstate.OperationRecord, error) {
				cp := stored
				return &cp, nil
			}, errRebuildOwner, errors.New("limit"), func(cur platformstate.OperationRecord) bool { return cur.CancellationRequestedAt != nil }, nil)
			if err != nil || steps != 1 {
				t.Fatalf("%s: err=%v steps=%d", mode, err, steps)
			}
		}
	})

	t.Run("propagates step error immediately", func(t *testing.T) {
		boom := errors.New("boom")
		steps := 0
		op := platformstate.OperationRecord{ID: "op", Status: "running", Revision: "r1"}
		stored := op
		err := runBoundedPhases(t.Context(), op, now, maxRebuildPhases, func(context.Context, platformstate.OperationRecord) error {
			steps++
			if steps == 2 {
				return boom
			}
			stored.Revision = "r2"
			return nil
		}, func(context.Context, string) (*platformstate.OperationRecord, error) {
			cp := stored
			return &cp, nil
		}, errRebuildOwner, errors.New("limit"), func(platformstate.OperationRecord) bool { return false }, nil)
		if !errors.Is(err, boom) || steps != 2 {
			t.Fatalf("err=%v steps=%d", err, steps)
		}
	})

	t.Run("enforces step limit", func(t *testing.T) {
		limitErr := errors.New("step limit reached")
		steps := 0
		op := platformstate.OperationRecord{ID: "op", Status: "running", Revision: "r1"}
		stored := op
		err := runBoundedPhases(t.Context(), op, now, 3, func(context.Context, platformstate.OperationRecord) error {
			steps++
			stored.Revision = fmt.Sprintf("r%d", steps+1)
			return nil
		}, func(context.Context, string) (*platformstate.OperationRecord, error) {
			cp := stored
			return &cp, nil
		}, errRebuildOwner, limitErr, func(platformstate.OperationRecord) bool { return false }, nil)
		if !errors.Is(err, limitErr) || steps != 3 {
			t.Fatalf("err=%v steps=%d", err, steps)
		}
	})
}

func TestPostgresDisklessReturnCompletesInSingleOperationTick(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	type obj = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_diskless_single_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	const uid, slug, from, to, agent = "u1", "alice", "gw-alice", "shared-a", "octogee-alice-coach"
	const id = "builder-return-gw-alice-g2"
	const now = int64(1_000_000)
	sha, rev := strings.Repeat("b", 40), strings.Repeat("c", 40)
	tag := "release@sha256:" + strings.Repeat("d", 64)
	payload := obj{"openclawSourceSha": sha, "imageRepository": "example.org/gateway", "imageTag": tag, "gatewayEdgeImage": obj{"imageRepository": "example.org/edge", "imageTag": tag}}
	pod := surge.SurgePod{UID: "pod-a", Name: "octogee-gateway-shared-a-app-12", PodIP: "10.0.0.4", ObservedGatewayImage: "example.org/gateway:" + tag, ObservedEdgeImage: "example.org/edge:" + tag}
	d := &deploymentReconciler{store: db, k8s: kube.NewClient("fixture", &sharedRebuildPods{endpoints: map[string]surge.SurgePod{to: pod}}), surge: &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t)}, now: func() time.Time { return time.UnixMilli(now) }}

	writer := obj{"podUid": "gone", "podName": "octogee-gateway-gw-alice-a-b", "exclusion": obj{"at": now - 1, "method": "terminal-pod"}}
	for _, gateway := range []string{to, from} {
		root := obj{"gatewayId": gateway, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		release := maps.Clone(payload)
		beat := obj{"status": "ready", "lastHeartbeatAt": now}
		rt := obj{"gatewayId": gateway, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": obj{}, "lastError": obj{}, "heartbeat": beat, "openclawHealthyBuild": sha}
		if gateway == from {
			root["gatewayClass"], root["imageProfile"], root["builderSlug"], root["ownerUid"], root["sizingTier"], root["sizingProfile"] = "isolated", "isolated", slug, uid, "s", "starter"
			root["allocation"] = obj{"leaseId": "wake", "generation": 2, "claimedByUid": uid, "ephemeralHomeGiB": 4}
			root["ephemeralWriter"] = writer
		} else {
			rt["kubernetes"] = obj{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": now, "pods": []any{obj{"uid": pod.UID, "name": pod.Name}}}
		}
		check(db.Gateways.CreateRoot(ctx, root))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: gateway, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: release, PayloadHash: helm.CanonicalFingerprint(release)}))
		check(db.FleetRegistry.Create(ctx, rt))
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: obj{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1}))
	sched := obj{"gatewayId": from, "assignmentEpoch": 3, "observedAt": 2, "snapshot": obj{"version": 1, "operationId": "saved", "agentIds": []string{agent}, "jobs": []any{}, "scratch": []any{}}}
	check(db.Users.Patch(ctx, uid, obj{"gateway": obj{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": obj{"status": "complete"}, "workspaceCheckpoint": obj{"gatewayId": from, "assignmentEpoch": 3, "commits": obj{"workspace": rev}, "observedAt": 2}, "scheduleCheckpoint": sched}, nil))
	check(db.Users.SetActivationLease(ctx, uid, obj{"leaseId": "wake", "generation": 2, "targetGatewayId": from, "sourceGatewayId": to, "sourceAssignmentEpoch": 2, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	gen, gw := 2, from
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gw, Generation: &gen, StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_old", RecordedAt: 1}))
	m := adminapi.PlacementMove{UID: uid, Slug: slug, From: from, To: to, Source: "builder-activation-lease", ID: id, DurableRecovery: true}
	_, err = m.Enqueue(ctx, db, now, false)
	check(err)

	d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b obj
		check(json.NewDecoder(req.Body).Decode(&b))
		action := strings.Split(req.URL.Path, "/")[1]
		out := obj{"migrationId": "mig-" + id, "slug": slug}
		switch action {
		case "resume-restore":
			next, target := 4, to
			check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &target, AssignmentEpoch: &next, StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_old", RecordedAt: now}))
			out["restored"] = true
		case "scheduler":
			out["operationId"], out["phase"], out["drained"], out["agentIds"] = b["migrationId"], b["phase"], true, []string{agent}
			if b["phase"] == "stage-requester" {
				out["stageRequesterProfileId"], out["agentIds"] = nil, []any{}
			}
		case "verify":
			out["ready"] = true
			out["checks"] = obj{"customerDir": true, "mountMarked": true, "coachWired": true}
		default:
			t.Fatalf("unexpected action %s", action)
		}
		w := httptest.NewRecorder()
		check(json.NewEncoder(w).Encode(out))
		return w.Result(), nil
	})

	check(d.operationTick(ctx))
	op, err := db.Journal.GetOperation(ctx, id)
	check(err)
	if op.Status != "succeeded" || op.Output["phase"] != "complete" {
		t.Fatalf("expected single operationTick completion, got status=%s output=%v", op.Status, op.Output)
	}
}
