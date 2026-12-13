package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testSharedMoves(t *testing.T, db *platformstate.Store) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	priv := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	for i, which := range []string{"wrong-job", "preflight", "interrupted", "reclaim", "restore", "ok", "builder", "stale-builder"} {
		slug := "move-" + which
		uid := "user-" + slug
		from, to := "shared-a", "shared-b"
		epoch := i
		builder := strings.HasSuffix(which, "builder")
		if builder {
			to = "gw-" + slug
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": "lease", "generation": 1, "claimedByUid": uid}}))
		}
		agent := "octogee-" + slug + "-coach"
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
		check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
		check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", i), Schema: fmt.Sprintf("agent_fixture_%d", i), RecordedAt: 100}))
		var id string
		deps := adminapi.ServerDeps{Store: db, Now: time.Now}
		reconcile := func() {
			users, err := db.Users.ListPendingPlacement(ctx)
			check(err)
			for i := range users {
				if users[i].UID == uid {
					check(deps.ReconcileActivation(ctx, &users[i]))
					return
				}
			}
			t.Fatal("missing pending placement")
		}
		if builder {
			id = "builder-activate-" + to + "-g1"
			check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 1, "sourceGatewayId": from, "sourceAssignmentEpoch": epoch, "targetGatewayId": to, "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
			check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
			reconcile()
			reconcile()
		} else if which == "ok" {
			a, err := db.Gateways.GetAssignment(ctx, from, uid)
			check(err)
			id = testPlacementAdmission(t, db, *a, to)
		} else {
			id, err = db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
			check(err)
		}
		load := func() platformstate.OperationRecord {
			op, err := db.Journal.GetOperation(ctx, id)
			check(err)
			return *op
		}
		sends := map[string]int{}
		stale := false
		client := &surge.SurgeRuntimeClient{PrivateKey: priv, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			var body map[string]any
			check(json.NewDecoder(req.Body).Decode(&body))
			if body["migrationId"] != "mig-"+id || body["slug"] != slug {
				t.Fatal("wrong request scope")
			}
			action := strings.Split(req.URL.Path, "/")[1]
			rsp := map[string]any{"slug": slug, "migrationId": "mig-" + id}
			switch action {
			case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
				rsp["imported"] = true
				rsp["certificatePem"] = "fixture"
				rsp["port"] = 4321
				action += "-" + body["mode"].(string)
				if builder && action == "finish-rsync-import-final" {
					if body["acknowledgeBuilderHandoff"] != true || body["preserveSource"] != true || body["loadStrategy"] != "expedited" {
						t.Fatal("did not hold builder activation")
					}
					op := load()
					pod := "dst"
					if which == "stale-builder" {
						pod = "old"
					}
					rsp["builderHandoff"] = map[string]any{"uid": uid, "slug": slug, "migrationId": "mig-" + id, "sourceGatewayId": from, "gatewayId": to, "sourceEpoch": epoch, "claimStartedAt": *op.StartedAt, "targetPodUid": pod, "systemConfigCommit": strings.Repeat("a", 40), "transferAttemptId": body["transferAttemptId"]}
				}
				if which == "reclaim" && action == "prepare-rsync-import-final" {
					if sends[action] == 0 {
						rsp["migrationId"] = "expired"
					} else if body["transferAttempt"] != float64(2) {
						t.Fatal("reused prior attempt")
					}
				}
			case "abort-rsync-import":
				rsp["imported"] = false
			case "verify":
				rsp["ready"] = true
			case "unmount":
				rsp["unmounted"] = true
				action += "-" + strings.Split(req.URL.Path, "/")[2]
			case "resume":
				if builder && (body["role"] != "target" || load().CutoverCommittedAt == nil) {
					t.Fatal("builder resumed before commit")
				}
				rsp["resumed"] = true
			case "flush":
				rsp["ok"] = true
			case "quiesce":
				rsp["drained"] = true
			case "schedules":
				rsp["op"] = body["op"]
				action = body["op"].(string)
				switch action {
				case "snapshot":
					a := agent
					if which == "wrong-job" {
						a = "other-agent"
					}
					rsp["records"] = []any{map[string]any{"agentId": a, "job": map[string]any{"name": "test"}, "sourceJobId": "j"}}
					rsp["skipped"] = []any{}
				case "remove":
					rsp["removed"] = 1
					rsp["failed"] = []any{}
				case "restore":
					rsp["created"] = 1
					rsp["existing"] = 0
					rsp["failed"] = []any{}
					if which == "restore" && sends[action] == 0 {
						rsp["migrationId"] = "stale"
					}
				default:
					t.Fatal("unexpected schedule call")
				}
			default:
				t.Fatal(action)
			}
			sends[action]++
			rec := httptest.NewRecorder()
			check(json.NewEncoder(rec).Encode(rsp))
			return rec.Result(), nil
		})}
		sm := migration.SharedMove{
			Worker: migration.TransferWorker{DB: db, Recover: func(_ context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
				if which != "reclaim" || task.Status != "failed" || task.Attempt != 1 {
					return errors.New("unverified attempt")
				}
				return nil
			}, Client: client, Now: time.Now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"}, PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
			Source: surge.SurgePod{UID: "src", PodIP: "10.0.0.1"}, Target: surge.SurgePod{UID: "dst", PodIP: "10.0.0.2"},
			CheckPair: func(_ context.Context, s migration.MoveState) error {
				if which == "interrupted" && !stale && sends["verify"] == 1 {
					task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+id, "final"))
					check(err)
					if task.Status == "succeeded" {
						stale = true
						return errors.New("lost observation")
					}
				}
				return nil
			},
			Preflight: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) error {
				if which == "preflight" {
					return errors.New("unsupported catalog")
				}
				return verify(ctx)
			},
		}
		first := load()
		err = sm.Run(ctx, first)
		op := load()
		if which == "stale-builder" {
			if err == nil || op.CutoverCommittedAt != nil || sends["resume"] != 0 || sends["finish-rsync-import-final"] != 1 {
				t.Fatal("stale target not rejected", err, sends)
			}
			continue
		}
		if which != "ok" && !builder {
			if err == nil || op.Status != "running" {
				t.Fatalf("%s expected resumable interruption, got %v %+v", which, err, op)
			}
			if loops.ClassifyOrphanedOperation(op, time.Now().Add(time.Minute).UnixMilli()) != "skip" || !loops.OperationNeedsDurableRestartResume(op) {
				t.Fatal("interruption breaks move custody")
			}
			if which == "interrupted" {
				changed := sm
				changed.Target.UID = "unexpected"
				if err := changed.Run(ctx, op); err == nil {
					t.Fatal("replayed against another pod")
				}
			}
			check(sm.Run(ctx, op))
			op = load()
		} else if err != nil {
			t.Fatalf("%s: %v %+v", which, err, op)
		}
		if err := sm.Run(ctx, first); err == nil {
			t.Fatal("replayed stale claim")
		}
		attempts := 1
		if which == "reclaim" {
			attempts = 2
		}
		rollback := which == "wrong-job" || which == "preflight"
		if rollback {
			if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil || sends["resume"] != 1 || sends["unmount-"+to] != 1 || sends["prepare-rsync-import-final"] != 0 || which == "wrong-job" && sends["remove"] != 0 {
				t.Fatalf("%s rollback failed: %v %+v", which, sends, op)
			}
		} else if builder {
			if op.Status != "succeeded" || op.CutoverCommittedAt == nil || sends["verify"] != 0 || sends["resume"] != 1 || nestedMap(op.SchedulerHandoff, "builderAcknowledgment")["targetPodUid"] != "dst" || sends["unmount-"+from] != 1 {
				t.Fatal("builder handoff failed", op.Status, sends)
			}
		} else if op.Status != "succeeded" || op.CutoverCommittedAt == nil || sends["verify"] != 1 || sends["unmount-"+from] != 1 || sends["resume"] != 0 || sends["prepare-rsync-import-final"] != attempts {
			t.Fatalf("%s cutover failed: %v %+v", which, sends, op)
		}
		if builder {
			reconcile()
		}
		u, err := db.Users.Get(ctx, uid)
		check(err)
		if builder && u.ActivationLease["status"] != "active" {
			t.Fatal("activation not complete", u.ActivationLease)
		}
		owner := to
		if rollback {
			owner = from
		}
		if builder && (u.Gateway.GatewayProfile != "isolated" || u.Gateway.ControlUIEnabled == nil || !*u.Gateway.ControlUIEnabled) {
			t.Fatal("wrong builder mirror", u.Gateway)
		}
		if u.Fences.Migration != nil || u.Gateway.GatewayID != owner {
			t.Fatal("wrong final authority")
		}
		tr, err := db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
		check(err)
		if which != "wrong-job" && (tr == nil || tr.RestoredTo != owner) {
			t.Fatal("missing recovery receipt")
		}
	}
}

