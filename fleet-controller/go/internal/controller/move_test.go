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
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type returnVM struct{ warmVM }

func (g *returnVM) Suspend(ctx context.Context, zone, name string) error {
	if err := g.warmVM.Suspend(ctx, zone, name); err != nil {
		return err
	}
	return errors.New("lost suspend response")
}

func (g *returnVM) Stop(context.Context, string, string) error {
	g.events = append(g.events, "stop")
	g.state.Status = "TERMINATED"
	return errors.New("lost stop response")
}

func testSharedMoves(t *testing.T, db *platformstate.Store, legacyOnly bool) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	priv := testFleetKey(t)
	var err error
	for i, which := range []string{"wrong-job", "preflight", "failed-flush", "interrupted", "reclaim", "finished", "preempted", "restore", "ok", "builder", "stale-builder", "flush-builder", "partial", "missing", "legacy-builder", "upgrade-builder", "expired-builder", "expired-upgrade-builder", "stop-builder", "starter-builder", "lost-starter-builder"} {
		expired := strings.HasPrefix(which, "expired-")
		upgraded := strings.HasSuffix(which, "upgrade-builder")
		legacy := which == "legacy-builder" || upgraded || expired
		if legacyOnly != legacy {
			continue
		}
		slug := "move-" + which
		uid := "user-" + slug
		from, to := "shared-a", "shared-b"
		epoch := i
		builder := strings.HasSuffix(which, "builder")
		fallback := which == "stop-builder"
		starter := strings.HasSuffix(which, "starter-builder")
		returnID := fmt.Sprint(98765 + i)
		instance := "99891"
		if upgraded {
			instance = "99892"
		}
		generation := 1
		priorGateway := "gw-" + slug
		schedulerID := "original-retirement"
		if expired {
			generation = 4
			instance = fmt.Sprint(99900 + i)
			priorGateway = "gw-detached-" + slug
			schedulerID = "mig-builder-return-" + priorGateway + "-g3:scheduler:1:claim:7"
		}
		operator := which == "flush-builder"
		lease := "lease"
		if operator {
			lease = "operator-pod"
		}
		if builder {
			to = "gw-" + slug
			var live any = 1
			if operator {
				live = nil
			}
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": live, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": lease, "generation": generation, "claimedByUid": uid}}))
		}
		agent := "octogee-" + slug + "-coach"
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
		check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
		check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", i), Schema: fmt.Sprintf("agent_fixture_%d", i), RecordedAt: 100}))
		if which == "builder" {
			check(db.Workspaces.Put(ctx, map[string]any{"slug": slug, "id": slug, "ownerUid": uid, "updatedAt": int64(1)}))
			check(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": slug, "projectSlug": "app1", "ownerUid": uid, "ownerActive": true, "giteaRepoName": "app1", "provisioningState": "active", "visibility": "private", "checkoutEnabled": true, "status": "archived", "archived": true, "agent": map[string]any{"enabled": true}, "commercialLifecycleStatus": "archived", "updatedAt": int64(1)}))
			check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-proj-app1-coach", GatewayID: &from, AssignmentEpoch: &epoch, StoreID: "22222222-aaaa-bbbb-cccc-dddddddddddd", Schema: "project", RecordedAt: 100}))
		}
		var id string
		var operatorPod *prelaunchTransport
		if operator {
			// An explicit user pin and a gateway with no override resolve to the same default cell.
			check(db.Users.Patch(ctx, uid, map[string]any{"agentStoreShardId": "agent_store_01", "openclaw": map[string]any{"managedBy": "operator"}}, nil))
			id, err = db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"source": "operator-isolated-gateway", "uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
			check(err)
			operatorPod = testOperatorPrelaunch(t, db, to, priv)
		} else if builder {
			if legacy {
				type rec = map[string]any
				receipt := rec{"uid": uid, "slug": slug, "sourceGatewayId": priorGateway, "sharedGatewayId": from, "returnOperationId": "builder-return-" + priorGateway + "-g3", "migrationId": schedulerID, "homeDiskId": "102", "homeDiskSource": "fixture-source", "instanceId": "99891", "instanceName": "legacy-vm", "zone": "test-a", "cutoverCommittedAt": 9, "completedAt": 10}
				if !upgraded {
					receipt["instanceId"] = instance
				}
				disk := rec{"id": "102", "source": "fixture-source"}
				if upgraded {
					disk["bootImage"] = rec{"id": "101", "project": "project", "name": "sample", "homeId": "102", "homeAdmission": true, "operationId": "boot-" + priorGateway + "-99891-101", "sourceComputer": rec{"name": "legacy-vm", "instanceId": "99891", "gatewayId": priorGateway, "zone": "test-a"}}
					if expired {
						disk["bootImage"].(rec)["nativeSchedulerRetirement"] = maps.Clone(receipt)
					}
				}
				check(db.Users.Patch(ctx, uid, rec{"home": rec{"homeDisk": disk}}, nil))
				check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
				if expired {
					// Only the owner placement receipt survives normal journal expiry.
					check(db.Users.CreatePlacementReceipt(ctx, uid, rec{"leaseId": "previous", "generation": 3, "kind": "returned", "at": 12, "builderSlug": slug, "operationId": receipt["returnOperationId"], "gatewayId": priorGateway, "sharedGatewayId": from, "operatorTerminated": false}))
				} else {
					check(db.Journal.CreateOperation(ctx, rec{"id": receipt["returnOperationId"], "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "steps": []any{}, "completedAt": 11, "cutoverCommittedAt": 9, "inputUid": uid, "input": rec{"uid": uid, "fromGatewayId": to, "toGatewayId": from}, "schedulerHandoff": rec{"uid": uid, "slug": slug, "migrationId": receipt["migrationId"], "fromGatewayId": to, "toGatewayId": from}}))
				}
				check(db.FleetRegistry.Create(ctx, rec{"gatewayId": to, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lastError": rec{}, "lifecycle": "serving", "helm": rec{}, "heartbeat": rec{}, "vm": rec{"instanceId": instance, "instanceName": "legacy-vm", "status": "RUNNING", "zone": "test-a", "internalIp": "10.0.0.2"}, "vmInstance": rec{"ownerUid": uid, "builderSlug": slug, "replicas": 1}}))
			}
			check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": generation, "sourceGatewayId": from, "sourceAssignmentEpoch": epoch, "targetGatewayId": to, "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
			if starter {
				check(db.Gateways.PatchRoot(ctx, to, map[string]any{"allocation": map[string]any{"leaseId": lease, "generation": generation, "claimedByUid": uid, "ephemeralHomeGiB": 4}, "ephemeralWriter": map[string]any{"podUid": "dst", "podName": "pod-starter"}}, nil))
				check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": to, "runtime": "cluster", "release": 1, "createdAt": 1, "lifecycle": "serving", "heartbeat": map[string]any{}, "lastError": map[string]any{}, "helm": map[string]any{}}))
			}
			id = testQueueActivation(t, db, uid, slug, from, to, generation)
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
		if which == "ok" {
			testQueuedHandoff(t, db, load())
		}
		targetUID := "dst"
		if legacy {
			targetUID = compute.GatewayVMPodName(to, instance)
		} else if which == "builder" || fallback {
			targetUID = compute.GatewayVMPodName(to, returnID)
		}
		sends := map[string]int{}
		skipped := map[string]any{"jobId": "platform", "name": "managed", "reason": "declared job; the platform recreates it on the target"}
		partial := which == "partial" || which == "missing"
		if which == "partial" {
			skipped["reason"] = "fixture capture failure"
		}
		stale := false
		sourceReady, readyAfterFlush := true, true
		client := &surge.SurgeRuntimeClient{PrivateKey: priv, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			var body map[string]any
			check(json.NewDecoder(req.Body).Decode(&body))
			retirement := legacy && req.URL.Path == "/scheduler/"+to && body["phase"] == "retire" && body["migrationId"] == schedulerID
			if !retirement && body["migrationId"] != "mig-"+id && !strings.HasPrefix(textField(body, "migrationId"), "mig-"+id+":scheduler:") || body["slug"] != slug {
				t.Fatal("wrong request scope")
			}
			action := strings.Split(req.URL.Path, "/")[1]
			// The Shared supervisor re-reads its broker snapshot before exporting
			// an activation manifest. It must be able to converge until quiescence.
			if operator && builder && (action == "push-rsync-state" || action == "quiesce") {
				phase, fenced := "preparing", false
				if action == "quiesce" && body["stopMattermost"] == false {
					phase = "waiting"
				} else if action == "quiesce" || body["mode"] == "final" {
					phase, fenced = "transferring", true
				}
				snap, err := usersnapshot.Load(ctx, db, uid, from)
				check(err)
				user, err := db.Users.Get(ctx, uid)
				check(err)
				if snap["runtimeMutationFenced"] != fenced || snap["gatewayId"] != from || user.Fences.Migration["phase"] != phase || user.Fences.Migration["operationId"] != id {
					t.Fatalf("%s %v: expected phase %s and mutation fence %t, got %v and %v", action, body["mode"], phase, fenced, user.Fences.Migration["phase"], snap["runtimeMutationFenced"])
				}
			}
			rsp := map[string]any{"slug": slug, "migrationId": "mig-" + id}
			switch action {
			case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
				rsp["imported"] = true
				rsp["certificatePem"] = "fixture"
				rsp["port"] = 4321
				action += "-" + body["mode"].(string)
				if !builder && which == "builder" && action == "finish-rsync-import-final" {
					// The receiving Shared broker acknowledges configured agents while
					// custody still belongs to the quiescing Builder. Archived agents are
					// carried in the roster, and do not appear in this report.
					a, err := db.Gateways.GetAssignment(ctx, from, uid)
					check(err)
					if a == nil || a.State != "quiescing" || a.Epoch != epoch+1 || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != id {
						t.Fatal("missing source assignment at target report", a)
					}
					rows, err := db.AgentStores.List(ctx, uid)
					check(err)
					for _, row := range rows {
						if row.AgentID == agent {
							row.AssignmentEpoch = &a.Epoch
							check(db.AgentStores.Put(ctx, uid, row))
						}
					}
				}
				if builder && action == "finish-rsync-import-final" {
					if body["acknowledgeBuilderHandoff"] != true || body["preserveSource"] != true || body["loadStrategy"] != "expedited" {
						t.Fatal("did not hold builder activation")
					}
					if operator {
						task, e := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+id, "final"))
						check(e)
						if task == nil || task.Attempt != 1 || task.Status != "running" || task.AttemptID != body["transferAttemptId"] || (body["readBuilderHandoffOnly"] == true) != (sends[action] == 1) {
							t.Fatal("pending confirmation changed attempt or lost claim")
						}
						if sends[action] < 2 {
							rec := httptest.NewRecorder()
							if sends[action] == 0 {
								rec.WriteHeader(http.StatusConflict)
								rec.WriteString(`{"error":"builder handoff pending"}`)
							} else {
								rec.WriteHeader(http.StatusNotFound)
								rec.WriteString(`{"error":"Builder handoff acknowledgment unavailable"}`)
							}
							sends[action]++
							return rec.Result(), nil
						}
					}
					op := load()
					pod := targetUID
					if which == "stale-builder" {
						pod = "old"
					}
					rsp["builderHandoff"] = map[string]any{"uid": uid, "slug": slug, "migrationId": "mig-" + id, "sourceGatewayId": from, "gatewayId": to, "sourceEpoch": epoch, "claimStartedAt": *op.StartedAt, "targetPodUid": pod, "systemConfigCommit": strings.Repeat("a", 40), "transferAttemptId": body["transferAttemptId"]}
				}
				if which == "preempted" && action == "finish-rsync-import-final" && sends[action] == 0 {
					stale = true
					sends[action]++
					return nil, errors.New("destination preempted")
				}
				if which == "reclaim" && action == "prepare-rsync-import-final" {
					if sends[action] == 0 {
						rsp["migrationId"] = "expired"
					} else if body["transferAttempt"] != float64(2) {
						t.Fatal("reused prior attempt")
					}
				}
				if which == "finished" && action == "prepare-rsync-import-final" && sends["finish-rsync-import-final"] == 1 {
					delete(rsp, "port")
					rsp["finished"] = true
				}
			case "abort-rsync-import":
				rsp["imported"] = false
			case "source-activation-ready":
				rsp["exportable"] = sourceReady && (sends["flush"] == 0 || readyAfterFlush)
			case "scheduler":
				action = textField(body, "phase")
				rsp["operationId"], rsp["phase"], rsp["drained"], rsp["agentIds"] = body["migrationId"], action, true, []string{agent}
				switch action {
				case "stage-requester":
					rsp["stageRequesterProfileId"] = "fixture"
					rsp["agentIds"] = []string{}
				case "export":
					if body["retainNonportable"] != true || body["targetRequesterProfileId"] != "fixture" {
						t.Fatal("requester scope lost")
					}
					rsp["snapshot"] = map[string]any{"version": 1, "operationId": body["migrationId"], "agentIds": []string{agent}, "jobs": []any{}, "scratch": []any{}, "retainedJobIds": []string{"retained"}}
				case "stage":
					if nestedMap(body, "snapshot")["retainedJobIds"] == nil {
						t.Fatal("dropped nonportable scope")
					}
				case "retire", "activate":
					if fallback && action == "retire" && !builder {
						sends[action]++
						return nil, errors.New("source offline")
					}
					if legacy && sends["retire"] == 0 {
						rsp["operationId"] = "another-scheduler"
					}
					if legacy && (!retirement || sends["restore"] != 0) {
						t.Fatal("retirement before restore requires the prior scheduler identity")
					}
					if load().CutoverCommittedAt == nil {
						t.Fatal("scheduler released before commit")
					}
				default:
					t.Fatal(action)
				}
			case "verify":
				rsp["ready"] = which != "interrupted" || sends[action] != 1
				if starter {
					if (load().CutoverCommittedAt != nil) != builder || builder && sends["resume"] != 1 || sends["restore"] != 0 {
						t.Fatal("unsafe verification order", sends)
					}
					rsp["checks"] = map[string]bool{"customerDir": true, "mountMarked": true, "coachWired": !builder, "configuredBuilderOverlay": builder, "workspaceGit": builder, "gitRemote": builder}
					if builder {
						rsp["configTransferMode"] = "configured-builder-system-config"
					}
					if sends[action] == 0 {
						rsp["slug"] = "another"
					}
				}
			case "unmount":
				if which == "restore" {
					tr, err := db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
					check(err)
					if tr == nil || tr.RestoredTo != to || sends["restore"] != 2 || req.URL.Path != "/unmount/"+from {
						t.Fatal("source cleanup preceded a confirmed schedule restore", sends)
					}
				}
				if operator && !builder {
					// Cluster cleanup restarts only OpenClaw, acknowledging before Ready.
					delete(operatorPod.pod.Status, "conditions")
				}
				rsp["unmounted"] = true
				action += "-" + strings.Split(req.URL.Path, "/")[2]
			case "resume":
				if operator && body["role"] == nil {
					if req.URL.Path != "/resume/"+from || load().CutoverCommittedAt != nil {
						t.Fatal("busy drain resumed wrong gateway")
					}
					action = "resume-source"
					if builder && sends[action] == 0 {
						rsp["migrationId"] = "other"
					}
				} else if builder && (body["role"] != "target" || load().CutoverCommittedAt == nil) {
					t.Fatal("builder resumed before commit")
				}
				if which == "legacy-builder" && sends[action] == 0 {
					// The VM became active before the controller received the resume reply.
					u, err := db.Users.Get(ctx, uid)
					check(err)
					u.ActivationLease["status"] = "active"
					u.ActivationLease["activeAt"] = *load().CutoverCommittedAt + 1
					check(db.Users.SetActivationLease(ctx, uid, u.ActivationLease, platformstate.ActivationLeaseFence{Statuses: []string{"activating"}}))
					sends[action]++
					return nil, io.EOF
				}
				rsp["resumed"] = true
			case "flush":
				if which == "interrupted" {
					switch sends[action] {
					case 0, 2:
						sends[action]++
						return nil, context.DeadlineExceeded
					case 1:
						delete(rsp, "ok")
					default:
						rsp["ok"] = true
					}
					break
				}
				rsp["ok"] = which != "failed-flush" && (!operator || !builder || sends[action] >= 2)
			case "quiesce":
				rsp["drained"], rsp["runningCount"] = true, 0
				if operator {
					if req.URL.Path != "/quiesce/"+from {
						t.Fatal("wrong drain target")
					}
					if body["stopMattermost"] == false {
						if body["timeoutMs"] != float64(30000) || len(body) != 4 {
							t.Fatal("bad initial drain request", body)
						}
						if builder && sends[action] < 2 {
							rsp["drained"], rsp["runningCount"] = false, 2-2*sends[action]
						}
					} else {
						if len(body) != 2 {
							t.Fatal("bad final drain request", body)
						}
						if !builder && sends[action] == 1 {
							rsp["drained"], rsp["runningCount"] = false, 1
						}
					}
				}
			case "schedules":
				rsp["op"] = body["op"]
				action = body["op"].(string)
				switch action {
				case "snapshot":
					a := agent
					if which == "wrong-job" {
						a = "other-agent"
					}
					rsp["records"] = []any{map[string]any{"agentId": a, "job": map[string]any{"name": "test", "enabled": true}, "sourceJobId": "j"}}
					rsp["skipped"] = []any{}
					switch {
					case which == "partial" || operator && !builder:
						rsp["skipped"] = []any{skipped}
					case which == "missing":
						delete(rsp, "skipped")
					case which == "ok":
						rsp["records"], rsp["skipped"] = []any{}, []any{skipped}
					}
				case "remove":
					if ids, _ := body["jobIds"].([]any); len(ids) != 1 || ids[0] != "j" || partial {
						t.Fatal("removed uncaptured or partially snapshotted schedules")
					}
					rsp["removed"] = 1
					rsp["failed"] = []any{}
				case "restore":
					if which == "restore" && (sends["push-rsync-state-final"] != 1 || sends["finish-rsync-import-final"] != 1 || load().CutoverCommittedAt == nil || req.URL.Path != "/schedules/"+to) {
						t.Fatal("schedule restore preceded the final import and cutover", sends)
					}
					records, _ := body["records"].([]any)
					if which == "ok" {
						if records == nil || len(records) > 0 || sends["remove"] != 0 {
							t.Fatal("declared-only snapshot transferred schedules")
						}
						rsp["created"], rsp["existing"], rsp["failed"] = 0, 0, []any{}
						break
					}
					if len(records) != 1 || records[0].(map[string]any)["sourceJobId"] != "j" || nestedMap(records[0].(map[string]any), "job")["enabled"] != true {
						t.Fatal("lost original enabled schedule")
					}
					if partial {
						if req.URL.Path != "/schedules/"+from || sends["resume"] != 1 {
							t.Fatal("must restore existing job to resumed source")
						}
						rsp["created"], rsp["existing"], rsp["failed"] = 0, 1, []any{}
						break
					}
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
			if action == "flush" && rsp["ok"] == false {
				rec.WriteHeader(500)
			}
			check(json.NewEncoder(rec).Encode(rsp))
			return rec.Result(), nil
		})}
		var sawAck, sawCutover bool
		priorVM := &priorSchedulerVM{testVM: testVM{state: compute.VmDescription{ID: instance, Name: "legacy-vm", Zone: "test-a", InternalIP: "10.0.0.2", Status: "RUNNING", Metadata: map[string]string{"gateway-id": to, "octogee-owner-uid": uid}}}}
		sm := migration.SharedMove{VM: priorVM,
			Worker: migration.TransferWorker{DB: db, Recover: func(_ context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
				if which != "reclaim" && which != "finished" && which != "preempted" || task.Status != "failed" || task.Attempt != 1 {
					return errors.New("unverified attempt")
				}
				return nil
			}, Client: client, Now: time.Now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"}, PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
			Source: surge.SurgePod{UID: "src", PodIP: "10.0.0.1"}, Target: surge.SurgePod{UID: targetUID, PodIP: "10.0.0.2", Ready: which == "ok", GatewayContainerRunning: true},
			CheckPair: func(_ context.Context, s migration.MoveState) error {
				if upgraded {
					priorVM.awaitingCutover = s.Operation.SchedulerHandoff["builderAcknowledgment"] != nil && s.Operation.CutoverCommittedAt == nil
				}
				if operator && s.Operation.SchedulerHandoff["builderAcknowledgment"] != nil {
					if s.Operation.CutoverCommittedAt == nil && !sawAck {
						testNativeBuilderTarget(t, db, s)
						sawAck = true
					}
					if s.Operation.CutoverCommittedAt != nil && !sawCutover {
						testNativeBuilderTarget(t, db, s)
						sawCutover = true
					}
				}
				if which == "finished" && !stale && sends["finish-rsync-import-final"] == 1 {
					return errors.New("pod set changed during surge")
				}
				if which == "preempted" && stale {
					return errors.New("waiting for verified destination")
				}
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
					if sends["flush"] != 0 {
						t.Fatal("preflight must precede flush")
					}
					return errors.New("unsupported catalog")
				}
				return verify(ctx)
			},
		}
		if starter {
			sm.Target.Name = "pod-starter"
			sm.Target.GatewayContainerID = "gw"
			sm.Target.EdgeContainerID = "edge"
		}
		if which == "preempted" {
			target := &sm.Target
			target.Name = "pod-old"
			target.Ready = true
			target.GatewayContainerRunning = true
			target.GatewayContainerID = "old-gw"
			target.EdgeContainerID = "old-edge"
			target.ObservedGatewayImage = "reg/gw@sha256:" + strings.Repeat("1", 64)
			target.ObservedEdgeImage = "reg/edge@sha256:" + strings.Repeat("2", 64)
			sm.ProveReplacement = func(_ context.Context, state migration.MoveState, previous surge.SurgePod) error {
				if previous.UID != "dst" || state.Assignment.State != "quiescing" || state.Operation.CutoverCommittedAt != nil || state.Transfer == nil || state.Transfer.RestoredTo != "" {
					t.Fatal("replacement without retained source")
				}
				return nil
			}
		}
		var offset time.Duration
		if operator {
			sm.Worker.Now = func() time.Time { return time.Now().Add(offset) }
		}
		retryBusy := func() error {
			t.Helper()
			held := load()
			user, e := db.Users.Get(ctx, uid)
			check(e)
			a, e := db.Gateways.GetAssignment(ctx, from, uid)
			check(e)
			if !loops.OperationNeedsDurableRestartResume(held) || held.NextAttemptAt == nil || held.LastProgressAt == nil || *held.NextAttemptAt-*held.LastProgressAt != 15000 || value(held.WaitingOn) != "builder-idle" || held.CutoverCommittedAt != nil || a == nil || a.State != "serving" || user.Fences.Migration["phase"] != "waiting" || sends["snapshot"]+sends["flush"]+sends["unmount-"+to] != 0 {
				t.Fatal("busy source incorrectly transitioned", held.Status, sends)
			}
			prev := sends["quiesce"]
			check(sm.Run(ctx, held))
			if sends["quiesce"] != prev || load().Revision != held.Revision {
				t.Fatal("ignored drain backoff")
			}
			offset += 16 * time.Second
			changed := sm
			changed.Target.UID = "replaced"
			if changed.Run(ctx, held) == nil || sends["quiesce"] != prev {
				t.Fatal("retry accepted changed target")
			}
			err := sm.Run(ctx, held)
			if *load().StartedAt != *held.StartedAt || sends["prepare-rsync-import-pre"] != 1 || sends["prepare-rsync-import-keys"] != 1 {
				t.Fatal("busy retry lost claim or repeated staging")
			}
			return err
		}
		first := load()
		if which == "ok" {
			incompatible := sm
			incompatible.CheckPair = func(context.Context, migration.MoveState) error {
				return migration.CompareRuntimeProof(strings.Repeat("1", 64), strings.Repeat("2", 64))
			}
			err := incompatible.Run(ctx, first)
			a, readErr := db.Gateways.GetAssignment(ctx, from, uid)
			check(readErr)
			if !errors.Is(err, migration.ErrRuntimeDifferent) || a == nil || a.State != "serving" || load().Revision != first.Revision || len(sends) != 0 {
				t.Fatal("mismatched runtimes changed the serving source", err, sends)
			}
		}
		if operator {
			// An upgraded controller can select a pending automatic wait
			// before the prior deadline, which must not delay the next step.
			now := time.Now().Add(-4 * time.Minute).UnixMilli()
			d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }}
			for _, delay := range []int64{30000, 120000, 0} {
				check(failureErr(d.recordFailure(ctx, load(), now, errors.New(errMoveRosterMounting.Error()))))
				now += delay
			}
			selected := selectOperations([]platformstate.OperationRecord{load()}, time.Now().UnixMilli())
			if len(selected) != 1 || *load().NextAttemptAt <= time.Now().UnixMilli() {
				t.Fatal("legacy readiness wait not selected")
			}
			first = selected[0]
		}
		err = sm.Run(ctx, first)
		if starter {
			held := load()
			if err == nil || held.Status != "running" || held.CutoverCommittedAt == nil || sends["verify"] != 1 || sends["restore"] != 0 {
				t.Fatal("activation crossed wrong verification receipt", err, held.Status, sends)
			}
			// A resumed controller must never issue pre-cutover work for a
			// committed placement, even with a valid claim and endpoints.
			if which == "starter-builder" {
				steps := append([]any(nil), held.Steps...)
				last := maps.Clone(steps[len(steps)-1].(map[string]any))
				steps[len(steps)-1] = last
				for _, phase := range []string{"remove-schedules", "keys-sync-state", "retire-source-scheduler", "unmount-source", "restore-schedules"} {
					last["name"] = phase
					check(db.Journal.PatchOperation(ctx, id, map[string]any{"steps": steps}, nil))
					wrong, before := load(), maps.Clone(sends)
					e := sm.Run(ctx, wrong)
					if e == nil || load().Revision != wrong.Revision || !maps.Equal(sends, before) {
						t.Fatalf("committed activation replayed %q: %v, requests %v -> %v", phase, e, before, sends)
					}
				}
				check(db.Journal.PatchOperation(ctx, id, map[string]any{"steps": held.Steps}, nil))
				held = load()
			}
			changed := sm
			changed.Target.Name = "replacement"
			if changed.Run(ctx, held) == nil || sends["verify"] != 1 || load().Revision != held.Revision {
				t.Fatal("replacement accepted during verification")
			}
			if which == "lost-starter-builder" {
				d := deploymentReconciler{store: db, now: time.Now}
				for _, tc := range []struct {
					uid, method string
					at          int64
				}{
					{"replacement", "terminal-pod", *held.CutoverCommittedAt},
					{"dst", "terminal-pod", *held.CutoverCommittedAt - 1},
					{"dst", "compute-instance-gone", *held.CutoverCommittedAt},
					{"dst", "heartbeat-missing", *held.CutoverCommittedAt},
				} {
					check(db.Gateways.PatchRoot(ctx, to, map[string]any{"ephemeralWriter": map[string]any{"podUid": tc.uid, "podName": "pod-starter", "exclusion": map[string]any{"at": tc.at, "method": tc.method}}}, nil))
					if d.sharedMove(ctx, held) == nil || load().Revision != held.Revision {
						t.Fatal("unproven activation loss accepted", tc)
					}
				}
				check(db.Gateways.PatchRoot(ctx, to, map[string]any{"ephemeralWriter": map[string]any{"podUid": "dst", "podName": "pod-starter", "exclusion": map[string]any{"at": time.Now().UnixMilli(), "method": "terminal-pod"}}}, nil))
				check(d.sharedMove(ctx, held))
				failed := load()
				a, e := db.Gateways.GetAssignment(ctx, to, uid)
				check(e)
				tr, e := db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
				check(e)
				if failed.Status != "failed" || value(failed.Error) != adminapi.DisklessActivationExcluded || failed.RolledBack == nil || *failed.RolledBack || failed.SchedulerHandoffReleased == nil || !*failed.SchedulerHandoffReleased || failed.SchedulerHandoffReleasedAt == nil || failed.CompletedAt == nil || *failed.SchedulerHandoffReleasedAt != *failed.CompletedAt || a == nil || a.State != "serving" || a.Epoch != epoch+1 || tr == nil || tr.RestoredTo != "" || sends["restore"] != 0 {
					t.Fatal("invalid terminal writer receipt")
				}
				continue
			}
			// The node may be identified only once Kubernetes reports placement.
			check(db.Gateways.PatchRoot(ctx, to, map[string]any{"ephemeralWriter": map[string]any{"podUid": "dst", "podName": "pod-starter", "node": map[string]any{"providerId": "gce://project/zone/node", "instanceId": "123"}}}, nil))
			err = sm.Run(ctx, held)
			if nestedMap(nestedMap(nestedMap(load().Output, "disklessWriter"), "writer"), "node")["instanceId"] != "123" {
				t.Fatal("late writer node not pinned", err)
			}
		}
		if upgraded {
			held := load()
			if err == nil || held.CutoverCommittedAt != nil || priorVM.checks != 2 || sends["retire"] != 0 || sends["restore"] != 0 {
				t.Fatal("boot image drift admitted at cutover", err, priorVM.checks, sends)
			}
			err = sm.Run(ctx, held)
		}
		resumeCount := 1
		if which == "legacy-builder" {
			held := load()
			if err == nil || held.CutoverCommittedAt == nil || sends["resume"] != 1 || sends["retire"] != 0 || sends["restore"] != 0 {
				t.Fatal("lost resume reply did not stop before retirement", err, sends)
			}
			err = sm.Run(ctx, held)
			resumeCount++
		}
		if legacy {
			held := load()
			owner, e := db.Users.Get(ctx, uid)
			check(e)
			if err == nil || held.CutoverCommittedAt == nil || held.Status != "running" || sends["resume"] != resumeCount || sends["restore"] != 0 || sends["retire"] != 1 || owner.Fences.PendingNativeSchedulerRetirement["migrationId"] != schedulerID || !loops.OperationNeedsDurableRestartResume(held) {
				t.Fatal("lost custody after invalid acknowledgement", err, sends)
			}
			err = sm.Run(ctx, held)
		}
		if operator {
			if err == nil || sends["resume-source"] != 1 || load().NextAttemptAt != nil {
				t.Fatal("missing scoped source resume", err, sends)
			}
			check(sm.Run(ctx, load()))
			if sends["quiesce"] != 1 {
				t.Fatal("repeated drain before resume proof")
			}
			check(retryBusy())
			err = retryBusy()
		}
		op := load()
		if which == "flush-builder" || which == "failed-flush" {
			for attempt := 1; attempt <= 2; attempt++ {
				if err == nil || op.Status != "running" || op.StartedAt == nil || op.CutoverCommittedAt != nil || sends["remove"] != 1 || sends["flush"] != attempt || sends["prepare-rsync-import-pre"] != 1 || sends["prepare-rsync-import-final"] != 0 || sends["unmount-"+to] != 0 || sends["resume"] != 0 || sends["restore"] != 0 {
					t.Fatalf("source flush retry released target: %v %v", sends, err)
				}
				if op.SchedulerHandoffReleased == nil || *op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt != nil {
					t.Fatal("missing active scheduler handoff")
				}
				claim := *op.StartedAt
				err = sm.Run(ctx, op)
				op = load()
				if *op.StartedAt != claim {
					t.Fatal("flush retry acquired another claim")
				}
			}
			if sends["flush"] != 3 || sends["remove"] != 1 || sends["prepare-rsync-import-pre"] != 1 {
				t.Fatalf("replayed transfer or schedules: %v", sends)
			}
		}
		if which == "interrupted" {
			for n := 1; n <= 3; n++ {
				if err == nil || op.Status != "running" || op.CutoverCommittedAt != nil || sends["flush"] != n || sends["resume"] != 0 || sends["unmount-"+to] != 0 || sends["restore"] != 0 || sends["remove"] != 1 || sends["prepare-rsync-import-final"] != 0 {
					t.Fatal("uncertain flush lost custody", n, err, sends)
				}
				if n == 1 {
					t.Run("roll-under-running-move", func(t *testing.T) { testRollUnderRunningMove(t, db, op) })
				}
				err = sm.Run(ctx, op)
				if n == 3 {
					op = load()
					break
				}
				if op.Revision != load().Revision {
					t.Fatal("lost acknowledgement changed claim")
				}
			}
		}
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
			if partial {
				tr, e := db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
				check(e)
				if tr == nil || tr.RestoredTo != "" || len(tr.Records) != 1 || sends["snapshot"] != 1 || sends["flush"]+sends["remove"]+sends["restore"] != 0 {
					t.Fatal("partial schedule fence missing from rollback checkpoint", err, sends)
				}
				category := "incomplete schedule snapshot: missing skip list"
				if which == "partial" {
					category = "incomplete schedule snapshot: capture failure"
					if len(tr.Skipped) != 1 || !maps.Equal(tr.Skipped[0].(map[string]any), skipped) {
						t.Fatal("partial snapshot lost skipped jobs")
					}
				}
				if err.Error() != category || op.Steps[len(op.Steps)-2].(map[string]any)["error"] != category {
					t.Fatal("expected sanitized schedule failure", err)
				}
			}
			if which == "interrupted" {
				changed := sm
				changed.Target.UID = "unexpected"
				if err := changed.Run(ctx, op); err == nil {
					t.Fatal("replayed against another pod")
				}
				if err := sm.Run(ctx, op); err == nil || load().CutoverCommittedAt != nil || sends["verify"] != 2 {
					t.Fatal("committed a target that lost its copy before a delayed cutover", err, sends)
				}
			}
			if which == "finished" {
				task, e := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+id, "final"))
				check(e)
				if task == nil || task.Status != "failed" || sends["verify"] != 0 {
					t.Fatal("finished import was not left with a failed transfer", task, sends)
				}
				stale = true
				restarting := sm
				restarting.Source.Ready = !sm.Source.Ready
				if err := restarting.Run(ctx, op); err == nil || load().Revision != op.Revision {
					t.Fatal("changed the move while its source gateway restarted", err)
				}
			}
			if which == "preempted" {
				sm.Target.UID = "new"
				sm.Target.Name = "pod-new"
				sm.Target.PodIP = "10.0.0.3"
				sm.Target.GatewayContainerID = "new-gw"
				sm.Target.EdgeContainerID = "new-edge"
				for _, reason := range []string{"warming", "changed-release", "changed-source", "unproven"} {
					blocked := sm
					switch reason {
					case "changed-release":
						blocked.Target.ObservedGatewayImage = "reg/gw@sha256:" + strings.Repeat("3", 64)
					case "changed-source":
						blocked.Source.UID = "new-source"
					case "unproven":
						blocked.ProveReplacement = func(context.Context, migration.MoveState, surge.SurgePod) error {
							return errors.New("old pod still present")
						}
					}
					if err := blocked.Run(ctx, op); err == nil || load().Revision != op.Revision || sends["resume"] != 0 || sends["restore"] != 0 || sends["unmount-"+from] != 0 || sends["prepare-rsync-import-final"] != 1 {
						t.Fatalf("%s advanced without proof (%v)", reason, err)
					}
					stale = false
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
		if which == "reclaim" || which == "finished" || which == "preempted" {
			attempts = 2
		}
		verified := 1
		if which == "interrupted" {
			verified = 3
		}
		if which == "finished" && (sends["push-rsync-state-final"] != 1 || sends["finish-rsync-import-final"] != 1) {
			t.Fatal("repeated the copy of a finished import", sends)
		}
		if op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || op.CompletedAt == nil || *op.SchedulerHandoffReleasedAt != *op.CompletedAt {
			t.Fatal("scheduler release did not follow completion", which)
		}
		if partial && (sends["restore"] != 1 || sends["snapshot"] != 1 || sends["remove"]+sends["flush"] != 0) {
			t.Fatal("partial snapshot not restored on restart", sends)
		}
		rollback := partial || which == "wrong-job" || which == "preflight" || which == "failed-flush"
		if rollback {
			if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil || sends["resume"] != 1 || sends["unmount-"+to] != 1 || sends["prepare-rsync-import-final"] != 0 || which == "wrong-job" && sends["remove"] != 0 {
				t.Fatalf("%s rollback failed: %v %+v", which, sends, op)
			}
		} else if builder {
			wantVerify := 0
			if starter {
				wantVerify = 2
			}
			if op.Status != "succeeded" || op.CutoverCommittedAt == nil || sends["verify"] != wantVerify || sends["resume"] != resumeCount || nestedMap(op.SchedulerHandoff, "builderAcknowledgment")["targetPodUid"] != targetUID || sends["unmount-"+from] != 1 {
				t.Fatal("builder handoff failed", op.Status, sends)
			}
		} else if op.Status != "succeeded" || op.CutoverCommittedAt == nil || sends["verify"] != verified || sends["unmount-"+from] != 1 || sends["resume"] != 0 || sends["prepare-rsync-import-final"] != attempts {
			t.Fatalf("%s cutover failed: %v %+v", which, sends, op)
		}
		if which == "ok" {
			d := deploymentReconciler{store: db}
			rows, err := db.Gateways.ListAssignments(ctx, to, 0)
			check(err)
			pins := []string{slug}
			check(d.checkCompletedImports(ctx, to, targetUID, rows, pins, nil, "next-user", from))
			t.Run("builder-after-shared-drain", func(t *testing.T) {
				testBuilderAfterSharedDrain(t, db, to, targetUID, uid)
			})
			for _, bad := range []struct{ pod, uid, src string }{
				{"other-pod", "next-user", from}, {targetUID, uid, from}, {targetUID, "next-user", "other-source"},
			} {
				if d.checkCompletedImports(ctx, to, bad.pod, rows, pins, nil, bad.uid, bad.src) == nil {
					t.Fatal("invalid live import proof accepted")
				}
			}
		}
		if which == "ok" && (!strings.Contains(textField(op.SchedulerHandoff, "migrationId"), ":scheduler:2:claim:") || op.FirstStartedAt == nil || *op.FirstStartedAt != 101) {
			t.Fatal("lost queued claim history")
		}
		if which == "preflight" {
			testRestoredHandoff(t, db, op, epoch)
		}
		if legacy {
			after, err := db.Users.Get(ctx, uid)
			check(err)
			if after.Fences.PendingNativeSchedulerRetirement != nil || sends["retire"] != 2 || op.Output["retiredSchedulerMigrationId"] != schedulerID {
				t.Fatal("scheduler not settled")
			}
		}
		if builder && !operator && which != "legacy-builder" {
			testPlacementVerb(t, db, uid, "activation-lease/advance", fmt.Sprintf(`{"leaseId":"lease","generation":%d,"fromStatus":"activating","toStatus":"active"}`, generation))
		}
		u, err := db.Users.Get(ctx, uid)
		check(err)
		if builder && !operator && u.ActivationLease["status"] != "active" {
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
		if which == "finished" {
			check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.leave-gateway"}, func(tx *platformstate.Store) error {
				if err := tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": platformstate.Clear}}, nil); err != nil {
					return err
				}
				return tx.Gateways.DeleteAssignment(ctx, to, uid, nil)
			}))
		}
		if builder {
			rows, err := db.AgentStores.List(ctx, uid)
			check(err)
			want := 1
			if which == "builder" {
				want = 2
			}
			if len(rows) != want {
				t.Fatalf("activation lost anchors: %+v", rows)
			}
			for _, row := range rows {
				if row.GatewayID == nil || *row.GatewayID != to || row.Generation == nil || *row.Generation != generation || row.AssignmentEpoch != nil {
					t.Fatalf("isolated broker cannot read activated anchor: %+v", row)
				}
				// Simulate an older deployment that retained the prior shared binding for a dormant project.
				if row.Schema == "project" {
					row.GatewayID = &from
					row.AssignmentEpoch = &epoch
					row.Generation = nil
					check(db.AgentStores.Put(ctx, uid, row))
				}
			}
			for j, row := range []platformstate.AgentStoreRecord{{Kind: "gateway-state"}, {Kind: "auxiliary", Family: "workboard"}, {Kind: "agent", AgentID: "octogee-unmatched-route"}} {
				row.GatewayID, row.Generation = &to, &generation
				row.StoreID = fmt.Sprintf("33333333-aaaa-bbbb-cccc-%012d", i*10+j)
				row.Schema = fmt.Sprintf("retained_%d_%d", i, j)
				row.RecordedAt = 101
				check(db.AgentStores.Put(ctx, uid, row))
			}
		}
		if operator {
			if !sawAck || !sawCutover || sends["finish-rsync-import-final"] != 3 || sends["push-rsync-state-final"] != 1 {
				t.Fatal("missing native builder handoff observations")
			}
			t.Run("resume-owned-home", func(t *testing.T) { testOwnedPodResume(t, db, to, operatorPod.pod) })
			builder = false
			from, to = to, "shared-pod"
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
			check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": to, "release": 1, "lastError": map[string]any{}, "runtime": "cluster", "createdAt": 1, "lifecycle": "serving", "helm": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": time.Now().UnixMilli()}}))
			id, err = db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "origin": "operator", "createdAt": 101, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
			check(err)
			sm.Source, sm.Target = sm.Target, sm.Source
			probe := &deploymentReconciler{namespace: "ns", store: db, k8s: kube.NewClient("ns", operatorPod)}
			operatorPod.pod.Status["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
			sm.Source, err = probe.movePod(ctx, from)
			check(err)
			t.Run("return-after-activation", func(t *testing.T) {
				testPreviousBuilderReceipt(t, db, load(), op, sm.Source)
			})
			t.Run("return-pins", func(t *testing.T) { testMoveImportPin(t, db, load(), sm.Source) })
			sm.CheckPair = func(ctx context.Context, s migration.MoveState) error {
				if sends["unmount-"+from] > 0 {
					beforeAck := s
					beforeAck.UnmountedSourcePodUID = ""
					if probe.checkReturningPod(ctx, beforeAck, sm.Source) == nil {
						t.Fatal("unready source allowed before acknowledgement")
					}
					stale := sm.Source
					stale.GatewayContainerID = "replacement"
					if probe.checkReturningPod(ctx, s, stale) == nil {
						t.Fatal("unmount acknowledged for a replacement container")
					}
					stale = sm.Source
					stale.UID = "replacement"
					if probe.checkReturningPod(ctx, s, stale) == nil {
						t.Fatal("unmount acknowledged for a replacement pod")
					}
				}
				return probe.checkReturningPod(ctx, s, sm.Source)
			}
			sends = map[string]int{}
			check(sm.Run(ctx, load()))
			check(retryBusy())
			if sends["resume-source"] != 1 || sends["quiesce"] != 4 {
				t.Fatal("return did not repeat both drains", sends)
			}
			tr, err := db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
			check(err)
			a, err := db.Gateways.GetAssignment(ctx, to, uid)
			check(err)
			if load().Status != "succeeded" || a == nil || a.Epoch != epoch+2 || tr == nil || tr.NativeExport != nil || tr.RestoredTo != to || sends["verify"] != 1 || sends["prepare-rsync-import-pre"] != 1 || sends["unmount-"+from] != 1 || sends["retire"] != 0 {
				t.Fatal("cluster return incomplete", sends, tr, a)
			}
			if len(tr.Skipped) != 1 || !maps.Equal(tr.Skipped[0].(map[string]any), skipped) || sends["remove"] != 1 || sends["restore"] != 1 {
				t.Fatal("missing durable declaration skip audit or lost movable job", sends)
			}
			t.Run("repeat-pins", func(t *testing.T) {
				repeat, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 102, "createdBy": "fixture", "inputUid": uid, "gatewayId": from, "input": map[string]any{"source": "operator-isolated-gateway", "uid": uid, "userSlug": slug, "fromGatewayId": to, "toGatewayId": from}, "steps": []any{}})
				check(err)
				defer func() { check(db.Journal.DeleteOperation(ctx, repeat)) }()
				next, err := db.Journal.GetOperation(ctx, repeat)
				check(err)
				shared := sm.Target
				shared.Image = "registry/octogee-gateway:aaaaaaa"
				shared.Ready, shared.GatewayContainerRunning = true, true
				testMoveImportPin(t, db, *next, shared)
			})
			t.Run("departed-owner", func(t *testing.T) { testDepartedOwner(t, db, *a, from, id) })
			t.Run("retire-pod", func(t *testing.T) { testRetireAfterReturn(t, db, from) })
		}
		if starter {
			builder = false
			from, to = to, "shared-starter"
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
			now := time.Now().UnixMilli()
			check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": to, "release": 1, "lastError": map[string]any{}, "runtime": "cluster", "createdAt": 1, "lifecycle": "serving", "helm": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now}, "kubernetes": map[string]any{"status": "ready", "observedAt": now, "totalPods": 1, "readyPods": 1}}))
			id = "builder-return-" + from + "-g1"
			sends = map[string]int{}
			next := u.ActivationLease
			next["returnRequestedAt"] = time.Now().UnixMilli()
			check(db.Users.SetActivationLease(ctx, uid, next, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
			testPlacementVerb(t, db, uid, "activation-lease/advance", `{"leaseId":"lease","generation":1,"fromStatus":"active","toStatus":"returning"}`)
			createGuestRelease(t, db, from)
			createGuestRelease(t, db, to)
			testPlacementVerb(t, db, uid, "placement-migrations", fmt.Sprintf(`{"operationId":%q,"slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":0,"source":"builder-activation-lease"}`, id, slug, from, to))
			sm.Source, sm.Target = sm.Target, sm.Source
			sm.Source.Ready = true
			testRolledBackStarterRetry(t, db, sm, load)
			sends = map[string]int{}
			// Exercise the production store-authority checks on both sides of the
			// source flush. Neither can require the later target verification.
			probe := deploymentReconciler{store: db, now: sm.Worker.Now, env: map[string]string{
				"OPENCLAW_AGENT_STORE_ADMIN_DSN":  "postgres://fixture/store",
				"OPENCLAW_AGENT_STORE_CLIENT_DSN": "postgres://fixture/store",
			}}
			checkHandoff := func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) error {
				check(verify(ctx))
				_, _, err := probe.resolveHandoff(ctx, in, storeTransfer)
				check(err)
				state, err := migration.ReadStoreHandoff(ctx, db, in, probe.now().UnixMilli(), false)
				check(err)
				if _, _, err = migration.PlanSharedCutover(state, probe.now().UnixMilli()); err == nil {
					t.Fatal("unverified Starter return allowed to cut over")
				}
				abort := errors.New("rollback replaced writer")
				err = db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
					writer := maps.Clone(state.Source.EphemeralWriter)
					writer["podUid"] = "replaced"
					if err := tx.Gateways.PatchRoot(ctx, in.From, map[string]any{"ephemeralWriter": writer}, nil); err != nil {
						return err
					}
					if _, err := migration.ReadStoreHandoff(ctx, tx, in, probe.now().UnixMilli(), false); err == nil {
						t.Fatal("store handoff accepted a replacement writer")
					}
					return abort
				})
				if !errors.Is(err, abort) {
					t.Fatal(err)
				}
				return nil
			}
			sm.Preflight = checkHandoff
			sm.Worker.PrepareStores = func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, checkHandoff(ctx, in, verify)
			}
			if e := sm.Run(ctx, load()); e == nil || load().CutoverCommittedAt != nil || sends["verify"] != 1 || sends["restore"] != 0 {
				t.Fatal("return crossed wrong verification receipt", e, sends)
			}
			check(sm.Run(ctx, load()))
			a, e := db.Gateways.GetAssignment(ctx, to, uid)
			check(e)
			done := load()
			if done.Status != "succeeded" || done.CutoverCommittedAt == nil || a == nil || a.Epoch != epoch+2 || sends["verify"] != 2 || sends["unmount-"+from] != 1 || sends["restore"] != 1 || sends["finish-rsync-import-final"] != 1 {
				t.Fatal("incomplete Starter return", sends)
			}
			check(db.FleetRegistry.Patch(ctx, from, map[string]any{"heartbeat": map[string]any{"lastHeartbeatAt": *done.CompletedAt + 1, "status": "ready", "mountedCustomers": []any{}, "migratingIn": []any{}}}, nil))
			body := fmt.Sprintf(`{"ownerUid":%q,"generation":1,"leaseId":"lease","reason":"builder-returned","authoritativeGatewayId":%q,"telemetryFenceOperationId":%q,"telemetryFenceStatus":"succeeded"}`, uid, to, id)
			req := httptest.NewRequest("POST", "/api/admin/isolated-gateways/"+from+"/retire-owned", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Internal-Service-Key", "fixture")
			rec := httptest.NewRecorder()
			adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: time.Now}).Handler().ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatal("real return proof rejected", rec.Code, rec.Body.String())
			}
		}
		if which == "builder" || fallback {
			expectedRows := 5
			expectedStatus := "SUSPENDED"
			if fallback {
				expectedStatus = "TERMINATED"
				expectedRows = 4
			}
			builder = false
			from, to = to, "shared-b"
			id = "builder-return-" + from + "-g1"
			sends = map[string]int{}
			vm := map[string]any{"startedAt": 1, "instanceId": returnID, "zone": "zone", "instanceName": "fixture", "internalIp": "10.0.0.2", "status": "RUNNING"}
			check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": from, "release": 1, "lastError": map[string]any{}, "runtime": "gce-vm", "createdAt": 1, "lifecycle": "serving", "helm": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": time.Now().UnixMilli()}, "vm": vm, "vmInstance": map[string]any{"ownerUid": uid, "builderSlug": slug, "replicas": 1}}))
			req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/migrate?dryRun=true", strings.NewReader(`{"to":"shared-b"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Internal-Service-Key", "fixture")
			rec := httptest.NewRecorder()
			adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: time.Now}).Handler().ServeHTTP(rec, req)
			if rec.Code != 409 {
				t.Fatal("operator bypassed active lease", rec.Code, rec.Body.String())
			}
			next := u.ActivationLease
			next["returnRequestedAt"] = time.Now().UnixMilli()
			check(db.Users.SetActivationLease(ctx, uid, next, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
			testPlacementVerb(t, db, uid, "activation-lease/advance", `{"leaseId":"lease","generation":1,"fromStatus":"active","toStatus":"returning"}`)
			shared, err := db.Gateways.ListAssignments(ctx, to, 0)
			check(err)
			createGuestRelease(t, db, from)
			createGuestRelease(t, db, to)
			testPlacementVerb(t, db, uid, "placement-migrations", fmt.Sprintf(`{"operationId":%q,"slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":%d,"source":"builder-activation-lease"}`, id, slug, from, to, len(shared)))
			sm.Source, sm.Target = sm.Target, sm.Source
			sm.Source.UID = compute.GatewayVMPodName(from, returnID)
			sm.Source.Name = sm.Source.UID
			t.Run("vm-return-after-activation", func(t *testing.T) {
				running := sm.Source
				running.GatewayContainerRunning, running.Ready, running.Image = true, true, "registry/octogee-gateway-builder:aaaaaaa"
				testPreviousBuilderReceipt(t, db, load(), op, running)
			})
			disk := map[string]any{"id": "88", "source": "projects/project/zones/zone/disks/home"}
			check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": disk}}, nil))
			guest := &returnVM{warmVM{testVM: testVM{state: compute.VmDescription{ID: returnID, Name: "fixture", Zone: "zone", Status: "RUNNING", InternalIP: "10.0.0.2", Metadata: map[string]string{"gateway-id": from, "octogee-owner-uid": uid}}}, disks: compute.GuestDisks{Home: disk, BootImageID: "21", BootDiskID: "22"}}}
			d := deploymentReconciler{store: db, vm: guest, now: time.Now}
			parked := false
			sm.Park = func(ctx context.Context, s migration.MoveState, stop *compute.GuestDisks, check func(context.Context) error) error {
				if s.Operation.CutoverCommittedAt == nil ||
					!fallback && (sends["activate"] != 1 || sends["retire"] != 1 || sends["unmount-"+from] != 1) ||
					fallback && (sends["activate"] != 0 || sends["retire"] != 2 || sends["unmount-"+from] != 0) {
					t.Fatal("misordered parking", sends)
				}
				if err := d.parkReturnedVM(ctx, s, stop, check); err != nil {
					return err
				}
				parked = guest.state.Status == expectedStatus
				return nil
			}
			rows, err := db.AgentStores.List(ctx, uid)
			check(err)
			if len(rows) != expectedRows {
				t.Fatal(rows)
			}
			for _, row := range rows {
				if row.AgentID == agent {
					stale := 2
					row.Generation = &stale
					check(db.AgentStores.Put(ctx, uid, row))
					if err = sm.Run(ctx, load()); err == nil || load().Status != "pending" || len(sends) != 0 {
						t.Fatal("stale allocation permitted", err, sends)
					}
					current := 1
					row.Generation = &current
					check(db.AgentStores.Put(ctx, uid, row))
				}
			}
			if which == "builder" {
				// A failed initial export must leave the source free to reconcile.
				sourceReady = false
				pending := load()
				err = sm.Run(ctx, pending)
				assignment, e := db.Gateways.GetAssignment(ctx, from, uid)
				check(e)
				owner, e := db.Users.Get(ctx, uid)
				check(e)
				if err == nil || load().Revision != pending.Revision || assignment == nil || assignment.State != "serving" || assignment.Epoch != epoch+1 ||
					owner.Fences.Migration != nil || len(sends) != 1 || sends["source-activation-ready"] != 1 {
					t.Fatal("unready source was claimed or quiesced", err, sends)
				}

				// Exportability can change while draining. Stop before final sync,
				// keep the staged scheduler and retry the same claim after repair.
				sourceReady, readyAfterFlush = true, false
				err = sm.Run(ctx, load())
				held := load()
				assignment, e = db.Gateways.GetAssignment(ctx, from, uid)
				check(e)
				if err == nil || held.Status != "running" || held.CutoverCommittedAt != nil || assignment == nil || assignment.State != "quiescing" ||
					sends["source-activation-ready"] != 3 || sends["flush"] != 1 || sends["prepare-rsync-import-final"] != 0 || sends["stage"] != 1 {
					t.Fatal("lost post-flush readiness fence", err, sends)
				}
				readyAfterFlush = true
				check(sm.Run(ctx, held))
				if sends["source-activation-ready"] != 4 || sends["stage"] != 1 || load().SchedulerHandoff["migrationId"] != held.SchedulerHandoff["migrationId"] {
					t.Fatal("retry replaced the original scheduler handoff", sends)
				}
			} else {
				check(sm.Run(ctx, load()))
			}
			rows, err = db.AgentStores.List(ctx, uid)
			check(err)
			if len(rows) != expectedRows {
				t.Fatal(rows)
			}
			for _, row := range rows {
				if row.AgentID == agent || row.Schema == "project" {
					if row.GatewayID == nil || *row.GatewayID != to || row.AssignmentEpoch == nil || *row.AssignmentEpoch != epoch+2 {
						t.Fatal("Shared broker lost user anchor", row)
					}
				} else if row.GatewayID == nil || *row.GatewayID != from || row.Generation == nil || *row.Generation != 1 || row.AssignmentEpoch != nil {
					t.Fatal("gateway-local store moved", row)
				}
			}
			op := load()
			rt, err := db.FleetRegistry.Get(ctx, from)
			check(err)
			at := number(rt.VMHome["checkpointRequestedAt"])
			if op.Status != "running" || op.CutoverCommittedAt == nil || at <= 0 || rt.VMHome["returnOperationId"] != id || parked || sends["verify"] != 0 {
				t.Fatal("checkpoint not held", op.Status, sends, rt.VMHome)
			}
			check(d.releaseNativeHold(ctx, *rt))
			still, err := db.FleetRegistry.Get(ctx, from)
			check(err)
			if still.Revision != rt.Revision {
				t.Fatal("live hold was released")
			}
			// After cutover the agent intentionally freezes its native writers.
			// The gateway cannot answer readiness until its request is cleared.
			frozen := map[string]any{"instanceId": returnID, "ready": false, "bundleVersion": "unavailable", "observedAt": at + 1, "freeBytes": int64(3 << 30), "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("d", 32)}
			check(db.FleetRegistry.Patch(ctx, from, map[string]any{"vmBootRecovery": frozen}, nil))
			check(sm.Run(ctx, load()))
			if sends["retire"] != 0 || parked {
				t.Fatal("source released before ACK")
			}
			for _, instance := range []string{"124", returnID} {
				rt.VMHome["checkpointAcknowledgedAt"] = at
				rt.VMHome["lastCheckpoint"] = map[string]any{"completedAt": at, "instanceId": instance}
				check(db.FleetRegistry.Patch(ctx, from, map[string]any{"vmHome": rt.VMHome}, nil))
				parkErr := sm.Run(ctx, load())
				if instance != returnID || fallback {
					check(parkErr)
				}
				if instance == returnID && fallback {
					held := load()
					if held.NextAttemptAt == nil || sends["retire"] != 1 || len(guest.events) != 0 || sends["activate"] != 0 {
						t.Fatal("one transient cleanup failure stopped the source", sends, guest.events)
					}
					check(sm.Run(ctx, held))
					sm.Worker.Now = func() time.Time { return time.UnixMilli(*held.NextAttemptAt + 1) }
					guest.disks.Home = map[string]any{"id": "87", "source": disk["source"]}
					if err := sm.Run(ctx, load()); err == nil || len(guest.events) != 0 || sends["activate"] != 0 {
						t.Fatal("parked changed home", err, sends, guest.events)
					}
					changed := maps.Clone(guest.disks.Home)
					check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": changed}}, nil))
					if err := sm.Run(ctx, load()); err == nil || len(guest.events) != 0 || sends["activate"] != 0 {
						t.Fatal("lost original home during retry")
					}
					check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": disk}}, nil))
					guest.disks.Home = disk
					parkErr = sm.Run(ctx, load())
				}
				if instance == returnID {
					expectedActivate := 1
					if fallback {
						expectedActivate = 0
					}
					if parkErr == nil || guest.state.Status != expectedStatus || sends["activate"] != expectedActivate {
						t.Fatal("unexpected activation state around park", parkErr, sends)
					}
					// The observer wins the race with the park transaction. Its
					// observation alone must neither wake nor transfer custody.
					root, e := db.Gateways.GetRoot(ctx, from)
					check(e)
					check(d.recordVM(ctx, *root, &guest.state, "observe"))
					live, e := db.FleetRegistry.Get(ctx, from)
					check(e)
					held := load()
					if live.VM["status"] != expectedStatus || live.VM["stopReason"] != nil || number(live.VMInstance["replicas"]) != 1 ||
						held.Output["nativeSourcePark"] != nil || !vmhealth.SuspendedCheckpointBlocked(live) || vmhealth.ReturnParkMatches(live, &held, u) {
						t.Fatal("uncommitted park became authoritative")
					}
					check(sm.Run(ctx, held))
					if len(guest.events) != 1 || load().ID != held.ID {
						t.Fatal("repeated VM power change or replaced operation")
					}
				}
				if parked != (instance == returnID) {
					t.Fatal("checkpoint accepted wrong instance")
				}
			}

			testPlacementVerb(t, db, uid, "activation-lease/complete", fmt.Sprintf(`{"leaseId":"lease","generation":1,"targetGatewayId":%q,"parked":true}`, from))
			u, err = db.Users.Get(ctx, uid)
			check(err)
			rt, err = db.FleetRegistry.Get(ctx, from)
			check(err)
			if load().Status != "succeeded" || u.Gateway.GatewayID != to || u.ActivationLease["status"] != "parked" || rt.VMHome["checkpointRequestedAt"] != nil || rt.VM["status"] != expectedStatus || sends["activate"] != 1 || sends["verify"] != 1 || sends["finish-rsync-import-final"] != 1 {
				t.Fatal("native return incomplete", load().Status, sends, u.ActivationLease, rt.VMHome)
			}
			if fallback {
				confirmed, err := adminapi.ConfirmedSchedulerRetirement(ctx, db, *u)
				check(err)
				if len(guest.events) != 1 || guest.events[0] != "stop" || nestedMap(load().Output, "nativeSourcePark")["parked"] != "stopped" || u.Fences.PendingNativeSchedulerRetirement == nil || !confirmed {
					t.Fatal("missing stop or retirement custody", guest.events)
				}
				continue
			}
			rt.VMHome["returnOperationId"] = id
			rt.VMHome["checkpointRequestedAt"] = at
			rt.VMHome["parkRequestedAt"] = at
			check(db.FleetRegistry.Patch(ctx, from, map[string]any{"vmHome": rt.VMHome}, nil))
			held, err := db.FleetRegistry.Get(ctx, from)
			check(err)
			guest.state.Status = "RUNNING"
			if d.releaseNativeHold(ctx, *held) == nil {
				t.Fatal("running VM released")
			}
			guest.state.Status, guest.state.ID = "SUSPENDED", "12345"
			if d.releaseNativeHold(ctx, *held) == nil {
				t.Fatal("replacement VM released")
			}
			guest.state.ID = returnID
			check(d.releaseNativeHolds(ctx))
			check(d.releaseNativeHold(ctx, *held))
			released, err := db.FleetRegistry.Get(ctx, from)
			check(err)
			journal, err := db.Journal.GetOperation(ctx, "native-return-hold-release-"+from+"-"+id)
			check(err)
			if released.VMHome["returnOperationId"] != nil || released.VMHome["parkRequestedAt"] != nil || released.VMHome["checkpointRequestedAt"] != nil || released.VMHome["lastCheckpoint"] == nil || journal == nil || journal.Status != "succeeded" || journal.ExpireAt == nil || journal.Input["returnOperationStatus"] != "succeeded" {
				t.Fatal("incomplete hold release", released.VMHome, journal)
			}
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

func testFleetKey(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
}

// Exercise both pending transitions immediately after successful cutover.
// The target retains its import marker on disk into the next move.
func testMoveImportPin(t *testing.T, db *platformstate.Store, op platformstate.OperationRecord, pod surge.SurgePod) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	state, err := migration.ReadMove(ctx, db, op)
	check(err)
	id, slug := state.Request.From, state.Request.Slug
	gate := signedResumeGate(t, id, slug, pod.UID, "aaaaaaa", 1)
	d := deploymentReconciler{store: db, surge: gate.client}
	gate.ready = true
	check(d.checkMoveRoster(ctx, id, pod, &state))
	refuse := func(s *migration.MoveState) {
		t.Helper()
		if d.checkMoveRoster(ctx, id, pod, s) == nil {
			t.Fatal("accepted ambiguous source marker")
		}
	}
	gate.terminal = completedResume(id, slug, pod.UID)
	refuse(nil)
	if state.Source.GatewayClass == "isolated" {
		for key, bad := range map[string]any{"slug": "other", "migrationId": "mig-old", "targetPodUid": "old", "completionStarted": false, "processHeld": true} {
			gate.terminal[key] = bad
			refuse(&state)
			delete(gate.terminal, key)
			refuse(&state)
			gate.terminal = completedResume(id, slug, pod.UID)
		}
		gate.generation = 2
		refuse(&state)
		gate.generation = 1
		check(d.checkMoveRoster(ctx, id, pod, &state))
	} else {
		refuse(&state)
		gate.terminal = nil
	}
	for _, pins := range [][]string{{"other"}, {slug, slug}, {slug, "other"}} {
		gate.pins = pins
		refuse(&state)
	}
	gate.pins = []string{slug}
	refuse(nil)
	gate.ready = false
	refuse(&state)
	gate.ready = true
	gate.reportUID = "old-pod"
	refuse(&state)
	gate.reportUID = pod.UID
	stale := state
	stale.Assignment.Revision = "stale"
	refuse(&stale)
	other, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 105, "createdBy": "fixture", "inputUid": state.Request.UID, "input": map[string]any{"uid": state.Request.UID, "fromGatewayId": id, "toGatewayId": "other"}, "steps": []any{}})
	check(err)
	refuse(&state)
	check(db.Journal.DeleteOperation(ctx, other))
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"lastError": map[string]any{"slug": "another-user", "message": "provisioning failed", "at": platformstate.ServerNowMarker}}, nil))
	check(d.checkMoveRoster(ctx, id, pod, &state))
}

