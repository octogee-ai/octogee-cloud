package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestSelectOperationsAllowsTargetRolloutForStallParkedIsolatedMove(t *testing.T) {
	targetID := "residentretained-m-732cd511"
	sourceID := "shared-20908a366510"
	uid := "u-resident"
	laneVM := "builder-vm"
	laneCluster := "cluster"
	started := int64(100)

	parkedMove := platformstate.OperationRecord{
		ID:        "builder-activate-" + targetID + "-g26",
		Kind:      "migrate-user",
		Status:    "running",
		CreatedAt: 100,
		StartedAt: &started,
		GatewayID: &targetID,
		InputUID:  &uid,
		Input: map[string]any{
			"uid":           uid,
			"userSlug":      "resident",
			"source":        "builder-activation-lease",
			"fromGatewayId": sourceID,
			"toGatewayId":   targetID,
		},
		StallPark: map[string]any{"parkedAt": int64(150), "claimStartedAt": started},
	}
	targetRollout := platformstate.OperationRecord{
		ID:          "rollout-target-24",
		Kind:        "rollout",
		Status:      "pending",
		CreatedAt:   200,
		GatewayID:   &targetID,
		RolloutLane: &laneVM,
		Input:       map[string]any{"gatewayId": targetID, "targetRelease": 24},
	}
	secondTargetRollout := platformstate.OperationRecord{
		ID:          "rollout-target-25",
		Kind:        "rollout",
		Status:      "pending",
		CreatedAt:   210,
		GatewayID:   &targetID,
		RolloutLane: &laneCluster,
		Input:       map[string]any{"gatewayId": targetID, "targetRelease": 25},
	}
	sourceRollout := platformstate.OperationRecord{
		ID:          "rollout-shared-source",
		Kind:        "rollout",
		Status:      "pending",
		CreatedAt:   220,
		GatewayID:   &sourceID,
		RolloutLane: &laneCluster,
		Input:       map[string]any{"gatewayId": sourceID, "targetRelease": 2},
	}
	userErase := platformstate.OperationRecord{
		ID:        "erase-owner",
		Kind:      "erase-user",
		Status:    "pending",
		CreatedAt: 230,
		InputUID:  &uid,
		Input:     map[string]any{"uid": uid, "deletionId": "del-1"},
	}

	selected := selectWithTargets([]platformstate.OperationRecord{
		parkedMove, targetRollout, secondTargetRollout, sourceRollout, userErase,
	}, 300, nil)
	if len(selected) != 1 || selected[0].ID != targetRollout.ID {
		t.Fatalf("expected only targetRollout to be selected alongside stall-parked move, got %+v", selected)
	}

	// Once targetRollout is running, subsequent ticks must continue selecting it.
	runningRollout := targetRollout
	rolloutStart := int64(250)
	runningRollout.Status = "running"
	runningRollout.StartedAt = &rolloutStart
	selected = selectWithTargets([]platformstate.OperationRecord{
		parkedMove, runningRollout, secondTargetRollout, sourceRollout,
	}, 310, nil)
	if len(selected) != 1 || selected[0].ID != runningRollout.ID {
		t.Fatalf("expected running targetRollout to remain runnable, got %+v", selected)
	}

	// When the previously stall-parked move is resumed, it yields to an active target rollout
	// so an operator can deploy a fix without waiting 30m for re-park, then runs once settled.
	resumedStalledMove := parkedMove
	resumedStalledMove.StallPark = map[string]any{"parkedAt": int64(150), "claimStartedAt": started, "resumedAt": int64(320)}
	resumedStalledMove.Output = map[string]any{"sharedMoveVersion": "1"}
	selected = selectWithTargets([]platformstate.OperationRecord{
		resumedStalledMove, targetRollout, secondTargetRollout, sourceRollout, userErase,
	}, 330, nil)
	if len(selected) != 1 || selected[0].ID != targetRollout.ID {
		t.Fatalf("expected resumed stall-parked move to yield to targetRollout, got %+v", selected)
	}
	selected = selectWithTargets([]platformstate.OperationRecord{
		resumedStalledMove, sourceRollout, userErase,
	}, 330, nil)
	if len(selected) != 1 || selected[0].ID != resumedStalledMove.ID {
		t.Fatalf("expected resumed stall-parked move to run once no targetRollout is active, got %+v", selected)
	}

	// An ordinary running move that has never stall-parked must still block targetRollout.
	neverParkedMove := parkedMove
	neverParkedMove.StallPark = nil
	neverParkedMove.Output = map[string]any{"sharedMoveVersion": "1"}
	selected = selectWithTargets([]platformstate.OperationRecord{
		neverParkedMove, targetRollout,
	}, 330, nil)
	if len(selected) != 1 || selected[0].ID != neverParkedMove.ID {
		t.Fatalf("expected never-parked active move to block targetRollout, got %+v", selected)
	}
}

type parkedDeployKubeTransport struct {
	vmChartTransport
	namespace      string
	controllerName string
	controllerUID  string
	sharedID       string
	sharedPodUID   string
	sharedPodIP    string
	sharedDigest   string
}

func (k *parkedDeployKubeTransport) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method == "GET" && req.Path == "/api/v1/namespaces/"+k.namespace+"/pods/"+k.controllerName {
		body := fmt.Sprintf(
			`{"metadata":{"name":%q,"uid":%q},"status":{"phase":"Running","containerStatuses":[{"name":"glm-controller","restartCount":0,"state":{"running":{}}}]}}`,
			k.controllerName, k.controllerUID,
		)
		return &kube.HTTPResponse{Status: 200, Body: []byte(body)}, nil
	}
	if req.Method == "GET" && req.Path == "/api/v1/namespaces/"+k.namespace+"/pods" {
		items := []any{}
		if req.Query["labelSelector"] == "app=octogee-gateway,gateway-id="+k.sharedID || req.Query["labelSelector"] == "app=octogee-gateway" {
			gwTag := "aaaaaaa-oc2026.12.13@" + k.sharedDigest
			items = append(items, map[string]any{
				"metadata": map[string]any{
					"name":      k.sharedPodUID,
					"uid":       k.sharedPodUID,
					"namespace": k.namespace,
					"labels":    map[string]any{"app": "octogee-gateway", "gateway-id": k.sharedID},
				},
				"spec": map[string]any{
					"containers": []any{
						map[string]any{"name": "gateway", "image": "registry/octogee-gateway:" + gwTag},
						map[string]any{"name": "gateway-edge", "image": "registry/gateway-edge:" + gwTag},
					},
				},
				"status": map[string]any{
					"phase":      "Running",
					"podIP":      k.sharedPodIP,
					"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
					"containerStatuses": []any{
						map[string]any{
							"name":        "gateway",
							"containerID": "containerd://" + k.sharedPodUID + "-gw",
							"imageID":     "registry/octogee-gateway@" + k.sharedDigest,
							"state":       map[string]any{"running": map[string]any{}},
						},
						map[string]any{
							"name":        "gateway-edge",
							"containerID": "containerd://" + k.sharedPodUID + "-edge",
							"imageID":     "registry/gateway-edge@" + k.sharedDigest,
							"state":       map[string]any{"running": map[string]any{}},
						},
					},
				},
			})
		}
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": "1"}, "items": items})
		return &kube.HTTPResponse{Status: 200, Body: body}, err
	}
	return k.vmChartTransport.Request(ctx, req)
}

func TestPostgresDeployToStallParkedActivationTarget(t *testing.T) {
	t.Run("before claim", func(t *testing.T) { testParkedDeploy(t, true) })
	t.Run("during import", func(t *testing.T) { testParkedDeploy(t, false) })
}

