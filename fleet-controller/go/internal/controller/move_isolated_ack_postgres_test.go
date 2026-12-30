package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type isolatedActivation struct {
	t               *testing.T
	db              *platformstate.Store
	id, uid         string
	slug            string
	from, to        string
	epoch           int
	sends           map[string]int
	pods            map[string]string
	client          *surge.SurgeRuntimeClient
	clock           time.Time
	replying        bool
	busyBeforeDrain bool
	stopOnAck       bool
	stopAt          string
	stopCommit      bool
	stopFinal       bool
	failOnceAck     bool
	duringFinal     func()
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

func newIsolatedActivation(t *testing.T, db *platformstate.Store, n int, runtime string) *isolatedActivation {
	ctx := t.Context()
	a := &isolatedActivation{t: t, db: db, slug: fmt.Sprintf("ack-%d", n), from: "shared-a", epoch: n, sends: map[string]int{}, pods: map[string]string{"10.0.0.1": "src", "10.0.0.2": "dst", "10.0.0.4": "dst-2"}, clock: time.Now()}
	a.uid, a.to = "user-"+a.slug, "gw-"+a.slug
	a.check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": a.to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": a.uid, "builderSlug": a.slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": "lease", "generation": 1, "claimedByUid": a.uid}}))
	a.registry(runtime)
	agent := "octogee-" + a.slug + "-coach"
	a.check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: a.uid, CreatedAt: 1}))
	a.check(db.Users.Admit(ctx, a.uid, platformstate.AdmitUserInput{Slug: a.slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	a.check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: a.from, UID: a.uid, Slug: a.slug, Source: "onboarding", State: "serving", Epoch: a.epoch, CreatedAt: 100, UpdatedAt: 100}))
	a.check(db.Users.Patch(ctx, a.uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": a.from, "gatewayAssignedAt": 100}}, nil))
	a.check(db.AgentStores.Put(ctx, a.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &a.from, AssignmentEpoch: &a.epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", n), Schema: fmt.Sprintf("agent_ack_%d", n), RecordedAt: 100}))
	a.check(db.Users.SetActivationLease(ctx, a.uid, map[string]any{"leaseId": "lease", "generation": 1, "sourceGatewayId": a.from, "sourceAssignmentEpoch": a.epoch, "targetGatewayId": a.to, "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	a.id = testQueueActivation(t, db, a.uid, a.slug, a.from, a.to, 1)
	a.client = &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(a.serve)}
	return a
}

func (a *isolatedActivation) registry(runtime string) {
	rt := map[string]any{"gatewayId": a.to, "runtime": runtime, "createdAt": 1, "release": 1, "lastError": map[string]any{}, "lifecycle": "serving", "helm": map[string]any{}, "heartbeat": map[string]any{}}
	if runtime == "gce-vm" {
		rt["vm"] = map[string]any{"instanceId": "4242" + strings.TrimPrefix(a.to, "gw-ack-"), "instanceName": "guest", "status": "RUNNING", "zone": "test-a", "internalIp": "10.0.0.2"}
		rt["vmInstance"] = map[string]any{"ownerUid": a.uid, "builderSlug": a.slug, "replicas": 1}
	}
	a.check(a.db.FleetRegistry.Create(a.t.Context(), rt))
}

// endAbandonedMove stops a move that a test left unfinished from holding the
// next user who leaves the same gateway.
func endAbandonedMove(t *testing.T, db *platformstate.Store, id string) {
	t.Cleanup(func() {
		ctx := context.Background()
		op, err := db.Journal.GetOperation(ctx, id)
		if err == nil && op != nil && op.Status == "running" {
			err = db.Journal.PatchOperation(ctx, id, map[string]any{"status": "failed"}, nil)
		}
		if err != nil {
			t.Error(err)
		}
	})
}

func seedSharedGateways(t *testing.T, db *platformstate.Store, ids ...string) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	artifact := map[string]any{"imageRepository": "registry/gateway", "imageTag": "build"}
	boot := deploymentReconciler{store: db, now: time.Now}
	for _, id := range ids {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		replicas := 1
		opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "registry/gateway", Replicas: &replicas}
		check(boot.recordDeployment(ctx, *root, opts, false))
		check(boot.recordDeployment(ctx, *root, opts, true))
	}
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
			if a.duringFinal != nil {
				a.duringFinal()
			}
			op := a.load()
			rsp["builderHandoff"] = map[string]any{"uid": a.uid, "slug": a.slug, "migrationId": "mig-" + a.id, "sourceGatewayId": a.from, "gatewayId": a.to, "sourceEpoch": a.epoch, "claimStartedAt": *op.StartedAt, "targetPodUid": a.pods[req.URL.Hostname()], "systemConfigCommit": strings.Repeat("a", 40), "transferAttemptId": body["transferAttemptId"]}
		}
	case "abort-rsync-import":
		rsp["imported"] = false
	case "quiesce":
		rsp["drained"], rsp["runningCount"] = true, 0
		if a.busyBeforeDrain || a.replying && body["stopMattermost"] != false {
			rsp["drained"], rsp["runningCount"] = false, 1
		}
	case "schedules":
		rsp["op"] = body["op"]
		action = fmt.Sprint(body["op"])
		switch action {
		case "snapshot":
			rsp["records"], rsp["skipped"] = []any{map[string]any{"agentId": "octogee-" + a.slug + "-coach", "job": map[string]any{"name": "daily", "enabled": true}, "sourceJobId": "j"}}, []any{}
		case "remove":
			rsp["removed"], rsp["failed"] = 1, []any{}
		case "restore":
			records, _ := body["records"].([]any)
			if len(records) != 1 {
				return nil, errors.New("restore lost the captured schedule")
			}
			rsp["created"], rsp["existing"], rsp["failed"] = 1, 0, []any{}
		}
	case "flush":
		rsp["ok"] = true
	case "verify":
		rsp["ready"] = true
	case "resume":
		rsp["resumed"] = true
	case "unmount":
		rsp["unmounted"] = req.URL.Hostname() != "10.0.0.3"
		action += "-" + strings.Split(req.URL.Path, "/")[2]
	default:
		return nil, errors.New("unexpected gateway call " + action)
	}
	a.sends[action]++
	a.sends[action+"@"+req.URL.Hostname()]++
	rec := httptest.NewRecorder()
	if err := json.NewEncoder(rec).Encode(rsp); err != nil {
		return nil, err
	}
	return rec.Result(), nil
}

func (a *isolatedActivation) move(worker string, target surge.SurgePod) migration.SharedMove {
	return a.moveFrom(worker, surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}, target)
}