// Native finish releases the process before returning the transfer receipt.
// The ensuing claim revision must verify the same terminal on both sides
// of the ownership transaction. It cannot borrow a restart receipt.
func testNativeBuilderTarget(t *testing.T, db *platformstate.Store, s migration.MoveState) {
	t.Helper()
	ctx := t.Context()
	in := s.Request
	pod := surge.SurgePod{UID: "dst", PodIP: "10.0.0.2", GatewayContainerRunning: true}
	gate := signedResumeGate(t, in.To, in.Slug, pod.UID, "aaaaaaa", 1)
	gate.ready = true
	gate.terminal = completedResume(in.To, in.Slug, pod.UID)
	d := deploymentReconciler{store: db, surge: gate.client}
	refuse := func(input migration.MoveState) {
		t.Helper()
		if _, err := d.readBuilderTargetHealth(ctx, pod, input); err == nil {
			t.Fatal("accepted unverified builder terminal")
		}
	}
	refuse(s)
	gate.terminal["migrationId"] = in.MigrationID
	pending := s
	pending.Operation.SchedulerHandoff = nil
	refuse(pending)
	stale := s
	stale.Request.BuilderLease = "other"
	refuse(stale)
	gate.generation = 2
	refuse(s)
	gate.generation = 1
	if err := db.Gateways.PatchRoot(ctx, in.To, map[string]any{"lastError": map[string]any{"slug": "another-user", "message": "provisioning failed", "at": platformstate.ServerNowMarker}}, nil); err != nil {
		t.Fatal(err)
	}
	h, err := d.readBuilderTargetHealth(ctx, pod, s)
	if err != nil || h.TerminalTarget == nil || *h.TerminalTarget != in.MigrationID || h.Status != "ready" {
		t.Fatalf("terminal rejected after builder ACK: %v", err)
	}
}

