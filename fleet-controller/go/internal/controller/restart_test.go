package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

type restartPod struct {
	mockKubeTransport
	id, uid string
}

func (p *restartPod) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method != "GET" || !strings.Contains(req.Path, "/pods") {
		return nil, fmt.Errorf("unexpected cluster mutation")
	}
	return &kube.HTTPResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":"1"},"items":[{"metadata":{"namespace":"fixture","name":"test-pod","uid":%q,"labels":{"gateway-id":%q}},"status":{"phase":"Running"}}]}`, p.uid, p.id))}, nil
}

func testProcessRestart(t *testing.T, db *platformstate.Store, id string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := &restartPod{id: id, uid: "bound-pod"}
	now := time.Now()
	d := deploymentReconciler{store: db, k8s: kube.NewClient("fixture", p), namespace: "fixture", now: func() time.Time { return now }}
	h := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
	// Restrict the entire test subprocess path to the fixture. Lose the
	// dispatch reply even though the gateway accepted the command.
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("BOOT", "boot1")
	sends := filepath.Join(dir, "sends")
	t.Setenv("SENDS", sends)
	check(os.WriteFile(filepath.Join(dir, "kubectl"), []byte(`#!/bin/sh
set -eu
/bin/cat >/dev/null
[ "$4" = test-pod ] && [ "$6" = gateway ] || exit 1
shift 11
if [ "$#" = 1 ]; then
 printf '{"version":1,"attemptId":"%s","bootId":"%s","health":true}' "$1" "$BOOT"
else
 [ "$2" = restart ] && [ "$3" = "$BOOT" ] || exit 1
 echo send >> "$SENDS"
 exit 2
fi
`), 0700))
	request := httptest.NewRequest("POST", "/api/admin/gateways/"+id+"/restart", nil)
	request.Header.Set("X-Internal-Service-Key", "fixture")
	request.Header.Set("Idempotency-Key", "restart-fixture")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	var result struct{ OperationID string }
	check(json.Unmarshal(w.Body.Bytes(), &result))
	get := func() *platformstate.OperationRecord {
		op, e := db.Journal.GetOperation(ctx, result.OperationID)
		check(e)
		return op
	}
	fence := func() recoveryMap { r, e := db.Gateways.GetRoot(ctx, id); check(e); return r.RuntimeRestartFence }
	if e := d.operationTick(ctx); e == nil || !strings.Contains(e.Error(), "unconfirmed") {
		t.Fatalf("restart dispatch error=%v status=%s", e, get().Status)
	}
	if get().Status != "running" || fence()["attemptId"] != result.OperationID {
		t.Fatal("lost restart dispatch")
	}
	now = now.Add(time.Minute)
	_, e := loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: now.UnixMilli()})
	check(e)
	check(d.operationTick(ctx))
	if get().Status != "running" {
		t.Fatal("unchanged boot considered successful")
	}
	t.Setenv("BOOT", "boot2")
	p.uid = "other-pod"
	if err := d.advanceOperation(ctx, *get()); err == nil || fence() == nil {
		t.Fatal("accepted unrelated pod")
	}
	p.uid = "bound-pod"
	check(d.operationTick(ctx))
	op := get()
	if op.Status != "succeeded" || op.Output["beforeBootId"] != "boot1" || op.Output["afterBootId"] != "boot2" || fence() != nil || len(op.Steps) != 1 {
		t.Fatal("restart unverified")
	}
	body, e := os.ReadFile(sends)
	check(e)
	if string(body) != "send\n" {
		t.Fatal("replayed a potentially delivered request")
	}
}

func TestRestartManagementDriver(t *testing.T) {
	path, e := exec.LookPath("node")
	if e != nil {
		t.Skip("Node is used only in gateway runtime")
	}
	// Exercise only the gateway wire protocol with a synthetic connection.
	code, _, found := strings.Cut(managementDriver, "const dependencies=")
	if !found {
		t.Fatal("missing probe")
	}
	code += `
 let sent=0;
 const deps={now:()=>123, ready:async()=>true, connect:async()=>({
    bootId:'boot', alive:()=>true, close:()=>{}, request:async(method,params)=>{
      if(method==='health')return;
      if(method!=='gateway.restart.request'||params.reason!=='octogee.runtime-restart'||!params.skipDeferral)throw Error();
      sent++;
      return {ok:true,status:'scheduled',restart:{ok:true}};
    }
 })};
 prove(attemptId,deps).then(r=>{clearTimeout(deadline);console.log(r.requested?'sent':'healthy',sent)},()=>{clearTimeout(deadline);console.log('rejected',sent)})
`
	for args, want := range map[string]string{"": "healthy 0", "restart boot 124": "sent 1", "restart old 124": "rejected 0", "restart boot 122": "rejected 0"} {
		cmd := exec.Command(path, append([]string{"--input-type=commonjs", "-", "fixture"}, strings.Fields(args)...)...)
		cmd.Stdin = strings.NewReader(code)
		got, e := cmd.CombinedOutput()
		if e != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("args %q got %q err %v", args, got, e)
		}
	}
}