func (a *isolatedActivation) moveFrom(worker string, source, target surge.SurgePod) migration.SharedMove {
	return migration.SharedMove{
		Worker: migration.TransferWorker{DB: a.db, Client: a.client, Now: a.now, Pod: platformstate.MigrationTransferLeasePod{Name: worker, UID: "pod-" + worker},
			Recover: func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error { return nil },
			PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
		Source: source,
		Target: target,
		CheckPair: func(_ context.Context, s migration.MoveState) error {
			acked := s.Operation.SchedulerHandoff["builderAcknowledgment"] != nil && s.Operation.CutoverCommittedAt == nil
			if s.Operation.CutoverCommittedAt != nil && a.stopCommit {
				a.stopCommit = false
				return errStopMove
			}
			if a.stopFinal && a.sends["finish-rsync-import-final"] > 0 && s.Operation.SchedulerHandoff["builderAcknowledgment"] == nil {
				a.stopFinal = false
				return errStopMove
			}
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

func (a *isolatedActivation) drive(t *testing.T, d *deploymentReconciler, sm migration.SharedMove, span time.Duration) error {
	ctx := t.Context()
	metrics := adminapi.NewMetricsRegistry()
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: a.db, Now: a.now,
		Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
			return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}}})
	defer func() { a.check(srv.Shutdown(ctx)) }()
	var last error
	deadline := a.clock.Add(span)
	for a.clock.Before(deadline) {
		if err := a.tick(d, sm); err != nil {
			last = err
		}
		a.check(d.observeStalls(ctx, metrics))
		_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: a.db, Now: a.now})
		a.check(err)
		op := a.load()
		if op.Status != "running" {
			break
		}
		if op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			a.call(t, srv, "/api/admin/operations/"+a.id+"/resume-parked", map[string]any{"reason": "fixture"}, http.StatusAccepted)
		}
		a.clock = a.clock.Add(time.Minute)
	}
	return last
}

func (a *isolatedActivation) call(t *testing.T, srv *adminapi.Server, path string, body map[string]any, want int) string {
	t.Helper()
	raw, err := json.Marshal(body)
	a.check(err)
	req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer fixture")
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	srv.Handler().ServeHTTP(out, req)
	if out.Code != want {
		t.Fatal(path, out.Code, out.Body.String())
	}
	return out.Body.String()
}