type controllerPodObservation struct {
	mockKubeTransport
	status  int
	uid     string
	restart int
}

func (p *controllerPodObservation) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Path != "/api/v1/namespaces/ns/pods/fleet" || req.Method != "GET" {
		return nil, errors.New("wrong pod observation")
	}
	body := fmt.Sprintf(`{"metadata":{"name":"fleet","uid":%q},"status":{"phase":"Running","containerStatuses":[{"name":"glm-controller","restartCount":%d,"state":{"running":{}}}]}}`, p.uid, p.restart)
	return &kube.HTTPResponse{Status: p.status, Body: []byte(body)}, nil
}
func TestTransferReclaimProof(t *testing.T) {
	ctx := t.Context()
	pod := &controllerPodObservation{status: 200, uid: "live", restart: 1}
	d := deploymentReconciler{namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "live"}, surge: &surge.SurgeRuntimeClient{PrivateKey: "fixture"}, k8s: kube.NewClient("ns", pod)}
	w, err := d.migrationWorker(ctx)
	if err != nil || w.RestartCount != 1 || w.Pod.Name != "fleet" {
		t.Fatalf("observation: %+v %v", w, err)
	}
	task := platformstate.MigrationTransferTask{LeasePod: &w.Pod, LeaseRestartCount: &w.RestartCount}
	for _, tc := range []struct {
		status  int
		uid     string
		restart int
		gone    bool
	}{{200, "live", 1, false}, {200, "live", 0, false}, {200, "live", 2, true}, {200, "new", 0, true}, {404, "", 0, true}, {403, "", 0, false}} {
		pod.status, pod.uid, pod.restart = tc.status, tc.uid, tc.restart
		gone, err := d.priorControllerGone(ctx, task)
		if gone != tc.gone || err != nil && tc.status != 403 {
			t.Fatalf("%+v: %v %v", tc, gone, err)
		}
	}
}
func testPlacementAdmission(t *testing.T, db *platformstate.Store, row platformstate.GatewayAssignment, target string) string {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	check(db.FleetRegistry.Patch(ctx, target, map[string]any{"heartbeat": map[string]any{"lastHeartbeatAt": now.UnixMilli(), "status": "ready"}, "kubernetes": map[string]any{"status": "ready", "observedAt": now.UnixMilli(), "totalPods": 1, "readyPods": 1}}, nil))
	check(db.Users.SetActivationLease(ctx, row.UID, map[string]any{"targetGatewayId": "gw-parked", "status": "parked", "leaseId": "parked", "generation": 9}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "client", "placementAutomationYieldedAt": now.UnixMilli()}, ""))
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: func() time.Time { return now }}).Handler()
	move := adminapi.SharedDrainMove(row, target, 7)
	api := func(id string, pair any, dry bool, status int) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"operationId": id, "slug": row.Slug, "fromGatewayId": row.GatewayID, "toGatewayId": target, "expectedTargetUsersAtMost": 7, "source": move.Source, "sharedDrain": map[string]any{"pairedTargetGatewayId": pair}})
		check(err)
		url := "/api/admin/users/" + row.UID + "/placement-migrations"
		if dry {
			url += "?dryRun=true"
		}
		req := httptest.NewRequest("POST", url, strings.NewReader(string(body)))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("placement admission %d: %s", rec.Code, rec.Body.String())
		}
		var result map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &result))
		return textField(result, "outcome")
	}
	api(move.ID, target, false, 409)
	api("stale", nil, false, 409)
	api(move.ID, nil, true, 200)
	if api(move.ID, nil, false, 200) != "created" || api(move.ID, nil, false, 200) != "already-enqueued" {
		t.Fatal("unsafe placement replay")
	}
	return move.ID
}
