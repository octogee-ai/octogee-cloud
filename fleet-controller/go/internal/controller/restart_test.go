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
