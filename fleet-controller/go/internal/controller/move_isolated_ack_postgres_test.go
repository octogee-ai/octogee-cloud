package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type isolatedActivation struct {
	t           *testing.T
	db          *platformstate.Store
	id, uid     string
	slug        string
	from, to    string
	epoch       int
	sends       map[string]int
	pods        map[string]string
	client      *surge.SurgeRuntimeClient
	clock       time.Time
	stopOnAck   bool
	stopAt      string
	failOnceAck bool
}

func (a *isolatedActivation) check(err error) {
	a.t.Helper()
	if err != nil {
		a.t.Fatal(err)
	}
}

func (a *isolatedActivation) load() platformstate.OperationRecord {
	op, err := a.db.Journal.GetOperation(context.Background(), a.id)
	a.check(err)
	return *op
}

func (a *isolatedActivation) now() time.Time { return a.clock }

func newIsolatedActivation(t *testing.T, db *platformstate.Store, n int) *isolatedActivation {
	ctx := t.Context()
	a := &isolatedActivation{t: t, db: db, slug: fmt.Sprintf("ack-%d", n), from: "shared-a", epoch: n, sends: map[string]int{}, pods: map[string]string{"10.0.0.1": "src", "10.0.0.2": "dst", "10.0.0.4": "dst-2"}, clock: time.Now()}
	a.uid, a.to = "user-"+a.slug, "gw-"+a.slug
	a.check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": a.to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": a.uid, "builderSlug": a.slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": "lease", "generation": 1, "claimedByUid": a.uid}}))
	a.check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": a.to, "runtime": "cluster", "createdAt": 1, "release": 1, "lastError": map[string]any{}, "lifecycle": "serving", "helm": map[string]any{}, "heartbeat": map[string]any{}}))
	agent := "octogee-" + a.slug + "-coach"
	a.check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: a.uid, CreatedAt: 1}))
	a.check(db.Users.Admit(ctx, a.uid, platformstate.AdmitUserInput{Slug: a.slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	a.check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: a.from, UID: a.uid, Slug: a.slug, Source: "onboarding", State: "serving", Epoch: a.epoch, CreatedAt: 100, UpdatedAt: 100}))
	a.check(db.Users.Patch(ctx, a.uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": a.from, "gatewayAssignedAt": 100}}, nil))
	a.check(db.AgentStores.Put(ctx, a.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &a.from, AssignmentEpoch: &a.epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", n), Schema: fmt.Sprintf("agent_ack_%d", n), RecordedAt: 100}))
	a.check(db.Users.SetActivationLease(ctx, a.uid, map[string]any{"leaseId": "lease", "generation": 1, "sourceGatewayId": a.from, "sourceAssignmentEpoch": a.epoch, "targetGatewayId": a.to, "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	a.check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
	deps := adminapi.ServerDeps{Store: db, Now: time.Now}
	for range 2 {
		users, err := db.Users.ListPendingPlacement(ctx)
		a.check(err)
		for i := range users {
			if users[i].UID == a.uid {
				a.check(deps.ReconcileActivation(ctx, &users[i]))
			}
		}
	}
	a.id = fmt.Sprintf("builder-activate-%s-g1", a.to)
	if op, err := db.Journal.GetOperation(ctx, a.id); err != nil || op == nil {
		t.Fatal("activation was not queued", err)
	}
	a.client = &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(a.serve)}
	return a
}

func (a *isolatedActivation) serve(req *http.Request) (*http.Response, error) {
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	action := strings.Split(req.URL.Path, "/")[1]
	rsp := map[string]any{"slug": a.slug, "migrationId": "mig-" + a.id}
	switch action {
	case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
		rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
		action += "-" + fmt.Sprint(body["mode"])
		if action == "finish-rsync-import-final" {
			op := a.load()
			rsp["builderHandoff"] = map[string]any{"uid": a.uid, "slug": a.slug, "migrationId": "mig-" + a.id, "sourceGatewayId": a.from, "gatewayId": a.to, "sourceEpoch": a.epoch, "claimStartedAt": *op.StartedAt, "targetPodUid": a.pods[req.URL.Hostname()], "systemConfigCommit": strings.Repeat("a", 40), "transferAttemptId": body["transferAttemptId"]}
		}
	case "abort-rsync-import":
		rsp["imported"] = false
	case "quiesce":
		rsp["drained"], rsp["runningCount"] = true, 0
	case "schedules":
		rsp["op"] = body["op"]
		action = fmt.Sprint(body["op"])
		switch action {
		case "snapshot":
			rsp["records"], rsp["skipped"] = []any{}, []any{}
		case "remove":
			rsp["removed"], rsp["failed"] = 0, []any{}
		case "restore":
			rsp["created"], rsp["existing"], rsp["failed"] = 0, 0, []any{}
		}
	case "flush":
		rsp["ok"] = true
	case "resume":
		rsp["resumed"] = true
	case "unmount":
		rsp["unmounted"] = true
		action += "-" + strings.Split(req.URL.Path, "/")[2]
	default:
		return nil, errors.New("unexpected gateway call " + action)
	}
	a.sends[action]++
	rec := httptest.NewRecorder()
	if err := json.NewEncoder(rec).Encode(rsp); err != nil {
		return nil, err
	}
	return rec.Result(), nil
}

func (a *isolatedActivation) move(worker string, target surge.SurgePod) migration.SharedMove {
	return migration.SharedMove{
		Worker: migration.TransferWorker{DB: a.db, Client: a.client, Now: a.now, Pod: platformstate.MigrationTransferLeasePod{Name: worker, UID: "pod-" + worker},
			Recover: func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error { return nil },
			PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
		Source: surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true},
		Target: target,
		CheckPair: func(_ context.Context, s migration.MoveState) error {
			acked := s.Operation.SchedulerHandoff["builderAcknowledgment"] != nil && s.Operation.CutoverCommittedAt == nil
			if acked && a.stopOnAck {
				a.stopOnAck = false
				return errStopMove
			}
			if n := len(s.Operation.Steps); a.stopAt != "" && n > 0 {
				last, _ := s.Operation.Steps[n-1].(map[string]any)
				if last["name"] == a.stopAt && last["status"] == "running" {
					a.stopAt = ""
					return errStopMove
				}
			}
			if acked && a.failOnceAck {
				a.failOnceAck = false
				return errors.New("lost endpoint observation")
			}
			return nil
		},
		Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
			return verify(ctx)
		},
	}
}

func isolatedPod(uid, ip string) surge.SurgePod {
	return surge.SurgePod{UID: uid, Name: uid, PodIP: ip, GatewayContainerID: uid + "-gw", EdgeContainerID: uid + "-edge", Ready: true, GatewayContainerRunning: true}
}

func (a *isolatedActivation) tick(d *deploymentReconciler, sm migration.SharedMove) error {
	ctx := a.t.Context()
	selected := selectOperations([]platformstate.OperationRecord{a.load()}, a.clock.UnixMilli())
	if len(selected) == 0 {
		return nil
	}
	op := selected[0]
	start := a.clock.UnixMilli()
	err := sm.Run(ctx, op)
	if err != nil {
		if _, e := d.recordFailure(ctx, op, start, err); e != nil {
			return errors.Join(err, e)
		}
	}
	return err
}

func (a *isolatedActivation) served() (string, bool) {
	ctx := a.t.Context()
	for _, gw := range []string{a.from, a.to} {
		row, err := a.db.Gateways.GetAssignment(ctx, gw, a.uid)
		a.check(err)
		if row != nil && row.State == "serving" {
			return gw, true
		}
	}
	return "", false
}

func TestPostgresIsolatedActivationAcknowledgment(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_ack_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	boot := deploymentReconciler{store: db, now: time.Now}
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build", "profileImages": map[string]any{"isolated": map[string]any{"imageRepository": "reg/octogee-gateway-builder", "imageTag": "build"}}}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: "shared-a", Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	root, err := db.Gateways.GetRoot(ctx, "shared-a")
	check(err)
	replicas := 1
	opts := helm.UpsertInstanceOpts{GatewayID: "shared-a", ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
	check(boot.recordDeployment(ctx, *root, opts, false))
	check(boot.recordDeployment(ctx, *root, opts, true))

	t.Run("a failed tick after the acknowledgment commits on the next controller without a second transfer", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 1)
		d := &deploymentReconciler{store: db, now: a.now}
		a.failOnceAck = true
		target := isolatedPod("dst", "10.0.0.2")
		if err := a.tick(d, a.move("fleet", target)); err == nil || err.Error() != "lost endpoint observation" {
			t.Fatal("expected the tick to fail between the acknowledgment and the commit", err)
		}
		op := a.load()
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
		if op.Status != "running" || op.CutoverCommittedAt != nil || task == nil || task.Status != "succeeded" || ack["transferAttemptId"] != task.AttemptID || a.sends["finish-rsync-import-final"] != 1 {
			t.Fatal("the acknowledgment and the completed transfer were not recorded together", op.Status, task, a.sends)
		}
		started := *op.StartedAt
		restarted := a.clock.Add(time.Minute)
		recovered, err := loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: restarted.UnixMilli(), Now: func() time.Time { return restarted }})
		check(err)
		reaped, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: func() time.Time { return restarted.Add(time.Hour) }})
		check(err)
		if len(recovered.Failed)+len(recovered.Resumed)+reaped.Reaped != 0 {
			t.Fatal("leadership recovery changed the move claim", recovered, reaped)
		}
		a.clock = a.clock.Add(31 * time.Second)
		check(a.tick(d, a.move("fleet-2", target)))
		op = a.load()
		after, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		if op.Status != "succeeded" || op.CutoverCommittedAt == nil || *op.StartedAt != started || after.AttemptID != task.AttemptID || a.sends["prepare-rsync-import-final"] != 1 || a.sends["finish-rsync-import-final"] != 1 {
			t.Fatal("the retry re-ran the final transfer or lost the commit", op.Status, a.sends)
		}
		if gw, ok := a.served(); !ok || gw != a.to {
			t.Fatal("the user is not served on the isolated gateway", gw)
		}
	})

	for i, tc := range []struct {
		name, stopAt string
		target       surge.SurgePod
	}{
		{"pod replaced after it acknowledged", "", isolatedPod("dst-2", "10.0.0.4")},
		{"gateway container restarted after it acknowledged", "", surge.SurgePod{UID: "dst", Name: "dst", PodIP: "10.0.0.2", GatewayContainerID: "dst-gw-2", EdgeContainerID: "dst-edge", Ready: true, GatewayContainerRunning: true}},
		{"pod replaced after the source quiesced", "final-sync-state", isolatedPod("dst-2", "10.0.0.4")},
	} {
		t.Run("an activation whose isolated target "+tc.name+" ends with the user served", func(t *testing.T) {
			a := newIsolatedActivation(t, db, 2+i)
			d := &deploymentReconciler{store: db, now: a.now}
			metrics := adminapi.NewMetricsRegistry()
			a.stopOnAck, a.stopAt = tc.stopAt == "", tc.stopAt
			if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the stop", err)
			}
			if (a.load().SchedulerHandoff["builderAcknowledgment"] != nil) != (tc.stopAt == "") {
				t.Fatal("unexpected acknowledgment state")
			}
			if row, err := db.Gateways.GetAssignment(ctx, a.from, a.uid); err != nil || row == nil || row.State != "quiescing" {
				t.Fatal("the source was not quiesced", row, err)
			}
			replaced := a.move("fleet", tc.target)
			srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: a.now,
				Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
					return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
				}}})
			defer func() { check(srv.Shutdown(ctx)) }()
			resumed := 0
			var last error
			deadline := a.clock.Add(6 * time.Hour)
			for a.clock.Before(deadline) {
				if err := a.tick(d, replaced); err != nil {
					last = err
				}
				check(d.observeStalls(ctx, metrics))
				_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: a.now})
				check(err)
				op := a.load()
				if op.Status != "running" {
					break
				}
				if op.StallPark != nil && op.StallPark["resumedAt"] == nil {
					req := httptest.NewRequest("POST", "/api/admin/operations/"+a.id+"/resume-parked", strings.NewReader(`{"reason":"fixture"}`))
					req.Header.Set("Authorization", "Bearer fixture")
					req.Header.Set("Content-Type", "application/json")
					out := httptest.NewRecorder()
					srv.Handler().ServeHTTP(out, req)
					if out.Code != http.StatusAccepted {
						t.Fatal("resume", out.Code, out.Body.String())
					}
					resumed++
				}
				a.clock = a.clock.Add(time.Minute)
			}
			op := a.load()
			gw, served := a.served()
			user, err := db.Users.Get(ctx, a.uid)
			check(err)
			t.Logf("after 6h: status=%s parked=%v resumed=%d lastError=%v served=%v on %q migrationFence=%v finalSends=%d", op.Status, op.StallPark != nil, resumed, last, served, gw, user.Fences.Migration["state"], a.sends["finish-rsync-import-final"])
			if op.Status == "running" || !served {
				t.Fatal("the activation never ended and the user is not served")
			}
		})
	}
}
