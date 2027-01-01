package controller

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestRecoveryTemplateDrift(t *testing.T) {
	images := recoveryMap{"gateway": "new", "gateway-edge": "edge"}
	original := recoveryMap{"gateway": "old", "gateway-edge": "edge"}
	row := recoveryMap{"name": "gateway", "image": "old"}
	spec := recoveryMap{"containers": []any{row, recoveryMap{"name": "gateway-edge", "image": "edge"}}}
	v := kube.K8sObject{Spec: recoveryMap{"template": recoveryMap{"spec": spec}}}
	patch, e := recoveryPatch(v, true, original, images)
	if e != nil || len(patch) != 2 || patch[0]["op"] != "test" || patch[0]["value"] != "old" || patch[1]["value"] != "new" {
		t.Fatalf("bad template patch: %v %v", patch, e)
	}
	row["image"] = "other"
	if _, e = recoveryPatch(v, true, original, images); e == nil {
		t.Fatal("accepted outside update")
	}
	row["image"] = "new"
	if p, e := recoveryPatch(v, true, original, images); e != nil || len(p) > 0 {
		t.Fatal("not idempotent")
	}
	v.Metadata = kube.ObjectMeta{Name: "octogee-gateway-shared", UID: "dep", ResourceVersion: "2", Namespace: "test"}
	v.Spec["replicas"] = 1
	r := sourceRepair{gw: "shared", d: &deploymentReconciler{namespace: "test"}, images: images}
	receipt := recoveryMap{"workload": recoveryMap{"deploymentName": v.Metadata.Name, "deploymentUid": "dep"}}
	if e := r.checkResumed(v, receipt); e != nil {
		t.Fatal(e)
	}
	v.Spec["paused"] = true
	if e := r.checkResumed(v, receipt); e == nil {
		t.Fatal("accepted paused deployment")
	}
	delete(v.Spec, "paused")
	v.Metadata.UID = "replaced"
	if e := r.checkResumed(v, receipt); e == nil {
		t.Fatal("accepted replacement deployment")
	}
	v.Metadata.UID = "dep"
	row["image"] = "other"
	if e := r.checkResumed(v, receipt); e == nil {
		t.Fatal("accepted changed deployment image")
	}
	spec["containers"] = []any{row, row}
	if _, e = recoveryPatch(v, true, original, images); e == nil {
		t.Fatal("accepted changed container roster")
	}
}

