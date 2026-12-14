package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type prelaunchTransport struct {
	mockKubeTransport
	pod kube.K8sObject
}

func (p *prelaunchTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method != "GET" || req.Path != "/api/v1/namespaces/ns/pods" {
		return nil, fmt.Errorf("wrong observation %s", req.Path)
	}
	out, _ := json.Marshal(map[string]any{"items": []kube.K8sObject{p.pod}})
	return &kube.HTTPResponse{Status: 200, Body: out}, nil
}

func testOperatorPrelaunch(t *testing.T, db *platformstate.Store, id, key string) *prelaunchTransport {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	tag := "aaaaaaa@sha256:" + strings.Repeat("1", 64)
	payload, err := artifact("reg/octogee-gateway", tag, tag, "reg/gateway-edge", tag, strings.Repeat("a", 40))
	check(err)
	rel := &platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	check(db.Gateways.CreateInitialRelease(ctx, *rel))
	tr := &prelaunchTransport{}
	d := &deploymentReconciler{namespace: "ns", store: db, k8s: kube.NewClient("ns", tr), now: time.Now}
	obs := &tr.pod
	obs.Metadata.Name = "target"
	obs.Metadata.UID = "dst"
	obs.Metadata.Labels = map[string]string{"gateway-id": id}
	opts, _, err := d.releaseOptions(t.Context(), *root, rel)
	check(err)
	check(d.recordDeployment(ctx, *root, opts, false))
	gw, edge := opts.ImageRepository+":"+tag, opts.GatewayEdgeImageRepository+":"+tag
	obs.Spec = map[string]any{"containers": []any{map[string]any{"name": "gateway", "image": gw}, map[string]any{"name": "gateway-edge", "image": edge}}}
	status := func(name, img string) map[string]any {
		return map[string]any{"name": name, "imageID": surge.ImmutableImage(img), "containerID": name + "-identity", "state": map[string]any{"running": map[string]any{}}}
	}
	obs.Status = map[string]any{"phase": "Running", "podIP": "10.0.0.2", "containerStatuses": []any{status("gateway", gw), status("gateway-edge", edge)}}
	current := &helm.HelmInstance{Replicas: opts.Replicas, DeploymentIntentFingerprint: opts.DeploymentIntentFingerprint}
	current.Image.Repository = opts.ImageRepository
	current.Image.Tag = tag
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	generation, uid, migration := 2, "dst", ""
	d.surge = prelaunchClient(t, id, key, "dst", "aaaaaaa", &generation, &uid, &migration)
	run := func(ok bool) {
		t.Helper()
		err := d.reconcilePod(ctx, *root, rel, current, rt, false)
		if (err == nil) != ok {
			t.Fatal("held claim", ok, err)
		}
		observed, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if (observed.LiveRelease != nil) != ok {
			t.Fatal("unexpected prelaunch admission")
		}
	}
	run(false)
	generation = 1
	uid = "other"
	run(false)
	uid = "dst"
	migration = "mig-stale"
	run(false)
	migration = ""
	run(true)
	if _, err := d.movePod(ctx, id); err == nil {
		t.Fatal("unready migration source admitted")
	}
	return tr
}

func prelaunchClient(t *testing.T, id, key, pod, version string, generation *int, uid, migration *string) *surge.SurgeRuntimeClient {
	return &surge.SurgeRuntimeClient{PrivateKey: key, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch req.URL.Path {
		case "/health":
			fmt.Fprintf(w, `{"podUid":%q,"status":"booting","rsyncAttemptFencing":true}`, pod)
		case "/surge-ready":
			w.WriteHeader(503)
			w.WriteString(`{"handoffReleased":false,"openclawUp":false,"prelaunchState":"held"}`)
		case "/fleet-state/" + id:
			if req.Method != "POST" || req.Header.Get("X-Fleet-Controller-Signature") == "" {
				t.Fatal("unsigned prelaunch probe")
			}
			process := map[string]any{"state": "held"}
			if *migration != "" {
				process["migrationId"] = *migration
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"podUid": uid, "gatewayId": id, "startedAt": 100, "status": "booting", "version": version, "customers": []string{}, "migratingIn": []string{}, "configuredBuilder": map[string]any{"state": "claimed", "generation": generation}, "openclawProcess": process}); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal(req.URL.Path)
		}
		return w.Result(), nil
	})}
}