// A direct return can still see the completed activation receipt. The
// original delivery cannot be inherited by a later pod or attempt.
func testPreviousBuilderReceipt(t *testing.T, db *platformstate.Store, returning, activation platformstate.OperationRecord, pod surge.SurgePod) {
	ctx := t.Context()
	state, err := migration.ReadMove(ctx, db, returning)
	if err != nil {
		t.Fatal(err)
	}
	id, slug := state.Request.From, state.Request.Slug
	check := func(expect bool, observed string, receipt string) {
		t.Helper()
		pod.UID = observed
		gate := signedResumeGate(t, id, slug, observed, "aaaaaaa", 1)
		gate.terminal = completedResume(id, slug, observed)
		gate.terminal["migrationId"] = receipt
		gate.ready = true
		d := deploymentReconciler{store: db, surge: gate.client}
		if err := d.checkMoveRoster(ctx, id, pod, &state); (err == nil) != expect {
			t.Fatalf("expected return eligibility %t, got %v", expect, err)
		}
	}
	previous := "mig-" + activation.ID
	original := textField(activation.Output, "targetPodUid")
	check(false, "replacement", previous)
	check(false, original, "mig-"+returning.ID)
	check(true, original, previous)
	task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(previous, "final"))
	if err != nil || task == nil {
		t.Fatal("missing completed activation attempt", err)
	}
	saved := *task
	task.AttemptID = "58ae9041-cbb7-4fba-a7fd-b633dd956123"
	if err := db.MigrationTasks.Claim(ctx, *task, task.Revision, false); err != nil {
		t.Fatal(err)
	}
	check(false, original, previous)
	updated, err := db.MigrationTasks.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MigrationTasks.Claim(ctx, saved, updated.Revision, false); err != nil {
		t.Fatal(err)
	}
}