func testSourceRecovery(t *testing.T, db *platformstate.Store) {
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	ctx := t.Context()
	gw, uid, slug, epoch := "shared-recovery", "recover-user", "recover", 7
	now := time.Now().UnixMilli()
	sha, oc := strings.Repeat("a", 40), strings.Repeat("b", 40)
	payload := recoveryMap{"imageRepository": "repo/gateway", "imageTag": "a@sha256:" + strings.Repeat("1", 64), "gatewayEdgeImage": recoveryMap{"imageRepository": "repo/edge", "imageTag": "a@sha256:" + strings.Repeat("2", 64)}, "openclawSourceSha": oc}
	auth := fixtureAuthority{release: adminapi.ResolvedGatewayRelease{SourceSHA: sha, OpenClawSourceSHA: oc, Payload: payload}}
	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "draining", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: gw, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: strings.Repeat("f", 64)}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: uid, Slug: slug, Epoch: epoch, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": gw, "gatewayAssignedAt": 2}}, nil))
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, Identity: fixtureAdminIdentity(), ReleaseAuthority: auth}).Handler()
	request := func(want int, extra ...string) string {
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+gw+"/recover-source", strings.NewReader(`{"sourceSha":"`+sha+`"`+strings.Join(extra, "")+`}`))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("want %d got %d %s", want, rec.Code, rec.Body.String())
		}
		var result recoveryMap
		check(json.Unmarshal(rec.Body.Bytes(), &result))
		return textField(result, "operationId")
	}
	request(409)
	agent := "octogee-" + slug + "-coach"
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gw, AssignmentEpoch: &epoch, StoreID: "11111111-1111-1111-1111-111111111111", Schema: "agent_recover", RecordedAt: 1}))
	// Go records a rejected preflight before claiming the migration. Use the
	// worker's actual history and recheck custody through the doctor below.
	const peer = "shared-recovery-peer"
	move := adminapi.SharedDrainMove(platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: gw, Epoch: epoch}, peer, 0)
	at := now - 2200000
	check(db.Journal.CreateOperation(ctx, recoveryMap{
		"id": move.ID, "kind": "migrate-user", "origin": "automatic", "status": "pending", "createdBy": "glm-controller-placement-policy",
		"createdAt": at, "inputUid": uid, "gatewayId": peer, "steps": []any{},
		"input": recoveryMap{"uid": uid, "userSlug": slug, "source": move.Source, "fromGatewayId": gw, "toGatewayId": peer},
	}))
	worker := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(at) }}
	for _, elapsed := range []int64{10, 30010, 120010} {
		at += elapsed
		pending, err := db.Journal.GetOperation(ctx, move.ID)
		check(err)
		check(failureErr(worker.recordFailure(ctx, *pending, at-1, &surge.SchedulerError{Status: 400, Code: "invalid_durable_config_preflight"})))
	}
	request(409) // No replacement pair.
	scaler, err := db.ControllerState.GetSharedPoolScaler(ctx)
	check(err)
	if scaler == nil {
		scaler = &platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: 1}
	}
	scaler.Replacements = append(scaler.Replacements, recoveryMap{"sourceGatewayId": gw, "targetGatewayId": peer})
	check(db.ControllerState.PutSharedPoolScaler(ctx, *scaler, scaler.Revision == "", nil))
	id := request(202)
	// A report-only park may land after recovery was requested. It must
	// remain parked through the doctor, with the operator retaining resume.
	pending, e := db.Journal.GetOperation(ctx, move.ID)
	check(e)
	stall := repeatedFailures(*pending)
	stall.queued = []string{}
	check(worker.journalStall(ctx, *pending, stall, now, true))
	parked, e := db.Journal.GetOperation(ctx, move.ID)
	check(e)
	auditID := textField(parked.StallPark, "auditId")
	check(db.Journal.PatchAudit(ctx, auditID, recoveryMap{"actor": "other"}, nil))
	rootBefore, e := db.Gateways.GetRoot(ctx, gw)
	check(e)
	if _, err := sourcerecovery.Capture(ctx, db, rootBefore, id); err == nil {
		t.Fatal("foreign park accepted")
	}
	check(db.Journal.PatchAudit(ctx, auditID, recoveryMap{"actor": "fleet-controller"}, nil))
	if _, err := sourcerecovery.Capture(ctx, db, rootBefore, id); err != nil {
		t.Fatalf("audited untouched preflight park: %v", err)
	}
	op, e := db.Journal.GetOperation(ctx, id)
	check(e)
	if op == nil || op.Kind != "restart-gateway" || len(selectOperations([]platformstate.OperationRecord{*op}, now)) != 1 {
		t.Fatal("repair is not executable")
	}
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"status": "running", "startedAt": now}, opFence(*op)))
	op, e = db.Journal.GetOperation(ctx, id)
	check(e)
	in := nestedMap(op.Input, "sourceRecovery")
	d := &deploymentReconciler{store: db, now: time.Now, env: map[string]string{"BUILD_SHA": sha}}
	r := sourceRepair{d: d, gw: gw, op: *op, input: in, images: nestedMap(in, "images"), payload: nestedMap(in, "payload"), pod: kube.ObjectMeta{UID: "pod", Name: "name"}}
	check(r.verifyRegistry(ctx, auth))
	check(r.check(ctx))
	w := recoveryWorkload{}
	target := recoveryMap{"podUid": "pod", "podName": "name", "sourceSha": sha, "agents": r.authority.Agents, "images": r.images, "postgresAgentStores": r.authority.Stores, "schedulerStateRecovery": true, "workload": w.identity()}
	fence := recoveryMap{"kind": "source-recovery", "attemptId": id, "auditId": id, "phase": "dispatched", "startedAt": now, "gatewayId": gw, "target": target, "doctor": recoveryMap{"requestId": id}, "installedImage": recoveryMap{"podUid": "pod", "gatewayImageId": r.images["gateway"], "verifiedAt": now}}
	check(db.Gateways.CompareAndSetRuntimeRestartFence(ctx, gw, nil, fence))
	prior := id
	retry := `,"supersedeRecoveryId":"` + prior + `"`
	request(409, retry)
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"status": "failed", "completedAt": now, "error": "another source operation is active"}, opFence(*op)))
	request(409)
	request(400, `,"supersedeRecoveryId":"bad/id"`)
	id = request(202, retry)
	op, e = db.Journal.GetOperation(ctx, id)
	check(e)
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"status": "running", "startedAt": now}, opFence(*op)))
	op, e = db.Journal.GetOperation(ctx, id)
	check(e)
	in = nestedMap(op.Input, "sourceRecovery")
	r.op, r.input, r.fence = *op, in, nil
	check(r.verifyRegistry(ctx, auth))
	w.pod.Metadata = r.pod
	if e = r.replaceFailed(ctx, w); e == nil {
		t.Fatal("replaced without installed images")
	}
	w.pod.Metadata.Labels = map[string]string{"gateway-id": gw}
	w.pod.Spec = recoveryMap{"containers": []any{recoveryMap{"name": "gateway", "image": r.images["gateway"]}, recoveryMap{"name": "gateway-edge", "image": r.images["gateway-edge"]}}}
	w.pod.Status = recoveryMap{"phase": "Running", "podIP": "127.0.0.1", "containerStatuses": []any{recoveryMap{"name": "gateway", "imageID": r.images["gateway"], "state": recoveryMap{"running": recoveryMap{}}}, recoveryMap{"name": "gateway-edge", "imageID": r.images["gateway-edge"], "state": recoveryMap{"running": recoveryMap{}}}}}
	w.rs.Spec = recoveryMap{"template": recoveryMap{"spec": w.pod.Spec}}
	w.dep.Spec = w.rs.Spec
	check(r.replaceFailed(ctx, w))
	r.fence = nil
	if e = r.replaceFailed(ctx, w); e == nil {
		t.Fatal("reused predecessor")
	}
	superseded, e := db.Journal.GetOperation(ctx, prior)
	check(e)
	if superseded.SourceRecoverySupersededBy == nil || *superseded.SourceRecoverySupersededBy != id || superseded.CancellationRequestedAt == nil {
		t.Fatal("predecessor history missing")
	}
	check(r.check(ctx))
	next := maps.Clone(r.fence)
	next["installedImage"] = recoveryMap{"podUid": "pod", "gatewayImageId": r.images["gateway"], "verifiedAt": time.Now().UnixMilli()}
	check(db.Gateways.CompareAndSetRuntimeRestartFence(ctx, gw, r.fence, next))
	now = time.Now().UnixMilli()
	for _, action := range []string{"claim", "doctor-complete", "healthy"} {
		r.fence = nil
		check(r.check(ctx))
		_, next, e := r.authority.Doctor(r.fence, in, sourcerecovery.Boot{Action: action, Gateway: gw, UID: "pod", Pod: "name", Release: "key", Request: id, Verified: []string{agent}, Now: now})
		check(e)
		if next != nil {
			check(db.Gateways.CompareAndSetRuntimeRestartFence(ctx, gw, r.fence, next))
		}
	}
	check(r.finish(ctx, w, recoveryMap{"health": true, "attemptId": id, "bootId": "boot", "version": 1}))
	still, e := db.Journal.GetOperation(ctx, move.ID)
	check(e)
	if parked.Revision != still.Revision || len(selectOperations([]platformstate.OperationRecord{*still}, now)) != 0 {
		t.Fatal("source repair changed the parked operation")
	}
	if e = r.finish(ctx, w, nil); e == nil {
		t.Fatal("accepted old claim")
	}
	root, e := db.Gateways.GetRoot(ctx, gw)
	check(e)
	cur, e := db.Journal.GetOperation(ctx, id)
	check(e)
	if root.RuntimeRestartFence != nil || root.DesiredRelease != 2 || *root.LiveRelease != 1 || number(nestedMap(cur.SourceRuntimeRecovery, "release")["release"]) != 2 {
		t.Fatal("recovery receipt or release missing")
	}
}