func TestPostgresRestartWithPendingAndRunningMigrateUser(t *testing.T) {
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
	ctx := t.Context()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-restart-test")
	check(err)
	defer pool.Close()

	newStore := func(t *testing.T, suffix string) *platformstate.Store {
		t.Helper()
		schema := fmt.Sprintf("go_restart_%s_%d", suffix, time.Now().UnixNano())
		_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
		check(err)
		t.Cleanup(func() {
			_, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
			if err != nil {
				t.Logf("drop schema %s: %v", schema, err)
			}
		})
		return platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	}

	setup := func(t *testing.T, db *platformstate.Store, gw string) (*deploymentReconciler, string, string, *string) {
		t.Helper()
		now := time.Now()
		artifact := guestArtifact()
		check(db.Gateways.CreateRoot(ctx, recoveryMap{
			"gatewayId": gw, "createdAt": now.UnixMilli(), "createdBy": "fixture",
			"updatedAt": now.UnixMilli(), "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1,
			"desiredStatus": "running", "configSchemaVersion": 1,
			"gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: gw, Release: 1, CreatedAt: now.UnixMilli(), CreatedBy: "fixture",
			Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact),
		}))
		p := &restartPod{id: gw, uid: "bound-pod"}
		d := &deploymentReconciler{
			store: db, k8s: kube.NewClient("fixture", p), namespace: "fixture",
			now: func() time.Time { return now },
		}
		root, err := db.Gateways.GetRoot(ctx, gw)
		check(err)
		replicas := 1
		check(d.recordDeployment(ctx, *root, helm.UpsertInstanceOpts{GatewayID: gw, ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}, true))

		dir := t.TempDir()
		t.Setenv("PATH", dir)
		boot := "boot1"
		sends := filepath.Join(dir, "sends")
		t.Setenv("BOOT_FILE", filepath.Join(dir, "boot"))
		t.Setenv("SENDS", sends)
		check(os.WriteFile(filepath.Join(dir, "boot"), []byte(boot), 0600))
		check(os.WriteFile(filepath.Join(dir, "kubectl"), []byte(`#!/bin/sh
set -eu
/bin/cat >/dev/null
[ "$4" = test-pod ] && [ "$6" = gateway ] || exit 1
shift 11
CUR=$(/bin/cat "$BOOT_FILE")
if [ "$#" = 1 ]; then
 printf '{"version":1,"attemptId":"%s","bootId":"%s","health":true}' "$1" "$CUR"
else
 [ "$2" = restart ] && [ "$3" = "$CUR" ] || exit 1
 echo send >> "$SENDS"
 echo boot2 > "$BOOT_FILE"
 printf '{"version":1,"attemptId":"%s","beforeBootId":"%s","requested":true}' "$1" "$CUR"
fi
`), 0700))

		h := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+gw+"/restart", nil)
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Idempotency-Key", "restart-"+gw)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 202 {
			t.Fatalf("submit restart: %d %s", w.Code, w.Body.String())
		}
		var result struct{ OperationID string }
		check(json.Unmarshal(w.Body.Bytes(), &result))
		return d, result.OperationID, sends, &boot
	}

	for _, tc := range []struct {
		name           string
		migrateCreated int64 // delta relative to restart CreatedAt
	}{
		{"pending-migrate-after-restart", 1000},
		{"pending-migrate-before-restart", -1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newStore(t, strings.ReplaceAll(tc.name, "-", "_"))
			const gw = "shared-restart"
			d, restartID, sends, _ := setup(t, db, gw)
			restartOp, err := db.Journal.GetOperation(ctx, restartID)
			check(err)
			check(db.Journal.CreateOperation(ctx, recoveryMap{
				"id": "mig-pending", "kind": "migrate-user", "status": "pending",
				"createdAt": restartOp.CreatedAt + tc.migrateCreated, "createdBy": "fixture",
				"inputUid": "u-move", "gatewayId": "shared-peer",
				"input": recoveryMap{"uid": "u-move", "userSlug": "move", "fromGatewayId": gw, "toGatewayId": "shared-peer"},
				"steps": []any{},
			}))

			// First tick selects restart-gateway ahead of pending migrate-user, commits fence, and sends restart.
			if err := d.operationTick(ctx); err != nil {
				t.Fatalf("restart deadlocked with pending migrate-user: %v", err)
			}
			// Second tick observes boot2 and completes restart-gateway.
			if err := d.operationTick(ctx); err != nil {
				t.Fatalf("restart completion failed: %v", err)
			}
			done, err := db.Journal.GetOperation(ctx, restartID)
			check(err)
			root, err := db.Gateways.GetRoot(ctx, gw)
			check(err)
			mig, err := db.Journal.GetOperation(ctx, "mig-pending")
			check(err)
			if done.Status != "succeeded" || root.RuntimeRestartFence != nil {
				t.Fatalf("expected restart succeeded with cleared fence, got status=%s err=%v fence=%v", done.Status, done.Error, root.RuntimeRestartFence)
			}
			if mig.Status != "pending" {
				t.Fatalf("expected pending migrate-user to remain queued until restart finished, got %s", mig.Status)
			}
			body, err := os.ReadFile(sends)
			check(err)
			if string(body) != "send\n" {
				t.Fatalf("expected exactly one restart dispatch, got %q", string(body))
			}
		})
	}

	t.Run("running-migrate-blocks-restart", func(t *testing.T) {
		db := newStore(t, "running_blocks")
		const gw = "shared-restart"
		d, restartID, sends, _ := setup(t, db, gw)
		now := d.now().UnixMilli()
		check(db.Journal.PatchOperation(ctx, restartID, recoveryMap{"status": "running", "startedAt": now, "firstStartedAt": now}, nil))
		check(db.Journal.CreateOperation(ctx, recoveryMap{
			"id": "mig-running", "kind": "migrate-user", "status": "running",
			"createdAt": now - 1000, "startedAt": now - 500, "createdBy": "fixture",
			"inputUid": "u-move", "gatewayId": "shared-peer",
			"input": recoveryMap{"uid": "u-move", "userSlug": "move", "fromGatewayId": gw, "toGatewayId": "shared-peer"},
			"steps": []any{},
		}))
		op, err := db.Journal.GetOperation(ctx, restartID)
		check(err)
		if err := d.advanceOperation(ctx, *op); err != errProcessRestart {
			t.Fatalf("expected errProcessRestart for running migrate-user, got %v", err)
		}
		root, err := db.Gateways.GetRoot(ctx, gw)
		check(err)
		if root.RuntimeRestartFence != nil {
			t.Fatalf("restart fence should not be set when migrate-user is running: %v", root.RuntimeRestartFence)
		}
		if _, err := os.Stat(sends); !os.IsNotExist(err) {
			t.Fatalf("must not dispatch restart while migrate-user is running")
		}
	})

	t.Run("pending-migrate-with-user-fence-blocks-restart", func(t *testing.T) {
		db := newStore(t, "fence_blocks")
		const gw, uid = "shared-restart", "u-fenced"
		d, restartID, sends, _ := setup(t, db, gw)
		now := d.now().UnixMilli()
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: now}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: "fenced", Persona: recoveryMap{"name": "Fenced"}, CreatedAt: now, ProvisioningStartedAt: now}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: uid, Slug: "fenced", Epoch: 1, State: "serving", Source: "migrate-user", CreatedAt: now, UpdatedAt: now}))
		check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": gw, "gatewayAssignedAt": now}}, nil))
		check(db.Users.SetFence(ctx, uid, "migration", recoveryMap{"operationId": "mig-fenced"}, "absent"))
		check(db.Journal.PatchOperation(ctx, restartID, recoveryMap{"status": "running", "startedAt": now, "firstStartedAt": now}, nil))
		check(db.Journal.CreateOperation(ctx, recoveryMap{
			"id": "mig-fenced", "kind": "migrate-user", "status": "pending",
			"createdAt": now + 1000, "createdBy": "fixture",
			"inputUid": uid, "gatewayId": "shared-peer",
			"input": recoveryMap{"uid": uid, "userSlug": "fenced", "fromGatewayId": gw, "toGatewayId": "shared-peer"},
			"steps": []any{},
		}))
		op, err := db.Journal.GetOperation(ctx, restartID)
		check(err)
		if err := d.advanceOperation(ctx, *op); err != errProcessRestart {
			t.Fatalf("expected errProcessRestart when assigned user holds migration fence, got %v", err)
		}
		if _, err := os.Stat(sends); !os.IsNotExist(err) {
			t.Fatalf("must not dispatch restart while assigned user holds migration fence")
		}
	})
}