type priorSchedulerVM struct {
	testVM
	awaitingCutover bool
	checks          int
}

func (v *priorSchedulerVM) ReadImage(context.Context, string, string) (*compute.BootImageConfig, error) {
	image := &compute.BootImageConfig{Image: "sample", ID: "101", Status: "READY", HomeAdmission: true}
	if v.awaitingCutover {
		v.checks++
		if v.checks == 2 {
			image.ID = "different"
		}
	}
	return image, nil
}

func (*priorSchedulerVM) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return compute.GuestDisks{BootImageName: "sample", BootImageID: "101", Home: map[string]any{"id": "102", "source": "fixture-source"}}, nil
}
func (*priorSchedulerVM) VerifyBootReplacement(context.Context, compute.BootReplacementWindow) (bool, error) {
	return false, errors.New("unexpected boot replacement")
}

func testQueueActivation(t *testing.T, db *platformstate.Store, uid, slug, from, target string, generation int) string {
	t.Helper()
	id := fmt.Sprintf("builder-activate-%s-g%d", target, generation)
	testPlacementVerb(t, db, uid, "placement-migrations", fmt.Sprintf(`{"operationId":%q,"slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":0,"source":"builder-activation-lease"}`, id, slug, from, target))
	testPlacementVerb(t, db, uid, "activation-lease/advance", fmt.Sprintf(`{"leaseId":"lease","generation":%d,"fromStatus":"provisioning","toStatus":"activating"}`, generation))
	return id
}

