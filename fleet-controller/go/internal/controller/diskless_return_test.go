package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresDisklessReturn(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	for _, status := range []string{"active", "activating", "returning"} {
		t.Run(status, func(t *testing.T) {
			fresh := status == "activating"
			type obj = map[string]any
			ctx := context.Background()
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
			schema := fmt.Sprintf("go_diskless_%d", time.Now().UnixNano())
			_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
			check(err)
			defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
			db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
			const uid, slug, from, to, agent = "u1", "alice", "gw-alice", "shared-a", "octogee-alice-coach"
			const id, activation = "builder-return-gw-alice-g2", "builder-activate-gw-alice-g2"
			const now = int64(1000000)
			sha, rev := strings.Repeat("b", 40), strings.Repeat("c", 40)
			tag := "release@sha256:" + strings.Repeat("d", 64)
			payload := obj{"openclawSourceSha": sha, "imageRepository": "example.org/gateway", "imageTag": tag, "gatewayEdgeImage": obj{"imageRepository": "example.org/edge", "imageTag": tag}}
			pod := surge.SurgePod{UID: "pod-a", Name: "octogee-gateway-shared-a-app-12", PodIP: "10.0.0.4", ObservedGatewayImage: "example.org/gateway:" + tag, ObservedEdgeImage: "example.org/edge:" + tag}
			pods := map[string]surge.SurgePod{to: pod}
			d := &deploymentReconciler{store: db, k8s: kube.NewClient("fixture", &sharedRebuildPods{endpoints: pods}), surge: &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t)}, now: func() time.Time { return time.UnixMilli(now) }}
			writer := obj{"podUid": "gone", "podName": "octogee-gateway-gw-alice-a-b"}
			for _, gateway := range []string{to, from} {
				root := obj{"gatewayId": gateway, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
				release := maps.Clone(payload)
				beat := obj{"status": "ready", "lastHeartbeatAt": now}
				rt := obj{"gatewayId": gateway, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": obj{}, "lastError": obj{}, "heartbeat": beat, "openclawHealthyBuild": sha}
				if gateway == from {
					root["gatewayClass"], root["imageProfile"], root["builderSlug"], root["ownerUid"], root["sizingTier"], root["sizingProfile"] = "isolated", "isolated", slug, uid, "s", "starter"
					root["allocation"] = obj{"leaseId": "wake", "generation": 2, "claimedByUid": uid, "ephemeralHomeGiB": 4}
					root["ephemeralWriter"] = writer
					if fresh {
						release["openclawSourceSha"] = strings.Repeat("e", 40)
					}
					beat["configStatus"] = obj{"acceptedCheckpoint": obj{"uid": uid, "assignmentEpoch": 3, "podUid": "gone", "observedAt": 3, "commit": rev}}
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
			sched := obj{"gatewayId": from, "assignmentEpoch": 2, "observedAt": 2, "snapshot": obj{"version": 1, "operationId": "saved", "agentIds": []string{agent}, "jobs": []any{}, "scratch": []any{}}}
			check(db.Users.Patch(ctx, uid, obj{"gateway": obj{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": obj{"status": "complete"}, "workspaceCheckpoint": obj{"gatewayId": from, "assignmentEpoch": 3, "commits": obj{"workspace": rev}, "observedAt": 2}, "scheduleCheckpoint": sched}, nil))
			lease := obj{"leaseId": "wake", "generation": 2, "targetGatewayId": from, "sourceGatewayId": to, "sourceAssignmentEpoch": 2, "activationOperationId": activation}
			lease["status"] = status
			if status == "returning" {
				lease["returnOperationId"], lease["returningAt"], lease["returnReason"] = id, 3, "admin-return"
			}
			check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
			m := adminapi.PlacementMove{UID: uid, Slug: slug, From: from, To: to, Source: "builder-activation-lease", ID: id, DurableRecovery: true}
			deny := func(reason string) {
				t.Helper()
				if _, err := m.Enqueue(ctx, db, now, false); err == nil {
					t.Fatalf("accepted %s", reason)
				}
			}
			writer["exclusion"] = obj{"at": now - 1, "method": "terminal-pod"}
			check(db.Gateways.PatchRoot(ctx, from, obj{"ephemeralWriter": writer}, nil))
			deny("stale schedule")
			sched["assignmentEpoch"] = 3
			check(db.Users.Patch(ctx, uid, obj{"scheduleCheckpoint": sched}, nil))
			if fresh {
				deny("interrupted activation without exclusion failure")
				check(db.Journal.CreateOperation(ctx, obj{"id": activation, "kind": "migrate-user", "status": "failed", "origin": "automatic", "createdBy": "glm-controller-placement-policy", "createdAt": 1, "inputUid": uid, "gatewayId": from, "steps": []any{}, "input": obj{"uid": uid, "userSlug": slug, "fromGatewayId": to, "toGatewayId": from, "source": m.Source}, "error": adminapi.DisklessActivationExcluded, "cutoverCommittedAt": 2, "completedAt": 3}))
			}
			delete(writer, "exclusion")
			check(db.Gateways.PatchRoot(ctx, from, obj{"ephemeralWriter": writer}, nil))
			deny("writer not excluded")
			writer["exclusion"] = obj{"at": now - 1, "method": "terminal-pod"}
			check(db.Gateways.PatchRoot(ctx, from, obj{"ephemeralWriter": writer}, nil))
			if !fresh {
				check(db.Journal.CreateOperation(ctx, obj{"id": id, "kind": "migrate-user", "status": "pending", "origin": "automatic", "createdBy": "glm-controller-placement-policy", "createdAt": 1, "inputUid": uid, "gatewayId": to, "steps": []any{}, "input": obj{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to, "source": m.Source}}))
			}
			result, err := m.Enqueue(ctx, db, now, false)
			check(err)
			if (result["outcome"] == "rearmed") != (!fresh) {
				t.Fatal(result)
			}
			replay, err := m.Enqueue(ctx, db, now, false)
			check(err)
			if replay["outcome"] != "already-enqueued" {
				t.Fatal(replay)
			}
			read := func() *platformstate.OperationRecord {
				op, err := db.Journal.GetOperation(ctx, id)
				check(err)
				return op
			}
			step := func() error {
				op := read()
				if len(selectOperations([]platformstate.OperationRecord{*op}, now)) != 1 {
					t.Fatalf("not selected %v %v", op.Status, op.Output["phase"])
				}
				return d.disklessReturnStep(ctx, *op)
			}
			tick := func() error {
				op := read()
				if len(selectOperations([]platformstate.OperationRecord{*op}, now)) != 1 {
					t.Fatalf("not selected %v %v", op.Status, op.Output["phase"])
				}
				return d.advanceOperation(ctx, *op)
			}
			if err := tick(); err == nil {
				t.Fatal("missing coach store")
			}
			generation, previousEpoch, gateway := 2, 2, from
			anchor := platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gateway, Generation: &generation, StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_old", RecordedAt: 1}
			if fresh {
				gateway, anchor.Generation, anchor.AssignmentEpoch = to, nil, &previousEpoch
			}
			check(db.AgentStores.Put(ctx, uid, anchor))
			assertPending := func(reason string) {
				t.Helper()
				if err := tick(); err == nil || read().Status != "pending" {
					t.Fatalf("accepted %s", reason)
				}
			}
			nestedMap(sched, "snapshot")["agentIds"] = []string{agent, "octogee-" + slug + "-proj-new-coach"}
			check(db.Users.Patch(ctx, uid, obj{"scheduleCheckpoint": sched}, nil))
			assertPending("scheduler agent without a corresponding store")
			nestedMap(sched, "snapshot")["agentIds"] = []string{agent}
			check(db.Users.Patch(ctx, uid, obj{"scheduleCheckpoint": sched}, nil))
			project := anchor
			project.AgentID, project.Schema, project.StoreID = "octogee-"+slug+"-proj-new-coach", "agent_project", "11111111-0000-0000-0000-000000000003"
			check(db.AgentStores.Put(ctx, uid, project))
			assertPending("scheduler omitting a current project store")
			check(db.AgentStores.Delete(ctx, uid, project.AgentID))
			if !fresh {
				generation = 1
				check(db.AgentStores.Put(ctx, uid, anchor))
				assertPending("store retained from a different isolated generation")
				generation = 2
				check(db.AgentStores.Put(ctx, uid, anchor))
			}
			restored, verified, activated, resumed := false, false, false, false
			rebind, fullVerify, drift := false, false, false
			d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
				var b obj
				check(json.NewDecoder(req.Body).Decode(&b))
				action := strings.Split(req.URL.Path, "/")[1]
				if req.Header.Get("X-Fleet-Controller-Signature") == "" || b["slug"] != slug || req.URL.Hostname() != pod.PodIP {
					t.Fatal("wrong endpoint", action)
				}
				out := obj{"migrationId": "mig-" + id, "slug": slug}
				switch action {
				case "durable-rebuild-preflight":
					if !fresh || nestedMap(b, "disklessShared")["fromGatewayId"] != from || b["expectedSystemConfigCommit"] != rev {
						t.Fatal("invalid preflight")
					}
					out["configRevision"], out["skippedSettings"] = rev, []any{}
				case "resume-restore":
					op := read()
					if op.CutoverCommittedAt == nil || nestedMap(nestedMap(b, "snapshot"), "restoreAuthority")["operationId"] != id || nestedMap(b, "workspaceCommits")["workspace"] != rev || (b["freshRuntimeStores"] == true) != fresh {
						t.Fatal("invalid restore authority")
					}
					if drift {
						next, gw := 4, to
						project.GatewayID, project.AssignmentEpoch, project.Generation = &gw, &next, nil
						check(db.AgentStores.Put(ctx, uid, project))
					}
					if fresh {
						next, gw := 4, to
						check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gw, AssignmentEpoch: &next, StoreID: "11111111-0000-0000-0000-000000000002", Schema: "agent_new", RecordedAt: now}))
						intent := maps.Clone(op.RestoreAttempt)
						intent["freshRuntimeStoreReceipt"] = obj{"podUid": pod.UID, "anchors": []any{obj{"agentId": agent, "schema": "agent_new", "storeId": "11111111-0000-0000-0000-000000000002"}}, "sourceAnchors": []any{obj{"storeId": "11111111-0000-0000-0000-000000000001", "schema": "agent_old"}}, "auxiliary": []any{}, "roster": []string{agent}, "reservedAt": now, "boundAt": now}
						if drift {
							receipt := nestedMap(intent, "freshRuntimeStoreReceipt")
							receipt["roster"] = []string{agent, project.AgentID}
							receipt["anchors"] = append(receipt["anchors"].([]any), obj{"agentId": project.AgentID, "schema": project.Schema, "storeId": project.StoreID})
						}
						check(db.Journal.PatchOperation(ctx, id, obj{"restoreAttempt": intent}, opFence(*op)))
					}
					if !fresh && rebind {
						next, gw := 4, to
						check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gw, AssignmentEpoch: &next, StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_old", RecordedAt: now}))
					}
					out["restored"], restored = true, true
				case "scheduler":
					if !restored {
						t.Fatal("early scheduler")
					}
					out["operationId"], out["phase"], out["drained"], out["agentIds"] = b["migrationId"], b["phase"], true, []string{agent}
					switch b["phase"] {
					case "stage-requester":
						out["stageRequesterProfileId"], out["agentIds"] = nil, []any{}
					case "stage":
						if b["migrationId"] != "mig-"+id+"-declarations" {
							t.Fatal("wrong staged id")
						}
					case "abort":
					case "activate":
						if !verified || resumed != fresh {
							t.Fatal("early activation")
						}
						activated = true
					default:
						t.Fatal("unexpected phase", b["phase"])
					}
				case "verify":
					out["ready"], verified = true, fullVerify
					if fullVerify {
						out["checks"] = obj{"customerDir": true, "mountMarked": true, "coachWired": true}
					}
				case "resume":
					if !fresh || !verified {
						t.Fatal("early resume")
					}
					out["resumed"], resumed = true, true
				default:
					t.Fatal("unexpected call", action)
				}
				w := httptest.NewRecorder()
				check(json.NewEncoder(w).Encode(out))
				return w.Result(), nil
			})
			check(step())
			check(step())
			if op := read(); op.Output["phase"] != "dispatched" || op.CutoverCommittedAt == nil {
				t.Fatal("cutover not committed")
			}
			changed := pod
			changed.UID = "changed"
			pods[to] = changed
			if err := step(); err == nil {
				t.Fatal("accepted replacement pod")
			}
			pods[to] = pod
			if !fresh {
				if err := step(); err == nil || read().Output["phase"] != "dispatched" {
					t.Fatal("accepted unchanged source coach authority")
				}
				rebind = true
			}
			drift = true
			if err := step(); err == nil || read().Output["phase"] != "dispatched" {
				t.Fatal("accepted a restored agent outside the committed schedule roster")
			}
			drift = false
			check(db.AgentStores.Delete(ctx, uid, project.AgentID))
			check(step())
			check(step())
			if err := step(); err == nil || read().Output["phase"] != "staged" {
				t.Fatal("accepted incomplete verification")
			}
			fullVerify = true
			check(tick())
			op := read()
			u, err := db.Users.Get(ctx, uid)
			check(err)
			if !activated || op.Status != "succeeded" || op.RestoreAttempt["phase"] != "acknowledged" || u.Gateway.GatewayID != to || u.Fences.RestoreFence != nil || u.ActivationLease["status"] != "returning" || u.ActivationLease["returnOperationId"] != id || number(u.ActivationLease["returningAt"]) <= 0 {
				t.Fatal("incomplete return")
			}
			if status == "returning" && (number(u.ActivationLease["returningAt"]) != 3 || u.ActivationLease["returnReason"] != "admin-return") {
				t.Fatal("overwrote earlier return request")
			}
		})
	}
}

func TestDisklessScheduleRequester(t *testing.T) {
	for _, tc := range []struct {
		requester string
		fresh     bool
		count     int
	}{{"original", false, 1}, {"other", false, 0}, {"original", true, 0}} {
		type obj = map[string]any
		job := obj{"id": "saved", "operatorSource": obj{"source": obj{"kind": "gateway", "snapshot": obj{"profileId": "original"}}}}
		plan := adminapi.RebuildPlan{Snapshot: obj{"jobs": []any{job}, "scratch": []any{obj{"jobId": "saved"}}}, Retained: []map[string]any{{"sourceJobId": "saved"}}}
		staged := disklessSchedules(&plan, "move", tc.requester, tc.fresh)
		if len(staged["jobs"].([]any)) != tc.count || len(staged["scratch"].([]any)) != tc.count || len(plan.Retained) != 1-tc.count {
			t.Fatalf("requester %s fresh %t: incorrect schedule custody", tc.requester, tc.fresh)
		}
	}
}
