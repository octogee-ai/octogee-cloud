package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type sharedCleanupPod struct {
	mockKubeTransport
	gatewayID, uid string
}

func (p *sharedCleanupPod) Request(_ context.Context, _ kube.HTTPRequest) (*kube.HTTPResponse, error) {
	image := "reg/test@sha256:" + strings.Repeat("1", 64)
	var containers []any
	for _, name := range []string{"gateway", "gateway-edge"} {
		containers = append(containers, map[string]any{"name": name, "image": image, "imageID": image, "containerID": name, "state": map[string]any{"running": map[string]any{}}})
	}
	pod := map[string]any{"metadata": map[string]any{"name": "cleanup", "uid": valueOr(p.uid, "pod"), "labels": map[string]string{"gateway-id": valueOr(p.gatewayID, "shared-cleanup")}}, "spec": map[string]any{"containers": containers}, "status": map[string]any{"phase": "Running", "podIP": "10.1.0.3", "containerStatuses": containers, "conditions": []any{map[string]string{"type": "Ready", "status": "True"}}}}
	buf, err := json.Marshal(map[string]any{"items": []any{pod}})
	return &kube.HTTPResponse{Status: 200, Body: buf}, err
}
func testStoreErasure(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id, uid, slug = "shared-cleanup", "u-cleanup", "cleanup"
	const erase, suspend, deletion = "erase-fixture", "suspend-fixture", "deletion-fixture"
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(10)}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Test"}, CreatedAt: 10, ProvisioningStartedAt: 12}))
	check(db.Users.Patch(ctx, uid, map[string]any{"accountLifecycle": map[string]any{"status": "deletion_scheduled", "deletionId": deletion, "suspendedAt": 200, "eraseAfter": 300}}, nil))
	check(db.Jobs.CreateDeletion(ctx, map[string]any{"deletionId": deletion, "uid": uid, "slug": slug, "version": 1, "status": "hibernating", "currentGatewayId": id, "requestedBy": "fixture", "requestedAt": 100, "eraseAfter": 300, "suspendedAt": 200, "suspensionOperationId": suspend, "erasureOperationId": erase, "cleanupContext": map[string]any{"uid": uid, "slug": slug, "currentGatewayId": id}}))
	for _, o := range []struct{ id, kind, status string }{{erase, "erase-user", "running"}, {suspend, "suspend-user", "succeeded"}} {
		check(db.Journal.CreateOperation(ctx, map[string]any{"id": o.id, "kind": o.kind, "status": o.status, "createdAt": 200, "startedAt": 300, "createdBy": "fixture", "input": map[string]any{"uid": uid, "deletionId": deletion}, "steps": []any{map[string]any{"name": "unmount-gateway", "status": "done"}}}))
	}
	op, err := db.Journal.GetOperation(ctx, erase)
	check(err)
	job, err := db.Jobs.GetDeletion(ctx, deletion)
	check(err)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	priv := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	started := 100
	attempts := 0
	pod := &sharedCleanupPod{uid: "pod"}
	customers, movingIn, confirmed := []any{"neighbor"}, []any{}, false
	shared := &surge.SurgeRuntimeClient{PrivateKey: priv, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		r := httptest.NewRecorder()
		out := map[string]any{"gatewayId": id, "podUid": pod.uid, "startedAt": started, "customers": customers, "migratingIn": movingIn, "status": "ready"}
		if req.URL.Path == "/unmount/"+id {
			attempts++
			var input map[string]any
			check(json.NewDecoder(req.Body).Decode(&input))
			out = input
			scope := nestedMap(out, "agentStoreErasure")
			if input["migrationId"] != "erase-erase-fixture-claim-300" || scope["podUid"] != pod.uid || scope["agentIds"].([]any)[0] != "octogee-cleanup-coach" {
				t.Fatal("missing cleanup scope")
			}
			if !confirmed {
				scope["agentIds"] = []any{}
			}
		}
		check(json.NewEncoder(r).Encode(out))
		return r.Result(), nil
	})}
	d := deploymentReconciler{store: db, k8s: kube.NewClient("fixture", pod), namespace: "fixture", surge: shared, now: func() time.Time { return time.UnixMilli(500) }}
	e := storeErasure{d: &d, op: *op, job: *job, uid: uid, slug: slug, cell: defaultCell}
	target := func(schema, agent string) migration.ErasureTarget {
		return migration.ErasureTarget{Schema: schema, OID: "123", Owner: "fixture", Family: "agent", Role: "agent", AgentID: agent, StoreID: "11111111-2222-3333-4444-555555555555"}
	}
	targets := []migration.ErasureTarget{target("coach", "octogee-cleanup-coach"), target("project", "octogee-cleanup-proj-1-coach")}
	stopped := func(targets []migration.ErasureTarget) error {
		_, err := e.stopped(ctx, "fixture", targets)
		return err
	}
	refused := func(reason string, unmounts int) {
		t.Helper()
		before := attempts
		if stopped(targets) == nil {
			t.Fatalf("accepted %s", reason)
		}
		if attempts != before+unmounts {
			t.Fatalf("%s: %d unmounts", reason, attempts-before)
		}
	}
	proven := func(reason string, unmounts int) {
		t.Helper()
		before := attempts
		for range 2 {
			check(stopped(targets))
		}
		if attempts != before+unmounts {
			t.Fatalf("%s: %d unmounts", reason, attempts-before)
		}
	}
	refused("incomplete shared unmount coverage", 1)
	pod.uid = "replaced-during-cleanup"
	refused("incomplete coverage on a replaced pod", 1)
	confirmed = true
	proven("a cleanup that its first pod did not finish", 1)

	bound, err := e.bind(ctx, targets)
	check(err)
	frozen, err := e.bind(ctx, nil)
	check(err)
	if !slices.Equal(bound, targets) || !slices.Equal(frozen, targets) {
		t.Fatal("lost erasure admission")
	}
	started++
	proven("a restarted gateway process", 1)

	pod.uid = "replaced-after-cleanup"
	customers = []any{"neighbor", slug}
	refused("a replaced pod that serves the user", 0)
	customers, movingIn = []any{"neighbor"}, []any{slug}
	refused("a replaced pod that receives the user", 0)
	movingIn, confirmed = []any{}, false
	refused("a replaced pod that did not confirm the cleanup", 1)
	confirmed = true
	all := targets
	targets = append(slices.Clone(all), target("late", "octogee-cleanup-proj-2-coach"))
	refused("an agent that the first cleanup did not cover", 0)
	targets = all
	proven("a replaced pod", 1)

	job, err = db.Jobs.GetDeletion(ctx, deletion)
	check(err)
	e.job = *job
	targets = all[1:]
	proven("a retry after some stores were dropped", 0)
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": 500}, nil))
	if _, err := e.bind(ctx, nil); err == nil {
		t.Fatal("lost erasure claim ignored")
	}
}