func TestWaitingForRecoveryImagesAndCrashLoopInstall(t *testing.T) {
	gw := "shared-gw"
	oldGW := "us-central1-docker.pkg.dev/test/repo/octogee-gateway:old@sha256:" + strings.Repeat("1", 64)
	oldEdge := "us-central1-docker.pkg.dev/test/repo/gateway-edge:old@sha256:" + strings.Repeat("2", 64)
	newGW := "us-central1-docker.pkg.dev/test/repo/octogee-gateway:new@sha256:" + strings.Repeat("3", 64)
	newEdge := "us-central1-docker.pkg.dev/test/repo/gateway-edge:new@sha256:" + strings.Repeat("4", 64)
	rogueGW := "us-central1-docker.pkg.dev/test/repo/octogee-gateway:rogue@sha256:" + strings.Repeat("9", 64)
	rogueEdge := "us-central1-docker.pkg.dev/test/repo/gateway-edge:rogue@sha256:" + strings.Repeat("8", 64)

	original := recoveryMap{"gateway": oldGW, "gateway-edge": oldEdge}
	expected := recoveryMap{"gateway": newGW, "gateway-edge": newEdge}

	makePod := func(phase, deletion, labelGW string, specGW, specEdge string, statuses []any) kube.K8sObject {
		return kube.K8sObject{
			Metadata: kube.ObjectMeta{
				Name:              "pod-1",
				UID:               "uid-1",
				Labels:            map[string]string{"gateway-id": labelGW},
				DeletionTimestamp: deletion,
			},
			Spec: recoveryMap{
				"containers": []any{
					recoveryMap{"name": "gateway", "image": specGW},
					recoveryMap{"name": "gateway-edge", "image": specEdge},
				},
			},
			Status: recoveryMap{
				"phase":             phase,
				"containerStatuses": statuses,
			},
		}
	}

	// installedRecoveryPodImages accepts a CrashLoopBackOff (waiting) pod as soon as imageIDs match expected.
	crashLoopNew := makePod("Running", "", gw, newGW, newEdge, []any{
		recoveryMap{"name": "gateway", "imageID": newGW, "state": recoveryMap{"waiting": recoveryMap{"reason": "CrashLoopBackOff"}}},
		recoveryMap{"name": "gateway-edge", "imageID": newEdge, "state": recoveryMap{"running": recoveryMap{}}},
	})
	if gotID, err := installedRecoveryPodImages(gw, crashLoopNew, expected); err != nil || gotID != newGW {
		t.Fatalf("expected CrashLoopBackOff pod with matching digests to pass installedRecoveryPodImages, got %q %v", gotID, err)
	}

	cases := []struct {
		name     string
		pod      kube.K8sObject
		original recoveryMap
		want     bool
	}{
		{
			name: "still pulling both containers on original images",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW, "state": recoveryMap{"waiting": recoveryMap{"reason": "CrashLoopBackOff"}}},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge, "state": recoveryMap{"running": recoveryMap{}}},
			}),
			original: original,
			want:     true,
		},
		{
			name: "gateway pulling original while edge already switched to expected",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway-edge", "imageID": newEdge},
			}),
			original: original,
			want:     true,
		},
		{
			name: "gateway imageID temporarily empty during pull",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway"},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     true,
		},
		{
			name:     "empty containerStatuses during transition",
			pod:      makePod("Running", "", gw, newGW, newEdge, nil),
			original: original,
			want:     true,
		},
		{
			name: "rogue third gateway digest rejected",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": rogueGW},
				recoveryMap{"name": "gateway-edge", "imageID": newEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "rogue third edge digest rejected even when gateway imageID empty",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway"},
				recoveryMap{"name": "gateway-edge", "imageID": rogueEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "non-immutable imageID rejected",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": "us-central1-docker.pkg.dev/test/repo/octogee-gateway:latest"},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "original image rejected when target originalImages absent",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: nil,
			want:     false,
		},
		{
			name: "duplicate gateway containerStatus rejected",
			pod: makePod("Running", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway", "imageID": newGW},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "spec mismatch rejected",
			pod: makePod("Running", "", gw, oldGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "non-Running phase rejected",
			pod: makePod("Pending", "", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "terminating pod rejected",
			pod: makePod("Running", "2026-12-21T00:00:00Z", gw, newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     false,
		},
		{
			name: "wrong gateway-id label rejected",
			pod: makePod("Running", "", "other-gw", newGW, newEdge, []any{
				recoveryMap{"name": "gateway", "imageID": oldGW},
				recoveryMap{"name": "gateway-edge", "imageID": oldEdge},
			}),
			original: original,
			want:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := waitingForRecoveryImages(gw, tc.pod, tc.original, expected); got != tc.want {
				t.Fatalf("waitingForRecoveryImages() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The retained gateway runs this embedded driver against OpenClaw's own
// SQLite anchor. Use the bundled format, including the read-only reopen.
func TestRecoveryConfiguration(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the OpenClaw recovery fixture")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, "-")
	cmd.Env = append(os.Environ(), "OPENCLAW_STATE_DIR="+root, "OPENCLAW_CONFIG_PATH=", "POD_UID=pod")
	cmd.Stdin = strings.NewReader(discoveryDriver + "\n" + `
const assert = require('node:assert/strict');
const root=process.env.OPENCLAW_STATE_DIR, agentId='octogee-alice-coach';
const storeId='11111111-aaaa-bbbb-cccc-dddddddddddd';
const dir=path.join(root,'agents',agentId,'agent');
fs.mkdirSync(dir,{recursive:true});
const db=new (require('node:sqlite').DatabaseSync)(path.join(dir,'openclaw-agent.sqlite'));
db.exec("CREATE TABLE openclaw_engine_anchor(store_id TEXT,engine TEXT,schema TEXT)");
db.prepare("INSERT INTO openclaw_engine_anchor VALUES(?, 'postgres', 'coach')").run(storeId);
db.close();
const file=path.join(root,'openclaw.json');
fs.writeFileSync(file,JSON.stringify({agents:{ownership:'explicit',entries:{[agentId]:{}}}}));
const read=()=>module.exports({podUid:'pod',stores:[{agentId,storeId,schema:'coach'}]});
assert.deepEqual(read().agentIds,[agentId]);
const extra=path.join(root,'agents','octogee-alice-proj-removed-coach');
fs.mkdirSync(extra);
assert.deepEqual(read(), {version:1,podUid:'pod',refusal:'unexpected-agent-directory'});
assert.ok(fs.lstatSync(extra).isDirectory());
fs.rmdirSync(extra);
fs.truncateSync(file,4*1024*1024+1);
assert.throws(read,/exceeds discovery bound/);
fs.renameSync(file,file+'.old');
fs.symlinkSync(file+'.old',file);
assert.throws(read,/ELOOP|noncanonical/);
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