func testParkedDeploy(t *testing.T, unclaimed bool) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type rec = map[string]any
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-parked-activation-deploy-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_parked_deploy_%t_%d", unclaimed, time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))

	id := "residentretained-m-732cd511"
	source := "shared-20908a366510"
	sharedPodUID := "pod-shared-src"
	sharedPodIP := "10.0.1.5"
	targetIP := "10.1.1.2"
	uid := "u-resident"
	slug := "resident"
	agent := "octogee-" + slug + "-coach"
	gen := 26
	leaseID := "lease-g26"
	moveID := fmt.Sprintf("builder-activate-%s-g%d", id, gen)
	migID := "mig-" + moveID
	podUID := compute.GatewayVMPodName(id, "123")

	digest1 := "sha256:" + strings.Repeat("1", 64)
	digest2 := "sha256:" + strings.Repeat("2", 64)
	digest3 := "sha256:" + strings.Repeat("3", 64)
	digest4 := "sha256:" + strings.Repeat("4", 64)
	openclawSHA := strings.Repeat("f", 40)
	openclawSHA3 := strings.Repeat("e", 40)
	buildSHA2 := strings.Repeat("b", 40)
	buildSHA3 := strings.Repeat("c", 40)
	buildSHA4 := strings.Repeat("d", 40)
	tagFor := func(d string) string { return "aaaaaaa-oc2026.12.13@" + d }
	payloadFor := func(d string) rec {
		img := func(name string) rec { return rec{"imageRepository": "registry/" + name, "imageTag": tagFor(d)} }
		p := img("octogee-gateway")
		p["profileImages"] = rec{"isolated": img("octogee-gateway-builder")}
		p["gatewayEdgeImage"] = img("gateway-edge")
		p["openclawSourceSha"] = openclawSHA
		return p
	}
	payload1 := payloadFor(digest1)
	payload2 := payloadFor(digest2)
	payload3 := payloadFor(digest3)
	payload4 := payloadFor(digest4)
	// Daily OpenClaw refresh within the same -oc2026.12.13 release tag.
	payload3["openclawSourceSha"] = openclawSHA3
	payload4["openclawSourceSha"] = openclawSHA3

	container := func(name, repo, digest string) rec {
		ref := "registry/" + repo + "@" + digest
		return rec{"name": name, "running": true, "imageReference": ref, "digests": []any{ref}}
	}

	home := rec{"id": "33", "sizeGb": 30, "source": "projects/project/zones/zone/disks/home"}
	alloc := rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": leaseID, "generation": gen, "claimedByUid": uid}

	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 50, "updatedBy": "glm-controller-disposable-gateway",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
		"sizingTier": "m", "sizingProfile": "retained", "ownerUid": uid, "builderSlug": slug, "allocation": alloc,
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload1, PayloadHash: helm.CanonicalFingerprint(payload1),
	}))
	// Source shared gateway stays on release 1 (payload1) throughout, because
	// refuseSharedReleaseDuringMove blocks deploying a shared gateway while a move is active.
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload1, PayloadHash: helm.CanonicalFingerprint(payload1),
	}))

	epoch := 4
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Resident"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed-activation"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: source, UID: uid, Slug: slug, State: "serving", Epoch: epoch,
			Source: "onboarding", CreatedAt: 50, UpdatedAt: 50,
		}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, rec{
			"openclaw": rec{"status": "complete"},
			"gateway":  rec{"gatewayId": source, "gatewayAssignedAt": 50},
			"home":     rec{"homeDisk": home},
		}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"leaseId": leaseID, "generation": gen, "sourceGatewayId": source, "sourceAssignmentEpoch": epoch,
		"targetGatewayId": id, "status": "activating", "activationOperationId": moveID, "builderSlug": slug,
	}, platformstate.ActivationLeaseFence{HasLeaseID: false}))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{
		Kind: "agent", AgentID: agent,
		GatewayID: &source, AssignmentEpoch: &epoch,
		StoreID: "11111111-2222-4333-8444-555555555555", Schema: "agent_resident", RecordedAt: 50,
	}))

	// Queue pending builder-activate operation so SharedMove.Run itself writes the real
	// claim checkpoint (identity, targetEndpoint, sourceEndpoint, schedulerHandoff).
	check(db.Journal.CreateOperation(ctx, rec{
		"id": moveID, "kind": "migrate-user", "origin": "automatic", "status": "pending",
		"createdAt": 95, "createdBy": "glm-controller-placement-policy", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "userSlug": slug, "source": "builder-activation-lease",
			"fromGatewayId": source, "toGatewayId": id,
		},
		"steps": []any{},
	}))

	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": source, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"openclawHealthyBuild": openclawSHA,
		"helm":                 rec{"imageTag": tagFor(digest1)},
		"lastError":            rec{},
		"heartbeat": rec{
			"status": "ready", "startedAt": 10, "lastHeartbeatAt": 95,
			"mountedCustomers": []string{slug},
		},
		"kubernetes": rec{
			"status": "ready", "totalPods": 1, "readyPods": 1,
			"pods": []any{rec{"uid": sharedPodUID}}, "observedAt": 95,
		},
	}))

	heldSample := rec{
		"instanceId": "123", "observedAt": 95, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": rec{}, "lastError": rec{},
		"heartbeat": rec{
			"status": "booting", "startedAt": 85, "lastHeartbeatAt": 95,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vm": rec{
			"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": targetIP,
			"status": "RUNNING", "startedAt": 80, "provisioningModel": "STANDARD",
		},
		"vmInstance":     rec{"replicas": 1, "ownerUid": uid, "builderSlug": slug},
		"vmHome":         rec{"checkpointAcknowledgedAt": 40, "lastCheckpoint": rec{"instanceId": "123", "completedAt": 45}},
		"vmBootRecovery": heldSample,
		"vmImages": rec{
			"instanceId": "123", "observedAt": 95,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest1),
				container("gateway-edge", "gateway-edge", digest1),
			},
		},
	}))

	now := int64(100)
	guest := &warmVM{
		testVM: testVM{state: compute.VmDescription{
			ID: "123", Name: "name", Zone: "zone", InternalIP: targetIP,
			Status:            "RUNNING",
			ProvisioningModel: compute.ProvisioningStandard,
			Metadata: map[string]string{
				"gateway-id":        id,
				"octogee-owner-uid": uid,
				"gateway-image":     "registry/octogee-gateway-builder@" + digest1,
			},
		}},
		disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"},
	}

	kubeTransport := &parkedDeployKubeTransport{
		namespace:      "fixture",
		controllerName: "glm-controller-0",
		controllerUID:  "pod-controller",
		sharedID:       source,
		sharedPodUID:   sharedPodUID,
		sharedPodIP:    sharedPodIP,
		sharedDigest:   digest1,
	}

	prelaunchState := "held"
	targetServing := false
	sourceUnmounted := false
	failFinalImport := true
	failRestoreOnce := true
	finalImportFailures := 0
	sends := map[string]int{}

	key := testFleetKey(t)
	var d deploymentReconciler
	surgeClient := &surge.SurgeRuntimeClient{
		PrivateKey: key,
		Now:        func() time.Time { return time.UnixMilli(now) },
		Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			host := req.URL.Hostname()
			w := httptest.NewRecorder()
			isSource := host == sharedPodIP
			switch req.URL.Path {
			case "/health":
				if isSource {
					fmt.Fprintf(w, `{"podUid":%q,"status":"ready","rsyncAttemptFencing":true}`, sharedPodUID)
				} else {
					status := "booting"
					if targetServing {
						status = "ready"
					}
					fmt.Fprintf(w, `{"podUid":%q,"status":%q,"rsyncAttemptFencing":true}`, podUID, status)
				}
				return w.Result(), nil
			case "/surge-ready":
				if isSource {
					fmt.Fprintf(w, `{"handoffReleased":true,"openclawUp":true,"prelaunchState":"none"}`)
				} else if targetServing {
					_ = json.NewEncoder(w).Encode(rec{
						"handoffReleased": true,
						"openclawUp":      true,
						"prelaunchState":  "serving",
						"terminalTarget": rec{
							"migrationId":       migID,
							"slug":              slug,
							"targetPodUid":      podUID,
							"processHeld":       false,
							"completionStarted": true,
						},
					})
				} else {
					w.WriteHeader(503)
					fmt.Fprintf(w, `{"handoffReleased":false,"openclawUp":false,"prelaunchState":%q}`, prelaunchState)
				}
				return w.Result(), nil
			case "/fleet-state/" + source:
				customers := []string{slug}
				if sourceUnmounted {
					customers = []string{}
				}
				_ = json.NewEncoder(w).Encode(rec{
					"podUid": sharedPodUID, "gatewayId": source, "startedAt": 10, "status": "ready",
					"version": "aaaaaaa-oc2026.12.13", "customers": customers, "migratingIn": []string{},
					"privateProjectAgentWorkspace": map[string]bool{slug: false},
				})
				return w.Result(), nil
			case "/fleet-state/" + id:
				if targetServing {
					_ = json.NewEncoder(w).Encode(rec{
						"podUid": podUID, "gatewayId": id, "startedAt": 100, "status": "ready",
						"version": "aaaaaaa-oc2026.12.13", "customers": []string{slug}, "migratingIn": []string{},
						"configuredBuilder":            rec{"state": "claimed", "generation": gen},
						"openclawProcess":              rec{"state": "serving"},
						"privateProjectAgentWorkspace": map[string]bool{slug: false},
					})
				} else {
					migrating := []string{}
					proc := rec{"state": prelaunchState}
					if prelaunchState == "hydrated" {
						migrating = []string{slug}
						proc["migrationId"] = migID
					}
					_ = json.NewEncoder(w).Encode(rec{
						"podUid": podUID, "gatewayId": id, "startedAt": 100, "status": "booting",
						"version": "aaaaaaa-oc2026.12.13", "customers": []string{}, "migratingIn": migrating,
						"configuredBuilder":            rec{"state": "claimed", "generation": gen},
						"openclawProcess":              proc,
						"privateProjectAgentWorkspace": map[string]bool{slug: false},
					})
				}
				return w.Result(), nil
			}

			var body rec
			check(json.NewDecoder(req.Body).Decode(&body))
			action := strings.Split(req.URL.Path, "/")[1]
			rsp := rec{"slug": slug, "migrationId": migID}
			switch action {
			case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
				mode := fmt.Sprint(body["mode"])
				keyName := action + "-" + mode
				sends[keyName]++
				if action == "prepare-rsync-import" {
					prelaunchState = "hydrated"
				}
				if action == "finish-rsync-import" && mode == "pre" {
					if body["preserveSource"] != true || body["loadStrategy"] != "expedited" {
						t.Fatalf("expected pre finish-rsync-import to keep preserveSource=true and loadStrategy=expedited, got %v", body)
					}
				}
				if action == "finish-rsync-import" && mode == "final" {
					if !targetServing && body["readBuilderHandoffOnly"] == true {
						w.WriteHeader(http.StatusNotFound)
						w.WriteString(`{"error":"Builder handoff acknowledgment unavailable"}`)
						return w.Result(), nil
					}
					if !targetServing {
						// Real gateway-supervisor (rsync_http.go:323, rsync_delivery.go:254) rejects preserveSource=true
						// on a held Builder target and requires omitting preserveSource and loadStrategy while sending
						// acknowledgeBuilderHandoff=true.
						if _, hasPreserve := body["preserveSource"]; hasPreserve {
							w.WriteHeader(http.StatusConflict)
							w.WriteString(`{"error":"migration import busy or held"}`)
							return w.Result(), nil
						}
						if _, hasLoad := body["loadStrategy"]; hasLoad {
							w.WriteHeader(http.StatusConflict)
							w.WriteString(`{"error":"migration import busy or held"}`)
							return w.Result(), nil
						}
						if body["acknowledgeBuilderHandoff"] != true {
							w.WriteHeader(http.StatusBadRequest)
							w.WriteString(`{"error":"invalid Builder handoff request"}`)
							return w.Result(), nil
						}
					}
					if failFinalImport {
						finalImportFailures++
						w.WriteHeader(http.StatusInternalServerError)
						w.WriteString(`{"error":"publish-agent-layout failed"}`)
						return w.Result(), nil
					}
					// releaseHeld -> finish -> release-target releases OpenClaw with terminalTarget before returning ACK.
					targetServing = true
					op, e := db.Journal.GetOperation(ctx, moveID)
					check(e)
					rsp["builderHandoff"] = rec{
						"uid": uid, "slug": slug, "migrationId": migID,
						"sourceGatewayId": source, "gatewayId": id, "sourceEpoch": epoch,
						"claimStartedAt": *op.StartedAt, "targetPodUid": podUID,
						"systemConfigCommit": strings.Repeat("a", 40),
						"transferAttemptId":  body["transferAttemptId"],
					}
				}
				rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
			case "abort-rsync-import":
				sends[action]++
				rsp["imported"] = false
			case "quiesce":
				sends[action]++
				rsp["drained"], rsp["runningCount"] = true, 0
			case "schedules":
				opName := fmt.Sprint(body["op"])
				sends["schedules-"+opName]++
				rsp["op"] = opName
				switch opName {
				case "snapshot":
					rsp["records"] = []any{rec{"agentId": agent, "job": rec{"name": "daily", "enabled": true}, "sourceJobId": "job-1"}}
					rsp["skipped"] = []any{}
				case "remove":
					rsp["removed"], rsp["failed"] = 1, []any{}
				case "restore":
					if failRestoreOnce {
						failRestoreOnce = false
						w.WriteHeader(http.StatusServiceUnavailable)
						w.WriteString(`{"error":"scheduler warming"}`)
						return w.Result(), nil
					}
					rsp["created"], rsp["existing"], rsp["failed"] = 1, 0, []any{}
				default:
					t.Fatalf("unexpected schedule op %s", opName)
				}
			case "flush":
				sends[action]++
				rsp["ok"] = true
			case "resume":
				sends[action]++
				rsp["resumed"] = true
				if body["role"] == "target" {
					targetServing = true
					op, e := db.Journal.GetOperation(ctx, moveID)
					check(e)
					u, e := db.Users.Get(ctx, uid)
					check(e)
					u.ActivationLease["status"] = "active"
					u.ActivationLease["activeAt"] = *op.CutoverCommittedAt + 1
					check(db.Users.SetActivationLease(ctx, uid, u.ActivationLease, platformstate.ActivationLeaseFence{Statuses: []string{"activating"}}))
					bundleLive, _, e := db.Gateways.GetVMRuntime(ctx, id)
					check(e)
					check(db.FleetRegistry.Patch(ctx, id, rec{
						"openclawHealthyBuild": openclawSHA3,
						"vmBootRecovery": rec{
							"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": true,
							"freeBytes": int64(3 << 30), "bundleVersion": bundleLive["version"],
							"currentPointId": "boot-" + strings.Repeat("a", 32),
						},
						"heartbeat": rec{
							"status": "ready", "startedAt": now - 5, "lastHeartbeatAt": now,
							"mountedCustomers":  []string{slug},
							"openclawProcess":   rec{"state": "serving"},
							"configuredBuilder": rec{"state": "claimed", "generation": gen},
						},
					}, nil))
				}
			case "unmount":
				sends[action]++
				sourceUnmounted = true
				rsp["unmounted"] = true
			default:
				t.Fatalf("unexpected POST action %s (%s)", action, req.URL.Path)
			}
			check(json.NewEncoder(w).Encode(rsp))
			return w.Result(), nil
		}),
	}

	d = deploymentReconciler{
		store:              db,
		k8s:                kube.NewClient("fixture", kubeTransport),
		vm:                 guest,
		surge:              surgeClient,
		chart:              "../../../../charts/octogee-gateway",
		chartFP:            strings.Repeat("1", 64),
		namespace:          "fixture",
		releaseEnvironment: "test",
		now:                func() time.Time { return time.UnixMilli(now) },
		env: map[string]string{
			"POD_NAME":                       "glm-controller-0",
			"POD_UID":                        "pod-controller",
			"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn,
			"OPENCLAW_AGENT_STORE_DSN":       dsn,
			"GATEWAY_VALUES_FILE":            values,
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`,
		},
	}
	d.storeHandoff = func(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error, mode storeHandoffMode) ([]migration.SourceAnchor, error) {
		if err := checkClaim(ctx); err != nil {
			return nil, err
		}
		h, _, err := d.resolveHandoff(ctx, in, mode)
		if err != nil {
			return nil, err
		}
		return h.Anchors, checkClaim(ctx)
	}

	// Render initial release-1 VM runtime bundle before starting the activation move.
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	rel1, err := db.Gateways.GetRelease(ctx, id, 1)
	check(err)
	user1, err := db.Users.Get(ctx, uid)
	check(err)
	opts1, _, err := d.vmReleaseOptions(ctx, *root, rt, rel1)
	check(err)
	bridge1, err := d.bridgeIP(ctx)
	check(err)
	bundle1, err := d.renderVMRelease(ctx, *root, rt, user1, opts1, bridge1, nil)
	check(err)
	check(db.Gateways.PutVMRuntime(ctx, id, bundle1))
	now += 10
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": rec{
			"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": false,
			"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
		},
		"heartbeat": rec{
			"status": "booting", "startedAt": 85, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest1),
				container("gateway-edge", "gateway-edge", digest1),
			},
		},
	}, nil))

	var priorAttempt int
	if unclaimed {
		op, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		check(d.journalStall(ctx, *op, operationStall{reason: "repeated-failure", attempts: 3, streak: 3, stuck: 96, stalled: 99, cause: "target readiness unavailable"}, now, true))
		for _, field := range []string{"sourceAssignmentEpoch", "sourceGatewayId", "activationOperationId", "generation", "leaseId"} {
			stale := *user1
			stale.ActivationLease = maps.Clone(user1.ActivationLease)
			delete(stale.ActivationLease, field)
			_, ok, e := parkedActivationTarget(ctx, db, *root, &stale)
			check(e)
			if ok {
				t.Fatalf("permitted rollout without %s", field)
			}
		}
		parked, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		for name, mutate := range map[string]func(*platformstate.OperationRecord){
			"cancelled":    func(o *platformstate.OperationRecord) { o.CancellationRequestedAt = &now },
			"superseded":   func(o *platformstate.OperationRecord) { o.SupersededBy = rec{} },
			"claimed":      func(o *platformstate.OperationRecord) { o.FirstStartedAt = &now },
			"transfer":     func(o *platformstate.OperationRecord) { o.SourceTransferExecution = rec{} },
			"resumed":      func(o *platformstate.OperationRecord) { o.StallPark["resumedAt"] = now },
			"unrelated":    func(o *platformstate.OperationRecord) { o.Input["source"] = "operator-isolated-gateway" },
			"wrong target": func(o *platformstate.OperationRecord) { o.GatewayID = &source },
		} {
			other := *parked
			other.Input = maps.Clone(parked.Input)
			other.StallPark = maps.Clone(parked.StallPark)
			mutate(&other)
			if unclaimedActivationTarget(other) != "" {
				t.Fatalf("unexpected exception for %s", name)
			}
		}
		competing := platformstate.OperationRecord{ID: "other", Kind: "restart-gateway", Status: "running", GatewayID: &id, Input: rec{"gatewayId": id}}
		roll := platformstate.OperationRecord{ID: "roll", Kind: "rollout", Status: "pending", GatewayID: &id, Input: rec{"gatewayId": id}}
		for _, op := range selectOperations([]platformstate.OperationRecord{*parked, competing, roll}, now) {
			if op.ID == roll.ID {
				t.Fatal("admitted rollout beside competing target work")
			}
		}
	} else {
		// 0. Run actual builder-activate move on release 1 until final-sync-state repeatedly fails and gets stall-parked.
		metrics := adminapi.NewMetricsRegistry()
		for range 10 {
			now += 600_000
			proc := rec{"state": prelaunchState}
			if prelaunchState == "hydrated" {
				proc["migrationId"] = migID
			}
			check(db.FleetRegistry.Patch(ctx, id, rec{
				"vmBootRecovery": rec{
					"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": false,
					"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
				},
				"heartbeat": rec{
					"status": "booting", "startedAt": 85, "lastHeartbeatAt": now,
					"mountedCustomers":  []string{},
					"openclawProcess":   proc,
					"configuredBuilder": rec{"state": "claimed", "generation": gen},
				},
				"vmImages": rec{
					"instanceId": "123", "observedAt": now,
					"containers": []any{
						container("gateway", "octogee-gateway-builder", digest1),
						container("gateway-edge", "gateway-edge", digest1),
					},
				},
			}, nil))
			_ = d.operationTick(ctx)
			check(d.observeStalls(ctx, metrics))
			op, e := db.Journal.GetOperation(ctx, moveID)
			check(e)
			if isParked(*op) {
				break
			}
		}
		parkedOp, err := db.Journal.GetOperation(ctx, moveID)
		check(err)
		if !isParked(*parkedOp) || parkedOp.Status != "running" || finalImportFailures < 3 {
			t.Fatalf("expected %s to stall-park at final-sync-state, got status=%s stallPark=%v waitingOn=%v history=%+v failures=%d", moveID, parkedOp.Status, parkedOp.StallPark, value(parkedOp.WaitingOn), parkedOp.AttemptHistory, finalImportFailures)
		}
		lastStep, _ := parkedOp.Steps[len(parkedOp.Steps)-1].(map[string]any)
		if lastStep["name"] != "final-sync-state" || lastStep["status"] != "running" {
			t.Fatalf("expected last step final-sync-state running, got %+v", lastStep)
		}
		failedFinalTask, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(migID, "final"))
		check(err)
		if failedFinalTask == nil || failedFinalTask.Status != "failed" || failedFinalTask.Attempt < 3 {
			t.Fatalf("expected failed final transfer task before upgrade, got %+v", failedFinalTask)
		}

		priorAttempt = failedFinalTask.Attempt
	}

	releases := map[string]adminapi.ResolvedGatewayRelease{
		buildSHA2: {Payload: payload2, Artifact: payload2, PayloadHash: helm.CanonicalFingerprint(payload2), SourceSHA: buildSHA2, OpenClawSourceSHA: openclawSHA, ManifestDigest: digest2},
		buildSHA3: {Payload: payload3, Artifact: payload3, PayloadHash: helm.CanonicalFingerprint(payload3), SourceSHA: buildSHA3, OpenClawSourceSHA: openclawSHA3, ManifestDigest: digest3},
		buildSHA4: {Payload: payload4, Artifact: payload4, PayloadHash: helm.CanonicalFingerprint(payload4), SourceSHA: buildSHA4, OpenClawSourceSHA: openclawSHA3, ManifestDigest: digest4},
	}
	auditor := &adminapi.MutationAuditor{Store: db, Now: d.now}
	handler := adminapi.NewServer(adminapi.ServerDeps{
		Store:              db,
		Auditor:            auditor,
		ReleaseAuthority:   multiReleaseAuthority(releases),
		InternalServiceKey: "fixture",
		Now:                d.now,
	}).Handler()

	deploy := func(sha, idem string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+id+"/deploy", strings.NewReader(`{"sourceSha":"`+sha+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Idempotency-Key", idem)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var out rec
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, textField(out, "operationId")
	}
	resumeParked := func(idem string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/operations/"+moveID+"/resume-parked", strings.NewReader(`{"reason":"target upgraded"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Idempotency-Key", idem)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	// 1. Deploy release 2 (ready-guest convergence path) while moveID is stall-parked.
	now += 10
	code, rollout2ID := deploy(buildSHA2, "deploy-r2")
	if code != 202 || rollout2ID == "" {
		t.Fatalf("expected 202 from deploy release 2, got %d op=%q", code, rollout2ID)
	}

	// 2. Premature resume-parked while liveRelease (1) != desiredRelease (2) must return 409 without burning IdempotencyScope.
	if rCode, body := resumeParked("resume-early-1"); rCode != 409 || !strings.Contains(body, "rollout is still in progress") {
		t.Fatalf("expected 409 refusing premature resume-parked, got %d: %s", rCode, body)
	}

	// 3. Stage VM bundle for release 2 and claim rollout2.
	now += 10
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	check(d.operationTick(ctx))

	roll2, err := db.Journal.GetOperation(ctx, rollout2ID)
	check(err)
	if roll2.Status != "running" || value(roll2.WaitingOn) != "gateway-convergence" {
		t.Fatalf("expected rollout2 running & waiting on gateway-convergence, got %+v", roll2)
	}

	now += 20
	bundle2, _, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	readySample2 := rec{
		"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": true,
		"freeBytes": int64(3 << 30), "bundleVersion": bundle2["version"], "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery":       readySample2,
		"openclawHealthyBuild": openclawSHA,
		"heartbeat":            rec{"status": "ready", "startedAt": now - 5, "lastHeartbeatAt": now},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2),
				container("gateway-edge", "gateway-edge", digest2),
			},
		},
	}, nil))
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	now += 5
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	// Before operationTick settles rollout2, resume-parked must still refuse so rollout2 isn't starved.
	if rCode, _ := resumeParked("resume-early-2"); rCode != 409 {
		t.Fatalf("expected 409 while rollout2 operation is still running, got %d", rCode)
	}
	check(d.operationTick(ctx))
	roll2, err = db.Journal.GetOperation(ctx, rollout2ID)
	check(err)
	if roll2.Status != "succeeded" {
		t.Fatalf("expected rollout2 succeeded, got %+v", roll2)
	}

	if unclaimed {
		op, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		owner, e := db.Users.Get(ctx, uid)
		check(e)
		if !parkedUnstartedSharedMove(*op) || owner.Fences.Migration != nil || owner.Gateway.GatewayID != source {
			t.Fatal("rollout disturbed the pending activation or Shared owner")
		}
		if rCode, body := resumeParked("resume-unclaimed"); rCode != 202 {
			t.Fatalf("expected resume after convergence, got %d: %s", rCode, body)
		}
		op, e = db.Journal.GetOperation(ctx, moveID)
		check(e)
		state, e := migration.ReadMove(ctx, db, *op)
		check(e)
		rel, e := db.Gateways.GetRelease(ctx, id, 2)
		check(e)
		for name, mutate := range map[string]func(*migration.MoveState, *platformstate.GatewayRelease, rec){
			"wrong parent family": func(_ *migration.MoveState, _ *platformstate.GatewayRelease, p rec) {
				p["profileImages"] = payload3["profileImages"]
			},
			"changed OpenClaw": func(_ *migration.MoveState, r *platformstate.GatewayRelease, _ rec) {
				r.Payload["openclawSourceSha"] = openclawSHA3
				r.PayloadHash = helm.CanonicalFingerprint(r.Payload)
			},
			"missing predecessor": func(_ *migration.MoveState, r *platformstate.GatewayRelease, _ rec) { r.SourceRelease = nil },
			"bad hash":            func(_ *migration.MoveState, r *platformstate.GatewayRelease, _ rec) { r.PayloadHash = "stale" },
			"late park": func(s *migration.MoveState, r *platformstate.GatewayRelease, _ rec) {
				s.Operation.StallPark["parkedAt"] = r.CreatedAt + 1
			},
			"premature resume": func(s *migration.MoveState, _ *platformstate.GatewayRelease, _ rec) {
				s.Operation.StallPark["resumedAt"] = *roll2.CompletedAt - 1
			},
			"missing resume receipt": func(s *migration.MoveState, _ *platformstate.GatewayRelease, _ rec) {
				delete(s.Operation.StallPark, "resumeAuditId")
			},
			"running before resume": func(s *migration.MoveState, _ *platformstate.GatewayRelease, _ rec) {
				start := number(s.Operation.StallPark["resumedAt"]) - 1
				s.Operation.Status = "running"
				s.Operation.FirstStartedAt, s.Operation.StartedAt, s.Request.ClaimStartedAt = &start, &start, start
			},
			"earlier claim": func(s *migration.MoveState, _ *platformstate.GatewayRelease, _ rec) {
				s.Operation.FirstStartedAt = &now
			},
		} {
			bad, r, shared := state, *rel, maps.Clone(payload1)
			bad.Operation.StallPark = maps.Clone(state.Operation.StallPark)
			r.Payload = maps.Clone(rel.Payload)
			mutate(&bad, &r, shared)
			ok, e := d.upgradedParkedBuilderFamily(ctx, bad, shared, &r)
			check(e)
			if ok {
				t.Fatalf("accepted %s", name)
			}
		}
		for name, mutate := range map[string]func(*platformstate.OperationRecord){
			"failed":       func(r *platformstate.OperationRecord) { r.Status = "failed" },
			"unrelated":    func(r *platformstate.OperationRecord) { r.Input["gatewayId"] = source },
			"automatic":    func(r *platformstate.OperationRecord) { r.Origin = new("automatic") },
			"wrong source": func(r *platformstate.OperationRecord) { r.Input["sourceSha"] = buildSHA3 },
			"wrong image":  func(r *platformstate.OperationRecord) { r.Output["imageTag"] = "stale" },
			"superseded":   func(r *platformstate.OperationRecord) { r.SupersededBy = rec{} },
		} {
			bad := *roll2
			bad.Input, bad.Output = maps.Clone(roll2.Input), maps.Clone(roll2.Output)
			mutate(&bad)
			if completedPreclaimDeploy(bad, rel, now) {
				t.Fatalf("accepted %s rollout", name)
			}
		}
		// A release pin is part of the durable handoff identity. Reconstruct
		// that identity with release 2 at both sides of the scheduler retry.
		assertPinned := func(op *platformstate.OperationRecord) {
			t.Helper()
			if op.StartedAt == nil || op.Output["reboundTargetRelease"] != nil {
				t.Fatal("expected first claim without a rebind")
			}
			var src, dst surge.SurgePod
			for key, pod := range map[string]*surge.SurgePod{"sourceEndpoint": &src, "targetEndpoint": &dst} {
				raw, e := json.Marshal(op.Output[key])
				check(e)
				check(json.Unmarshal(raw, pod))
			}
			req := state.Request
			req.ClaimStartedAt, req.ToRelease = *op.StartedAt, 2
			dst.Ready = true
			raw, e := json.Marshal([]any{req, src, dst})
			check(e)
			if op.Output["identity"] != fmt.Sprintf("%x", sha256.Sum256(raw)) || !strings.Contains(dst.ObservedGatewayImage, digest2) || !strings.Contains(dst.ObservedEdgeImage, digest2) {
				t.Fatal("durable claim is not bound to release 2")
			}
		}
		// The audited deployment must be found even outside the recent activity window.
		for i := range 51 {
			check(db.Journal.CreateOperation(ctx, rec{
				"id": fmt.Sprintf("later-%d", i), "kind": "restart-gateway", "origin": "operator", "status": "succeeded",
				"createdAt": now + 1, "createdBy": "fixture", "gatewayId": id, "input": rec{"gatewayId": id}, "steps": []any{},
			}))
		}
		// A first claim pins release 2 directly. It never rebinds a prior
		// endpoint. Keep the target on this same build through the retry.
		openclawSHA3 = openclawSHA
		failFinalImport = false
		now += 10
		tickErr := d.operationTick(ctx)
		moved, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		if moved.Status != "running" || moved.Output["reboundTargetRelease"] != nil || moved.CutoverCommittedAt == nil || moved.SchedulerHandoff["builderAcknowledgment"] == nil {
			t.Fatalf("expected first claim and cutover on upgraded target, got %s cutover=%v ack=%v: %v", moved.Status, moved.CutoverCommittedAt, moved.SchedulerHandoff["builderAcknowledgment"] != nil, tickErr)
		}
		assertPinned(moved)
		// A different release with identical images must not inherit the claim.
		next, e := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
			GatewayID: id, ExpectedLatestRelease: 2, SourceRelease: new(2), Payload: rel.Payload, PayloadHash: rel.PayloadHash,
			CreatedAt: now + 1, CreatedBy: "fixture", UpdatedBy: "fixture", Activate: true,
		})
		check(e)
		setLive := func(n int) {
			check(db.Gateways.PatchRoot(ctx, id, rec{"desiredRelease": n, "liveRelease": n}, nil))
			check(db.FleetRegistry.Patch(ctx, id, rec{"release": n}, nil))
		}
		setLive(next)
		now += 60_000
		if err := d.operationTick(ctx); err == nil || !strings.Contains(err.Error(), "migration checkpoint mismatch") {
			t.Fatalf("expected refusal of release %d during recovery, got %v", next, err)
		}
		blocked, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		assertPinned(blocked)
		owner, e = db.Users.Get(ctx, uid)
		check(e)
		assignment, e := db.Gateways.GetAssignment(ctx, id, uid)
		check(e)
		if blocked.Status != "running" || blocked.Output["identity"] != moved.Output["identity"] || blocked.CutoverCommittedAt == nil || *blocked.CutoverCommittedAt != *moved.CutoverCommittedAt ||
			owner.Gateway.GatewayID != id || assignment == nil || assignment.State != "serving" || assignment.Epoch != epoch+1 ||
			sends["schedules-restore"] != 1 || sends["unmount"] != 0 || sends["resume"] != 1 {
			t.Fatalf("unexpected effects while release changed: status=%s sends=%v", blocked.Status, sends)
		}
		setLive(2)
		now += 60_000
		check(d.operationTick(ctx))
		done, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		assertPinned(done)
		if done.Output["identity"] != moved.Output["identity"] {
			t.Fatal("claim changed across retry")
		}
		owner, e = db.Users.Get(ctx, uid)
		check(e)
		if done.Status != "succeeded" || done.SchedulerHandoffReleased == nil || !*done.SchedulerHandoffReleased || owner.Gateway.GatewayID != id || owner.ActivationLease["status"] != "active" || sends["schedules-restore"] != 2 || sends["unmount"] != 1 {
			t.Fatalf("expected serving Builder after schedule retry, got %s sends=%v", done.Status, sends)
		}
		return
	}

	// 4. Resume moveID on release 2, then simulate octo-gateway-agent crash-looping on release 2
	// so rt.VMImages["observedAt"] goes stale (>180_000ms) while moveID is unparked (waitingOn == nil, resumedAt >= parkedAt).
	now += 10
	if rCode, body := resumeParked("resume-after-r2"); rCode != 202 {
		t.Fatalf("expected 202 from resume-parked after rollout2, got %d: %s", rCode, body)
	}
	now += 240_000
	if err := d.operationTick(ctx); err == nil {
		t.Fatal("expected stale vmImages tick to return transient guest not current error")
	}
	stalledResumedOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if isParked(*stalledResumedOp) || stalledResumedOp.WaitingOn != nil ||
		stalledResumedOp.NextAttemptAt == nil || *stalledResumedOp.NextAttemptAt <= now {
		t.Fatalf("expected unparked move in retry backoff after stale vmImages, got waitingOn=%v nextAttemptAt=%v stallPark=%v", stalledResumedOp.WaitingOn, stalledResumedOp.NextAttemptAt, stalledResumedOp.StallPark)
	}

	// Deploy release 3 while moveID is operator-resumed (not parked) and rt.VMImages["observedAt"] is stale (>180s).
	now += 10
	code, rollout3ID := deploy(buildSHA3, "deploy-r3")
	if code != 202 || rollout3ID == "" {
		t.Fatalf("expected 202 from deploy release 3, got %d op=%q", code, rollout3ID)
	}
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	// Tick 1 stages the release 3 VM runtime bundle and claims rollout3 while moveID yields.
	check(d.observeVM(ctx, *root, rt))
	if guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+digest2 {
		t.Fatalf("expected staging tick to write bundle before publishing metadata, got %q", guest.state.Metadata["gateway-image"])
	}
	check(d.operationTick(ctx))
	roll3, err := db.Journal.GetOperation(ctx, rollout3ID)
	check(err)
	if roll3.Status != "running" {
		t.Fatalf("expected rollout3 claimed while resumed move yields, got %+v", roll3)
	}

	// Tick 2 sees staged release 3 bundle + !ready + stale vmImages (>180s) and calls PublishGuestImage
	// BEFORE ready so the host octo-gateway-agent wrapper pulls release 3 and revives.
	now += 5
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	if guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+digest3 {
		t.Fatalf("expected PublishGuestImage to unstick stale agent with release 3 metadata, got %q", guest.state.Metadata["gateway-image"])
	}
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	if root.LiveRelease == nil || *root.LiveRelease != 2 {
		t.Fatalf("expected liveRelease to remain 2 until revived agent reports release 3 vmImages, got %v", root.LiveRelease)
	}

	// 4b. Before release 3 converges on the guest, simulate a running pre-#1515 agent on release 2 that
	// keeps reporting FRESH vmImages (observedAt < 180s) while unable to apply release 3, and deploy
	// release 4 (superseding rollout3!).
	now += 10
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2),
				container("gateway-edge", "gateway-edge", digest2),
			},
		},
	}, nil))
	code, rollout4ID := deploy(buildSHA4, "deploy-r4")
	if code != 202 || rollout4ID == "" {
		t.Fatalf("expected 202 from deploy release 4 superseding release 3, got %d op=%q", code, rollout4ID)
	}
	// First operationTick settles rollout3 as failed ("release superseded...") and next tick claims rollout4.
	check(d.operationTick(ctx))
	roll3, err = db.Journal.GetOperation(ctx, rollout3ID)
	check(err)
	if roll3.Status != "failed" || !strings.Contains(value(roll3.Error), "superseded") {
		t.Fatalf("expected rollout3 superseded, got %+v", roll3)
	}
	check(d.operationTick(ctx))
	roll4, err := db.Journal.GetOperation(ctx, rollout4ID)
	check(err)
	if roll4.Status != "running" {
		t.Fatalf("expected rollout4 claimed running after rollout3 superseded, got %+v", roll4)
	}

	// Stage release 4 VM runtime bundle at current `now`.
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	if guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+digest3 {
		t.Fatalf("expected staging release 4 not to publish metadata immediately while vmImages is fresh, got %q", guest.state.Metadata["gateway-image"])
	}

	// At +30s (<= 60s since bundle renderedAt) with fresh vmImages, PublishGuestImage still waits for in-place apply.
	now += 30_000
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"heartbeat": rec{"status": "ready", "startedAt": now - 35_000, "lastHeartbeatAt": now},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2),
				container("gateway-edge", "gateway-edge", digest2),
			},
		},
	}, nil))
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	if err := d.observeVM(ctx, *root, rt); err == nil || !strings.Contains(err.Error(), "waiting for installed guest release") {
		t.Fatalf("expected waiting for installed guest release at <=60s, got %v", err)
	}
	if guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+digest3 {
		t.Fatalf("expected PublishGuestImage not to fire at <=60s when vmImages is fresh, got %q", guest.state.Metadata["gateway-image"])
	}

	// At +65s (> 60s since bundle renderedAt), EVEN WITH FRESH vmImages (observedAt == now),
	// PublishGuestImage fires to upgrade octo-gateway-agent onto release 4!
	now += 35_000
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"heartbeat": rec{"status": "ready", "startedAt": now - 70_000, "lastHeartbeatAt": now},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2),
				container("gateway-edge", "gateway-edge", digest2),
			},
		},
	}, nil))
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	if guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+digest4 {
		t.Fatalf("expected >60s staged bundle to PublishGuestImage for release 4 despite fresh vmImages, got %q", guest.state.Metadata["gateway-image"])
	}

	// Upgraded release 4 agent applies release 4 across held target gate and reports fresh held-prelaunch vmImages.
	now += 20
	heldSample4 := rec{
		"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": heldSample4,
		"heartbeat": rec{
			"status": "booting", "startedAt": now - 5, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "hydrated", "migrationId": migID},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest4),
				container("gateway-edge", "gateway-edge", digest4),
			},
		},
	}, nil))
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	if root.LiveRelease == nil || *root.LiveRelease != 4 {
		t.Fatalf("expected liveRelease=4 after revived held convergence, got %v", root.LiveRelease)
	}
	check(d.operationTick(ctx))
	roll4, err = db.Journal.GetOperation(ctx, rollout4ID)
	check(err)
	if roll4.Status != "succeeded" {
		t.Fatalf("expected rollout4 succeeded on held guest, got %+v", roll4)
	}

	// 5. Completing rollout4 immediately woke moveID's NextAttemptAt (no extra resume-parked or 8m wait needed!).
	// Tick A: rebinds (1 -> 2(succeeded) -> 3(superseded) -> 4(succeeded)), executes held-target final-sync-state
	// (omitting preserveSource & loadStrategy, releasing OpenClaw with terminalTarget, and recording builderAcknowledgment),
	// and yields transiently before cutover while FleetRegistry still holds the pre-release booting heartbeat.
	failFinalImport = false
	now += 10
	_ = d.operationTick(ctx)
	ackOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if ackOp.Output["reboundTargetRelease"] != float64(4) || ackOp.SchedulerHandoff["builderAcknowledgment"] == nil || ackOp.CutoverCommittedAt != nil {
		t.Fatalf("expected rebound release 4 and persisted builderAcknowledgment before FleetRegistry ready heartbeat, got cutover=%v handoff=%v output=%v", ackOp.CutoverCommittedAt, ackOp.SchedulerHandoff, ackOp.Output)
	}

	// Tick B: gateway-supervisor posts ready heartbeat + openclawHealthyBuild and vm-gateway-agent posts ready vmBootRecovery.
	// ReadReleasedOwnerHealth verifies terminalTarget + builderAcknowledgment, commits cutover, runs resume, and hits the 1st schedule-restore 503.
	now += 360_000
	bundleLive, _, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"openclawHealthyBuild": openclawSHA3,
		"vmBootRecovery": rec{
			"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": true,
			"freeBytes": int64(3 << 30), "bundleVersion": bundleLive["version"],
			"currentPointId": "boot-" + strings.Repeat("a", 32),
		},
		"heartbeat": rec{
			"status": "ready", "startedAt": now - 360_005, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{slug},
			"openclawProcess":   rec{"state": "serving"},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest4),
				container("gateway-edge", "gateway-edge", digest4),
			},
		},
	}, nil))
	_ = d.operationTick(ctx)
	midOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if midOp.CutoverCommittedAt == nil {
		t.Fatalf("expected cutover committed once target reports ready heartbeat, got status=%s output=%v", midOp.Status, midOp.Output)
	}

	// Tick C: after schedule-restore backoff, completes restore-schedules -> unmount-source -> succeeded!
	now += 360_000
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": rec{
			"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": true,
			"freeBytes": int64(3 << 30), "bundleVersion": bundleLive["version"],
			"currentPointId": "boot-" + strings.Repeat("a", 32),
		},
		"heartbeat": rec{
			"status": "ready", "startedAt": now - 720_005, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{slug},
			"openclawProcess":   rec{"state": "serving"},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest4),
				container("gateway-edge", "gateway-edge", digest4),
			},
		},
	}, nil))
	check(d.operationTick(ctx))

	doneOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if doneOp.Status != "succeeded" || doneOp.RolledBack == nil || *doneOp.RolledBack ||
		doneOp.CutoverCommittedAt == nil || doneOp.SchedulerHandoffReleased == nil || !*doneOp.SchedulerHandoffReleased {
		t.Fatalf("expected builder-activate to complete succeeded after target upgrade rebind, got %+v", doneOp)
	}
	reboundTarget, _ := doneOp.Output["targetEndpoint"].(map[string]any)
	if !strings.Contains(textField(reboundTarget, "observedGatewayImage"), digest4) ||
		!strings.Contains(textField(reboundTarget, "observedEdgeImage"), digest4) {
		t.Fatalf("expected rebound targetEndpoint to record release 4 digest, got %+v", reboundTarget)
	}
	finalTask, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(migID, "final"))
	check(err)
	if finalTask == nil || finalTask.Status != "succeeded" || finalTask.Attempt != priorAttempt+1 {
		t.Fatalf("expected final transfer task recovered and succeeded on next attempt, got %+v (prior=%d)", finalTask, priorAttempt)
	}
	tr, err := db.ScheduleTransfers.Get(ctx, uid, migID)
	check(err)
	if tr == nil || tr.RestoredTo != id {
		t.Fatalf("expected schedule transfer restored to %s, got %+v", id, tr)
	}
	srcAssign, err := db.Gateways.GetAssignment(ctx, source, uid)
	check(err)
	dstAssign, err := db.Gateways.GetAssignment(ctx, id, uid)
	check(err)
	if srcAssign != nil || dstAssign == nil || dstAssign.State != "serving" || dstAssign.Epoch != epoch+1 {
		t.Fatalf("expected serving assignment cut over to %s (epoch %d), got src=%+v dst=%+v", id, epoch+1, srcAssign, dstAssign)
	}
	finalUser, err := db.Users.Get(ctx, uid)
	check(err)
	if finalUser.Gateway == nil || finalUser.Gateway.GatewayID != id || finalUser.ActivationLease["status"] != "active" {
		t.Fatalf("expected user gateway=%s and lease=active, got gw=%+v lease=%v", id, finalUser.Gateway, finalUser.ActivationLease)
	}
	if sends["unmount"] != 1 || sends["resume"] != 1 || sends["schedules-restore"] != 2 {
		t.Fatalf("unexpected post-cutover RPC counts: %+v", sends)
	}
}

