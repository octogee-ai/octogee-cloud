package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type sharedRebuildPods struct {
	mockKubeTransport
	endpoints map[string]surge.SurgePod
}

func (p *sharedRebuildPods) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	_, id, _ := strings.Cut(req.Query["labelSelector"], "gateway-id=")
	ep := p.endpoints[id]
	var containers []any
	for name, image := range map[string]string{"gateway": ep.ObservedGatewayImage, "gateway-edge": ep.ObservedEdgeImage} {
		containers = append(containers, map[string]any{"name": name, "image": image, "imageID": image, "containerID": ep.UID + "-" + name, "state": map[string]any{"running": map[string]any{}}})
	}
	pod := map[string]any{"metadata": map[string]any{"name": ep.Name, "uid": ep.UID, "labels": map[string]string{"gateway-id": id}}, "spec": map[string]any{"containers": containers}, "status": map[string]any{"phase": "Running", "podIP": ep.PodIP, "containerStatuses": containers, "conditions": []any{map[string]string{"type": "Ready", "status": "True"}}}}
	raw, e := json.Marshal(map[string]any{"items": []any{pod}})
	return &kube.HTTPResponse{Status: 200, Body: raw}, e
}

func testAutomaticSharedExecution(t *testing.T, d *deploymentReconciler, op platformstate.OperationRecord, pods [2]surge.SurgePod) {
	ctx, db := t.Context(), d.store
	original, originalPods := op, pods
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	uid, slug := textField(op.Input, "uid"), textField(op.Input, "userSlug")
	from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
	epoch := int(number(op.Input["expectedSourceEpoch"]))
	agent, mig := "octogee-"+slug+"-coach", "mig-"+op.ID
	rev := strings.Repeat("c", 40)
	endpoints := map[string]surge.SurgePod{from: pods[0], to: pods[1]}
	d.k8s = kube.NewClient("fixture", &sharedRebuildPods{endpoints: endpoints})
	d.initializeSharedConfig = func(context.Context, string, string, int64, int64) (string, error) {
		t.Fatal("incomplete history initialized")
		return "", nil
	}
	historyOpen := false
	d.env = map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": "postgres://fixture/agent", "OPENCLAW_AGENT_STORE_DSN": "postgres://fixture/agent"}
	d.transcriptRead = func(_ context.Context, scope transcriptScope, allow bool, current func() error) error {
		h := scope.handoff
		if historyOpen == allow || h.UID != uid || h.Source.Gateway != from || h.Target.Gateway != to || h.Epoch != epoch || len(h.Anchors) != 1 || h.Anchors[0].Schema != "agent_auto" {
			t.Fatal("wrong transcript scope")
		}
		check(current())
		historyOpen = allow
		return nil
	}
	excluded, restored, resumed, activated := false, false, false, false
	badReport, missingReceipt := true, true
	d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		action := strings.Split(req.URL.Path, "/")[1]
		if req.Header.Get("X-Fleet-Controller-Signature") == "" || action != "fleet-state" && (b["slug"] != slug || b["migrationId"] != mig && b["migrationId"] != mig+"-declarations") {
			t.Fatal("wrong scope", action)
		}
		response := map[string]any{"migrationId": mig, "slug": slug}
		switch action {
		case "quiesce":
			if b["schedulerHandoff"] != true || b["schedulerMigrationId"] != mig {
				t.Fatal("missing scheduler hold")
			}
			response["drained"], response["runningCount"] = true, 0
		case "scheduler":
			response["operationId"], response["phase"], response["drained"], response["agentIds"] = b["migrationId"], b["phase"], true, []string{agent}
			switch b["phase"] {
			case "export":
				response["snapshot"] = map[string]any{"version": 1, "agentIds": []string{agent}, "operationId": mig, "jobs": []any{}, "scratch": []any{}}
			case "abort", "stage":
				if !restored || historyOpen {
					t.Fatal("staging before fresh stores")
				}
			case "activate":
				if !resumed {
					t.Fatal("activation before ingress")
				}
				activated = true
			default:
				t.Fatal(b["phase"])
			}
		case "flush":
			if b["reason"] != "shared-durable-rebuild" {
				t.Fatal(b)
			}
			check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": map[string]any{"gatewayId": from, "assignmentEpoch": epoch, "commits": map[string]any{"workspace": rev}, "observedAt": d.now().UnixMilli()}}, nil))
			response["ok"], response["systemConfigCommit"] = true, rev
		case "durable-rebuild-preflight":
			scope := nestedMap(b, "plannedShared")
			if b["expectedSystemConfigCommit"] != rev || scope["targetPodUid"] != pods[1].UID || number(scope["claimStartedAt"]) != *op.StartedAt || scope["fromGatewayId"] != from || b["targetOpenClawSourceSha"] != nestedMap(op.Input, "targetRelease")["openclawSourceSha"] {
				t.Fatal("preflight scope changed")
			}
			response["configRevision"], response["skippedSettings"] = rev, []any{}
			if badReport {
				badReport = false
				response["configRevision"] = strings.Repeat("e", 40)
			}
		case "unmount":
			if excluded {
				t.Fatal("source excluded twice")
			}
			scope := nestedMap(b, "agentStoreErasure")
			ids, _ := scope["agentIds"].([]any)
			if scope["durableSource"] != true || scope["podUid"] != pods[0].UID || len(ids) != 1 || ids[0] != agent {
				t.Fatal("wrong source coverage")
			}
			response["agentStoreErasure"] = scope
			excluded = true
		case "fleet-state":
			if !excluded {
				t.Fatal("source unmount expected")
			}
			response = map[string]any{"gatewayId": from, "podUid": pods[0].UID, "startedAt": 1, "customers": []string{"neighbor"}, "migratingIn": []string{}, "status": "ready"}
		case "resume-restore":
			snapshot := nestedMap(b, "snapshot")
			if !historyOpen || !excluded || snapshot["gatewayId"] != to || nestedMap(snapshot, "restoreAuthority")["operationId"] != op.ID || nestedMap(b, "workspaceCommits")["workspace"] != rev {
				t.Fatal("unscoped restore")
			}
			response["restored"] = true
			if missingReceipt {
				missingReceipt = false
				break
			}
			current, e := db.Journal.GetOperation(ctx, op.ID)
			check(e)
			attempt := maps.Clone(current.RestoreAttempt)
			if attempt["durableRebuildHomePromotion"] != nil || nestedMap(attempt, "sharedSourceExclusion")["podUid"] != pods[0].UID || nestedMap(attempt, "plannedSharedRestore")["targetPodUid"] != pods[1].UID {
				t.Fatal("dispatch missing Shared proof")
			}
			fresh := map[string]any{"agentId": agent, "schema": "agent_auto_new", "storeId": "11111111-0000-0000-0000-000000000002"}
			next := epoch + 1
			check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &to, AssignmentEpoch: &next, Schema: textField(fresh, "schema"), StoreID: textField(fresh, "storeId"), RecordedAt: d.now().UnixMilli()}))
			attempt["freshRuntimeStoreReceipt"] = map[string]any{"podUid": pods[1].UID, "anchors": []any{fresh}, "state": nil, "auxiliary": []any{}, "sourceAnchors": []any{map[string]any{"kind": "agent", "gatewayId": from, "assignmentEpoch": epoch, "generation": 3, "recordedAt": 1, "agentId": agent, "schema": "agent_auto", "storeId": "11111111-0000-0000-0000-000000000001"}}, "roster": []string{agent}, "reservedAt": d.now().UnixMilli(), "boundAt": d.now().UnixMilli()}
			check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"restoreAttempt": attempt}, opFence(*current)))
			restored = true
		case "verify":
			response["ready"] = true
		case "resume":
			u, e := db.Users.Get(ctx, uid)
			check(e)
			if b["role"] != "target" || u.Gateway.GatewayID != to || u.Fences.RestoreFence != nil {
				t.Fatal("ingress resumed before commit")
			}
			response["resumed"], resumed = true, true
		default:
			t.Fatal(action)
		}
		w := httptest.NewRecorder()
		check(json.NewEncoder(w).Encode(response))
		return w.Result(), nil
	})
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	returned := textField(owner.Fences.PendingNativeSchedulerRetirement, "returnOperationId")
	for _, phase := range []string{"saved", "prepared", "excluding", "excluded", "holding"} {
		check(db.Journal.PatchOperation(ctx, returned, map[string]any{"status": "failed"}, nil))
		if err := d.durableRebuildStep(ctx, op); !errors.Is(err, errRebuildOwner) {
			t.Fatalf("before %s: moved on without a confirmed receipt: %v", phase, err)
		}
		check(db.Journal.PatchOperation(ctx, returned, map[string]any{"status": "succeeded"}, nil))
		if len(selectOperations([]platformstate.OperationRecord{op}, d.now().UnixMilli())) != 1 {
			t.Fatal("worker not selected", phase)
		}
		if phase == "prepared" && (d.durableRebuildStep(ctx, op) == nil || excluded) {
			t.Fatal("unverified config accepted")
		}
		if phase == "holding" {
			// Rebuild a returning Builder with a historic isolated generation on
			// its current Shared assignment, including a retarget before binding.
			history, e := db.AgentStores.List(ctx, uid)
			check(e)
			generation := 3
			history[0].Generation = &generation
			check(db.AgentStores.Put(ctx, uid, history[0]))
			delete(endpoints, from)
		}
		if err := d.durableRebuildStep(ctx, op); err != nil {
			t.Fatalf("before %s: %v", phase, err)
		}
		next, e := db.Journal.GetOperation(ctx, op.ID)
		check(e)
		op = *next
		if op.Output["phase"] != phase {
			t.Fatal(phase, op.Output)
		}
		u, e := db.Users.Get(ctx, uid)
		check(e)
		if op.CutoverCommittedAt == nil && u.Gateway.GatewayID != from {
			t.Fatal("source custody lost early")
		}
	}
	if op.SchedulerHandoffReleased == nil || *op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt != nil {
		t.Fatal("missing held scheduler")
	}
	before := op.Revision
	_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: d.now().UnixMilli() + 1, Now: d.now})
	check(err)
	recovered, err := db.Journal.GetOperation(ctx, op.ID)
	check(err)
	if recovered == nil || recovered.Revision != before {
		t.Fatal("leader takeover changed dispatched restore")
	}
	other := pods[1]
	other.UID = "replacement"
	endpoints[to] = other
	if d.durableRebuildStep(ctx, op) == nil || !missingReceipt {
		t.Fatal("wrong pod restored")
	}
	endpoints[to] = pods[1]
	if err := d.durableRebuildStep(ctx, op); err != errRebuildStores {
		t.Fatal("missing receipt accepted", err)
	}
	assertStepSequence(t, func() []any { cur, _ := db.Journal.GetOperation(ctx, op.ID); return cur.Steps }(), []struct{ name, status string }{
		{"quiesce-source", "done"},
		{"preflight-target", "done"},
		{"prepare-source-exclusion", "done"},
		{"exclude-source", "done"},
		{"stage-target-restore", "done"},
		{"restore-target", "running"},
	})
	delete(endpoints, to)
	op, pods[1] = testSharedRetarget(t, d, op, pods[1])
	to = textField(op.Input, "toGatewayId")
	endpoints[to] = pods[1]
	for _, next := range []string{"excluded", "holding"} {
		check(d.durableRebuildStep(ctx, op))
		current, e := db.Journal.GetOperation(ctx, op.ID)
		check(e)
		op = *current
		if op.Output["phase"] != next {
			t.Fatal("retarget did not revalidate", next, op.Output)
		}
	}
	check(db.Users.AddAgents(ctx, uid, []string{"octogee-" + slug + "-proj-dropped-coach"}))
	if err := d.advanceOperation(ctx, op); err != nil {
		t.Fatalf("complete automatic rebuild in single tick: %v", err)
	}
	next, e := db.Journal.GetOperation(ctx, op.ID)
	check(e)
	op = *next
	if op.Output["phase"] != "complete" {
		t.Fatal("complete", op.Output)
	}
	if owner, e := db.Users.Get(ctx, uid); e != nil || !slices.Equal(owner.Agents.AgentIDs, []string{agent}) {
		t.Fatal("registered agents do not match the restored roster", e, owner.Agents.AgentIDs)
	}
	if !activated || op.Status != "succeeded" || op.CutoverCommittedAt == nil || op.RestoreAttempt["phase"] != "acknowledged" {
		t.Fatal("incomplete", op.Output)
	}
	assertStepSequence(t, op.Steps, []struct{ name, status string }{
		{"quiesce-source", "done"},
		{"preflight-target", "done"},
		{"prepare-source-exclusion", "done"},
		{"exclude-source", "done"},
		{"stage-target-restore", "done"},
		{"restore-target", "failed"},
		{"preflight-target", "done"},
		{"stage-target-restore", "done"},
		{"restore-target", "done"},
		{"stage-scheduler", "done"},
		{"cutover-firestore", "done"},
		{"activate-target", "done"},
		{"activate-scheduler", "done"},
		{"restore-durable-schedule-declarations", "done"},
	})
	rows, e := db.Gateways.ListAssignments(ctx, to, 0)
	check(e)
	pins := []string{slug}
	check(d.checkCompletedImports(ctx, to, pods[1].UID, rows, pins, nil, "next-user", from))
	for _, bad := range []struct {
		pod, uid string
		pins     []string
	}{
		{"replaced", "next-user", pins}, {pods[1].UID, uid, pins}, {pods[1].UID, "next-user", []string{slug, slug}}, {pods[1].UID, "next-user", []string{"unknown"}},
	} {
		if d.checkCompletedImports(ctx, to, bad.pod, rows, bad.pins, nil, bad.uid, from) == nil {
			t.Fatal("unverified import accepted")
		}
	}
	t.Run("back-to-back-shared-drain", func(t *testing.T) {
		testBackToBackSharedDrainPins(t, d, to, pods[1], op)
	})
	testConcurrentSharedDrainAdmission(t, d, from, to, pods, slug)
	endpoints[from] = pods[0]
	testSharedCompensation(t, d, original, originalPods, false)
	testSharedCompensation(t, d, original, originalPods, true)
}
