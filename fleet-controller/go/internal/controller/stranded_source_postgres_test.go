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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type strandedPods struct {
	sharedRebuildPods
	controller *kube.HTTPResponse
}

func (p *strandedPods) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if strings.HasSuffix(req.Path, "/pods/fleet") {
		return p.controller, nil
	}
	return p.sharedRebuildPods.Request(ctx, req)
}

func TestPostgresStrandedSourceCallsOnlyWhatItOwns(t *testing.T) {
	db, closeStore := openWakeTestStore(t)
	t.Cleanup(closeStore)
	shared, builder := "shared-t"+fixtureSuffix(), "builder-"+fixtureSuffix()
	seedSharedGateways(t, db, shared)
	seedWakeGateway(t, db, builder, "isolated", nil, "running")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.Gateways.PatchRoot(t.Context(), builder, map[string]any{"ownerUid": "u-alice", "builderSlug": "alice"}, nil))
	image := "registry/gateway@sha256:" + strings.Repeat("a", 64)
	pod := surge.SurgePod{UID: "pod-1", Name: "gateway-pod", PodIP: "10.0.0.2", ObservedGatewayImage: image, ObservedEdgeImage: image}
	pods := &strandedPods{sharedRebuildPods: sharedRebuildPods{endpoints: map[string]surge.SurgePod{shared: pod, builder: pod}}}
	var sent []map[string]any
	d := &deploymentReconciler{namespace: "ns", store: db, now: time.Now, k8s: kube.NewClient("ns", pods),
		surge: &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			var body map[string]any
			check(json.NewDecoder(req.Body).Decode(&body))
			sent = append(sent, body)
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString(`{"imported":false}`)
			return rec.Result(), nil
		})}}
	call := func(id, migration, slug, action string) error {
		t.Helper()
		sent = nil
		_, err := d.strandedSourceRPC(t.Context(), id, migration, slug, action, map[string]any{"mode": "final"})
		return err
	}
	refused := func(err error, message string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), message) || len(sent) != 0 {
			t.Errorf("got %v after %d gateway calls, want %q", err, len(sent), message)
		}
	}

	refused(call(builder, "mig-owner", "bob", "resume"), "gateway owner changed")
	if err := call(builder, "mig-owner", "alice", "resume"); err != nil && strings.Contains(err.Error(), "owner changed") {
		t.Error("the gateway's own user was refused", err)
	}

	restarts := 1
	running := func(uid string, count int) *kube.HTTPResponse {
		return &kube.HTTPResponse{Status: 200, Body: fmt.Appendf(nil, `{"metadata":{"name":"fleet","uid":%q},"status":{"containerStatuses":[{"name":"glm-controller","restartCount":%d}]}}`, uid, count)}
	}
	claim := func(migration string, change func(*platformstate.MigrationTransferTask)) {
		t.Helper()
		task := platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(migration, "final"), Kind: "user-transfer", MigrationID: migration, Slug: "alice", Mode: "final",
			SourceGatewayID: "shared-source", TargetGatewayID: shared, Status: "running", Attempt: 1, AttemptID: "attempt-1", CreatedAt: 1, UpdatedAt: 1, StartedAt: 1,
			LeasePod: &platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "live"}, LeaseRestartCount: &restarts}
		if change != nil {
			change(&task)
		}
		check(db.MigrationTasks.Claim(t.Context(), task, "", true))
	}
	const live = "transfer owner may still be running"
	claim("mig-copy", nil)
	for _, tc := range []struct {
		name       string
		controller *kube.HTTPResponse
		message    string
	}{
		{"the controller that owns the copy still runs", running("live", 1), live},
		{"its state cannot be read", &kube.HTTPResponse{Status: 403}, live},
		{"it restarted", running("live", 2), ""},
		{"another controller replaced it", running("next", 0), ""},
		{"it is gone", &kube.HTTPResponse{Status: 404}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods.controller = tc.controller
			err := call(shared, "mig-copy", "alice", "abort-rsync-import")
			if tc.message != "" {
				refused(err, tc.message)
			} else if err != nil || len(sent) != 1 || sent[0]["transferAttemptId"] != "attempt-1" {
				t.Errorf("%v, sent %v", err, sent)
			}
		})
	}

	claim("mig-other-user", func(task *platformstate.MigrationTransferTask) { task.Slug = "bob" })
	claim("mig-other-target", func(task *platformstate.MigrationTransferTask) { task.TargetGatewayID = "shared-other" })
	for _, migration := range []string{"mig-other-user", "mig-other-target"} {
		refused(call(shared, migration, "alice", "abort-rsync-import"), "transfer cleanup identity changed")
	}
	check(db.Gateways.PatchRoot(t.Context(), shared, map[string]any{"desiredStatus": "retired"}, nil))
	refused(call(shared, "mig-copy", "alice", "resume"), "gateway unavailable")
}