func testPlacementVerb(t *testing.T, db *platformstate.Store, uid, path, body string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/"+path, strings.NewReader(body))
	req.Header.Set("X-Internal-Service-Key", "fixture")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: time.Now}).Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%s %d: %s", path, rec.Code, rec.Body.String())
	}
}

func TestPostgresBusyResumeReleasesUnjournaledSnapshot(t *testing.T) {
	db, closeStore := openWakeTestStore(t)
	t.Cleanup(closeStore)
	from, to := "shared-a", "shared-b"
	seedSharedGateways(t, db, from, to)
	a := newMoveBetween(t, db, 1, from, to)
	target := isolatedPod("dst", "10.0.0.2")
	var snapshots []string
	var released string
	a.client.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/resume/"+from || req.URL.Path == "/schedules/"+from {
			var body map[string]any
			copy, err := req.GetBody()
			a.check(err)
			defer copy.Close()
			a.check(json.NewDecoder(copy).Decode(&body))
			if body["migrationId"] != "mig-"+a.id || body["slug"] != a.slug {
				t.Fatal("unexpected source scope", body)
			}
			if body["op"] == "snapshot" {
				snapshots = append(snapshots, fmt.Sprint(body["schedulerMigrationId"]))
			} else if req.URL.Path == "/resume/"+from {
				released, _ = body["releaseScheduleFence"].(string)
			}
		}
		return a.serve(req)
	})
	first := a.move("first", target)
	first.CheckPair = func(context.Context, migration.MoveState) error {
		if len(snapshots) != 0 {
			return errStopMove // lost the worker before the snapshot write
		}
		return nil
	}
	if err := first.Run(t.Context(), a.load()); !errors.Is(err, errStopMove) {
		t.Fatalf("expected interruption after snapshot: %v", err)
	}
	op := a.load()
	claim, _ := op.SchedulerHandoff["migrationId"].(string)
	tr, err := db.ScheduleTransfers.Get(t.Context(), a.uid, "mig-"+a.id)
	a.check(err)
	if tr != nil || claim == "" || len(snapshots) != 1 || snapshots[0] != claim {
		t.Fatal("expected a source-only snapshot", snapshots)
	}
	a.replying = true
	restarted := a.move("second", target)
	a.check(restarted.Run(t.Context(), op))
	if gw, ok := a.served(); !ok || gw != from || a.load().NextAttemptAt == nil || released != claim {
		t.Fatalf("busy resume released %q, want %q and serving source", released, claim)
	}
	a.replying = false
	a.clock = a.clock.Add(time.Minute)
	a.check(restarted.Run(t.Context(), a.load()))
	if op := a.load(); op.Status != "succeeded" || op.SchedulerHandoff["migrationId"] != claim || len(snapshots) != 2 || !strings.HasPrefix(snapshots[1], claim+":resume:") || a.sends["restore"] != 1 {
		t.Fatalf("retry did not move with a fresh snapshot claim: %v %v", snapshots, a.sends)
	}
}