func TestPostgresRebindUpgradedBuilderTargetGuardsAndContainerRestart(t *testing.T) {
	t.Parallel()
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
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-rebind-guards-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_rebind_guards_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	digest1 := "sha256:" + strings.Repeat("1", 64)
	digest2 := "sha256:" + strings.Repeat("2", 64)
	digest3 := "sha256:" + strings.Repeat("3", 64)
	openclawSHA := strings.Repeat("e", 40)
	refreshedSHA := strings.Repeat("d", 40)
	payload := func(ocVer, d, sha string) map[string]any {
		img := func(n string) map[string]any {
			return map[string]any{"imageRepository": "registry/" + n, "imageTag": "aaaaaaa-oc" + ocVer + "@" + d}
		}
		p := img("octogee-gateway")
		p["profileImages"] = map[string]any{"isolated": img("octogee-gateway-builder")}
		p["gatewayEdgeImage"] = img("gateway-edge")
		p["openclawSourceSha"] = sha
		return p
	}
	p1 := payload("2026.12.13", digest1, openclawSHA)
	pMismatch := payload("2026.12.14", digest2, refreshedSHA)
	pSameOC := payload("2026.12.13", digest3, refreshedSHA)

	if got := adminapi.PayloadOpenClawVersion(p1); got != "2026.12.13" {
		t.Fatalf("expected PayloadOpenClawVersion=2026.12.13, got %q", got)
	}
	fallbackPayload := map[string]any{
		"imageTag":      "unversioned",
		"profileImages": pMismatch["profileImages"],
	}
	if got := adminapi.PayloadOpenClawVersion(fallbackPayload); got != "2026.12.14" {
		t.Fatalf("expected fallback PayloadOpenClawVersion=2026.12.14, got %q", got)
	}

	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": "shared-a", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: "shared-a", Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: p1, PayloadHash: helm.CanonicalFingerprint(p1),
	}))

	a := newIsolatedActivation(t, db, 1, "gce-vm")
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: a.to, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: p1, PayloadHash: helm.CanonicalFingerprint(p1),
	}))
	podName := compute.GatewayVMPodName(a.to, "42421")
	a.pods["10.0.0.2"] = podName

	oldPod := surge.SurgePod{
		UID: podName, Name: podName, PodIP: "10.0.0.2",
		Ready: true, GatewayContainerRunning: true,
		Image:                "registry/octogee-gateway-builder:aaaaaaa-oc2026.12.13@" + digest1,
		ObservedGatewayImage: "registry/octogee-gateway-builder@" + digest1,
		ObservedEdgeImage:    "registry/gateway-edge@" + digest1,
		GatewayContainerID:   "docker://old-gw",
		EdgeContainerID:      "docker://old-edge",
	}
	reconciler := &deploymentReconciler{store: db, now: a.now}
	withFamilyCheck := func(target surge.SurgePod) migration.SharedMove {
		m := a.move("fleet", target)
		baseCheck := m.CheckPair
		m.CheckPair = func(ctx context.Context, s migration.MoveState) error {
			if err := baseCheck(ctx, s); err != nil {
				return err
			}
			sharedRel, err := db.Gateways.GetRelease(ctx, s.Request.From, s.Source.DesiredRelease)
			check(err)
			isoRel, err := db.Gateways.GetRelease(ctx, s.Request.To, s.Target.DesiredRelease)
			check(err)
			if !adminapi.SameGuestImages(sharedRel.Payload, isoRel.Payload) {
				ok, err := reconciler.upgradedParkedBuilderFamily(ctx, s, sharedRel.Payload, isoRel)
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("isolated release differs from shared guest family")
				}
			}
			return nil
		}
		return m
	}

	a.stopAt = "final-sync-state"
	if err := a.tick(reconciler, withFamilyCheck(oldPod)); !errors.Is(err, errStopMove) {
		t.Fatalf("expected move to stop at final-sync-state, got %v", err)
	}
	started := *a.load().StartedAt

	// Append release 2 with mismatched -oc version (-oc2026.12.14 vs -oc2026.12.13) and different openclawSourceSha.
	srcRel := 1
	rel2, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
		GatewayID: a.to, ExpectedLatestRelease: 1, CreatedAt: started + 10, CreatedBy: "operator",
		SourceRelease: &srcRel, Payload: pMismatch, PayloadHash: helm.CanonicalFingerprint(pMismatch), Activate: true, UpdatedBy: "operator",
	})
	check(err)
	check(db.Gateways.PatchRoot(ctx, a.to, map[string]any{"liveRelease": rel2}, nil))
	check(db.FleetRegistry.Patch(ctx, a.to, map[string]any{"release": rel2}, nil))

	mismatchPod := oldPod
	mismatchPod.Image = "registry/octogee-gateway-builder:aaaaaaa-oc2026.12.14@" + digest2
	mismatchPod.ObservedGatewayImage = "registry/octogee-gateway-builder@" + digest2
	mismatchPod.ObservedEdgeImage = "registry/gateway-edge@" + digest2
	mismatchPod.GatewayContainerID = "docker://new-gw"
	mismatchPod.EdgeContainerID = "docker://new-edge"

	// 1. Without stallPark + succeeded rollout, rebind must be rejected.
	smMismatch := withFamilyCheck(mismatchPod)
	if err := smMismatch.Run(ctx, a.load()); err == nil || !strings.Contains(err.Error(), "migration checkpoint mismatch") {
		t.Fatalf("expected checkpoint mismatch without stallPark/rollout, got %v", err)
	}

	// 2. With stallPark resumed but without succeeded rollout, rebind must still be rejected.
	check(db.Journal.PatchOperation(ctx, a.id, map[string]any{
		"stallPark": map[string]any{"claimStartedAt": started, "parkedAt": started + 5, "resumedAt": started + 20},
	}, nil))
	if err := smMismatch.Run(ctx, a.load()); err == nil || !strings.Contains(err.Error(), "migration checkpoint mismatch") {
		t.Fatalf("expected checkpoint mismatch without succeeded rollout, got %v", err)
	}

	// 3. Record succeeded rollout for release 2 (-oc2026.12.14): mismatched -oc version + different openclawSourceSha must fail closed!
	completed := started + 15
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rollout-r2", "kind": "rollout", "status": "succeeded",
		"createdAt": started + 10, "startedAt": started + 11, "completedAt": completed,
		"createdBy": "operator", "gatewayId": a.to,
		"input": map[string]any{"gatewayId": a.to, "targetRelease": rel2},
		"steps": []any{},
	}))
	if err := smMismatch.Run(ctx, a.load()); err == nil || !strings.Contains(err.Error(), "isolated release differs from shared guest family") {
		t.Fatalf("expected mismatched -oc version with different openclawSourceSha to fail closed, got %v", err)
	}
	if a.load().Output["reboundTargetRelease"] != nil {
		t.Fatalf("expected failed-closed version mismatch not to rebind operation output, got %v", a.load().Output)
	}

	// 4. Append intermediate release 3 (superseded before completing) and live release 4, verifying
	// lineage guards:
	//   - missing intermediate rollout op (or created before ClaimStartedAt) fails closed;
	//   - non-succeeded rollout on the live target release (release 4) fails closed;
	//   - superseded intermediate rollout (release 3) + succeeded live rollout (release 4) succeeds!
	digest4 := "sha256:" + strings.Repeat("4", 64)
	pSameOC4 := payload("2026.12.13", digest4, refreshedSHA)
	srcRel2 := 2
	rel3, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
		GatewayID: a.to, ExpectedLatestRelease: 2, CreatedAt: started + 25, CreatedBy: "operator",
		SourceRelease: &srcRel2, Payload: pSameOC, PayloadHash: helm.CanonicalFingerprint(pSameOC), Activate: true, UpdatedBy: "operator",
	})
	check(err)
	srcRel3 := rel3
	rel4, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
		GatewayID: a.to, ExpectedLatestRelease: 3, CreatedAt: started + 30, CreatedBy: "operator",
		SourceRelease: &srcRel3, Payload: pSameOC4, PayloadHash: helm.CanonicalFingerprint(pSameOC4), Activate: true, UpdatedBy: "operator",
	})
	check(err)
	check(db.Gateways.PatchRoot(ctx, a.to, map[string]any{"liveRelease": rel4}, nil))
	check(db.FleetRegistry.Patch(ctx, a.to, map[string]any{"release": rel4}, nil))

	newPod := mismatchPod
	newPod.Image = "registry/octogee-gateway-builder:aaaaaaa-oc2026.12.13@" + digest4
	newPod.ObservedGatewayImage = "registry/octogee-gateway-builder@" + digest4
	newPod.ObservedEdgeImage = "registry/gateway-edge@" + digest4

	// 4a. Record non-succeeded rollout on live release 4 and pre-claim rollout on intermediate release 3: both must fail closed.
	completed4 := started + 35
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rollout-r3-stale", "kind": "rollout", "status": "failed",
		"createdAt": started - 1, "startedAt": started - 1, "completedAt": started,
		"createdBy": "operator", "gatewayId": a.to,
		"input": map[string]any{"gatewayId": a.to, "targetRelease": rel3},
		"steps": []any{},
	}))
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rollout-r4-failed", "kind": "rollout", "status": "failed",
		"createdAt": started + 30, "startedAt": started + 31, "completedAt": completed4,
		"createdBy": "operator", "gatewayId": a.to,
		"input": map[string]any{"gatewayId": a.to, "targetRelease": rel4},
		"steps": []any{},
	}))
	if err := withFamilyCheck(newPod).Run(ctx, a.load()); err == nil || !strings.Contains(err.Error(), "migration checkpoint mismatch") {
		t.Fatalf("expected checkpoint mismatch when live target release rollout did not succeed, got %v", err)
	}

	// 4b. Even with a succeeded rollout on live release 4, missing an after-claim rollout op for intermediate release 3 must fail closed.
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rollout-r4", "kind": "rollout", "status": "succeeded",
		"createdAt": started + 30, "startedAt": started + 31, "completedAt": completed4,
		"createdBy": "operator", "gatewayId": a.to,
		"input": map[string]any{"gatewayId": a.to, "targetRelease": rel4},
		"steps": []any{},
	}))
	if err := withFamilyCheck(newPod).Run(ctx, a.load()); err == nil || !strings.Contains(err.Error(), "migration checkpoint mismatch") {
		t.Fatalf("expected checkpoint mismatch when intermediate release 3 has no post-claim rollout op, got %v", err)
	}
	checkState, err := migration.ReadMove(ctx, db, a.load())
	check(err)
	isoRel4, err := db.Gateways.GetRelease(ctx, a.to, rel4)
	check(err)
	if ok, uErr := reconciler.upgradedParkedBuilderFamily(ctx, checkState, p1, isoRel4); uErr != nil || ok {
		t.Fatalf("expected upgradedParkedBuilderFamily=false without post-claim intermediate rollout op, got ok=%v err=%v", ok, uErr)
	}

	// 4c. Record the superseded intermediate rollout op for release 3 (created >= ClaimStartedAt).
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rollout-r3-superseded", "kind": "rollout", "status": "failed",
		"createdAt": started + 25, "startedAt": started + 26, "completedAt": started + 31,
		"error":     "release superseded or gateway no longer active",
		"createdBy": "operator", "gatewayId": a.to,
		"input": map[string]any{"gatewayId": a.to, "targetRelease": rel3},
		"steps": []any{},
	}))

	wrongVMPod := newPod
	wrongVMPod.UID = compute.GatewayVMPodName(a.to, "99999")
	wrongVMPod.Name = wrongVMPod.UID
	if err := withFamilyCheck(wrongVMPod).Run(ctx, a.load()); err == nil || !strings.Contains(err.Error(), "migration checkpoint mismatch") {
		t.Fatalf("expected checkpoint mismatch when VM instance UID changed, got %v", err)
	}

	// 5. Same VM UID with matching -oc2026.12.13, superseded intermediate release 3, and succeeded live release 4 rebinds and finishes cleanly!
	check(withFamilyCheck(newPod).Run(ctx, a.load()))
	done := a.load()
	if done.Status != "succeeded" || done.Output["reboundTargetRelease"] != float64(4) {
		t.Fatalf("expected move to succeed after container-restart rebind to release 4, got status=%s output=%v", done.Status, done.Output)
	}
}

type multiReleaseAuthority map[string]adminapi.ResolvedGatewayRelease

func (m multiReleaseAuthority) ResolveBySourceSHA(_ context.Context, sha string) (*adminapi.ResolvedGatewayRelease, error) {
	rel, ok := m[sha]
	if !ok {
		return nil, fmt.Errorf("unknown sha %s", sha)
	}
	return &rel, nil
}
