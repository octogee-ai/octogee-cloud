package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type wakePod struct {
	mockKubeTransport
	uid string
}

func (w *wakePod) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	response, err := (&sharedCleanupPod{}).Request(ctx, req)
	if err != nil {
		return nil, err
	}
	var list map[string]any
	if err = json.Unmarshal(response.Body, &list); err != nil {
		return nil, err
	}
	pod := list["items"].([]any)[0].(map[string]any)
	metadata := nestedMap(pod, "metadata")
	metadata["uid"] = w.uid
	nestedMap(metadata, "labels")["gateway-id"] = "shared-wake"
	for _, rows := range []any{nestedMap(pod, "spec")["containers"], nestedMap(pod, "status")["containerStatuses"]} {
		for _, entry := range rows.([]any) {
			container := entry.(map[string]any)
			name := textField(container, "name")
			if name == "gateway" {
				name = "octogee-gateway"
			}
			image := "registry/" + name + "@sha256:" + strings.Repeat("1", 64)
			container["image"], container["imageID"] = image, image
		}
	}
	response.Body, err = json.Marshal(list)
	return response, err
}

func seedWake(t *testing.T, db *platformstate.Store, payload map[string]any, at int64, rev string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug, id, prior = "u-wake", "wake", "shared-wake", "recovered-fixture"
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Wake"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Users.AddAgents(ctx, uid, []string{"octogee-wake-coach", "octogee-wake-proj-old-coach"}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "requested", "generation": 2, "sourceGatewayId": id, "sourceAssignmentEpoch": 3, "status": "requested"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": prior, "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": slug, "durableRecovery": true, "toGatewayId": id}, "restoreAttempt": map[string]any{"phase": "acknowledged", "assignmentEpoch": 3, "expectedSystemConfigCommit": rev}, "steps": []any{}}))
	op := prior
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1, UpdatedByOperationID: &op}))
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at}, "kubernetes": map[string]any{"status": "ready", "totalPods": 1, "readyPods": 1, "pods": []any{map[string]any{"uid": "wake-pod"}}, "observedAt": at}, "openclawHealthyBuild": payload["openclawSourceSha"]}))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}}, nil))
}
