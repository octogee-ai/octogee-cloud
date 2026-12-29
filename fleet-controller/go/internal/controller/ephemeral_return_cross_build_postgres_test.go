package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type crossBuildReturnKube struct {
	controllerPod kube.K8sObject
	gateways      map[string]kube.K8sObject
}

func (c *crossBuildReturnKube) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method == "GET" && strings.HasSuffix(req.Path, "/pods/"+c.controllerPod.Metadata.Name) {
		raw, _ := json.Marshal(c.controllerPod)
		return &kube.HTTPResponse{Status: 200, Body: raw}, nil
	}
	if req.Method == "GET" && strings.HasSuffix(req.Path, "/pods") {
		sel := req.Query["labelSelector"]
		const prefix = "app=octogee-gateway,gateway-id="
		var items []kube.K8sObject
		if id, ok := strings.CutPrefix(sel, prefix); ok {
			if pod, exists := c.gateways[id]; exists {
				items = append(items, pod)
			}
		}
		var list kube.K8sList[kube.K8sObject]
		list.Metadata.ResourceVersion = "1"
		list.Items = items
		raw, _ := json.Marshal(list)
		return &kube.HTTPResponse{Status: 200, Body: raw}, nil
	}
	return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
}

func TestPostgresEphemeralHomeCrossBuildLiveReturn(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-ephem-cross-return")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_ephem_ret_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	releasePayload := func(shaChar, gwDigestChar, builderDigestChar, edgeDigestChar, shortTag string) map[string]any {
		return map[string]any{
			"imageRepository":   "reg/octogee-gateway",
			"imageTag":          shortTag + "@sha256:" + strings.Repeat(gwDigestChar, 64),
			"openclawSourceSha": strings.Repeat(shaChar, 40),
			"gatewayEdgeImage": map[string]any{
				"imageRepository": "reg/octogee-gateway-edge",
				"imageTag":        shortTag + "@sha256:" + strings.Repeat(edgeDigestChar, 64),
			},
			"profileImages": map[string]any{
				"isolated": map[string]any{
					"imageRepository": "reg/octogee-gateway-builder",
					"imageTag":        shortTag + "@sha256:" + strings.Repeat(builderDigestChar, 64),
				},
			},
		}
	}
	gatewayPodObj := func(gwID, podName, podUID, podIP, gwImg, gwDigest, edgeImg, edgeDigest string) kube.K8sObject {
		return kube.K8sObject{
			Metadata: kube.ObjectMeta{
				Name:      podName,
				Namespace: "ns",
				UID:       podUID,
				Labels:    map[string]string{"app": "octogee-gateway", "gateway-id": gwID},
			},
			Spec: map[string]any{
				"containers": []any{
					map[string]any{"name": "gateway", "image": gwImg},
					map[string]any{"name": "gateway-edge", "image": edgeImg},
				},
			},
			Status: map[string]any{
				"phase": "Running",
				"podIP": podIP,
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
				},
				"containerStatuses": []any{
					map[string]any{
						"name":        "gateway",
						"ready":       true,
						"image":       gwImg,
						"imageID":     gwDigest,
						"containerID": "containerd://" + podUID + "-gw",
						"state":       map[string]any{"running": map[string]any{}},
					},
					map[string]any{
						"name":        "gateway-edge",
						"ready":       true,
						"image":       edgeImg,
						"imageID":     edgeDigest,
						"containerID": "containerd://" + podUID + "-edge",
						"state":       map[string]any{"running": map[string]any{}},
					},
				},
			},
		}
	}

	priv := testFleetKey(t)
	now := time.UnixMilli(1_700_000_000_000)

	cases := []struct {
		name           string
		ephemeral      bool
		targetSHAChar  string
		targetTag      string
		targetGWChar   string
		targetBldChar  string
		targetEdgeChar string
		wantSuccess    bool
		wantErr        error
		wantErrSubstr  string
	}{
		{
			name:           "ephemeral-home returns to rolled-ahead shared image with same openclaw sha",
			ephemeral:      true,
			targetSHAChar:  "a",
			targetTag:      "4b33151-oc2026.12.25",
			targetGWChar:   "2",
			targetBldChar:  "4",
			targetEdgeChar: "6",
			wantSuccess:    true,
		},
		{
			name:           "ephemeral-home returns to rolled-ahead shared build with newer openclaw sha",
			ephemeral:      true,
			targetSHAChar:  "b",
			targetTag:      "4b33151-oc2026.12.29",
			targetGWChar:   "2",
			targetBldChar:  "4",
			targetEdgeChar: "6",
			wantSuccess:    true,
		},
		{
			name:           "persistent cluster builder still rejected when openclaw sha differs",
			ephemeral:      false,
			targetSHAChar:  "b",
			targetTag:      "4b33151-oc2026.12.29",
			targetGWChar:   "2",
			targetBldChar:  "4",
			targetEdgeChar: "6",
			wantSuccess:    false,
			wantErr:        migration.ErrRuntimeDifferent,
		},
		{
			name:           "persistent cluster builder still rejected when guest image digest differs",
			ephemeral:      false,
			targetSHAChar:  "a",
			targetTag:      "4b33151-oc2026.12.25",
			targetGWChar:   "2",
			targetBldChar:  "4",
			targetEdgeChar: "6",
			wantSuccess:    false,
			wantErrSubstr:  "isolated release differs from shared guest family",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			suffix := fmt.Sprintf("c%d", i)
			uid := "u-xret-" + suffix
			slug := "xret" + suffix
			from := "builder-" + slug
			to := "shared-xret" + suffix
			opID := fmt.Sprintf("builder-return-%s-g1", from)
			migID := "mig-" + opID
			agent := "octogee-" + slug + "-coach"
			srcPodName := "octogee-gateway-" + from + "-0"
			srcPodUID := "src-pod-uid-" + suffix
			dstPodName := "octogee-gateway-" + to + "-0"
			dstPodUID := "dst-pod-uid-" + suffix
			srcIP := fmt.Sprintf("10.42.0.%d", 10+i*2)
			dstIP := fmt.Sprintf("10.42.0.%d", 11+i*2)

			srcPayload := releasePayload("a", "1", "3", "5", "8cb2452-oc2026.12.25")
			dstPayload := releasePayload(tc.targetSHAChar, tc.targetGWChar, tc.targetBldChar, tc.targetEdgeChar, tc.targetTag)

			alloc := map[string]any{"leaseId": "lease-" + suffix, "generation": 1, "claimedByUid": uid}
			srcRoot := map[string]any{
				"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
				"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
				"configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated",
				"ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small",
				"builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": alloc,
			}
			if tc.ephemeral {
				alloc["ephemeralHomeGiB"] = 4
				srcRoot["ephemeralWriter"] = map[string]any{"podName": srcPodName, "podUid": srcPodUID}
			}
			check(db.Gateways.CreateRoot(ctx, srcRoot))
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
				GatewayID: from, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
				Payload: srcPayload, PayloadHash: helm.CanonicalFingerprint(srcPayload),
			}))
			check(db.Gateways.CreateRoot(ctx, map[string]any{
				"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
				"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
				"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
			}))
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
				GatewayID: to, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
				Payload: dstPayload, PayloadHash: helm.CanonicalFingerprint(dstPayload),
			}))

			nowMs := now.UnixMilli()
			check(db.FleetRegistry.Create(ctx, map[string]any{
				"gatewayId": from, "runtime": "cluster", "release": 1, "createdAt": 1, "lifecycle": "serving",
				"openclawHealthyBuild": strings.Repeat("a", 40),
				"helm":                 map[string]any{}, "lastError": map[string]any{},
				"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": nowMs, "mountedCustomers": []any{slug}},
				"kubernetes": map[string]any{
					"status": "ready", "observedAt": nowMs, "totalPods": 1, "readyPods": 1,
					"pods": []any{map[string]any{"name": srcPodName, "uid": srcPodUID}},
				},
			}))
			check(db.FleetRegistry.Create(ctx, map[string]any{
				"gatewayId": to, "runtime": "cluster", "release": 1, "createdAt": 1, "lifecycle": "serving",
				"openclawHealthyBuild": strings.Repeat(tc.targetSHAChar, 40),
				"helm":                 map[string]any{}, "lastError": map[string]any{},
				"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": nowMs, "mountedCustomers": []any{}},
				"kubernetes": map[string]any{
					"status": "ready", "observedAt": nowMs, "totalPods": 1, "readyPods": 1,
					"pods": []any{map[string]any{"name": dstPodName, "uid": dstPodUID}},
				},
			}))

			check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 100, UpdatedAt: 100,
			}))
			check(db.Users.Patch(ctx, uid, map[string]any{
				"openclaw": map[string]any{"status": "complete"},
				"gateway":  map[string]any{"gatewayId": from, "gatewayAssignedAt": 100},
			}, nil))
			gen := 1
			check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{
				Kind: "agent", AgentID: agent, GatewayID: &from, Generation: &gen,
				StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", 100+i), Schema: fmt.Sprintf("agent_xret_%d", i), RecordedAt: 100,
			}))
			check(db.Users.SetActivationLease(ctx, uid, map[string]any{
				"leaseId": "lease-" + suffix, "generation": 1, "status": "active", "builderSlug": slug,
				"sourceGatewayId": "shared-old", "sourceAssignmentEpoch": 1, "targetGatewayId": from,
				"activationOperationId": "builder-activate-" + from + "-g1", "activeAt": 200, "returnRequestedAt": 300,
			}, platformstate.ActivationLeaseFence{HasLeaseID: true}))

			move := adminapi.PlacementMove{
				UID: uid, Slug: slug, From: from, To: to, ID: opID, Source: "builder-activation-lease",
			}
			_, admitErr := move.Enqueue(ctx, db, nowMs, false)
			if tc.wantSuccess {
				check(admitErr)
			} else {
				if admitErr == nil {
					t.Fatal("expected persistent builder mismatch to be refused at admission")
				}
				// Seed the operation + returning lease directly to also prove
				// controller execution refuses the persistent cross-build return.
				check(db.Users.SetActivationLease(ctx, uid, map[string]any{
					"leaseId": "lease-" + suffix, "generation": 1, "status": "returning", "builderSlug": slug,
					"sourceGatewayId": "shared-old", "sourceAssignmentEpoch": 1, "targetGatewayId": from,
					"activationOperationId": "builder-activate-" + from + "-g1", "activeAt": 200,
					"returnRequestedAt": 300, "returningAt": nowMs, "returnOperationId": opID,
				}, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
				check(db.Journal.CreateOperation(ctx, map[string]any{
					"id": opID, "kind": "migrate-user", "status": "pending", "origin": "automatic",
					"createdBy": "glm-controller-placement-policy", "createdAt": nowMs,
					"gatewayId": to, "inputUid": uid, "steps": []any{},
					"input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to, "source": "builder-activation-lease"},
				}))
			}

			srcGWTag := "8cb2452-oc2026.12.25@sha256:" + strings.Repeat("3", 64)
			srcEdgeTag := "8cb2452-oc2026.12.25@sha256:" + strings.Repeat("5", 64)
			dstGWTag := tc.targetTag + "@sha256:" + strings.Repeat(tc.targetGWChar, 64)
			dstEdgeTag := tc.targetTag + "@sha256:" + strings.Repeat(tc.targetEdgeChar, 64)
			k8sTransport := &crossBuildReturnKube{
				controllerPod: kube.K8sObject{
					Metadata: kube.ObjectMeta{Name: "glm-controller-0", Namespace: "ns", UID: "ctrl-uid"},
					Status: map[string]any{
						"phase": "Running",
						"containerStatuses": []any{
							map[string]any{"name": "glm-controller", "restartCount": 0, "state": map[string]any{"running": map[string]any{}}},
						},
					},
				},
				gateways: map[string]kube.K8sObject{
					from: gatewayPodObj(from, srcPodName, srcPodUID, srcIP,
						"reg/octogee-gateway-builder:"+srcGWTag, "reg/octogee-gateway-builder@sha256:"+strings.Repeat("3", 64),
						"reg/octogee-gateway-edge:"+srcEdgeTag, "reg/octogee-gateway-edge@sha256:"+strings.Repeat("5", 64)),
					to: gatewayPodObj(to, dstPodName, dstPodUID, dstIP,
						"reg/octogee-gateway:"+dstGWTag, "reg/octogee-gateway@sha256:"+strings.Repeat(tc.targetGWChar, 64),
						"reg/octogee-gateway-edge:"+dstEdgeTag, "reg/octogee-gateway-edge@sha256:"+strings.Repeat(tc.targetEdgeChar, 64)),
				},
			}

			preparedModes := map[string]bool{}
			pushedModes := map[string]bool{}
			finishedModes := map[string]bool{}
			surgeClient := &surge.SurgeRuntimeClient{
				PrivateKey: priv,
				Now:        func() time.Time { return now },
				Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
					host := req.URL.Hostname()
					isSource := host == srcIP
					jsonResp := func(payload map[string]any) (*http.Response, error) {
						raw, _ := json.Marshal(payload)
						return &http.Response{
							StatusCode: 200,
							Body:       io.NopCloser(strings.NewReader(string(raw))),
							Header:     http.Header{"Content-Type": []string{"application/json"}},
						}, nil
					}
					if req.Method == "GET" && req.URL.Path == "/health" {
						podUID := dstPodUID
						if isSource {
							podUID = srcPodUID
						}
						return jsonResp(map[string]any{
							"podUid":              podUID,
							"rsyncAttemptFencing": true,
							"status":              "ready",
						})
					}
					if req.Method == "GET" && req.URL.Path == "/surge-ready" {
						prelaunch := "none"
						if isSource {
							prelaunch = "serving"
						}
						return jsonResp(map[string]any{
							"handoffReleased": true,
							"openclawUp":      true,
							"prelaunchState":  prelaunch,
						})
					}
					if req.Method == "POST" && strings.HasPrefix(req.URL.Path, "/fleet-state/") {
						if isSource {
							return jsonResp(map[string]any{
								"gatewayId":                    from,
								"podUid":                       srcPodUID,
								"status":                       "ready",
								"version":                      "8cb2452-oc2026.12.25",
								"startedAt":                    1000,
								"customers":                    []string{slug},
								"migratingIn":                  []string{},
								"privateProjectCoachWorkspace": false,
							})
						}
						return jsonResp(map[string]any{
							"gatewayId":                    to,
							"podUid":                       dstPodUID,
							"status":                       "ready",
							"version":                      tc.targetTag,
							"startedAt":                    1000,
							"customers":                    []string{},
							"migratingIn":                  []string{},
							"privateProjectCoachWorkspace": false,
						})
					}
					var body map[string]any
					check(json.NewDecoder(req.Body).Decode(&body))
					action := strings.Split(req.URL.Path, "/")[1]
					rsp := map[string]any{"slug": slug, "migrationId": migID}
					switch action {
					case "quiesce":
						rsp["drained"] = true
						rsp["runningCount"] = 0
					case "schedules":
						rsp["op"] = body["op"]
						rsp["records"] = []any{}
						rsp["skipped"] = []any{}
						rsp["failed"] = []any{}
						rsp["removed"] = 0
						rsp["created"] = 0
						rsp["existing"] = 0
					case "flush":
						rsp["ok"] = true
					case "resume":
						rsp["resumed"] = true
					case "prepare-rsync-import":
						if isSource || body["migrationId"] != migID {
							rec := httptest.NewRecorder()
							rec.WriteHeader(409)
							return rec.Result(), nil
						}
						preparedModes[textField(body, "mode")] = true
						rsp["imported"] = true
						rsp["port"] = 4321
						rsp["certificatePem"] = "fixture-cert"
					case "push-rsync-state":
						mode := textField(body, "mode")
						if !isSource || body["migrationId"] != migID || !preparedModes[mode] {
							rec := httptest.NewRecorder()
							rec.WriteHeader(409)
							return rec.Result(), nil
						}
						pushedModes[mode] = true
						rsp["imported"] = true
					case "finish-rsync-import":
						mode := textField(body, "mode")
						if isSource || body["migrationId"] != migID || !pushedModes[mode] {
							rec := httptest.NewRecorder()
							rec.WriteHeader(409)
							return rec.Result(), nil
						}
						finishedModes[mode] = true
						rsp["imported"] = true
					case "verify":
						rsp["ready"] = true
						rsp["checks"] = map[string]bool{
							"customerDir": true,
							"mountMarked": true,
							"coachWired":  true,
						}
					case "unmount":
						rsp["unmounted"] = true
					default:
						rec := httptest.NewRecorder()
						rec.WriteHeader(404)
						return rec.Result(), nil
					}
					return jsonResp(rsp)
				}),
			}

			d := &deploymentReconciler{
				store:     db,
				k8s:       kube.NewClient("ns", k8sTransport),
				namespace: "ns",
				surge:     surgeClient,
				now:       func() time.Time { return now },
				env:       map[string]string{"POD_NAME": "glm-controller-0", "POD_UID": "ctrl-uid"},
				storeHandoff: func(_ context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error, _ bool) ([]migration.SourceAnchor, error) {
					if err := checkClaim(ctx); err != nil {
						return nil, err
					}
					return in.Anchors, nil
				},
			}

			op, err := db.Journal.GetOperation(ctx, opID)
			check(err)
			runErr := d.sharedMove(ctx, *op)
			if !tc.wantSuccess {
				if runErr == nil {
					t.Fatal("expected controller sharedMove to reject persistent cross-build return")
				}
				if tc.wantErr != nil && !errors.Is(runErr, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, runErr)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(runErr.Error(), tc.wantErrSubstr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrSubstr, runErr)
				}
				return
			}
			check(runErr)

			done, err := db.Journal.GetOperation(ctx, opID)
			check(err)
			row, err := db.Gateways.GetAssignment(ctx, to, uid)
			check(err)
			if done.Status != "succeeded" || done.CutoverCommittedAt == nil || row == nil || row.State != "serving" || row.Epoch != 3 ||
				!pushedModes["keys"] || !pushedModes["pre"] || !pushedModes["final"] || !finishedModes["final"] {
				t.Fatalf("ephemeral cross-build live return did not complete: status=%s err=%v cutover=%v row=%+v pushed=%v finished=%v", done.Status, done.Error, done.CutoverCommittedAt, row, pushedModes, finishedModes)
			}
		})
	}

	t.Run("building live-build mismatch never short-circuits on matching desired releases", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		sharedPayload := releasePayload("a", "1", "3", "5", "8cb2452-oc2026.12.25")
		const from, to = "shared-xmatch", "builder-xmatch"
		check(db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: from, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: sharedPayload, PayloadHash: helm.CanonicalFingerprint(sharedPayload),
		}))
		check(db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated",
			"ownerUid": "u-xmatch", "builderSlug": "xmatch", "sizingTier": "s", "sizingProfile": "small",
			"allocation": map[string]any{"leaseId": "lease-xmatch", "generation": 1, "claimedByUid": "u-xmatch"},
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: to, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: sharedPayload, PayloadHash: helm.CanonicalFingerprint(sharedPayload),
		}))
		d := &deploymentReconciler{store: db, now: func() time.Time { return now }}
		liveRel := 1
		state := migration.MoveState{
			Request: migration.HandoffRequest{From: from, To: to, BuilderLease: "lease-xmatch"},
			Source:  platformstate.GatewayRoot{GatewayID: from, GatewayClass: "shared", DesiredRelease: 1, LiveRelease: &liveRel},
			Target:  platformstate.GatewayRoot{GatewayID: to, GatewayClass: "isolated", DesiredRelease: 1, LiveRelease: &liveRel},
		}
		ok, err := d.builderReleasesCompatible(ctx, state, true, false, strings.Repeat("a", 40), strings.Repeat("b", 40), true)
		check(err)
		if ok {
			t.Fatal("expected live-build mismatch on building move to refuse matching desired releases without upgraded parked builder proof")
		}
		ok, err = d.builderReleasesCompatible(ctx, state, true, false, strings.Repeat("a", 40), "", true)
		check(err)
		if ok {
			t.Fatal("expected one-sided empty target build to refuse building move")
		}
		ok, err = d.builderReleasesCompatible(ctx, state, true, false, strings.Repeat("a", 40), strings.Repeat("a", 40), false)
		check(err)
		if !ok {
			t.Fatal("expected desired-release check to accept matching desired releases")
		}

		// Ephemeral return with matching or differing desired releases must refuse
		// unexplained live-build drift (where observed builds do not match each release).
		ephemGiB := 4
		ephemState := migration.MoveState{
			Request: migration.HandoffRequest{From: to, To: from, ReturnLease: "lease-xmatch", Diskless: true},
			Source: platformstate.GatewayRoot{
				GatewayID: to, GatewayClass: "isolated", DesiredRelease: 1, LiveRelease: &liveRel,
				Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease-xmatch", Generation: 1, ClaimedByUID: "u-xmatch", EphemeralHomeGiB: &ephemGiB},
			},
			Target: platformstate.GatewayRoot{GatewayID: from, GatewayClass: "shared", DesiredRelease: 1, LiveRelease: &liveRel},
		}
		ok, err = d.builderReleasesCompatible(ctx, ephemState, false, true, strings.Repeat("a", 40), strings.Repeat("b", 40), true)
		check(err)
		if ok {
			t.Fatal("expected ephemeral return to refuse unexplained live-build drift when desired releases match")
		}
		ok, err = d.builderReleasesCompatible(ctx, ephemState, false, true, strings.Repeat("a", 40), "", true)
		check(err)
		if ok {
			t.Fatal("expected ephemeral return to refuse one-sided empty target build")
		}
		// Unmeasured cross-build desired releases (A vs B) must also refuse if target
		// observed build drifted back to A instead of matching its desired release B.
		const toNewer = "shared-xmatchb"
		newerPayload := releasePayload("b", "2", "4", "6", "4b33151-oc2026.12.29")
		check(db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": toNewer, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: toNewer, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: newerPayload, PayloadHash: helm.CanonicalFingerprint(newerPayload),
		}))
		ephemDrift := ephemState
		ephemDrift.Request.To = toNewer
		ephemDrift.Target = platformstate.GatewayRoot{GatewayID: toNewer, GatewayClass: "shared", DesiredRelease: 1, LiveRelease: &liveRel}
		ok, err = d.builderReleasesCompatible(ctx, ephemDrift, false, true, strings.Repeat("a", 40), strings.Repeat("a", 40), false)
		check(err)
		if ok {
			t.Fatal("expected unmeasured ephemeral cross-build return to refuse target build drift from B to A")
		}
		ok, err = d.builderReleasesCompatible(ctx, ephemDrift, false, true, strings.Repeat("a", 40), strings.Repeat("b", 40), false)
		check(err)
		if !ok {
			t.Fatal("expected unmeasured ephemeral cross-build return to accept verified builds matching A and B")
		}
	})
}