func (a *isolatedActivation) failActivation(t *testing.T) {
	ctx := t.Context()
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: a.db, Now: a.now,
		Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
			return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}}})
	defer func() { a.check(srv.Shutdown(ctx)) }()
	op := a.load()
	a.check(a.db.FleetRegistry.Patch(ctx, a.to, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": *op.CompletedAt + 1, "mountedCustomers": []any{}, "migratingIn": []any{}}}, nil))
	a.call(t, srv, "/api/admin/isolated-gateways/"+a.to+"/retire-owned", map[string]any{"ownerUid": a.uid, "leaseId": "lease", "generation": 1, "reason": "activation-failed", "telemetryFenceOperationId": a.id, "telemetryFenceStatus": "terminal-failure"}, http.StatusOK)
	a.call(t, srv, "/api/admin/users/"+a.uid+"/activation-lease/fail", map[string]any{"leaseId": "lease", "generation": 1, "targetGatewayId": a.to, "operationId": a.id, "message": *op.Error}, http.StatusOK)
	u, err := a.db.Users.Get(ctx, a.uid)
	a.check(err)
	root, err := a.db.Gateways.GetRoot(ctx, a.to)
	a.check(err)
	if u.ActivationLease["status"] != "failed" || root.DesiredStatus != "retired" {
		t.Fatal("the failed activation was not settled", u.ActivationLease["status"], root.DesiredStatus)
	}
}

func (a *isolatedActivation) reactivate(t *testing.T, d *deploymentReconciler) {
	ctx := t.Context()
	a.to = a.to + "-2"
	a.check(a.db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": a.to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": a.uid, "builderSlug": a.slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": "lease-2", "generation": 2, "claimedByUid": a.uid}}))
	a.registry("cluster")
	row, err := a.db.Gateways.GetAssignment(ctx, a.from, a.uid)
	a.check(err)
	a.epoch = row.Epoch
	prior := "lease"
	a.check(a.db.Users.SetActivationLease(ctx, a.uid, map[string]any{"leaseId": "lease-2", "generation": 2, "sourceGatewayId": a.from, "sourceAssignmentEpoch": a.epoch, "targetGatewayId": a.to, "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &prior, Statuses: []string{"failed"}}))
	a.id = fmt.Sprintf("builder-activate-%s-g2", a.to)
	testPlacementVerb(t, a.db, a.uid, "placement-migrations", fmt.Sprintf(`{"operationId":%q,"slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":0,"source":"builder-activation-lease"}`, a.id, a.slug, a.from, a.to))
	testPlacementVerb(t, a.db, a.uid, "activation-lease/advance", `{"leaseId":"lease-2","generation":2,"fromStatus":"provisioning","toStatus":"activating"}`)
	a.pods["10.0.0.5"] = "dst-3"
	a.clock = a.clock.Add(time.Hour)
	a.drive(t, d, a.move("fleet", isolatedPod("dst-3", "10.0.0.5")), time.Hour)
	op := a.load()
	row, err = a.db.Gateways.GetAssignment(ctx, a.to, a.uid)
	a.check(err)
	if op.Status != "succeeded" || op.CutoverCommittedAt == nil || row == nil || row.State != "serving" {
		t.Fatal("a fresh activation after the rollback did not succeed", op.Status, op.Error, row)
	}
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

func guestArtifact() map[string]any {
	digest := "build@sha256:" + strings.Repeat("a", 64)
	return map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build", "openclawSourceSha": strings.Repeat("a", 40),
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/octogee-gateway-edge", "imageTag": digest},
		"profileImages":    map[string]any{"isolated": map[string]any{"imageRepository": "reg/octogee-gateway-builder", "imageTag": digest}}}
}

func createGuestRelease(t *testing.T, db *platformstate.Store, gatewayID string) {
	t.Helper()
	existing, err := db.Gateways.GetRelease(t.Context(), gatewayID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if existing != nil {
		return
	}
	payload := guestArtifact()
	if err := db.Gateways.CreateInitialRelease(t.Context(), platformstate.GatewayRelease{GatewayID: gatewayID, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}); err != nil {
		t.Fatal(err)
	}
}

func (a *isolatedActivation) acceptsReturn(t *testing.T) {
	ctx := t.Context()
	lease := "lease"
	u, err := a.db.Users.Get(ctx, a.uid)
	a.check(err)
	next := map[string]any{}
	for k, v := range u.ActivationLease {
		next[k] = v
	}
	next["status"], next["returnOperationId"] = "returning", fmt.Sprintf("builder-return-%s-g1", a.to)
	a.check(a.db.Users.SetActivationLease(ctx, a.uid, next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &lease, Statuses: []string{"active"}}))
	createGuestRelease(t, a.db, a.to)
	now := time.Now().UnixMilli()
	a.check(a.db.FleetRegistry.Patch(ctx, a.from, map[string]any{"heartbeat": map[string]any{"lastHeartbeatAt": now, "status": "ready"}, "kubernetes": map[string]any{"status": "ready", "observedAt": now, "totalPods": 1, "readyPods": 1}}, nil))
	req := httptest.NewRequest("POST", "/api/admin/users/"+a.uid+"/placement-migrations?dryRun=true", strings.NewReader(fmt.Sprintf(`{"operationId":"builder-return-%s-g1","slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":100,"source":"builder-activation-lease"}`, a.to, a.slug, a.to, a.from)))
	req.Header.Set("X-Internal-Service-Key", "fixture")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	adminapi.NewServer(adminapi.ServerDeps{Store: a.db, InternalServiceKey: "fixture", Now: time.Now}).Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal("a return for the user was refused", rec.Code, rec.Body.String())
	}
}

func (a *isolatedActivation) onlyUnmountedSource(t *testing.T, before map[string]int, source surge.SurgePod) {
	t.Helper()
	release := "unmount-" + a.from + "@" + source.PodIP
	for call, n := range a.sends {
		if n != before[call] && (strings.HasSuffix(call, "@10.0.0.1") || strings.HasSuffix(call, "@10.0.0.3")) && call != release {
			t.Fatal("the move expected more from the changed source than its cleanup", call, a.sends)
		}
	}
	if a.sends[release]-before[release] != 1 {
		t.Fatal("the source was not asked to release the user", a.sends)
	}
}

func TestPostgresIsolatedActivationAcknowledgment(t *testing.T) {
	t.Parallel()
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
	artifact := guestArtifact()
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: "shared-a", Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	root, err := db.Gateways.GetRoot(ctx, "shared-a")
	check(err)
	replicas := 1
	opts := helm.UpsertInstanceOpts{GatewayID: "shared-a", ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
	check(boot.recordDeployment(ctx, *root, opts, false))
	check(boot.recordDeployment(ctx, *root, opts, true))

	t.Run("a VM wake still in progress after the pre-drain leaves the Shared Coach online", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 76, "gce-vm")
		a.hook(func(req *http.Request) {
			if strings.HasPrefix(req.URL.Path, "/quiesce/") && a.sends["quiesce"] == 0 {
				a.check(db.FleetRegistry.Patch(ctx, a.to, map[string]any{"vmHome": map[string]any{"idleSleep": map[string]any{"epoch": 10}}}, nil))
			}
		})
		sm := a.move("fleet", isolatedPod("dst", "10.0.0.2"))
		err := sm.Run(ctx, a.load())
		snap, snapshotErr := usersnapshot.Load(ctx, db, a.uid, a.from)
		a.check(snapshotErr)
		if owner, ok := a.served(); !ok || owner != a.from || snap["runtimeMutationFenced"] != false ||
			a.sends["quiesce"] != 1 || a.sends["snapshot"] != 0 || !errors.Is(err, migration.ErrWakePending) {
			t.Fatal("stopped the Shared Coach before the VM was ready", owner, a.sends, err)
		}
		a.check(db.FleetRegistry.Patch(ctx, a.to, map[string]any{"vmHome": map[string]any{}}, nil))
		a.check(sm.Run(ctx, a.load()))
		if owner, ok := a.served(); !ok || owner != a.to {
			t.Fatal("transfer did not finish after the VM settled", owner)
		}
	})

	t.Run("Shared Coach keeps serving until the isolated wake and reply both complete", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 75, "cluster")
		_, err := db.SleepState.EnsureAwake(ctx, a.to, "gke-pod-snapshot", "", 1)
		a.check(err)
		sleep, err := db.SleepState.BeginSleepPrep(ctx, a.to, "fleet", 10, 100)
		a.check(err)
		a.check(db.SleepState.CommitSleeping(ctx, a.to, sleep, "snap", "hash", 1, nil, map[string]string{"coach": "before-move"}, 20))
		wake, err := db.SleepState.BeginWake(ctx, a.to, "fleet", 30, 100)
		a.check(err)

		// A ready pod can still be waiting for Mattermost replay or retrying a failed wake.
		sm := a.move("fleet", isolatedPod("dst", "10.0.0.2"))
		for attempt := range 2 {
			if err := sm.Run(ctx, a.load()); !errors.Is(err, migration.ErrWakePending) {
				t.Fatalf("expected wake deferral, got %v", err)
			}
			snap, err := usersnapshot.Load(ctx, db, a.uid, a.from)
			a.check(err)
			rows, err := db.Gateways.ListAssignmentsForUID(ctx, a.uid)
			a.check(err)
			if len(rows) != 1 || rows[0].GatewayID != a.from || rows[0].State != "serving" ||
				snap["runtimeMutationFenced"] != false || a.sends["quiesce"] != 0 || a.load().CutoverCommittedAt != nil {
				t.Fatal("Shared lost the conversation before wake completed", rows, a.sends)
			}
			if attempt == 0 {
				a.check(db.SleepState.AbortWake(ctx, a.to, wake, 40, "cold_boot", "restore interrupted"))
			}
		}
		wake, err = db.SleepState.BeginWake(ctx, a.to, "fleet", 50, 100)
		a.check(err)
		a.check(db.SleepState.CommitAwake(ctx, a.to, wake, "http://10.0.0.2", 60))
		a.replying = true
		a.check(sm.Run(ctx, a.load()))
		if owner, ok := a.served(); !ok || owner != a.from || a.load().NextAttemptAt == nil || a.sends["snapshot"] != 0 ||
			a.sends["quiesce"] != 2 || a.sends["resume@10.0.0.1"] != 1 {
			t.Fatal("the live reply lost its source", owner, a.sends)
		}
		a.replying = false
		a.clock = a.clock.Add(time.Minute)
		a.check(sm.Run(ctx, a.load()))
		if owner, ok := a.served(); !ok || owner != a.to || a.load().Status != "succeeded" {
			t.Fatal("activation did not finish after the reply", owner, a.sends)
		}
	})

	recoverSleep := func(t *testing.T, n int, sourceOnly bool) {
		// Recovery leaves a resident on Shared. Keep it out of later return capacity checks.
		db, cleanup := openWakeTestStore(t)
		defer cleanup()
		seedSharedGateways(t, db, "shared-a")
		a := newIsolatedActivation(t, db, n, "cluster")
		target := isolatedPod("dst", "10.0.0.2")
		a.stopAt = "final-sync-state"
		if err := a.move("fleet", target).Run(ctx, a.load()); !errors.Is(err, errStopMove) {
			t.Fatalf("expected interruption before final transfer, got %v", err)
		}
		if _, serving := a.served(); serving {
			t.Fatal("expected Shared to be quiescing")
		}
		_, err := db.SleepState.EnsureAwake(ctx, a.to, "gke-pod-snapshot", "", 1)
		a.check(err)
		epoch, err := db.SleepState.BeginSleepPrep(ctx, a.to, "fleet", 10, 100)
		a.check(err)
		a.check(db.SleepState.CommitSleeping(ctx, a.to, epoch, "snap", "hash", 1, nil, nil, 20))
		if sourceOnly {
			sm := a.move("source-only", surge.SurgePod{})
			s, err := migration.ReadMove(ctx, db, a.load())
			a.check(err)
			a.check(migration.RecoverDrainedBuilder(ctx, sm.Worker, s, sm.Source, sm.CheckPair))
			if owner, ok := a.served(); !ok || owner != a.from || !migration.RollingBack(a.load()) || a.sends["unmount-"+a.to] != 0 {
				t.Fatal("wake recovery must reopen only the source and defer target cleanup", owner, a.sends)
			}
			wake, err := db.SleepState.BeginWake(ctx, a.to, "fleet", 30, 100)
			a.check(err)
			a.check(db.SleepState.CommitAwake(ctx, a.to, wake, "http://10.0.0.2", 40))
		}
		err = a.move("new-controller", target).Run(ctx, a.load())
		owner, serving := a.served()
		if err != nil || !serving || owner != a.from || a.sends["resume@10.0.0.1"] != 1 || a.sends["restore@10.0.0.1"] != 1 || a.sends["unmount-"+a.to] != 1 || a.sends["finish-rsync-import-final"] != 0 {
			t.Fatal("stranded Shared after target sleep", owner, err, a.sends)
		}
	}
	t.Run("recover Shared after an interrupted drain if the destination fell asleep", func(t *testing.T) { recoverSleep(t, 77, false) })
	t.Run("recover Shared first and clean up after wake without restoring twice", func(t *testing.T) { recoverSleep(t, 177, true) })

	t.Run("claimed import waits for wake without rolling back", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 78, "cluster")
		target := isolatedPod("dst", "10.0.0.2")
		a.stopFinal = true
		if err := a.move("fleet", target).Run(ctx, a.load()); !errors.Is(err, errStopMove) {
			t.Fatalf("expected interruption after final import claim, got %v", err)
		}
		_, err := db.SleepState.EnsureAwake(ctx, a.to, "gke-pod-snapshot", "", 1)
		a.check(err)
		epoch, err := db.SleepState.BeginSleepPrep(ctx, a.to, "fleet", 10, 100)
		a.check(err)
		a.check(db.SleepState.CommitSleeping(ctx, a.to, epoch, "snap", "hash", 1, nil, nil, 20))
		wake, err := db.SleepState.BeginWake(ctx, a.to, "fleet", 30, 100)
		a.check(err)
		before := a.load()
		err = a.move("new-controller", target).Run(ctx, before)
		if !errors.Is(err, migration.ErrWakePending) || a.load().Revision != before.Revision || a.sends["resume@10.0.0.1"] != 0 {
			t.Fatalf("claimed final import lost wake deferral: %v", err)
		}
		a.check(db.SleepState.CommitAwake(ctx, a.to, wake, "http://10.0.0.2", 40))
		a.check(a.move("new-controller", target).Run(ctx, a.load()))
		if owner, ok := a.served(); !ok || owner != a.to {
			t.Fatal("claimed transfer never resumed", owner)
		}
	})

	t.Run("a migration requests a VM wake only once", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 79, "gce-vm")
		root, err := db.Gateways.GetRoot(ctx, a.to)
		a.check(err)
		a.check(db.FleetRegistry.Patch(ctx, a.to, map[string]any{"vmHome": map[string]any{"idleSleep": map[string]any{"epoch": 10}}}, nil))
		d := &deploymentReconciler{store: db, now: a.now}
		requestedAt := a.clock.UnixMilli()
		initial, err := migration.ReadMove(ctx, db, a.load())
		a.check(err)
		for range 2 {
			err = d.requestVMWakeForMigration(ctx, initial, *root, false)
			if !errors.Is(err, migration.ErrWakePending) {
				t.Fatalf("return did not wait for VM wake: %v", err)
			}
			rt, err := db.FleetRegistry.Get(ctx, a.to)
			a.check(err)
			if rt.VMHome["idleSleep"].(map[string]any)["wakeRequestedAt"] != float64(requestedAt) {
				t.Fatalf("return did not record wake request: %v", rt.VMHome)
			}
			a.clock = a.clock.Add(time.Minute)
		}
	})

	t.Run("a failed tick after the acknowledgment commits on the next controller without a second transfer", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 1, "cluster")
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

	replacement := isolatedPod("dst-2", "10.0.0.4")
	restarted := surge.SurgePod{UID: "dst", Name: "dst", PodIP: "10.0.0.2", GatewayContainerID: "dst-gw-2", EdgeContainerID: "dst-edge", Ready: true, GatewayContainerRunning: true}
	for i, tc := range []struct {
		name, stopAt, runtime string
		target                surge.SurgePod
		left                  bool
	}{
		{"pod replaced after it acknowledged", "", "cluster", replacement, false},
		{"gateway container restarted after it acknowledged", "", "cluster", restarted, false},
		{"pod replaced after the source quiesced", "final-sync-state", "cluster", replacement, false},
		{"pod replaced while its final transfer was left running", "", "cluster", isolatedPod("dst-4", "10.0.0.6"), true},
	} {
		t.Run("an activation whose isolated target "+tc.name+" rolls back to the shared source", func(t *testing.T) {
			a := newIsolatedActivation(t, db, []int{2, 3, 4, 19}[i], tc.runtime)
			d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
			a.stopOnAck, a.stopAt, a.stopFinal = tc.stopAt == "" && !tc.left, tc.stopAt, tc.left
			if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the stop", err)
			}
			if task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final")); err != nil || tc.left && (task == nil || task.Status != "running") {
				t.Fatal("the final transfer was not left running", task, err)
			}
			if (a.load().SchedulerHandoff["builderAcknowledgment"] != nil) != (tc.stopAt == "" && !tc.left) {
				t.Fatal("unexpected acknowledgment state")
			}
			if row, err := db.Gateways.GetAssignment(ctx, a.from, a.uid); err != nil || row == nil || row.State != "quiescing" {
				t.Fatal("the source was not quiesced", row, err)
			}
			finals := a.sends["finish-rsync-import-final"]
			targetCalls := 0
			for call, n := range a.sends {
				if strings.HasSuffix(call, "@"+tc.target.PodIP) {
					targetCalls += n
				}
			}
			sm := a.move("fleet", tc.target)
			sm.Worker.Recover = func(ctx context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
				return d.reclaimableTransfer(ctx, task)
			}
			last := a.drive(t, d, sm, 6*time.Hour)
			op := a.load()
			if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil || op.Error == nil || *op.Error != "isolated target pod replaced before cutover; source retained" {
				t.Fatal("the activation did not roll back", op.Status, op.Error, last)
			}
			user, err := db.Users.Get(ctx, a.uid)
			check(err)
			src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
			check(err)
			dst, err := db.Gateways.GetAssignment(ctx, a.to, a.uid)
			check(err)
			if src == nil || src.State != "serving" || dst != nil || user.Fences.Migration != nil || user.Gateway.GatewayID != a.from {
				t.Fatal("the user is not serving on the shared source", src, dst, user.Fences.Migration)
			}
			transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
			check(err)
			if transfer == nil || transfer.RestoredTo != a.from || a.sends["restore@10.0.0.1"] != 1 || a.sends["resume@10.0.0.1"] != 1 {
				t.Fatal("schedules or ingress were not restored on the source", transfer, a.sends)
			}
			after := 0
			for call, n := range a.sends {
				if strings.HasSuffix(call, "@"+tc.target.PodIP) {
					after += n
				}
			}
			if a.sends["finish-rsync-import-final"] != finals || a.sends["resume@10.0.0.2"]+a.sends["resume@"+tc.target.PodIP] != 0 || after-targetCalls != 1 || a.sends["unmount-"+a.to+"@"+tc.target.PodIP] != 1 {
				t.Fatal("the rollback wrote to the target beyond discarding its copy", a.sends)
			}
			a.failActivation(t)
			a.reactivate(t, d)
		})
	}
	t.Run("a rollback keeps waiting while another live controller holds the replaced target's running transfer", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 20, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet-2", "POD_UID": "pod-fleet-2"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not leave the final transfer running", err)
		}
		sm := a.move("fleet-2", isolatedPod("dst-4", "10.0.0.6"))
		sm.Worker.Recover = func(ctx context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
			return d.reclaimableTransfer(ctx, task)
		}
		last := a.drive(t, d, sm, time.Hour)
		op := a.load()
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		if op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != "previous controller still owns transfer" || task.Status != "running" || task.Attempt != 1 || a.sends["unmount-"+a.to+"@10.0.0.6"] != 0 || a.sends["resume@10.0.0.1"] != 0 {
			t.Fatal("a transfer another controller may still drive was discarded", op.Status, last, task.Status, a.sends)
		}
	})
	rebuilt := surge.SurgePod{UID: "src-2", Name: "src", PodIP: "10.0.0.3", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge-2", Ready: true, GatewayContainerRunning: true}
	t.Run("an activation whose shared source pod is replaced before the final transfer rolls back to the rebuilt source", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 8, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "final-sync-state"
		if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the final transfer", err)
		}
		last := a.drive(t, d, a.moveFrom("fleet", rebuilt, isolatedPod("dst", "10.0.0.2")), 6*time.Hour)
		op := a.load()
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.Error == nil || *op.Error != "shared migration failed before final sync; source retained on a replaced pod; schedules await restore from the schedule transfer" {
			t.Fatal("the activation did not roll back", op.Status, op.Error, last)
		}
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		dst, err := db.Gateways.GetAssignment(ctx, a.to, a.uid)
		check(err)
		if src == nil || src.State != "serving" || dst != nil || user.Fences.Migration != nil || a.sends["finish-rsync-import-final"] != 0 || a.sends["unmount-"+a.to+"@10.0.0.2"] != 1 || a.sends["resume@10.0.0.2"] != 0 {
			t.Fatal("the user is not back on the rebuilt source with the target copy discarded", src, dst, a.sends)
		}
	})
	flapped := surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw", EdgeContainerID: "src-edge", ObservedGatewayImage: "registry/octogee-gateway@sha256:" + strings.Repeat("f", 64), Ready: false, GatewayContainerRunning: true}
	for i, stop := range []string{"acknowledgment", "commit"} {
		t.Run("an activation waits out a health-only change of its shared source after the "+stop, func(t *testing.T) {
			a := newIsolatedActivation(t, db, 30+i, "cluster")
			d := &deploymentReconciler{store: db, now: a.now}
			a.stopOnAck, a.stopCommit = stop == "acknowledgment", stop == "commit"
			if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the stop", err)
			}
			last := a.drive(t, d, a.moveFrom("fleet", flapped, isolatedPod("dst", "10.0.0.2")), 20*time.Minute)
			op := a.load()
			step, _ := op.Steps[len(op.Steps)-1].(map[string]any)
			if op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != "migration checkpoint mismatch" || op.Output["reboundSourcePodUid"] != nil || step["name"] == "rollback:unmount-target" || (op.CutoverCommittedAt != nil) != (stop == "commit") {
				t.Fatal("a health-only source change moved the activation", op.Status, last, step, op.Output["reboundSourcePodUid"])
			}
			last = a.drive(t, d, a.move("fleet", isolatedPod("dst", "10.0.0.2")), 20*time.Minute)
			op = a.load()
			dst, err := db.Gateways.GetAssignment(ctx, a.to, a.uid)
			check(err)
			if op.Status != "succeeded" || op.CutoverCommittedAt == nil || op.Output["reboundSourcePodUid"] != nil || dst == nil || dst.State != "serving" || a.sends["restore@10.0.0.2"] != 1 || a.sends["unmount-"+a.from+"@10.0.0.1"] != 1 {
				t.Fatal("the activation did not resume once the source was healthy again", op.Status, last, a.sends)
			}
		})
	}
	t.Run("an activation rolling back from a replaced target finishes after its shared source gateway container restarts", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 32, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopOnAck = true
		if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the acknowledgment", err)
		}
		a.stopAt = "rollback:unmount-target"
		if err := a.tick(d, a.move("fleet", replacement)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not enter its rollback", err)
		}
		restarted := surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}
		last := a.drive(t, d, a.moveFrom("fleet", restarted, replacement), time.Hour)
		op := a.load()
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.Error == nil || *op.Error != "isolated target pod replaced before cutover; source retained" {
			t.Fatal("the rollback did not finish", op.Status, op.Error, last)
		}
		if src == nil || src.State != "serving" || user.Fences.Migration != nil || transfer == nil || transfer.RestoredTo != a.from || a.sends["restore@10.0.0.1"] != 1 || a.sends["resume@10.0.0.1"] != 1 || a.sends["unmount-"+a.to+"@10.0.0.4"] != 1 {
			t.Fatal("the user is not back on the shared source", src, user.Fences.Migration, transfer, a.sends)
		}
	})
	t.Run("a rollback that discards a running transfer finishes after its shared source gateway container restarts", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 33, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not leave the final transfer running", err)
		}
		a.stopAt = "rollback:unmount-target"
		if err := a.tick(d, a.move("fleet", replacement)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not enter its rollback", err)
		}
		restarted := surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}
		sm := a.moveFrom("fleet", restarted, replacement)
		sm.Worker.Recover = func(ctx context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
			return d.reclaimableTransfer(ctx, task)
		}
		last := a.drive(t, d, sm, time.Hour)
		op := a.load()
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || task.Status != "failed" || src == nil || src.State != "serving" || user.Fences.Migration != nil || a.sends["restore@10.0.0.1"] != 1 || a.sends["resume@10.0.0.1"] != 1 || a.sends["unmount-"+a.to+"@10.0.0.4"] != 1 {
			t.Fatal("the rollback did not finish", op.Status, op.Error, last, task.Status, a.sends)
		}
	})
	restartedSource := surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}
	for n, source := range map[int]struct {
		name string
		pod  surge.SurgePod
	}{9: {"pod is replaced", rebuilt}, 16: {"gateway container restarts", restartedSource}} {
		t.Run("an activation whose shared source "+source.name+" after the final transfer commits on the isolated target", func(t *testing.T) {
			a := newIsolatedActivation(t, db, n, "cluster")
			d := &deploymentReconciler{store: db, now: a.now}
			a.stopOnAck = true
			if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the acknowledgment", err)
			}
			acked := a.load().SchedulerHandoff["builderAcknowledgment"]
			before := map[string]int{}
			for call, n := range a.sends {
				before[call] = n
			}
			sm := a.moveFrom("fleet", source.pod, isolatedPod("dst", "10.0.0.2"))
			observe := sm.CheckPair
			sm.CheckPair = func(ctx context.Context, s migration.MoveState) error {
				if s.Operation.CutoverCommittedAt == nil && s.Assignment.State != "quiescing" {
					t.Error("the source assignment left quiescing before the commit", s.Assignment.State)
				}
				return observe(ctx, s)
			}
			last := a.drive(t, d, sm, time.Hour)
			op := a.load()
			task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
			check(err)
			user, err := db.Users.Get(ctx, a.uid)
			check(err)
			src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
			check(err)
			dst, err := db.Gateways.GetAssignment(ctx, a.to, a.uid)
			check(err)
			if op.Status != "succeeded" || op.CutoverCommittedAt == nil || op.RolledBack == nil || *op.RolledBack {
				t.Fatal("the activation did not commit", op.Status, last)
			}
			if src != nil || dst == nil || dst.State != "serving" || user.Fences.Migration != nil || user.Gateway.GatewayID != a.to || user.ActivationLease["status"] != "activating" {
				t.Fatal("the user is not serving on the isolated gateway", src, dst, user.Fences.Migration, user.ActivationLease["status"])
			}
			transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
			check(err)
			if transfer == nil || transfer.RestoredTo != a.to || a.sends["restore@10.0.0.2"] != 1 || a.sends["restore"] != 1 {
				t.Fatal("schedules were not restored once on the target", transfer, a.sends)
			}
			if task.Status != "succeeded" || task.Attempt != 1 || a.sends["finish-rsync-import-final"] != 1 || !reflect.DeepEqual(op.SchedulerHandoff["builderAcknowledgment"], acked) {
				t.Fatal("the final transfer ran again", task.Attempt, a.sends)
			}
			a.onlyUnmountedSource(t, before, source.pod)
		})
	}
	for i, tc := range []struct {
		name, runtime string
		stop          func(a *isolatedActivation)
		target        surge.SurgePod
	}{
		{"both pods are replaced after the final transfer", "cluster", func(a *isolatedActivation) { a.stopOnAck = true }, isolatedPod("dst-2", "10.0.0.4")},
		{"the source pod is replaced while the final transfer is running", "cluster", func(a *isolatedActivation) { a.stopFinal = true }, isolatedPod("dst", "10.0.0.2")},
		{"the source pod is replaced after the final transfer to a virtual machine", "gce-vm", func(a *isolatedActivation) { a.stopOnAck = true }, isolatedPod("dst", "10.0.0.2")},
	} {
		t.Run("an activation does not commit when "+tc.name, func(t *testing.T) {
			a := newIsolatedActivation(t, db, 11+i, tc.runtime)
			d := &deploymentReconciler{store: db, now: a.now}
			tc.stop(a)
			if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the stop", err)
			}
			finals := a.sends["finish-rsync-import-final"]
			last := a.drive(t, d, a.moveFrom("fleet", rebuilt, tc.target), time.Hour)
			op := a.load()
			src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
			check(err)
			if op.Status != "running" || op.CutoverCommittedAt != nil || op.RolledBack != nil || last == nil || last.Error() != "migration checkpoint mismatch" || src == nil || src.State != "quiescing" || a.sends["finish-rsync-import-final"] != finals || a.sends["unmount-"+a.to+"@"+tc.target.PodIP] != 0 || a.sends["resume@10.0.0.3"] != 0 {
				t.Fatal("the activation changed behavior", op.Status, last, a.sends)
			}
		})
	}
	for i, tc := range []struct {
		runtime, name string
		source        surge.SurgePod
	}{{"cluster", "pod is replaced", rebuilt}, {"gce-vm", "pod is replaced", rebuilt}, {"cluster", "gateway container restarts", restartedSource}, {"gce-vm", "gateway container restarts", restartedSource}} {
		runtime := tc.runtime
		t.Run("a committed activation to a "+runtime+" target finishes after its shared source "+tc.name, func(t *testing.T) {
			a := newIsolatedActivation(t, db, []int{14, 15, 17, 18}[i], runtime)
			d := &deploymentReconciler{store: db, now: a.now}
			a.stopCommit = true
			if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the commit", err)
			}
			testPlacementVerb(t, db, a.uid, "activation-lease/advance", `{"leaseId":"lease","generation":1,"fromStatus":"activating","toStatus":"active"}`)
			before := map[string]int{}
			for call, n := range a.sends {
				before[call] = n
			}
			last := a.drive(t, d, a.moveFrom("fleet", tc.source, isolatedPod("dst", "10.0.0.2")), time.Hour)
			op := a.load()
			user, err := db.Users.Get(ctx, a.uid)
			check(err)
			src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
			check(err)
			dst, err := db.Gateways.GetAssignment(ctx, a.to, a.uid)
			check(err)
			transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
			check(err)
			if op.Status != "succeeded" || op.CutoverCommittedAt == nil || op.RolledBack == nil || *op.RolledBack {
				t.Fatal("the committed activation did not finish", op.Status, last)
			}
			if src != nil || dst == nil || dst.State != "serving" || user.Fences.Migration != nil || user.Gateway.GatewayID != a.to || user.ActivationLease["status"] != "active" {
				t.Fatal("the user is not serving on the isolated gateway", src, dst, user.Fences.Migration, user.ActivationLease["status"])
			}
			if transfer == nil || transfer.RestoredTo != a.to || a.sends["restore@10.0.0.2"] != 1 || a.sends["restore"] != 1 {
				t.Fatal("schedules were not restored once on the target", transfer, a.sends)
			}
			a.onlyUnmountedSource(t, before, tc.source)
			a.acceptsReturn(t)
		})
	}
	t.Run("an activation to a virtual machine whose endpoint changes before the commit does not roll back", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 6, "gce-vm")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopOnAck = true
		if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the acknowledgment", err)
		}
		last := a.drive(t, d, a.move("fleet", replacement), 10*time.Minute)
		op := a.load()
		if op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != "migration checkpoint mismatch" || a.sends["resume@10.0.0.1"] != 0 {
			t.Fatal("a virtual machine target changed behavior", op.Status, last)
		}
	})
	t.Run("an activation whose isolated target pod is replaced after the commit does not roll back", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 7, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopCommit = true
		if err := a.tick(d, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the commit", err)
		}
		last := a.drive(t, d, a.move("fleet", replacement), 10*time.Minute)
		op := a.load()
		dst, err := db.Gateways.GetAssignment(ctx, a.to, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		if op.Status != "running" || last == nil || last.Error() != "migration checkpoint mismatch" || op.CutoverCommittedAt == nil || op.RolledBack != nil || dst == nil || dst.State != "serving" || src != nil || a.sends["resume@10.0.0.1"] != 0 || a.sends["unmount-"+a.to+"@10.0.0.4"] != 0 {
			t.Fatal("a committed activation rolled back", op.Status, last, a.sends)
		}
	})
	report := map[string]any{"lastError": map[string]any{"slug": "another-user", "message": "provisioning failed", "at": platformstate.ServerNowMarker}}
	for i, tc := range []struct {
		name   string
		target bool
		patch  map[string]any
	}{
		{"the shared source records another user's error", false, report},
		{"the shared source records a shutdown report", false, map[string]any{"lastPreStopFlush": map[string]any{"at": 1}}},
		{"the isolated target records an error", true, report},
	} {
		t.Run("an activation finishes when "+tc.name+" during the final transfer", func(t *testing.T) {
			a := newIsolatedActivation(t, db, 40+i, "cluster")
			endAbandonedMove(t, db, a.id)
			gateway := a.from
			if tc.target {
				gateway = a.to
			}
			a.duringFinal = func() { a.check(db.Gateways.PatchRoot(ctx, gateway, tc.patch, nil)) }
			err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2")))
			op := a.load()
			if gw, ok := a.served(); err != nil || op.Status != "succeeded" || !ok || gw != a.to || a.sends["finish-rsync-import-final"] != 1 {
				t.Fatal("the report stopped the move", err, op.Status, gw, a.sends)
			}
		})
	}
	for i, tc := range []struct {
		name   string
		target bool
		patch  map[string]any
	}{
		{"the isolated target changes its access", true, map[string]any{"builderAccess": map[string]any{"controlUiEnabled": false}}},
		{"the shared source starts draining", false, map[string]any{"desiredStatus": "draining"}},
	} {
		t.Run("an activation does not commit when "+tc.name+" during the final transfer", func(t *testing.T) {
			a := newIsolatedActivation(t, db, 50+i, "cluster")
			endAbandonedMove(t, db, a.id)
			gateway := a.from
			if tc.target {
				gateway = a.to
			}
			a.duringFinal = func() { a.check(db.Gateways.PatchRoot(ctx, gateway, tc.patch, nil)) }
			err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2")))
			op := a.load()
			src, e := db.Gateways.GetAssignment(ctx, a.from, a.uid)
			check(e)
			if err == nil || err.Error() != "migration state changed" || op.Status != "running" || op.CutoverCommittedAt != nil || src == nil || src.State != "quiescing" {
				t.Fatal("the move ignored a gateway change", err, op.Status, op.CutoverCommittedAt, src)
			}
		})
	}
}
